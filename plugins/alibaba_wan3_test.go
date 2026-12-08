package plugins_test

import (
	"fmt"
	"maps"
	"testing"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/pkg/jsplugin"
	builtinplugins "github.com/QuantumNous/new-api/plugins"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestAlibabaWan3(t *testing.T) {
	source, err := builtinplugins.Source("alibaba")
	require.NoError(t, err)
	registry := jsplugin.NewRegistry()
	plugin, err := registry.RegisterFactory(source, jsplugin.Options{Key: "alibaba"})
	require.NoError(t, err)

	roundTrip := func(t *testing.T, value any) map[string]any {
		encoded, marshalErr := common.Marshal(value)
		require.NoError(t, marshalErr)
		var decoded map[string]any
		require.NoError(t, common.Unmarshal(encoded, &decoded))
		return decoded
	}
	submitCtx := func(model, upstream string, body map[string]any) map[string]any {
		return map[string]any{"model": model, "upstreamModel": upstream, "baseUrl": "https://dashscope.aliyuncs.com", "apiKey": "k", "requestBody": body}
	}
	usageCtx := func(purpose string, body map[string]any) map[string]any {
		return map[string]any{"model": "wan3.0-video", "upstreamModel": "wan3.0-video", "usagePurpose": purpose, "requestBody": body}
	}
	decodeResponses := func(model string, body map[string]any) (map[string]any, error) {
		value, callErr := plugin.Engine.CallPath(t.Context(), "protocols", []string{"openai_responses", "decodeRequest"}, map[string]any{"model": model, "body": map[string]any{"kind": "json", "value": body}, "stream": false})
		if callErr != nil {
			return nil, callErr
		}
		return roundTrip(t, value), nil
	}

	t.Run("duration -1 becomes the auto_duration marker in every decoder", func(t *testing.T) {
		resolved, callErr := decodeResponses("wan3.0-video", map[string]any{"model": "wan3.0-video", "input": "a cat", "duration": -1})
		require.NoError(t, callErr)
		requestBody := resolved["requestBody"].(map[string]any)
		assert.Equal(t, true, requestBody["auto_duration"])
		assert.NotContains(t, requestBody, "duration")

		value, callErr := plugin.Engine.CallPath(t.Context(), "protocols", []string{"openai_video", "decodeRequest"}, map[string]any{"model": "wan3.0-video", "body": map[string]any{"kind": "json", "value": map[string]any{"model": "wan3.0-video", "prompt": "a cat", "seconds": -1}}})
		require.NoError(t, callErr)
		requestBody = roundTrip(t, value)["requestBody"].(map[string]any)
		assert.Equal(t, true, requestBody["auto_duration"])
		assert.NotContains(t, requestBody, "seconds")
		assert.NotContains(t, requestBody, "duration")

		value, callErr = plugin.Engine.CallPath(t.Context(), "native", []string{"createVideoTask"}, map[string]any{"body": map[string]any{"kind": "json", "value": map[string]any{
			"model": "wan3.0-video", "input": map[string]any{"prompt": "a cat"}, "parameters": map[string]any{"duration": -1, "ratio": "16:9"},
		}}})
		require.NoError(t, callErr)
		requestBody = roundTrip(t, value)["requestBody"].(map[string]any)
		assert.Equal(t, true, requestBody["auto_duration"])
		assert.NotContains(t, requestBody, "duration")
		parameters := requestBody["metadata"].(map[string]any)["parameters"].(map[string]any)
		assert.Equal(t, "16:9", parameters["ratio"])
		assert.NotContains(t, parameters, "duration")
	})

	t.Run("auto_duration submits -1 upstream and bills 30 seconds up front", func(t *testing.T) {
		body := map[string]any{"model": "wan3.0-video", "prompt": "a cat", "auto_duration": true}
		value, callErr := plugin.Engine.Call(t.Context(), "buildSubmitRequest", submitCtx("wan3.0-video", "wan3.0-video", body))
		require.NoError(t, callErr)
		parameters := roundTrip(t, value)["body"].(map[string]any)["parameters"].(map[string]any)
		assert.Equal(t, float64(-1), parameters["duration"])

		value, callErr = plugin.Engine.Call(t.Context(), "extractUsage", usageCtx("facts", body))
		require.NoError(t, callErr)
		assert.Equal(t, map[string]any{"seconds": float64(30), "resolution": "1080P"}, roundTrip(t, value))

		value, callErr = plugin.Engine.Call(t.Context(), "extractUsage", usageCtx("billing_ratios", body))
		require.NoError(t, callErr)
		assert.Equal(t, float64(30), roundTrip(t, value)["seconds"])

		_, callErr = plugin.Engine.Call(t.Context(), "buildSubmitRequest", submitCtx("wan2.7-t2v", "wan2.7-t2v", map[string]any{"model": "wan2.7-t2v", "prompt": "a cat", "auto_duration": true}))
		require.ErrorContains(t, callErr, "only supported by wan3.0")
	})

	// /v1/video/generations has no plugin decoder, so -1 reaches the plugin as
	// a vendor parameter in metadata.
	t.Run("metadata parameters keep -1 on /v1/video/generations", func(t *testing.T) {
		body, facts, _ := submitAlibabaRequest(t, plugin, "wan3.0-video", map[string]any{
			"model": "wan3.0-video", "prompt": "a cat", "metadata": map[string]any{"parameters": map[string]any{"duration": -1}},
		})
		assert.Equal(t, float64(-1), body["parameters"].(map[string]any)["duration"])
		assert.Equal(t, float64(30), facts["seconds"])
	})

	t.Run("channel-mapped alias resolves defaults from the upstream model", func(t *testing.T) {
		direct, callErr := plugin.Engine.Call(t.Context(), "buildSubmitRequest", submitCtx("wan3.0-video", "wan3.0-video", map[string]any{"model": "wan3.0-video", "prompt": "a cat"}))
		require.NoError(t, callErr)
		alias, callErr := plugin.Engine.Call(t.Context(), "buildSubmitRequest", submitCtx("my-wan3", "wan3.0-video", map[string]any{"model": "my-wan3", "prompt": "a cat"}))
		require.NoError(t, callErr)
		assert.Equal(t, roundTrip(t, direct)["body"], roundTrip(t, alias)["body"])
		assert.Equal(t, "1080P", roundTrip(t, alias)["body"].(map[string]any)["parameters"].(map[string]any)["resolution"])
	})

	t.Run("size maps to a resolution tier and unknown sizes are rejected", func(t *testing.T) {
		value, callErr := plugin.Engine.Call(t.Context(), "buildSubmitRequest", submitCtx("wan3.0-video", "wan3.0-video", map[string]any{"model": "wan3.0-video", "prompt": "a cat", "size": "1280*720"}))
		require.NoError(t, callErr)
		parameters := roundTrip(t, value)["body"].(map[string]any)["parameters"].(map[string]any)
		assert.Equal(t, "720P", parameters["resolution"])
		assert.NotContains(t, parameters, "size")
		assert.Equal(t, "16:9", parameters["ratio"])

		_, callErr = plugin.Engine.Call(t.Context(), "buildSubmitRequest", submitCtx("wan3.0-video", "wan3.0-video", map[string]any{"model": "wan3.0-video", "prompt": "a cat", "size": "1000*1000"}))
		require.ErrorContains(t, callErr, "invalid size")
		_, callErr = plugin.Engine.Call(t.Context(), "buildSubmitRequest", submitCtx("wan3.0-video", "wan3.0-video", map[string]any{"model": "wan3.0-video", "prompt": "a cat", "duration": 31}))
		require.ErrorContains(t, callErr, "between 2 and 30")
	})

	t.Run("image-only input stays rejected for t2v models and accepted for wan3.0", func(t *testing.T) {
		imageOnly := []any{map[string]any{"type": "input_image", "image_url": "https://cdn.example/first.png"}}
		_, callErr := decodeResponses("wan2.7-t2v", map[string]any{"model": "wan2.7-t2v", "input": imageOnly})
		require.ErrorContains(t, callErr, "input is required")

		resolved, callErr := decodeResponses("wan3.0-video", map[string]any{"model": "wan3.0-video", "input": imageOnly})
		require.NoError(t, callErr)
		assert.Equal(t, "image_to_video", resolved["action"])

		value, callErr := plugin.Engine.Call(t.Context(), "buildSubmitRequest", submitCtx("wan3.0-video", "wan3.0-video", map[string]any{"model": "wan3.0-video", "prompt": "", "images": []any{"https://cdn.example/first.png"}}))
		require.NoError(t, callErr)
		input := roundTrip(t, value)["body"].(map[string]any)["input"].(map[string]any)
		assert.Equal(t, []any{map[string]any{"type": "first_frame", "url": "https://cdn.example/first.png"}}, input["media"])
		assert.NotContains(t, input, "img_url")
	})

	t.Run("completion facts read the wan3.0 usage block", func(t *testing.T) {
		value, callErr := plugin.Engine.Call(t.Context(), "extractUsageOnComplete", map[string]any{}, map[string]any{}, map[string]any{
			"output": map[string]any{"task_status": "SUCCEEDED", "video_url": "https://upstream.example/v.mp4"},
			"usage":  map[string]any{"video_count": 1, "duration": 7.5, "output_video_duration": 7.5, "SR": 720, "ratio": "16:9"},
		})
		require.NoError(t, callErr)
		assert.Equal(t, map[string]any{"seconds": 7.5, "resolution": "720P"}, roundTrip(t, value))

		value, callErr = plugin.Engine.Call(t.Context(), "extractUsageOnComplete", map[string]any{}, map[string]any{}, map[string]any{
			"output": map[string]any{"task_status": "SUCCEEDED", "duration": 5, "resolution": "1080p"},
		})
		require.NoError(t, callErr)
		assert.Equal(t, map[string]any{"seconds": float64(5), "resolution": "1080P"}, roundTrip(t, value))
	})
}

// HappyWan 与万相 3.0 走同一套全能接口：节点经 /v1/videos 发的文生、首帧、参考图加参考音色三种
// 请求都要原样到达上游；参考上限、最长时长与预扣秒数按模型能力判。
func TestAlibabaHappyWan(t *testing.T) {
	plugin := newAlibabaPlugin(t)
	const (
		first = "https://cdn.example/first.png"
		woman = "https://cdn.example/z-woman.png"
		man   = "https://cdn.example/a-man.png"
		voice = "https://cdn.example/voice.mp3"
		clip  = "https://cdn.example/clip.mp4"
	)
	decode := func(model, kind string, payload any) (map[string]any, error) {
		body := map[string]any{"kind": kind, "value": payload}
		if kind == "multipart" {
			body = map[string]any{"kind": kind, "fields": payload, "files": []any{}}
		}
		value, err := plugin.Engine.CallPath(t.Context(), "protocols", []string{"openai_video", "decodeRequest"}, map[string]any{"model": model, "body": body})
		if err != nil {
			return nil, err
		}
		return alibabaObject(t, value), nil
	}
	submit := func(t *testing.T, model string, intent map[string]any) (map[string]any, map[string]any) {
		t.Helper()
		request := intent["requestBody"].(map[string]any)
		body, facts, url := submitAlibabaRequest(t, plugin, model, request)
		assert.Equal(t, "https://dashscope.aliyuncs.com/api/v1/services/aigc/video-generation/video-synthesis", url)
		return body, facts
	}

	assert.Contains(t, plugin.Meta.Models, "happywan")
	assert.NotContains(t, plugin.Meta.Models, "happywan-prime")
	schema, _ := plugin.Meta.UsageForModel("happywan")
	assert.Equal(t, []string{"480P", "720P", "1080P"}, schema["resolution"].Enum)
	assert.Contains(t, schema, "seconds")

	t.Run("text to video JSON", func(t *testing.T) {
		intent, err := decode("happywan", "json", map[string]any{"model": "happywan", "prompt": "a cat", "seconds": "3", "size": "832x480", "generate_audio": false})
		require.NoError(t, err)
		assert.Equal(t, "text_to_video", intent["action"])
		body, facts := submit(t, "happywan", intent)
		assert.Equal(t, map[string]any{"prompt": "a cat"}, body["input"])
		// 百炼 HappyWan 参数表没有 prompt_extend，插件不替客户端默认带上。
		assert.Equal(t, map[string]any{"resolution": "480P", "ratio": "16:9", "duration": float64(3), "audio": false}, body["parameters"])
		assert.Equal(t, map[string]any{"seconds": float64(3), "resolution": "480P"}, facts)
	})

	t.Run("first frame multipart", func(t *testing.T) {
		intent, err := decode("happywan", "multipart", map[string]any{
			"model": []any{"happywan"}, "prompt": []any{"a cat"}, "seconds": []any{"4"}, "size": []any{"720x1280"},
			"generate_audio": []any{"true"}, "input_reference": []any{first},
		})
		require.NoError(t, err)
		assert.Equal(t, "image_to_video", intent["action"])
		body, facts := submit(t, "happywan", intent)
		assert.Equal(t, map[string]any{"prompt": "a cat", "media": []any{map[string]any{"type": "first_frame", "url": first}}}, body["input"])
		assert.Equal(t, map[string]any{"resolution": "720P", "ratio": "9:16", "duration": float64(4), "audio": true}, body["parameters"])
		assert.Equal(t, map[string]any{"seconds": float64(4), "resolution": "720P"}, facts)
	})

	canonical := func(model string, extra map[string]any) map[string]any {
		body := map[string]any{
			"model": model, "prompt": "图1的女人对图2的男人说：“你好。”音色用音频1",
			"generation_mode": "reference_to_video", "reference_images": []any{woman, man},
		}
		maps.Copy(body, extra)
		return body
	}

	t.Run("canonical reference to video keeps the client's order", func(t *testing.T) {
		for _, model := range []string{"happywan", "wan3.0-video"} {
			intent, err := decode(model, "json", canonical(model, map[string]any{
				"reference_audios": []any{voice}, "generate_audio": true, "seconds": "3", "size": "480x832",
			}))
			require.NoError(t, err, model)
			assert.Equal(t, "reference_to_video", intent["action"], model)
			body, facts := submit(t, model, intent)
			assert.Equal(t, map[string]any{
				"prompt": "图1的女人对图2的男人说：“你好。”音色用音频1",
				"media": []any{
					map[string]any{"type": "reference_image", "url": woman},
					map[string]any{"type": "reference_image", "url": man},
					map[string]any{"type": "reference_audio", "url": voice},
				},
			}, body["input"], model)
			parameters := body["parameters"].(map[string]any)
			assert.Equal(t, "480P", parameters["resolution"], model)
			assert.Equal(t, "9:16", parameters["ratio"], model)
			assert.Equal(t, float64(3), parameters["duration"], model)
			assert.Equal(t, true, parameters["audio"], model)
			assert.Equal(t, map[string]any{"seconds": float64(3), "resolution": "480P"}, facts, model)

			value, err := plugin.Engine.Call(t.Context(), "buildSubmitRequest", map[string]any{
				"model": model, "upstreamModel": model, "baseUrl": "https://dashscope.aliyuncs.com", "apiKey": "k", "requestBody": intent["requestBody"],
			})
			require.NoError(t, err, model)
			assert.Equal(t, "reference_to_video", alibabaObject(t, value)["action"], model)
		}
	})

	urls := func(count int) []any {
		list := make([]any, count)
		for i := range count {
			list[i] = fmt.Sprintf("https://cdn.example/%d", i)
		}
		return list
	}

	t.Run("reference limits follow the model", func(t *testing.T) {
		_, err := decode("happywan", "json", canonical("happywan", map[string]any{"reference_images": urls(50), "reference_audios": urls(10)}))
		require.NoError(t, err)
		for _, tc := range []struct {
			model   string
			extra   map[string]any
			wantErr string
		}{
			{"happywan", map[string]any{"reference_images": urls(51)}, "reference_images must contain 1 to 50 URLs"},
			{"happywan", map[string]any{"reference_audios": urls(11)}, "reference_audios must contain 0 to 10 URLs"},
			{"wan3.0-video", map[string]any{"reference_images": urls(11)}, "reference_images must contain 1 to 10 URLs"},
			{"happywan", map[string]any{"reference_images": []any{}}, "reference_images must contain 1 to 50 URLs"},
			{"happywan", map[string]any{"reference_images": []any{"http://cdn.example/a.png"}}, "reference_images[0] must be an https URL"},
			{"happywan", map[string]any{"metadata": map[string]any{}}, "generation_mode cannot be combined with metadata"},
			{"happywan", map[string]any{"input_reference": first}, "generation_mode cannot be combined with input_reference"},
			{"happywan", map[string]any{"generate_audio": "true"}, "generate_audio must be a boolean"},
			{"happywan", map[string]any{"seconds": "3.5"}, "seconds must be -1 or a positive integer"},
			{"happywan", map[string]any{"prompt": " "}, "prompt is required"},
			{"wan2.7-i2v", nil, "wan2.7-i2v does not support reference_to_video"},
		} {
			_, err := decode(tc.model, "json", canonical(tc.model, tc.extra))
			require.ErrorContains(t, err, tc.wantErr, tc.model)
		}
		// 渠道映射换了上游模型、时长越界、没有开关声音能力的模型，都在建单前按上游模型拒绝。
		translated, err := decode("happywan", "json", canonical("happywan", nil))
		require.NoError(t, err)
		for _, tc := range []struct {
			upstream string
			request  any
			wantErr  string
		}{
			{"wan2.7-i2v", translated["requestBody"], "wan2.7-i2v does not support reference_to_video"},
			{"happywan", map[string]any{"model": "happywan", "prompt": "a cat", "seconds": "46"}, "happywan duration must be -1 or an integer between 2 and 45"},
			{"wan2.7-t2v", map[string]any{"model": "wan2.7-t2v", "prompt": "a cat", "generate_audio": false}, "wan2.7-t2v does not support generate_audio"},
			// /v1/video/generations 没有解码器：未翻译的参考字段不能被静默丢掉后按文生视频扣费。
			{"happywan", canonical("happywan", nil), "reference_to_video requires /v1/videos"},
			{"happywan", map[string]any{"model": "happywan", "input": map[string]any{}, "metadata": map[string]any{"input": map[string]any{"media": []any{map[string]any{"type": "file", "url": clip}}}}}, "invalid input.media type or url"},
		} {
			_, err := plugin.Engine.Call(t.Context(), "buildSubmitRequest", map[string]any{
				"model": tc.upstream, "upstreamModel": tc.upstream, "baseUrl": "https://dashscope.aliyuncs.com", "apiKey": "k", "requestBody": tc.request,
			})
			require.ErrorContains(t, err, tc.wantErr, tc.upstream)
		}
	})

	t.Run("billing covers input plus output seconds", func(t *testing.T) {
		reference := []any{map[string]any{"type": "reference_video", "url": clip}}
		for _, tc := range []struct {
			model   string
			request map[string]any
			seconds float64
		}{
			{"happywan", map[string]any{"media": reference, "duration": 5}, 90},
			{"happywan", map[string]any{"auto_duration": true}, 45},
			{"wan3.0-video", map[string]any{"media": reference, "duration": 5}, 30},
			{"wan3.0-video", map[string]any{"auto_duration": true}, 30},
		} {
			request := map[string]any{"model": tc.model, "prompt": "a cat"}
			maps.Copy(request, tc.request)
			_, facts, _ := submitAlibabaRequest(t, plugin, tc.model, request)
			assert.Equal(t, tc.seconds, facts["seconds"], tc.model)
		}

		value, err := plugin.Engine.Call(t.Context(), "extractUsageOnComplete",
			map[string]any{"model": "happywan", "upstreamModel": "happywan"}, map[string]any{},
			map[string]any{"usage": map[string]any{"input_video_duration": 4.25, "output_video_duration": 6.5, "duration": 10.75, "SR": 720}})
		require.NoError(t, err)
		assert.Equal(t, map[string]any{"seconds": 10.75, "resolution": "720P"}, alibabaObject(t, value))

		value, err = plugin.Engine.Call(t.Context(), "extractUsage", map[string]any{
			"model": "happywan", "upstreamModel": "happywan", "usagePurpose": "billing_ratios",
			"requestBody": map[string]any{"model": "happywan", "prompt": "a cat", "size": "1280x720"},
		})
		require.NoError(t, err)
		assert.Equal(t, map[string]any{"seconds": float64(5), "resolution-720P": float64(2)}, alibabaObject(t, value))
	})
}
