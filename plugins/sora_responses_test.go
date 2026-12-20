package plugins_test

import (
	"bytes"
	"fmt"
	"io"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/constant"
	"github.com/QuantumNous/new-api/model"
	"github.com/QuantumNous/new-api/pkg/jsplugin"
	builtinplugins "github.com/QuantumNous/new-api/plugins"
	"github.com/QuantumNous/new-api/relay/channel"
	taskplugin "github.com/QuantumNous/new-api/relay/channel/task/jsplugin"
	relaycommon "github.com/QuantumNous/new-api/relay/common"
	"github.com/QuantumNous/new-api/service"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestSoraResponsesProtocol(t *testing.T) {
	testVideoResponsesProtocol(t, videoResponsesTestCase{
		pluginKey: "sora",
		model:     "sora-2-pro",
		requestBody: map[string]any{
			"model":   "sora-2-pro",
			"input":   "waves at sunset",
			"seconds": 8,
			"size":    "1792x1024",
		},
		wantAction: "text_to_video",
		wantRequest: map[string]any{
			"model":   "sora-2-pro",
			"prompt":  "waves at sunset",
			"seconds": float64(8),
			"size":    "1792x1024",
		},
		wantUsageKeys:  []string{"seconds", "size"},
		wantVendorName: "sora",
	})
}

// agnes 走 Sora 方言但不实现 /content：快照带 video_id 无 url 时按 video_id 问自家端点取出片地址；
// 真 Sora（无 video_id）与 New API 网关上游仍走 /v1/videos/{id}/content。
func TestSoraArtifactContentAgnesLookup(t *testing.T) {
	service.InitHttpClient()
	const videoURL = "https://storage.agnes.example/videos/v1.mp4?X-Amz-Signature=sig"
	lookupBodies := map[string]struct {
		status int
		body   string
	}{
		"vid/with space": {http.StatusOK, `{"video_id":"vid/with space","status":"completed","url":"` + videoURL + `"}`},
		"no-url":         {http.StatusOK, `{"video_id":"no-url","status":"completed"}`},
		"denied":         {http.StatusForbidden, `{"error":{"message":"forbidden"}}`},
		"html":           {http.StatusOK, `<html>gateway error</html>`},
	}
	var lookups int
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		lookups++
		assert.Equal(t, http.MethodGet, r.Method)
		assert.Equal(t, "/agnesapi", r.URL.Path)
		assert.Equal(t, "Bearer agnes-key", r.Header.Get("Authorization"))
		if r.URL.Query().Get("video_id") == "vid/with space" {
			assert.Equal(t, "agnes-video-2.5-flash", r.URL.Query().Get("model_name"))
		}
		answer := lookupBodies[r.URL.Query().Get("video_id")]
		w.WriteHeader(answer.status)
		_, _ = w.Write([]byte(answer.body))
	}))
	defer upstream.Close()

	plugin := loadSoraPlugin(t)
	vendor := taskplugin.New(plugin)
	vendor.Init(&relaycommon.RelayInfo{ChannelMeta: &relaycommon.ChannelMeta{ApiKey: "agnes-key", ChannelBaseUrl: upstream.URL}})
	gateway := taskplugin.New(plugin)
	gateway.Init(&relaycommon.RelayInfo{ChannelMeta: &relaycommon.ChannelMeta{
		ChannelType: constant.ChannelTypeNewAPI, ApiKey: "sk-gateway", ChannelBaseUrl: "https://gateway.example",
	}})
	proxied := func(base, key string) *channel.TaskContentRequest {
		return &channel.TaskContentRequest{
			URL:     base + "/v1/videos/video_up/content",
			Method:  http.MethodHead,
			Headers: map[string]string{"Authorization": "Bearer " + key},
		}
	}
	direct := &channel.TaskContentRequest{URL: videoURL, Method: http.MethodGet, Credentialless: true}

	for _, tc := range []struct {
		name        string
		adaptor     *taskplugin.TaskAdaptor
		data        map[string]any
		want        *channel.TaskContentRequest
		wantErr     string
		wantLookups int
	}{
		{name: "agnes lookup", adaptor: vendor, data: map[string]any{"id": "video_up", "status": "completed", "video_id": "vid/with space", "model": "agnes-video-2.5-flash"}, want: direct, wantLookups: 1},
		{name: "agnes snapshot url", adaptor: vendor, data: map[string]any{"id": "video_up", "video_id": "vid", "url": videoURL}, want: direct},
		{name: "agnes lookup without url", adaptor: vendor, data: map[string]any{"id": "video_up", "video_id": "no-url"}, wantErr: "artifact_not_found", wantLookups: 1},
		{name: "agnes lookup denied", adaptor: vendor, data: map[string]any{"id": "video_up", "video_id": "denied"}, wantErr: "agnes video lookup failed: HTTP 403", wantLookups: 1},
		{name: "agnes lookup not json", adaptor: vendor, data: map[string]any{"id": "video_up", "video_id": "html"}, wantErr: "agnes video lookup failed: HTTP 200", wantLookups: 1},
		{name: "real sora", adaptor: vendor, data: map[string]any{"id": "video_up", "status": "completed"}, want: proxied(upstream.URL, "agnes-key")},
		{name: "new api gateway", adaptor: gateway, data: map[string]any{"id": "video_up", "video_id": "vid/with space"}, want: proxied("https://gateway.example", "sk-gateway")},
	} {
		t.Run(tc.name, func(t *testing.T) {
			lookups = 0
			data, err := common.Marshal(tc.data)
			require.NoError(t, err)
			task := &model.Task{TaskID: "task-public", Status: model.TaskStatusSuccess, Data: data,
				PrivateData: model.TaskPrivateData{UpstreamTaskID: "video_up"}}
			descriptor, err := tc.adaptor.BuildContentRequest(t.Context(), task, "video", channel.TaskArtifactClientRequest{Method: http.MethodHead})
			assert.Equal(t, tc.wantLookups, lookups)
			if tc.wantErr != "" {
				require.ErrorContains(t, err, tc.wantErr)
				return
			}
			require.NoError(t, err)
			assert.Equal(t, tc.want, descriptor)
		})
	}
}

func loadSoraPlugin(t *testing.T) *jsplugin.LoadedPlugin {
	t.Helper()
	source, err := builtinplugins.Source("sora")
	require.NoError(t, err)
	plugin, err := jsplugin.NewRegistry().RegisterFactory(source, jsplugin.Options{Key: "sora"})
	require.NoError(t, err)
	return plugin
}

// agnes 视频走 Sora 方言的 /v1/videos，但上游要求 mode 必填、seconds 为字符串、size 只收档位；
// 像素尺寸改写为 aspect_ratio。真 Sora 与 New API 网关上游原样透传。
func TestSoraSubmitAgnesVideoDialect(t *testing.T) {
	plugin := loadSoraPlugin(t)
	submit := func(t *testing.T, ctx map[string]any) (map[string]any, error) {
		t.Helper()
		ctx["baseUrl"] = "https://api.agnes.example"
		ctx["apiKey"] = "agnes-key"
		value, err := plugin.Engine.Call(t.Context(), "buildSubmitRequest", ctx)
		if err != nil {
			return nil, err
		}
		encoded, err := common.Marshal(value)
		require.NoError(t, err)
		var descriptor map[string]any
		require.NoError(t, common.Unmarshal(encoded, &descriptor))
		return descriptor, nil
	}
	body := func(t *testing.T, descriptor map[string]any) map[string]any {
		t.Helper()
		value, ok := descriptor["body"].(map[string]any)
		require.True(t, ok, "descriptor body must be a JSON object: %v", descriptor)
		return value
	}

	t.Run("agnes text adds mode and stringifies seconds", func(t *testing.T) {
		descriptor, err := submit(t, map[string]any{
			"upstreamModel": "agnes-video-2.5-flash",
			"requestBody":   map[string]any{"model": "agnes-video-2.5-flash", "prompt": "海浪", "seconds": 8},
		})
		require.NoError(t, err)
		assert.Equal(t, "https://api.agnes.example/v1/videos", descriptor["url"])
		assert.Equal(t, map[string]any{"model": "agnes-video-2.5-flash", "prompt": "海浪", "mode": "text", "seconds": "8"}, body(t, descriptor))
	})
	t.Run("agnes pixel size becomes aspect ratio", func(t *testing.T) {
		descriptor, err := submit(t, map[string]any{
			"upstreamModel": "agnes-video-2.5",
			"requestBody":   map[string]any{"model": "agnes-video-2.5", "prompt": "海浪", "seconds": "4", "size": "720x1280"},
		})
		require.NoError(t, err)
		assert.Equal(t, map[string]any{"model": "agnes-video-2.5", "prompt": "海浪", "mode": "text", "seconds": "4", "aspect_ratio": "9:16"}, body(t, descriptor))
	})
	t.Run("agnes tier size and explicit mode pass through, omitted seconds sends billed default", func(t *testing.T) {
		descriptor, err := submit(t, map[string]any{
			"upstreamModel": "agnes-video-2.5",
			"requestBody":   map[string]any{"model": "agnes-video-2.5", "prompt": "海浪", "mode": "text", "size": "1080P"},
		})
		require.NoError(t, err)
		assert.Equal(t, map[string]any{"model": "agnes-video-2.5", "prompt": "海浪", "mode": "text", "seconds": "4", "size": "1080P"}, body(t, descriptor))
	})
	t.Run("agnes duration becomes seconds and extra fields are dropped", func(t *testing.T) {
		descriptor, err := submit(t, map[string]any{
			"upstreamModel": "agnes-video-2.5",
			"requestBody":   map[string]any{"model": "agnes-video-2.5", "prompt": "海浪", "duration": 8, "metadata": map[string]any{"seconds": 8}},
		})
		require.NoError(t, err)
		assert.Equal(t, map[string]any{"model": "agnes-video-2.5", "prompt": "海浪", "mode": "text", "seconds": "8"}, body(t, descriptor))
	})
	t.Run("agnes unknown pixel size is rejected before dispatch", func(t *testing.T) {
		_, err := submit(t, map[string]any{
			"upstreamModel": "agnes-video-2.5",
			"requestBody":   map[string]any{"model": "agnes-video-2.5", "prompt": "海浪", "size": "1234x567"},
		})
		require.ErrorContains(t, err, "agnes video does not support size 1234x567")
	})
	// agnes-video-2.5 文档 size 档位含 1080P（像素串被拒）；1080P 像素尺寸改写为 size=1080P 加画幅，
	// 首帧模式画幅跟随首帧图只发档位。flash 文档只收 720P，建单前拒绝，不让上游 400。
	t.Run("agnes 1080P pixel size becomes 1080P tier with aspect ratio", func(t *testing.T) {
		descriptor, err := submit(t, map[string]any{
			"upstreamModel": "agnes-video-2.5",
			"requestBody":   map[string]any{"model": "agnes-video-2.5", "prompt": "海浪", "seconds": "4", "size": "1920x1080"},
		})
		require.NoError(t, err)
		assert.Equal(t, map[string]any{"model": "agnes-video-2.5", "prompt": "海浪", "mode": "text", "seconds": "4", "size": "1080P", "aspect_ratio": "16:9"}, body(t, descriptor))
		descriptor, err = submit(t, map[string]any{
			"upstreamModel": "agnes-video-2.5",
			"requestBody":   map[string]any{"model": "agnes-video-2.5", "prompt": "海浪", "seconds": "4", "size": "1080x1920", "image": "https://s3.example.com/frame.png"},
		})
		require.NoError(t, err)
		assert.Equal(t, map[string]any{"model": "agnes-video-2.5", "prompt": "海浪", "mode": "keyframe", "seconds": "4", "size": "1080P", "first_frame": "https://s3.example.com/frame.png"}, body(t, descriptor))
	})
	t.Run("agnes flash rejects 1080P before dispatch", func(t *testing.T) {
		_, err := submit(t, map[string]any{
			"upstreamModel": "agnes-video-2.5-flash",
			"requestBody":   map[string]any{"model": "agnes-video-2.5-flash", "prompt": "海浪", "size": "1080x1920"},
		})
		require.ErrorContains(t, err, "agnes-video-2.5-flash only supports 720P, not size 1080x1920")
	})
	t.Run("1080P pixel sizes are declared usage facts", func(t *testing.T) {
		for _, size := range []string{"1920x1080", "1080x1920"} {
			value, err := plugin.Engine.Call(t.Context(), "extractUsage", map[string]any{
				"upstreamModel": "agnes-video-2.5",
				"requestBody":   map[string]any{"model": "agnes-video-2.5", "prompt": "海浪", "seconds": 4, "size": size},
			})
			require.NoError(t, err)
			encoded, err := common.Marshal(value)
			require.NoError(t, err)
			var facts map[string]any
			require.NoError(t, common.Unmarshal(encoded, &facts))
			assert.Equal(t, size, facts["size"])
			assert.Contains(t, plugin.Meta.UsageSchema["size"].Enum, size)
		}
	})
	t.Run("agnes first frame URL from multipart text field becomes keyframe", func(t *testing.T) {
		descriptor, err := submit(t, map[string]any{
			"upstreamModel": "agnes-video-2.5-flash",
			"action":        "image_to_video",
			"requestBody": map[string]any{
				"model": "agnes-video-2.5-flash", "prompt": "海浪", "seconds": 4, "size": "1280x720",
				"input_reference": "https://s3.example.com/frame.png?X-Amz-Expires=3600",
			},
		})
		require.NoError(t, err)
		assert.Equal(t, map[string]any{
			"model": "agnes-video-2.5-flash", "prompt": "海浪", "mode": "keyframe",
			"first_frame": "https://s3.example.com/frame.png?X-Amz-Expires=3600",
			"seconds":     "4",
		}, body(t, descriptor))
	})
	// 节点按模型是否有声给文生与首帧请求带 generate_audio；agnes 没有该开关且拒收（400 generate_audio 不是允许的请求字段），
	// 适配器须在所有模式统一丢弃，不能只在参考模式丢。
	t.Run("agnes drops generate_audio in text and keyframe modes", func(t *testing.T) {
		text, err := submit(t, map[string]any{
			"upstreamModel": "agnes-video-2.5",
			"requestBody":   map[string]any{"model": "agnes-video-2.5", "prompt": "海浪", "seconds": 4, "size": "1280x720", "generate_audio": true},
		})
		require.NoError(t, err)
		assert.Equal(t, map[string]any{
			"model": "agnes-video-2.5", "prompt": "海浪", "mode": "text", "aspect_ratio": "16:9", "seconds": "4",
		}, body(t, text))
		keyframe, err := submit(t, map[string]any{
			"upstreamModel": "agnes-video-2.5",
			"action":        "image_to_video",
			"requestBody": map[string]any{
				"model": "agnes-video-2.5", "prompt": "海浪", "seconds": 4, "generate_audio": false,
				"input_reference": "https://s3.example.com/frame.png",
			},
		})
		require.NoError(t, err)
		assert.Equal(t, map[string]any{
			"model": "agnes-video-2.5", "prompt": "海浪", "mode": "keyframe",
			"first_frame": "https://s3.example.com/frame.png", "seconds": "4",
		}, body(t, keyframe))
	})
	t.Run("agnes first frame must be a URL", func(t *testing.T) {
		_, err := submit(t, map[string]any{
			"upstreamModel": "agnes-video-2.5",
			"requestBody":   map[string]any{"model": "agnes-video-2.5", "prompt": "海浪", "input_reference": "data:image/png;base64,AAAA"},
		})
		require.ErrorContains(t, err, "agnes video first frame must be an http(s) URL")
	})
	t.Run("agnes first frame conflicts with another mode", func(t *testing.T) {
		_, err := submit(t, map[string]any{
			"upstreamModel": "agnes-video-2.5",
			"requestBody":   map[string]any{"model": "agnes-video-2.5", "prompt": "海浪", "mode": "text", "image": "https://s3.example.com/frame.png"},
		})
		require.ErrorContains(t, err, "agnes video first frame requires keyframe mode")
	})
	t.Run("agnes first frame file is rejected before dispatch", func(t *testing.T) {
		_, err := submit(t, map[string]any{
			"upstreamModel": "agnes-video-2.5",
			"requestBody":   map[string]any{"model": "agnes-video-2.5", "prompt": "海浪"},
			"files":         []any{map[string]any{"field": "input_reference", "ref": "f0", "filename": "a.png"}},
		})
		require.ErrorContains(t, err, "agnes video takes image URLs, not uploaded files")
	})
	// canonical 参考图生视频（宿主规范字段）对应 agnes 的 reference 模式：参考图进 images[]，参考音频进 audios[]，
	// 顺序即 <Picture N> / <Audio N> 编号，提示词原样透传；agnes 没有 generate_audio 开关，不上送。
	const sceneImage = "https://s3.example.com/scene.png?X-Amz-Expires=3600"
	const roleImage = "https://s3.example.com/role.png?X-Amz-Expires=3600"
	const voiceAudio = "https://s3.example.com/voice.mp3?X-Amz-Expires=3600"
	referenceRequest := func(extra map[string]any) map[string]any {
		request := map[string]any{
			"model": "agnes-video-2.5", "prompt": "<Picture 1> 的角色走进 <Picture 2> 的场景，说话", "seconds": "6", "size": "1280x720",
			"generation_mode": "reference_to_video", "reference_images": []any{roleImage, sceneImage},
		}
		for key, value := range extra {
			request[key] = value
		}
		return map[string]any{"upstreamModel": "agnes-video-2.5", "requestBody": request}
	}
	t.Run("agnes reference images and audios become reference mode in order", func(t *testing.T) {
		descriptor, err := submit(t, referenceRequest(map[string]any{"reference_audios": []any{voiceAudio}, "generate_audio": true}))
		require.NoError(t, err)
		assert.Equal(t, "https://api.agnes.example/v1/videos", descriptor["url"])
		assert.Equal(t, map[string]any{
			"model": "agnes-video-2.5", "prompt": "<Picture 1> 的角色走进 <Picture 2> 的场景，说话", "mode": "reference",
			"seconds": "6", "aspect_ratio": "16:9",
			"images": []any{roleImage, sceneImage}, "audios": []any{voiceAudio},
		}, body(t, descriptor))
	})
	t.Run("agnes reference without audios sends no audios field", func(t *testing.T) {
		descriptor, err := submit(t, referenceRequest(map[string]any{"size": "720x1280"}))
		require.NoError(t, err)
		assert.Equal(t, map[string]any{
			"model": "agnes-video-2.5", "prompt": "<Picture 1> 的角色走进 <Picture 2> 的场景，说话", "mode": "reference",
			"seconds": "6", "aspect_ratio": "9:16", "images": []any{roleImage, sceneImage},
		}, body(t, descriptor))
	})
	t.Run("agnes reference accepts eight images and three audios, not more", func(t *testing.T) {
		urls := func(prefix string, n int) []any {
			list := make([]any, 0, n)
			for i := 0; i < n; i++ {
				list = append(list, fmt.Sprintf("https://s3.example.com/%s%d.bin", prefix, i))
			}
			return list
		}
		descriptor, err := submit(t, referenceRequest(map[string]any{"reference_images": urls("i", 8), "reference_audios": urls("a", 3)}))
		require.NoError(t, err)
		assert.Len(t, body(t, descriptor)["images"], 8)
		assert.Len(t, body(t, descriptor)["audios"], 3)
		_, err = submit(t, referenceRequest(map[string]any{"reference_images": urls("i", 9)}))
		require.ErrorContains(t, err, "agnes video reference_images must contain 1 to 8 URLs")
		_, err = submit(t, referenceRequest(map[string]any{"reference_audios": urls("a", 4)}))
		require.ErrorContains(t, err, "agnes video reference_audios must contain at most 3 URLs")
	})
	t.Run("agnes reference rejects missing images, non URL media and other modes before dispatch", func(t *testing.T) {
		_, err := submit(t, referenceRequest(map[string]any{"reference_images": []any{}}))
		require.ErrorContains(t, err, "agnes video reference_images must contain 1 to 8 URLs")
		_, err = submit(t, referenceRequest(map[string]any{"reference_images": []any{"data:image/png;base64,AAAA"}}))
		require.ErrorContains(t, err, "agnes video reference_images[0] must be an http(s) URL")
		_, err = submit(t, referenceRequest(map[string]any{"reference_audios": []any{"/tmp/voice.mp3"}}))
		require.ErrorContains(t, err, "agnes video reference_audios[0] must be an http(s) URL")
		_, err = submit(t, referenceRequest(map[string]any{"generation_mode": "audio_to_video"}))
		require.ErrorContains(t, err, "agnes video does not support generation_mode audio_to_video")
		_, err = submit(t, referenceRequest(map[string]any{"first_frame": "https://s3.example.com/f.png"}))
		require.ErrorContains(t, err, "agnes video reference_to_video cannot be combined with first_frame")
		_, err = submit(t, referenceRequest(map[string]any{"input_reference": "https://s3.example.com/f.png"}))
		require.ErrorContains(t, err, "agnes video reference_to_video cannot be combined with input_reference")
	})
	t.Run("new api gateway upstream keeps canonical reference fields", func(t *testing.T) {
		request := referenceRequest(nil)
		request["upstream"] = map[string]any{"kind": "new_api"}
		descriptor, err := submit(t, request)
		require.NoError(t, err)
		assert.Equal(t, "reference_to_video", body(t, descriptor)["generation_mode"])
		assert.NotContains(t, body(t, descriptor), "mode")
	})
	t.Run("real sora passes through unchanged", func(t *testing.T) {
		descriptor, err := submit(t, map[string]any{
			"upstreamModel": "sora-2",
			"requestBody":   map[string]any{"model": "sora-2", "prompt": "海浪", "seconds": 8, "size": "1280x720"},
		})
		require.NoError(t, err)
		assert.Equal(t, map[string]any{"model": "sora-2", "prompt": "海浪", "seconds": float64(8), "size": "1280x720"}, body(t, descriptor))
	})
	t.Run("new api gateway upstream passes through unchanged", func(t *testing.T) {
		descriptor, err := submit(t, map[string]any{
			"upstreamModel": "agnes-video-2.5",
			"upstream":      map[string]any{"kind": "new_api"},
			"requestBody":   map[string]any{"model": "agnes-video-2.5", "prompt": "海浪", "seconds": 8},
		})
		require.NoError(t, err)
		assert.Equal(t, map[string]any{"model": "agnes-video-2.5", "prompt": "海浪", "seconds": float64(8)}, body(t, descriptor))
	})
}

// agnes 收方形像素尺寸（1024x1024、960x960 改写为 1:1 画幅），计费用量的 size 枚举必须同样接受，
// 否则建单前就被宿主以 plugin_usage_invalid 拒绝。表外尺寸在 buildSubmitRequest 处拒绝，见上方方言测试。
func TestSoraAgnesSquareSizeUsageFacts(t *testing.T) {
	plugin := loadSoraPlugin(t)
	estimate := func(t *testing.T, size string) (map[string]float64, error) {
		t.Helper()
		const videoModel = "agnes-video-2.5-flash"
		info := &relaycommon.RelayInfo{
			ChannelMeta:     &relaycommon.ChannelMeta{ApiKey: "agnes-key", ChannelBaseUrl: "https://api.agnes.example", UpstreamModelName: videoModel},
			OriginModelName: videoModel,
			TaskRelayInfo:   &relaycommon.TaskRelayInfo{PublicTaskID: "task_public"},
		}
		adaptor := taskplugin.New(plugin)
		adaptor.Init(info)
		c, _ := gin.CreateTestContext(httptest.NewRecorder())
		c.Request = httptest.NewRequest(http.MethodPost, "/v1/videos", nil)
		c.Set("task_request", map[string]any{"model": videoModel, "prompt": "星仔待机", "seconds": "4", "size": size})
		require.Nil(t, adaptor.ValidateRequestAndSetAction(c, info))
		return adaptor.EstimateBillingValidated(c, info)
	}
	for _, size := range []string{"1024x1024", "960x960"} {
		t.Run(size, func(t *testing.T) {
			ratios, err := estimate(t, size)
			require.NoError(t, err)
			assert.Equal(t, map[string]float64{"seconds": 4}, ratios)
		})
	}
}

// OpenAI 类型渠道上的 multipart 建单不经插件解码器，宿主把表单归一成自己的请求结构：seconds 另抄成 duration，
// 未知字段进 metadata。agnes 拒收多余字段，发给它的请求体只能是它认的那几个。
func TestSoraAgnesMultipartFirstFrameThroughHostRequest(t *testing.T) {
	const videoModel = "agnes-video-2.5-flash"
	const frame = "https://s3.example.com/frame.png?X-Amz-Expires=3600"
	var form bytes.Buffer
	writer := multipart.NewWriter(&form)
	for _, field := range [][2]string{{"model", videoModel}, {"prompt", "海浪"}, {"seconds", "4"}, {"size", "1280x720"}, {"input_reference", frame}} {
		require.NoError(t, writer.WriteField(field[0], field[1]))
	}
	require.NoError(t, writer.Close())

	info := &relaycommon.RelayInfo{
		ChannelMeta:     &relaycommon.ChannelMeta{ApiKey: "agnes-key", ChannelBaseUrl: "https://api.agnes.example", UpstreamModelName: videoModel},
		OriginModelName: videoModel,
		TaskRelayInfo:   &relaycommon.TaskRelayInfo{PublicTaskID: "task_public"},
	}
	adaptor := taskplugin.New(loadSoraPlugin(t))
	adaptor.Init(info)
	c, _ := gin.CreateTestContext(httptest.NewRecorder())
	c.Request = httptest.NewRequest(http.MethodPost, "/v1/videos", bytes.NewReader(form.Bytes()))
	c.Request.Header.Set("Content-Type", writer.FormDataContentType())
	// 与生产分发中间件一致：请求体先进可重读缓存。
	storage, err := common.GetBodyStorage(c)
	require.NoError(t, err)
	c.Request.Body = io.NopCloser(storage)
	require.Nil(t, adaptor.ValidateRequestAndSetAction(c, info))
	reader, err := adaptor.BuildRequestBody(c, info)
	require.NoError(t, err)
	sent, err := io.ReadAll(reader)
	require.NoError(t, err)
	var body map[string]any
	require.NoError(t, common.Unmarshal(sent, &body))
	assert.Equal(t, map[string]any{
		"model": videoModel, "prompt": "海浪", "mode": "keyframe", "first_frame": frame,
		"seconds": "4",
	}, body)
}

// /v1/videos 的 JSON 建单带 generation_mode=reference_to_video 时，解码器必须把规范字段原样带进 requestBody，
// 并按参考图生视频定 action；否则宿主会把它当成文生视频计，参考图字段也到不了建单钩子。
func TestSoraOpenAIVideoDecodeCanonicalReference(t *testing.T) {
	plugin := loadSoraPlugin(t)
	decode := func(t *testing.T, request map[string]any) map[string]any {
		t.Helper()
		value, err := plugin.Engine.CallPath(t.Context(), "protocols", []string{"openai_video", "decodeRequest"}, map[string]any{
			"model": "agnes-video-2.5", "body": map[string]any{"kind": "json", "value": request},
		})
		require.NoError(t, err)
		encoded, err := common.Marshal(value)
		require.NoError(t, err)
		var decoded map[string]any
		require.NoError(t, common.Unmarshal(encoded, &decoded))
		return decoded
	}
	t.Run("reference_to_video keeps canonical fields and sets the action", func(t *testing.T) {
		decoded := decode(t, map[string]any{
			"model": "agnes-video-2.5", "prompt": "海浪", "seconds": "6", "generation_mode": "reference_to_video",
			"reference_images": []any{"https://s3.example.com/a.png"}, "reference_audios": []any{"https://s3.example.com/a.mp3"},
		})
		assert.Equal(t, "reference_to_video", decoded["action"])
		requestBody := decoded["requestBody"].(map[string]any)
		assert.Equal(t, []any{"https://s3.example.com/a.png"}, requestBody["reference_images"])
		assert.Equal(t, []any{"https://s3.example.com/a.mp3"}, requestBody["reference_audios"])
	})
	t.Run("text and first frame keep their actions", func(t *testing.T) {
		assert.Equal(t, "text_to_video", decode(t, map[string]any{"model": "agnes-video-2.5", "prompt": "海浪"})["action"])
		assert.Equal(t, "image_to_video", decode(t, map[string]any{"model": "agnes-video-2.5", "prompt": "海浪", "input_reference": "https://s3.example.com/f.png"})["action"])
	})
}

// OpenAI 类型渠道上的 JSON 建单也不经插件解码器：宿主把请求体读成自己的 TaskSubmitReq 再交给建单钩子，
// 不认识的顶层字段会被丢掉。agnes 参考图生视频的规范字段（generation_mode、reference_images、reference_audios）
// 必须原样到达钩子，否则 agnes 只收到文生请求、参考图被静默丢弃（llm-dev 实测：9 张参考图建单成功、上游入参图数为 0）。
func TestSoraAgnesReferenceThroughHostJSONRequest(t *testing.T) {
	const videoModel = "agnes-video-2.5"
	const sceneImage = "https://s3.example.com/scene.png?X-Amz-Expires=3600"
	const voiceAudio = "https://s3.example.com/voice.mp3?X-Amz-Expires=3600"
	request := map[string]any{
		"model": videoModel, "prompt": "<Picture 1> 说话", "seconds": "6", "size": "1280x720", "generate_audio": true,
		"generation_mode": "reference_to_video", "reference_images": []any{sceneImage}, "reference_audios": []any{voiceAudio},
	}
	encoded, err := common.Marshal(request)
	require.NoError(t, err)
	info := &relaycommon.RelayInfo{
		ChannelMeta:     &relaycommon.ChannelMeta{ApiKey: "agnes-key", ChannelBaseUrl: "https://api.agnes.example", UpstreamModelName: videoModel},
		OriginModelName: videoModel,
		TaskRelayInfo:   &relaycommon.TaskRelayInfo{PublicTaskID: "task_public"},
	}
	adaptor := taskplugin.New(loadSoraPlugin(t))
	adaptor.Init(info)
	c, _ := gin.CreateTestContext(httptest.NewRecorder())
	c.Request = httptest.NewRequest(http.MethodPost, "/v1/videos", bytes.NewReader(encoded))
	c.Request.Header.Set("Content-Type", "application/json")
	storage, err := common.GetBodyStorage(c)
	require.NoError(t, err)
	c.Request.Body = io.NopCloser(storage)
	require.Nil(t, adaptor.ValidateRequestAndSetAction(c, info))
	assert.Equal(t, constant.TaskActionReferenceToVideo, info.Action, "参考图生视频不能记成 image_to_video")
	reader, err := adaptor.BuildRequestBody(c, info)
	require.NoError(t, err)
	sent, err := io.ReadAll(reader)
	require.NoError(t, err)
	var body map[string]any
	require.NoError(t, common.Unmarshal(sent, &body))
	assert.Equal(t, map[string]any{
		"model": videoModel, "prompt": "<Picture 1> 说话", "mode": "reference", "seconds": "6", "aspect_ratio": "16:9",
		"images": []any{sceneImage}, "audios": []any{voiceAudio},
	}, body)
}
