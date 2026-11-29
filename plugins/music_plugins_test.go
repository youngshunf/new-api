package plugins_test

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/dto"
	"github.com/QuantumNous/new-api/middleware"
	"github.com/QuantumNous/new-api/pkg/jsplugin"
	"github.com/QuantumNous/new-api/pluginkit"
	builtinplugins "github.com/QuantumNous/new-api/plugins"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// 以下应答样例取自 Kie.ai 实测原文，只留解析用到的字段，音频地址换成示例域名。
const (
	kieCreated        = `{"code":200,"msg":"success","data":{"taskId":"31ef814a576927eb2b552cac32b070e9"}}`
	kieDurationError  = `{"code":422,"msg":"duration must be between 10 and 360 seconds","data":null}`
	kieUnknownTask    = `{"code":422,"msg":"recordInfo is null","data":null}`
	kieRecordSuccess  = `{"code":200,"msg":"success","data":{"taskId":"t1","state":"success","failCode":null,"failMsg":null,"resultJson":"{\"code\":200,\"data\":[{\"audio_url\":\"https://media.example/a.mp3\",\"duration\":158.0},{\"audio_url\":\"https://media.example/b.mp3\",\"duration\":72.4}]}","response":{"code":200,"msg":"success","data":[{"audio_url":"https://media.example/a.mp3","duration":158.0},{"audio_url":"https://media.example/b.mp3","duration":72.4}]}}}`
	kieRecordRejected = `{"code":200,"msg":"success","data":{"taskId":"t1","state":"fail","failCode":"400","failMsg":"Your tags contain artist name taylor swift","response":{"code":400,"msg":"Your tags contain artist name taylor swift"}}}`
)

func loadMusicPlugin(t *testing.T) (*jsplugin.LoadedPlugin, *jsplugin.Registry) {
	t.Helper()
	source, err := builtinplugins.Source("kie-suno")
	require.NoError(t, err)
	registry := jsplugin.NewRegistry()
	plugin, err := registry.RegisterFactory(source, jsplugin.Options{Key: "kie-suno"})
	require.NoError(t, err)
	return plugin, registry
}

// musicJSON 把钩子返回值或应答样例归一成 JSON 值，断言与引擎内部类型无关。
func musicJSON(t *testing.T, value any) any {
	t.Helper()
	encoded, isText := value.(string)
	if !isText {
		raw, err := common.Marshal(value)
		require.NoError(t, err)
		encoded = string(raw)
	}
	var decoded any
	require.NoError(t, common.UnmarshalJsonStr(encoded, &decoded))
	return decoded
}

func TestMusicKieSunoManifest(t *testing.T) {
	plugin, registry := loadMusicPlugin(t)
	meta := plugin.Meta
	assert.Equal(t, "1.0.0", meta.Version)
	assert.Equal(t, "per_task", meta.FetchMode)
	assert.Equal(t, []string{"suno-v6"}, meta.Models)
	assert.Equal(t, "https://api.kie.ai", meta.BaseURL)
	assert.False(t, meta.SubmitReplaySafe(), "Kie.ai has no idempotency key")
	assert.Empty(t, meta.ChannelTypes)
	assert.Empty(t, meta.AllowedHosts, "the audio host must not become reachable with the channel key")
	assert.Equal(t, jsplugin.UsageFieldSchema{
		Type: "number", Unit: "count",
		UnitLabel:   pluginkit.LocalizedText{"en": "generation", "zh": "次"},
		Description: pluginkit.LocalizedText{"en": "Music generation unit price", "zh": "音乐生成单价"},
	}, meta.UsageSchema["generations"])

	binding, found := registry.Generation().LookupDeclaredRoute(http.MethodPost, "/v1/music/generations")
	require.True(t, found)
	assert.Equal(t, jsplugin.RouteTypeSubmit, binding.Route.Type)
}

func TestMusicKieSunoNativeSubmit(t *testing.T) {
	plugin, _ := loadMusicPlugin(t)
	decode := func(body string) (any, error) {
		decoded, err := plugin.CallRouteDecode(t.Context(), 0, "submitMusic", jsplugin.RouteRequestContext{
			Path: "/v1/music/generations", Method: http.MethodPost,
			Body: map[string]any{"kind": "json", "value": musicJSON(t, body)},
		})
		return decoded.Value, err
	}

	value, err := decode(`{"model":"suno-v6","mode":"lyrics_to_song","prompt":" warm pop ","lyrics":"[verse]\nhello","duration_seconds":180,"callBackUrl":"https://hook.example"}`)
	require.NoError(t, err)
	assert.Equal(t, musicJSON(t, `{"kind":"submit","model":"suno-v6","requestBody":{"model":"suno-v6","mode":"lyrics_to_song","prompt":"warm pop","lyrics":"[verse]\nhello","duration_seconds":180}}`), musicJSON(t, value))

	value, err = decode(`{"model":"suno-v6","mode":"text_to_instrumental","prompt":"calm piano"}`)
	require.NoError(t, err)
	assert.Equal(t, musicJSON(t, `{"kind":"submit","model":"suno-v6","requestBody":{"model":"suno-v6","mode":"text_to_instrumental","prompt":"calm piano"}}`), musicJSON(t, value))

	for name, body := range map[string]string{
		"missing model":             `{"mode":"text_to_instrumental","prompt":"p"}`,
		"unknown mode":              `{"model":"suno-v6","mode":"text_to_song","prompt":"p"}`,
		"blank prompt":              `{"model":"suno-v6","mode":"text_to_instrumental","prompt":"  "}`,
		"instrumental with lyrics":  `{"model":"suno-v6","mode":"text_to_instrumental","prompt":"p","lyrics":"l"}`,
		"song without lyrics":       `{"model":"suno-v6","mode":"lyrics_to_song","prompt":"p"}`,
		"duration is not a integer": `{"model":"suno-v6","mode":"text_to_instrumental","prompt":"p","duration_seconds":"60"}`,
	} {
		_, err = decode(body)
		assert.Error(t, err, name)
	}

	rendered, err := plugin.Engine.CallMember(t.Context(), "native", "musicSubmitted", map[string]any{}, map[string]any{"task_id": "task_public", "status": "NOT_START"})
	require.NoError(t, err)
	assert.Equal(t, musicJSON(t, `{"task_id":"task_public","status":"queued"}`), musicJSON(t, rendered))
}

func TestMusicKieSunoSubmitRequest(t *testing.T) {
	plugin, _ := loadMusicPlugin(t)
	build := func(requestBody map[string]any) any {
		value, err := plugin.Engine.Call(t.Context(), "buildSubmitRequest", map[string]any{
			"baseUrl": "https://api.kie.ai", "apiKey": "kie-key", "model": "suno-v6", "upstreamModel": "suno-v6", "requestBody": requestBody,
		})
		require.NoError(t, err)
		return musicJSON(t, value)
	}
	descriptor := func(input map[string]any) any {
		return musicJSON(t, map[string]any{
			"url": "https://api.kie.ai/api/v1/jobs/createTask", "method": "POST",
			"headers": map[string]any{"Authorization": "Bearer kie-key", "Content-Type": "application/json"},
			"body":    map[string]any{"model": "ai-music-api/generate", "input": input},
		})
	}

	// 标题按字符截断：第 80 个字符是代理对，按 UTF-16 截会切坏。
	title := strings.Repeat("曲", 79) + "🎵"
	prompt := title + "尾声"
	assert.Equal(t, descriptor(map[string]any{
		"custom_mode": true, "instrumental": true, "model": "V6", "title": title, "style": prompt,
	}), build(map[string]any{"mode": "text_to_instrumental", "prompt": prompt, "lyrics": "ignored"}))

	assert.Equal(t, descriptor(map[string]any{
		"custom_mode": true, "instrumental": false, "model": "V6", "title": "warm pop", "style": "warm pop",
		"lyrics": "[verse]\nhello", "duration": 180,
	}), build(map[string]any{"mode": "lyrics_to_song", "prompt": "warm pop", "lyrics": "[verse]\nhello", "duration_seconds": 180}))
}

func TestMusicKieSunoSubmitResponse(t *testing.T) {
	plugin, _ := loadMusicPlugin(t)
	// 经 CallParseSubmitResponse：宿主在这里拒绝空 taskId，immediate 失败也不例外。
	submit := func(body string) pluginkit.SubmitResult {
		result, err := plugin.CallParseSubmitResponse(t.Context(), map[string]any{"publicTaskId": "task_public"},
			pluginkit.SubmitResponse{StatusCode: http.StatusOK, Body: musicJSON(t, body)})
		require.NoError(t, err)
		return result
	}

	accepted := submit(kieCreated)
	assert.Equal(t, "31ef814a576927eb2b552cac32b070e9", accepted.TaskID)
	assert.Nil(t, accepted.Immediate)

	for name, tc := range map[string]struct{ body, reason string }{
		"input rejected":  {kieDurationError, "input_rejected: duration must be between 10 and 360 seconds"},
		"vendor key":      {`{"code":401,"msg":"You do not have access permissions"}`, "You do not have access permissions"},
		"vendor arrears":  {`{"code":402,"msg":"Insufficient credits"}`, "Insufficient credits"},
		"vendor limit":    {`{"code":429,"msg":"Call frequency too high"}`, "Call frequency too high"},
		"vendor fault":    {`{"code":500,"msg":""}`, "music generation failed with vendor code 500"},
		"missing task id": {`{"code":200,"msg":"success","data":null}`, "music generation returned no task id"},
		"not JSON":        {`"<html>maintenance</html>"`, "music generation failed without a vendor code"},
	} {
		result := submit(tc.body)
		assert.Equal(t, "task_public", result.TaskID, name)
		require.NotNil(t, result.Immediate, name)
		assert.Equal(t, "FAILURE", result.Immediate.Status, name)
		assert.Equal(t, tc.reason, result.Immediate.Reason, name)
	}
}

func TestMusicKieSunoPollResults(t *testing.T) {
	plugin, _ := loadMusicPlugin(t)
	query, err := plugin.Engine.Call(t.Context(), "buildQueryRequest", map[string]any{"baseUrl": "https://api.kie.ai", "apiKey": "kie-key", "taskId": "a b"})
	require.NoError(t, err)
	assert.Equal(t, musicJSON(t, `{"url":"https://api.kie.ai/api/v1/jobs/recordInfo?taskId=a%20b","method":"GET","headers":{"Authorization":"Bearer kie-key"}}`), musicJSON(t, query))

	state := func(value string) string { return `{"code":200,"data":{"state":"` + value + `"}}` }
	for name, tc := range map[string]struct{ body, status, reason string }{
		"waiting":               {state("waiting"), "QUEUED", ""},
		"queuing":               {state("queuing"), "QUEUED", ""},
		"generating":            {state("generating"), "IN_PROGRESS", ""},
		"success":               {kieRecordSuccess, "SUCCESS", ""},
		"success without audio": {`{"code":200,"data":{"state":"success","response":{"data":[{"audio_url":""}]}}}`, "UNKNOWN", ""},
		"input rejected":        {kieRecordRejected, "FAILURE", "input_rejected: Your tags contain artist name taylor swift"},
		"other failure":         {`{"code":200,"data":{"state":"fail","failCode":"500","failMsg":"Internal error"}}`, "FAILURE", "Internal error"},
		"unknown state":         {state("paused"), "UNKNOWN", ""},
		"query error":           {kieUnknownTask, "UNKNOWN", ""},
		"query error with data": {`{"code":500,"data":{"state":"success"}}`, "UNKNOWN", ""},
		"not JSON":              {`"<html></html>"`, "UNKNOWN", ""},
	} {
		result, err := plugin.CallParseTaskResult(t.Context(), map[string]any{"taskId": "t1"}, musicJSON(t, tc.body), map[string]any{"status": 200})
		require.NoError(t, err, name)
		assert.Equal(t, tc.status, result.Status, name)
		if tc.reason != "" {
			assert.Equal(t, tc.reason, result.Reason, name)
		}
	}
}

func TestMusicKieSunoArtifacts(t *testing.T) {
	plugin, _ := loadMusicPlugin(t)
	list := func(status, data string) any {
		value, err := plugin.Engine.Call(t.Context(), "listArtifacts", map[string]any{"status": status, "data": musicJSON(t, data)})
		require.NoError(t, err)
		return musicJSON(t, value)
	}
	content := func(key, data string) (any, error) {
		value, err := plugin.Engine.Call(t.Context(), "buildContentRequest", map[string]any{
			"artifactKey": key, "data": musicJSON(t, data), "apiKey": "kie-key", "authHeader": "Bearer kie-key",
			"clientRequest": map[string]any{"method": http.MethodHead},
		})
		return musicJSON(t, value), err
	}
	both := musicJSON(t, `[{"key":"audio-1","type":"audio","mimeType":"audio/mpeg"},{"key":"audio-2","type":"audio","mimeType":"audio/mpeg"}]`)
	threeTracks := `{"code":200,"data":{"state":"success","response":{"data":[{"audio_url":"https://media.example/1.mp3"},{"audio_url":""},{"audio_url":"https://media.example/2.mp3"},{"audio_url":"https://media.example/3.mp3"}]}}}`
	onlyResultJSON := `{"code":200,"data":{"state":"success","resultJson":"{\"data\":[{\"audio_url\":\"https://media.example/r.mp3\"}]}"}}`

	assert.Equal(t, both, list("SUCCESS", kieRecordSuccess))
	assert.Equal(t, both, list("SUCCESS", threeTracks))
	assert.Equal(t, musicJSON(t, `[{"key":"audio-1","type":"audio","mimeType":"audio/mpeg"}]`), list("SUCCESS", onlyResultJSON))
	assert.Equal(t, musicJSON(t, `[]`), list("IN_PROGRESS", kieRecordSuccess))
	assert.Equal(t, musicJSON(t, `[]`), list("SUCCESS", `{"code":200,"data":{"state":"success","resultJson":"not json"}}`))

	// 音频在另一个域名且公开可读：固定 GET、不带任何渠道凭据。
	for key, tc := range map[string]struct{ data, url string }{
		"audio-1": {onlyResultJSON, "https://media.example/r.mp3"},
		"audio-2": {threeTracks, "https://media.example/2.mp3"},
	} {
		descriptor, err := content(key, tc.data)
		require.NoError(t, err, key)
		assert.Equal(t, musicJSON(t, `{"url":"`+tc.url+`","method":"GET","credentialless":true}`), descriptor, key)
	}
	for _, missing := range []string{"audio-3", "audio"} {
		_, err := content(missing, threeTracks)
		assert.Error(t, err, missing)
	}
}

func TestMusicKieSunoUsage(t *testing.T) {
	plugin, _ := loadMusicPlugin(t)
	ratios, err := plugin.CallUsage(t.Context(), "extractUsage", map[string]any{"usagePurpose": "billing_ratios"})
	require.NoError(t, err)
	assert.Nil(t, ratios, "a per-call price must not be multiplied")

	for _, hook := range []string{"extractUsage", "extractUsageOnComplete"} {
		facts, err := plugin.CallUsage(t.Context(), hook, map[string]any{"usagePurpose": "facts", "requestBody": map[string]any{"duration_seconds": 360}})
		require.NoError(t, err, hook)
		assert.Equal(t, musicJSON(t, `{"generations":1}`), musicJSON(t, facts), hook)
	}
}

// 经宿主的错误出口验证：厂商账户问题改写为 503，网关自己的裁决原样保留。
func TestMusicKieSunoNativeErrors(t *testing.T) {
	plugin, _ := loadMusicPlugin(t)
	unavailable := `{"error":{"code":"upstream_unavailable","message":"music provider is unavailable"}}`
	for name, tc := range map[string]struct {
		code       string
		status     int
		message    string
		wantStatus int
		want       string
	}{
		"vendor key":              {"fail_to_fetch_task", 401, `{"code":401,"msg":"no access"}`, 503, unavailable},
		"vendor arrears":          {"fail_to_fetch_task", 402, `{"code":402,"msg":"Insufficient credits"}`, 503, unavailable},
		"vendor forbidden":        {"fail_to_fetch_task", 403, `{"code":403,"msg":"package exhausted"}`, 503, unavailable},
		"vendor blocked page":     {"fail_to_fetch_task", 403, "<html>blocked</html>", 503, unavailable},
		"vendor empty forbidden":  {"fail_to_fetch_task", 403, "", 503, unavailable},
		"vendor rate limit":       {"fail_to_fetch_task", 429, "slow down", 429, `{"error":{"code":"rate_limit_exceeded","message":"slow down"}}`},
		"vendor fault":            {"fail_to_fetch_task", 500, "stack trace", 500, `{"error":{"code":"server_error","message":"Task request failed"}}`},
		"owner quota":             {"insufficient_user_quota", 403, "user quota is not enough", 403, `{"error":{"code":"insufficient_user_quota","message":"user quota is not enough"}}`},
		"quota without a message": {"insufficient_user_quota", 403, "", 403, `{"error":{"code":"insufficient_user_quota","message":"Access denied"}}`},
		"token quota":             {"pre_consume_token_quota_failed", 403, "token quota is not enough", 403, `{"error":{"code":"pre_consume_token_quota_failed","message":"token quota is not enough"}}`},
		"token model not allowed": {"", 403, "This token has no access to model suno-v6", 403, `{"error":{"code":"permission_denied","message":"This token has no access to model suno-v6"}}`},
		"no channel":              {"model_not_found", 503, "no available channel", 503, `{"error":{"code":"model_not_found","message":"Task request failed"}}`},
	} {
		recorder := httptest.NewRecorder()
		c, _ := gin.CreateTestContext(recorder)
		c.Request = httptest.NewRequest(http.MethodPost, "/v1/music/generations", nil)
		c.Set(jsplugin.ContextKeyPinnedRoute, jsplugin.PinnedRoute{Plugin: plugin})
		c.Set(jsplugin.ContextKeyRouteRequest, jsplugin.RouteRequestContext{Path: "/v1/music/generations", Method: http.MethodPost})

		require.True(t, middleware.RespondTaskPluginError(c, &dto.TaskError{Code: tc.code, Message: tc.message, StatusCode: tc.status}), name)

		assert.Equal(t, tc.wantStatus, recorder.Code, name)
		assert.JSONEq(t, tc.want, recorder.Body.String(), name)
	}
}

func TestMusicKieSunoResponsesProtocol(t *testing.T) {
	plugin, _ := loadMusicPlugin(t)
	call := func(hook string, args ...any) (any, error) {
		value, err := plugin.Engine.CallPath(t.Context(), "protocols", []string{"openai_responses", hook}, args...)
		return musicJSON(t, value), err
	}
	decode := func(model, upstreamModel, body string) (any, error) {
		return call("decodeRequest", map[string]any{
			"model": model, "upstreamModel": upstreamModel, "body": map[string]any{"kind": "json", "value": musicJSON(t, body)},
		})
	}

	resolved, err := decode("suno-v6", "", `{"model":"suno-v6","input":[{"role":"user","content":[{"type":"input_text","text":"calm piano"}]}]}`)
	require.NoError(t, err)
	assert.Equal(t, musicJSON(t, `{"kind":"submit","model":"suno-v6","requestBody":{"model":"suno-v6","mode":"text_to_instrumental","prompt":"calm piano"}}`), resolved)
	_, err = decode("other-model", "", `{"model":"other-model","input":"calm piano"}`)
	assert.Error(t, err)
	_, err = decode("suno-v6", "", `{"model":"suno-v6","input":""}`)
	assert.Error(t, err)

	protocolContext := map[string]any{"artifacts": map[string]any{
		"audio-1": map[string]any{"url": "https://gateway.example/1?a=1&b=2"},
		"audio-2": map[string]any{"url": "https://gateway.example/2"},
	}}
	text := "<audio controls src=\"https://gateway.example/1?a=1&amp;b=2\"></audio>\n<audio controls src=\"https://gateway.example/2\"></audio>"
	final, err := call("renderFinal", protocolContext, map[string]any{"status": "SUCCESS"})
	require.NoError(t, err)
	assert.Equal(t, musicJSON(t, map[string]any{
		"output": []any{map[string]any{"type": "message", "status": "completed", "role": "assistant",
			"content": []any{map[string]any{"type": "output_text", "text": text, "annotations": []any{}, "logprobs": []any{}}}}},
		"metadata": map[string]any{"vendor": "kie-suno"},
	}), final)

	done, err := call("renderEvents", protocolContext, map[string]any{"status": "SUCCESS"}, nil)
	require.NoError(t, err)
	assert.Equal(t, musicJSON(t, map[string]any{
		"events": []any{map[string]any{"type": "output", "data": text}},
		"state":  map[string]any{"status": "SUCCESS", "progress": nil}, "done": true,
	}), done)
	failed, err := call("renderEvents", protocolContext, map[string]any{"status": "FAILURE", "fail_reason": "input_rejected: no"}, nil)
	require.NoError(t, err)
	assert.Equal(t, musicJSON(t, `{"events":[{"type":"error","code":"task_failed","message":"input_rejected: no"}],"state":{"status":"FAILURE","progress":null},"done":true}`), failed)
}
