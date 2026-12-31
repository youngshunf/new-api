package ali

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/MoeForge/moego/ojson"
	"github.com/QuantumNous/new-api/common"
	relaycommon "github.com/QuantumNous/new-api/relay/common"
	"github.com/QuantumNous/new-api/relay/constant"
	relayhelper "github.com/QuantumNous/new-api/relay/helper"
	"github.com/QuantumNous/new-api/relaykit/dto"
	"github.com/QuantumNous/new-api/relaykit/types"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestConvertOpenAIRequestFiltersThinkingBudgetByUpstreamModel(t *testing.T) {
	tests := []struct {
		name          string
		requestModel  string
		upstreamModel string
		budget        string
		wantBudget    bool
		wantValue     int64
	}{
		{
			name:          "qwen",
			requestModel:  "qwen-plus",
			upstreamModel: "qwen-plus",
			budget:        "128",
			wantBudget:    true,
			wantValue:     128,
		},
		{
			name:          "qwq explicit zero",
			requestModel:  "qwq-32b",
			upstreamModel: "qwq-32b",
			budget:        "0",
			wantBudget:    true,
			wantValue:     0,
		},
		{
			name:          "unsupported upstream overrides qwen request",
			requestModel:  "qwen-plus",
			upstreamModel: "deepseek-r1",
			budget:        "128",
			wantBudget:    false,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			request := &dto.GeneralOpenAIRequest{
				Model:          tt.requestModel,
				EnableThinking: json.RawMessage(`true`),
				ThinkingBudget: json.RawMessage(tt.budget),
			}
			info := &relaycommon.RelayInfo{
				ChannelMeta: &relaycommon.ChannelMeta{
					UpstreamModelName: tt.upstreamModel,
				},
			}

			convertedValue, err := (&Adaptor{}).ConvertOpenAIRequest(nil, info, request)
			require.NoError(t, err)
			converted, ok := convertedValue.(*dto.GeneralOpenAIRequest)
			require.True(t, ok)

			if tt.wantBudget {
				assert.Equal(t, tt.budget, string(converted.ThinkingBudget))
			} else {
				assert.Nil(t, converted.ThinkingBudget)
			}

			encoded, err := common.Marshal(converted)
			require.NoError(t, err)

			assert.True(t, ojson.GetBytes(encoded, "enable_thinking").Bool())
			value := ojson.GetBytes(encoded, "thinking_budget")
			assert.Equal(t, tt.wantBudget, value.Exists())
			if tt.wantBudget {
				assert.Equal(t, tt.wantValue, value.Int())
			}
		})
	}
}

func TestConvertOpenAIRequestPreservesExplicitZeroForMappedQwenModel(t *testing.T) {
	const (
		clientModel   = "customer-model"
		upstreamModel = "Qwen/Qwen3-235B-A22B-Thinking-2507"
	)

	c, _ := gin.CreateTestContext(httptest.NewRecorder())
	c.Set("model_mapping", `{"customer-model":"Qwen/Qwen3-235B-A22B-Thinking-2507"}`)

	request := &dto.GeneralOpenAIRequest{
		Model:          clientModel,
		EnableThinking: json.RawMessage(`true`),
		ThinkingBudget: json.RawMessage(`0`),
	}
	info := &relaycommon.RelayInfo{
		OriginModelName: clientModel,
		ChannelMeta: &relaycommon.ChannelMeta{
			UpstreamModelName: clientModel,
		},
	}

	err := relayhelper.ModelMappedHelper(c, info, request)
	require.NoError(t, err)
	assert.True(t, info.IsModelMapped)
	assert.Equal(t, upstreamModel, info.UpstreamModelName)
	assert.Equal(t, upstreamModel, request.Model)

	convertedValue, err := (&Adaptor{}).ConvertOpenAIRequest(c, info, request)
	require.NoError(t, err)
	converted, ok := convertedValue.(*dto.GeneralOpenAIRequest)
	require.True(t, ok)
	assert.Equal(t, json.RawMessage(`0`), converted.ThinkingBudget)

	encoded, err := common.Marshal(converted)
	require.NoError(t, err)

	value := ojson.GetBytes(encoded, "thinking_budget")
	assert.True(t, value.Exists())
	assert.Equal(t, int64(0), value.Int())
}

// Image models the alibaba task plugin does not claim reach this adaptor only
// through a channel misconfiguration. The rejection is a client error that
// skips channel retries; a retryable 500 would be re-attempted on unrelated
// channels and still end as a 500 for the client.
func TestConvertImageRequestRejectsUnclaimedModelWithoutRetry(t *testing.T) {
	for _, name := range []string{"wanx-style-repaint-v1", "custom-image-model"} {
		info := &relaycommon.RelayInfo{ChannelMeta: &relaycommon.ChannelMeta{UpstreamModelName: name}}
		_, err := (&Adaptor{}).ConvertImageRequest(nil, info, dto.ImageRequest{Model: name, Prompt: "a cat"})
		var apiErr *types.NewAPIError
		require.ErrorAs(t, err, &apiErr, name)
		assert.Equal(t, http.StatusBadRequest, apiErr.StatusCode, name)
		assert.True(t, types.IsSkipRetryError(apiErr), name)
		assert.Contains(t, apiErr.Error(), name)
	}
}

// Claude clients reach DashScope two ways: models on the Anthropic-compatible
// list keep Claude Messages and get the cc_entrypoint marker block (block
// form verified live 2026-10-05; a plain string system did not search) and
// the agent billing key; other models are converted to compatible-mode Chat,
// where hosted web search becomes enable_search / search_options and a forced
// search is billed as one turbo call.
func TestConvertClaudeRequestWebSearch(t *testing.T) {
	t.Setenv(aliAnthropicMessagesModelsEnv, defaultAliAnthropicMessagesModels)
	const (
		chatModel      = "llama-4-scout"
		anthropicModel = "qwen3.8-flash"
		marker         = `{"type":"text","text":"x-anthropic-billing-header: cc_entrypoint=cli;"}`
		messages       = `"messages":[{"role":"user","content":"Weather?"}]`
		searchTool     = `{"type":"web_search_20250305","name":"web_search"}`
		forcedChoice   = `"tool_choice":{"type":"tool","name":"web_search"},`
	)
	domains := make([]string, 26)
	for i := range domains {
		domains[i] = fmt.Sprintf("d%d.example", i)
	}
	tooManyDomains, err := common.Marshal(domains)
	require.NoError(t, err)

	tests := []struct {
		name      string
		model     string
		body      string            // Claude request fields after model and max_tokens
		want      map[string]string // gjson path -> raw JSON; "" means absent
		wantCodes []string
		noCodes   []string
		wantTurbo int
	}{
		{
			name:  "auto search on Chat",
			model: chatModel,
			body:  messages + `,"tools":[` + searchTool + `]`,
			want:  map[string]string{"enable_search": "true", "search_options": "", "tool_choice": "", "web_search_options": ""},
		},
		{
			name:      "forced search on Chat",
			model:     chatModel,
			body:      forcedChoice + messages + `,"tools":[` + searchTool + `]`,
			want:      map[string]string{"enable_search": "true", "search_options": `{"forced_search":true}`, "tool_choice": "", "web_search_options": ""},
			wantTurbo: 1,
		},
		{
			name:    "allowed domains become assigned_site_list",
			model:   chatModel,
			body:    messages + `,"tools":[{"type":"web_search_20250305","name":"web_search","allowed_domains":["a.example","b.example"]}]`,
			want:    map[string]string{"search_options": `{"assigned_site_list":["a.example","b.example"]}`},
			noCodes: []string{"unsupported_domain_filter"},
		},
		{
			name:      "more than 25 allowed domains are dropped",
			model:     chatModel,
			body:      messages + `,"tools":[{"type":"web_search_20250305","name":"web_search","allowed_domains":` + string(tooManyDomains) + `}]`,
			want:      map[string]string{"enable_search": "true", "search_options": ""},
			wantCodes: []string{"unsupported_domain_filter"},
		},
		{
			name:      "search limits and excluded domains are semantic loss",
			model:     chatModel,
			body:      messages + `,"tools":[{"type":"web_search_20250305","name":"web_search","max_uses":2,"blocked_domains":["a.example"]}]`,
			want:      map[string]string{"enable_search": "true"},
			wantCodes: []string{"unsupported_search_limit", "unsupported_domain_filter"},
		},
		{
			name:      "user location is presentation loss",
			model:     chatModel,
			body:      messages + `,"tools":[{"type":"web_search_20250305","name":"web_search","user_location":{"type":"approximate","city":"Paris"}}]`,
			want:      map[string]string{"enable_search": "true", "search_options": ""},
			wantCodes: []string{"unsupported_search_tuning"},
		},
		{
			name:  "marker without system",
			model: anthropicModel,
			body:  messages + `,"tools":[` + searchTool + `]`,
			want:  map[string]string{"system": `[` + marker + `]`},
		},
		{
			name:  "marker before string system",
			model: anthropicModel,
			body:  `"system":"Be brief.",` + messages + `,"tools":[` + searchTool + `]`,
			want:  map[string]string{"system": `[` + marker + `,{"type":"text","text":"Be brief."}]`},
		},
		{
			name:  "marker before array system",
			model: anthropicModel,
			body:  `"system":[{"type":"text","text":"Be brief."}],` + messages + `,"tools":[` + searchTool + `]`,
			want:  map[string]string{"system": `[` + marker + `,{"type":"text","text":"Be brief."}]`},
		},
		{
			name:  "marker for empty array system",
			model: anthropicModel,
			body:  `"system":[],` + messages + `,"tools":[` + searchTool + `]`,
			want:  map[string]string{"system": `[` + marker + `]`},
		},
		{
			name:  "marker already sent by the client",
			model: anthropicModel,
			body:  `"system":"x-anthropic-billing-header: cc_version=2.1; cc_entrypoint=cli;",` + messages + `,"tools":[` + searchTool + `]`,
			want:  map[string]string{"system": `"x-anthropic-billing-header: cc_version=2.1; cc_entrypoint=cli;"`},
		},
		{
			name:  "no marker without a search tool",
			model: anthropicModel,
			body:  `"system":"Be brief.",` + messages + `,"tools":[{"name":"f","input_schema":{"type":"object"}}]`,
			want:  map[string]string{"system": `"Be brief."`},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			c, _ := gin.CreateTestContext(httptest.NewRecorder())
			info := &relaycommon.RelayInfo{
				RelayFormat:     types.RelayFormatClaude,
				OriginModelName: tt.model,
				ChannelMeta:     &relaycommon.ChannelMeta{UpstreamModelName: tt.model},
			}
			adaptor := &Adaptor{}
			adaptor.Init(info)
			var request dto.ClaudeRequest
			require.NoError(t, common.UnmarshalJsonStr(`{"model":"`+tt.model+`","max_tokens":64,`+tt.body+`}`, &request))
			var converted any
			for range 2 { // converting the same request twice adds one marker
				converted, err = adaptor.ConvertClaudeRequest(c, info, &request)
				require.NoError(t, err)
			}
			wire, err := common.Marshal(converted)
			require.NoError(t, err)
			for path, want := range tt.want {
				value := ojson.GetBytes(wire, path)
				if want == "" {
					assert.False(t, value.Exists(), "%s in %s", path, wire)
					continue
				}
				assert.JSONEq(t, want, value.Raw, path)
			}
			var codes []string
			for _, diagnostic := range info.ConversionDiagnostics() {
				codes = append(codes, diagnostic.Code)
			}
			for _, code := range tt.wantCodes {
				assert.Contains(t, codes, code)
			}
			for _, code := range tt.noCodes {
				assert.NotContains(t, codes, code)
			}
			turbo := 0
			if info.ResponsesUsageInfo != nil && info.ResponsesUsageInfo.BuiltInTools[aliSearchTurboKey] != nil {
				turbo = info.ResponsesUsageInfo.BuiltInTools[aliSearchTurboKey].CallCount
			}
			assert.Equal(t, tt.wantTurbo, turbo)
			wantKey := ""
			if tt.model == anthropicModel {
				wantKey = aliSearchAgentKey
			}
			assert.Equal(t, wantKey, info.WebSearchBillingKey)
		})
	}
}

// DashScope Responses bills web search like the agent strategy and reports
// the count in usage.x_tools; it replaces the web_search_call items counted
// under the protocol keys.
func TestAliResponsesWebSearchUsage(t *testing.T) {
	for _, raw := range []string{
		`{"status":"completed","usage":{"x_tools":{"web_search":{"count":2}}}}`,
		`{"type":"response.completed","response":{"usage":{"x_tools":{"web_search":{"count":2}}}}}`,
	} {
		info := &relaycommon.RelayInfo{
			RelayMode:   constant.RelayModeResponses,
			RelayFormat: types.RelayFormatOpenAIResponses,
			ChannelMeta: &relaycommon.ChannelMeta{ChannelBaseUrl: "https://dashscope.invalid"},
		}
		adaptor := &Adaptor{}
		adaptor.Init(info)
		url, err := adaptor.GetRequestURL(info)
		require.NoError(t, err)
		assert.Equal(t, "https://dashscope.invalid/compatible-mode/v1/responses", url)

		info.CountBillableToolCall(dto.BuildInCallWebSearchCall, "")
		info.ApplyVendorToolUsage([]byte(raw))
		counts := map[string]int{}
		for name, tool := range info.ResponsesUsageInfo.BuiltInTools {
			counts[name] = tool.CallCount
		}
		assert.Equal(t, map[string]int{aliSearchAgentKey: 2, dto.BuildInToolWebSearch: 0, dto.BuildInToolWebSearchPreview: 0}, counts, raw)
	}
}

// Bailian multimodal embedding models are served only by the native
// multimodal-embedding endpoint, which takes input.contents; text embedding
// models keep compatible mode and the OpenAI body.
func TestEmbeddingRequestByModel(t *testing.T) {
	const (
		base       = "https://dashscope.invalid"
		nativePath = "/api/v1/services/embeddings/multimodal-embedding/multimodal-embedding"
	)
	tests := []struct {
		model    string
		request  string // OpenAI embedding request fields after model
		wantPath string
		wantBody string // "" means a conversion error
	}{
		{
			model:    "qwen3-vl-embedding",
			request:  `"input":"a cat"`,
			wantPath: nativePath,
			wantBody: `{"model":"qwen3-vl-embedding","input":{"contents":[{"text":"a cat"}]}}`,
		},
		{
			model:    "tongyi-embedding-vision-plus-2026-03-06",
			request:  `"input":["a cat","a dog"],"dimensions":1024`,
			wantPath: nativePath,
			wantBody: `{"model":"tongyi-embedding-vision-plus-2026-03-06","input":{"contents":[{"text":"a cat"},{"text":"a dog"}]},"parameters":{"dimension":1024}}`,
		},
		{
			model: "multimodal-embedding-v1",
			request: `"input":[{"type":"text","text":"a cat"},` +
				`{"type":"image_url","image_url":{"url":"data:image/png;base64,iVBORw0KGgo="}},` +
				`{"type":"video_url","video_url":{"url":"https://example.com/cat.mp4"}}]`,
			wantPath: nativePath,
			wantBody: `{"model":"multimodal-embedding-v1","input":{"contents":[{"text":"a cat"},` +
				`{"image":"data:image/png;base64,iVBORw0KGgo="},{"video":"https://example.com/cat.mp4"}]}}`,
		},
		{
			model:    "qwen3-vl-embedding",
			request:  `"input":[{"type":"image_url","image_url":{"url":""}}]`,
			wantPath: nativePath,
		},
		{
			model:    "text-embedding-v4",
			request:  `"input":"a cat","dimensions":1024`,
			wantPath: "/compatible-mode/v1/embeddings",
			wantBody: `{"model":"text-embedding-v4","input":"a cat","dimensions":1024}`,
		},
	}
	for _, tt := range tests {
		info := &relaycommon.RelayInfo{
			RelayMode:   constant.RelayModeEmbeddings,
			RelayFormat: types.RelayFormatEmbedding,
			ChannelMeta: &relaycommon.ChannelMeta{ChannelBaseUrl: base, UpstreamModelName: tt.model},
		}
		url, err := (&Adaptor{}).GetRequestURL(info)
		require.NoError(t, err, tt.request)
		assert.Equal(t, base+tt.wantPath, url, tt.request)

		var request dto.EmbeddingRequest
		require.NoError(t, common.UnmarshalJsonStr(`{"model":"`+tt.model+`",`+tt.request+`}`, &request))
		converted, err := (&Adaptor{}).ConvertEmbeddingRequest(nil, info, request)
		if tt.wantBody == "" {
			assert.Error(t, err, tt.request)
			continue
		}
		require.NoError(t, err, tt.request)
		wire, err := common.Marshal(converted)
		require.NoError(t, err)
		assert.JSONEq(t, tt.wantBody, string(wire), tt.request)
	}
}

// The native response becomes an OpenAI embedding list. prompt_tokens is all
// billable input and image_tokens its visual part, priced at the image ratio;
// output_tokens is not priced and never billed. A response without usage
// bills the request estimate.
func TestMultimodalEmbeddingResponse(t *testing.T) {
	tests := []struct {
		name      string
		model     string
		body      string
		estimate  int
		wantData  []dto.EmbeddingResponseItem
		wantUsage *dto.Usage // nil means an upstream error
	}{
		{
			name:  "visual tokens reported apart",
			model: "qwen3-vl-embedding",
			body: `{"output":{"embeddings":[{"index":0,"embedding":[0.1,-0.2],"type":"text"},{"index":1,"embedding":[0.3,0.4],"type":"image"}]},` +
				`"usage":{"input_tokens":43,"image_tokens":1247,"total_tokens":1290},"request_id":"r1"}`,
			wantData: []dto.EmbeddingResponseItem{
				{Object: "embedding", Index: 0, Embedding: []float64{0.1, -0.2}},
				{Object: "embedding", Index: 1, Embedding: []float64{0.3, 0.4}},
			},
			wantUsage: &dto.Usage{PromptTokens: 1290, TotalTokens: 1290,
				PromptTokensDetails: dto.InputTokenDetails{TextTokens: 43, ImageTokens: 1247}},
		},
		{
			name:  "input_tokens split in input_tokens_details",
			model: "tongyi-embedding-vision-plus",
			body: `{"output":{"embeddings":[{"index":0,"embedding":[0.5],"type":"fused"}]},` +
				`"usage":{"input_tokens":903,"input_tokens_details":{"image_tokens":896,"text_tokens":7},"output_tokens":3,"total_tokens":906},"request_id":"r2"}`,
			wantData: []dto.EmbeddingResponseItem{{Object: "embedding", Index: 0, Embedding: []float64{0.5}}},
			wantUsage: &dto.Usage{PromptTokens: 903, TotalTokens: 903,
				PromptTokensDetails: dto.InputTokenDetails{TextTokens: 7, ImageTokens: 896}},
		},
		{
			name:      "no usage bills the estimate",
			model:     "qwen3-vl-embedding",
			body:      `{"output":{"embeddings":[{"index":0,"embedding":[0.5],"type":"text"}]},"request_id":"r3"}`,
			estimate:  12,
			wantData:  []dto.EmbeddingResponseItem{{Object: "embedding", Index: 0, Embedding: []float64{0.5}}},
			wantUsage: &dto.Usage{PromptTokens: 12, TotalTokens: 12},
		},
		{
			name:  "error code in a 200 body",
			model: "qwen3-vl-embedding",
			body:  `{"code":"InvalidParameter","message":"The input is invalid.","request_id":"r4"}`,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			w := httptest.NewRecorder()
			c, _ := gin.CreateTestContext(w)
			info := &relaycommon.RelayInfo{
				RelayMode:   constant.RelayModeEmbeddings,
				RelayFormat: types.RelayFormatEmbedding,
				ChannelMeta: &relaycommon.ChannelMeta{UpstreamModelName: tt.model},
			}
			info.SetEstimatePromptTokens(tt.estimate)
			resp := &http.Response{StatusCode: http.StatusOK, Header: http.Header{}, Body: io.NopCloser(strings.NewReader(tt.body))}

			usage, apiErr := (&Adaptor{}).DoResponse(c, resp, info)
			if tt.wantUsage == nil {
				require.NotNil(t, apiErr)
				assert.Equal(t, http.StatusInternalServerError, apiErr.StatusCode)
				assert.Equal(t, "InvalidParameter", string(apiErr.GetErrorCode()))
				assert.Empty(t, w.Body.String())
				return
			}
			require.Nil(t, apiErr)
			assert.Equal(t, tt.wantUsage, usage)

			var got dto.EmbeddingResponse
			require.NoError(t, common.Unmarshal(w.Body.Bytes(), &got))
			assert.Equal(t, dto.EmbeddingResponse{Object: "list", Data: tt.wantData, Model: tt.model, Usage: *tt.wantUsage}, got)
		})
	}
}

// ocr_options moves a chat completion to the native endpoint; the answer comes
// back as a chat completion whose content is the recognition result.
func TestOCRChatCompletion(t *testing.T) {
	const (
		base  = "https://dashscope.invalid"
		image = `{"type":"image_url","image_url":{"url":"data:image/png;base64,iVBORw0KGgo=","max_pixels":8388608}}`
	)
	newInfo := func(stream bool) *relaycommon.RelayInfo {
		return &relaycommon.RelayInfo{
			RelayMode:   constant.RelayModeChatCompletions,
			RelayFormat: types.RelayFormatOpenAI,
			IsStream:    stream,
			ChannelMeta: &relaycommon.ChannelMeta{ChannelBaseUrl: base, UpstreamModelName: "qwen3.5-ocr"},
		}
	}
	convert := func(t *testing.T, a *Adaptor, info *relaycommon.RelayInfo, body string) (any, error) {
		var request dto.GeneralOpenAIRequest
		require.NoError(t, common.UnmarshalJsonStr(body, &request))
		return a.ConvertOpenAIRequest(nil, info, &request)
	}
	body := func(options, content string) string {
		return `{"model":"qwen3.5-ocr"` + options + `,"messages":[{"role":"user","content":[` + content + `]}]}`
	}
	const options = `,"ocr_options":{"task":"advanced_recognition"}`

	a, info := &Adaptor{}, newInfo(false)
	converted, err := convert(t, a, info, body(options+`,"max_tokens":6000`, image))
	require.NoError(t, err)
	wire, err := common.Marshal(converted)
	require.NoError(t, err)
	assert.JSONEq(t, `{"model":"qwen3.5-ocr","input":{"messages":[{"role":"user","content":[`+
		`{"image":"data:image/png;base64,iVBORw0KGgo=","max_pixels":8388608,"enable_rotate":false}]}]},`+
		`"parameters":{"ocr_options":{"task":"advanced_recognition"},"max_tokens":6000}}`, string(wire))
	url, err := a.GetRequestURL(info)
	require.NoError(t, err)
	assert.Equal(t, base+"/api/v1/services/aigc/multimodal-generation/generation", url)

	// Without ocr_options the same model stays in compatible mode.
	plain := &Adaptor{}
	_, err = convert(t, plain, newInfo(false), body("", image))
	require.NoError(t, err)
	url, err = plain.GetRequestURL(newInfo(false))
	require.NoError(t, err)
	assert.Equal(t, base+"/compatible-mode/v1/chat/completions", url)

	for name, rejected := range map[string]struct {
		body   string
		stream bool
	}{
		"unknown task":      {body: body(`,"ocr_options":{"task":"table_parsing"}`, image)},
		"text part":         {body: body(options, image+`,{"type":"text","text":"read it"}`)},
		"only text":         {body: body(options, `{"type":"text","text":"read it"}`)},
		"two images":        {body: body(options, image+`,`+image)},
		"fractional pixels": {body: body(options, `{"type":"image_url","image_url":{"url":"data:x","max_pixels":1.5}}`)},
		"stream":            {body: body(options, image), stream: true},
	} {
		_, err := convert(t, &Adaptor{}, newInfo(rejected.stream), rejected.body)
		var apiErr *types.NewAPIError
		require.ErrorAs(t, err, &apiErr, name)
		assert.Equal(t, http.StatusBadRequest, apiErr.StatusCode, name)
	}

	respond := func(upstream string) (*httptest.ResponseRecorder, any, *types.NewAPIError) {
		w := httptest.NewRecorder()
		c, _ := gin.CreateTestContext(w)
		resp := &http.Response{StatusCode: http.StatusOK, Header: http.Header{}, Body: io.NopCloser(strings.NewReader(upstream))}
		usage, apiErr := a.DoResponse(c, resp, info)
		return w, usage, apiErr
	}

	w, usage, apiErr := respond(`{"output":{"choices":[{"finish_reason":"length","message":{"content":[{"ocr_result":` +
		`{"words_info":[{"text":"午饭 35","rotate_rect":[398,153,134,27,90],"location":[1,2]}]}}]}}]},` +
		`"usage":{"input_tokens":2100,"output_tokens":400,"image_tokens":2048},"request_id":"r1"}`)
	require.Nil(t, apiErr)
	assert.Equal(t, &dto.Usage{PromptTokens: 2100, CompletionTokens: 400, TotalTokens: 2500,
		PromptTokensDetails: dto.InputTokenDetails{ImageTokens: 2048}}, usage)
	var response dto.OpenAITextResponse
	require.NoError(t, common.Unmarshal(w.Body.Bytes(), &response))
	require.Len(t, response.Choices, 1)
	assert.Equal(t, "length", response.Choices[0].FinishReason)
	assert.JSONEq(t, `{"words_info":[{"text":"午饭 35","rotate_rect":[398,153,134,27,90]}]}`, response.Choices[0].Message.StringContent())

	// Negative upstream counts must never turn into a credit.
	info.SetEstimatePromptTokens(7)
	_, usage, apiErr = respond(`{"output":{"choices":[{"message":{"content":[{"ocr_result":{}}]}}]},"usage":{"input_tokens":-5,"output_tokens":-9}}`)
	require.Nil(t, apiErr)
	assert.Equal(t, &dto.Usage{PromptTokens: 7, TotalTokens: 7}, usage)

	// A truncated answer without a result is still reported and billed.
	w, usage, apiErr = respond(`{"output":{"choices":[{"finish_reason":"length","message":{"content":[{"text":"half"}]}}]},"usage":{"input_tokens":10,"output_tokens":4096}}`)
	require.Nil(t, apiErr)
	assert.Equal(t, 4106, usage.(*dto.Usage).TotalTokens)
	response = dto.OpenAITextResponse{}
	require.NoError(t, common.Unmarshal(w.Body.Bytes(), &response))
	assert.Equal(t, "length", response.Choices[0].FinishReason)
	assert.Empty(t, response.Choices[0].Message.StringContent())

	// No recognition result is a failure, not an image without text.
	for _, upstream := range []string{
		`{"output":{"choices":[{"message":{"content":[{"text":"sorry"}]}}]}}`,
		`{"code":"InvalidParameter","message":"bad image","request_id":"r2"}`,
	} {
		w, _, apiErr = respond(upstream)
		require.NotNil(t, apiErr, upstream)
		assert.Equal(t, http.StatusInternalServerError, apiErr.StatusCode, upstream)
		assert.Empty(t, w.Body.String(), upstream)
	}
}
