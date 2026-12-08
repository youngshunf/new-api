package openai

import (
	"bytes"
	"io"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/QuantumNous/new-api/common"
	relaycommon "github.com/QuantumNous/new-api/relay/common"
	relayconstant "github.com/QuantumNous/new-api/relay/constant"
	"github.com/QuantumNous/new-api/relaykit/dto"
	"github.com/QuantumNous/new-api/relaykit/types"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"
)

// TestConvertImageEditRequestMultipart verifies that ConvertImageRequest
// re-serializes multipart image edit requests with all fields (including
// stream) and the file intact, both when the form was already parsed and when
// it must be re-parsed from the reusable body.
func TestConvertImageEditRequestMultipart(t *testing.T) {
	gin.SetMode(gin.TestMode)

	newMultipartContext := func(t *testing.T, prompt string) *gin.Context {
		var body bytes.Buffer
		writer := multipart.NewWriter(&body)
		require.NoError(t, writer.WriteField("model", "gpt-image-1"))
		require.NoError(t, writer.WriteField("prompt", prompt))
		require.NoError(t, writer.WriteField("stream", "true"))
		require.NoError(t, writer.WriteField("partial_images", "3"))
		part, err := writer.CreateFormFile("image", "input.png")
		require.NoError(t, err)
		_, err = part.Write([]byte("fake image"))
		require.NoError(t, err)
		require.NoError(t, writer.WriteField("complexity", "low"))
		for _, name := range []string{"mask", "markup"} {
			part, err := writer.CreateFormFile(name, name+".png")
			require.NoError(t, err)
			_, err = part.Write([]byte("fake " + name))
			require.NoError(t, err)
		}
		require.NoError(t, writer.Close())

		c, _ := gin.CreateTestContext(httptest.NewRecorder())
		c.Request = httptest.NewRequest(http.MethodPost, "/v1/images/edits", &body)
		c.Request.Header.Set("Content-Type", writer.FormDataContentType())
		return c
	}

	convertAndReplay := func(t *testing.T, c *gin.Context, prompt string) {
		info := &relaycommon.RelayInfo{
			RelayMode: relayconstant.RelayModeImagesEdits,
		}
		request := dto.ImageRequest{
			Model:  "gpt-image-1",
			Prompt: prompt,
			Stream: common.GetPointer(true),
		}

		converted, err := (&Adaptor{}).ConvertImageRequest(c, info, request)
		require.NoError(t, err)
		convertedBody, ok := converted.(*bytes.Buffer)
		require.True(t, ok)

		replayedRequest := httptest.NewRequest(http.MethodPost, "/v1/images/edits", bytes.NewReader(convertedBody.Bytes()))
		replayedRequest.Header.Set("Content-Type", c.Request.Header.Get("Content-Type"))
		require.NoError(t, replayedRequest.ParseMultipartForm(32<<20))

		require.Equal(t, "gpt-image-1", replayedRequest.PostForm.Get("model"))
		require.Equal(t, prompt, replayedRequest.PostForm.Get("prompt"))
		require.Equal(t, "true", replayedRequest.PostForm.Get("stream"))
		require.Equal(t, "3", replayedRequest.PostForm.Get("partial_images"))
		require.Len(t, replayedRequest.MultipartForm.File["image"], 1)
		require.Equal(t, "low", replayedRequest.PostForm.Get("complexity"))
		require.Len(t, replayedRequest.MultipartForm.File["mask"], 1)
		require.Len(t, replayedRequest.MultipartForm.File["markup"], 1)

		file, err := replayedRequest.MultipartForm.File["image"][0].Open()
		require.NoError(t, err)
		defer file.Close()
		fileBytes, err := io.ReadAll(file)
		require.NoError(t, err)
		require.Equal(t, []byte("fake image"), fileBytes)
	}

	t.Run("with pre-parsed form", func(t *testing.T) {
		prompt := "edit this image"
		c := newMultipartContext(t, prompt)
		require.NoError(t, c.Request.ParseMultipartForm(32<<20))

		convertAndReplay(t, c, prompt)
	})

	t.Run("re-parses reusable body when form is missing", func(t *testing.T) {
		prompt := "edit without pre-parsed form"
		c := newMultipartContext(t, prompt)

		storage, err := common.GetBodyStorage(c)
		require.NoError(t, err)
		c.Request.Body = io.NopCloser(storage)
		c.Request.MultipartForm = nil
		c.Request.PostForm = nil

		convertAndReplay(t, c, prompt)
	})
}

// agnes 生图靠顶层 aspect_ratio 定画幅，经网关必须原样送到上游；其他 OpenAI 兼容上游不认该字段。
func TestConvertImageGenerationRequestAspectRatio(t *testing.T) {
	cases := []struct {
		name     string
		body     string
		expected string
	}{
		{
			name:     "agnes keeps aspect_ratio",
			body:     `{"model":"agnes-image-2.5-flash","prompt":"p","aspect_ratio":"9:16","unknown":1}`,
			expected: `{"model":"agnes-image-2.5-flash","prompt":"p","aspect_ratio":"9:16"}`,
		},
		{
			name:     "agnes without aspect_ratio is unchanged",
			body:     `{"model":"agnes-image-2.5-flash","prompt":"p","size":"720x1280"}`,
			expected: `{"model":"agnes-image-2.5-flash","prompt":"p","size":"720x1280"}`,
		},
		{
			name:     "gpt-image turns aspect_ratio into size",
			body:     `{"model":"gpt-image-2.5-flare","prompt":"p","aspect_ratio":"9:16"}`,
			expected: `{"model":"gpt-image-2.5-flare","prompt":"p","size":"864x1536"}`,
		},
		{
			name:     "other models drop aspect_ratio",
			body:     `{"model":"dall-e-3","prompt":"p","aspect_ratio":"9:16"}`,
			expected: `{"model":"dall-e-3","prompt":"p"}`,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var request dto.ImageRequest
			require.NoError(t, common.Unmarshal([]byte(tc.body), &request))

			converted, err := (&Adaptor{}).ConvertImageRequest(nil, &relaycommon.RelayInfo{
				RelayMode: relayconstant.RelayModeImagesGenerations,
			}, request)
			require.NoError(t, err)
			outbound, err := common.Marshal(converted)
			require.NoError(t, err)

			require.JSONEq(t, tc.expected, string(outbound))
		})
	}
}

// gpt-image 只认 size：图生图的 multipart 表单里 aspect_ratio 换成 size；换不了在派发前回 400。
func TestConvertImageRequestGptImageAspectRatio(t *testing.T) {
	gin.SetMode(gin.TestMode)

	var body bytes.Buffer
	writer := multipart.NewWriter(&body)
	require.NoError(t, writer.WriteField("model", "gpt-image-2.5-flare"))
	require.NoError(t, writer.WriteField("prompt", "p"))
	require.NoError(t, writer.WriteField("aspect_ratio", "16:9"))
	part, err := writer.CreateFormFile("image", "input.png")
	require.NoError(t, err)
	_, err = part.Write([]byte("fake image"))
	require.NoError(t, err)
	require.NoError(t, writer.Close())
	c, _ := gin.CreateTestContext(httptest.NewRecorder())
	c.Request = httptest.NewRequest(http.MethodPost, "/v1/images/edits", &body)
	c.Request.Header.Set("Content-Type", writer.FormDataContentType())

	converted, err := (&Adaptor{}).ConvertImageRequest(c, &relaycommon.RelayInfo{RelayMode: relayconstant.RelayModeImagesEdits},
		dto.ImageRequest{Model: "gpt-image-2.5-flare", Prompt: "p"})
	require.NoError(t, err)
	outbound := httptest.NewRequest(http.MethodPost, "/v1/images/edits", converted.(*bytes.Buffer))
	outbound.Header.Set("Content-Type", c.Request.Header.Get("Content-Type"))
	require.NoError(t, outbound.ParseMultipartForm(1<<20))
	require.Equal(t, []string{"1536x864"}, outbound.MultipartForm.Value["size"])
	require.NotContains(t, outbound.MultipartForm.Value, "aspect_ratio")

	for _, raw := range []string{
		`{"model":"gpt-image-2.5-flare","prompt":"p","aspect_ratio":"9:16","size":"1024x1024"}`,
		`{"model":"gpt-image-2.5-flare","prompt":"p","aspect_ratio":"21:9"}`,
	} {
		var request dto.ImageRequest
		require.NoError(t, common.Unmarshal([]byte(raw), &request))
		_, err := (&Adaptor{}).ConvertImageRequest(nil, &relaycommon.RelayInfo{RelayMode: relayconstant.RelayModeImagesGenerations}, request)
		var apiErr *types.NewAPIError
		require.ErrorAs(t, err, &apiErr, raw)
		require.Equal(t, http.StatusBadRequest, apiErr.StatusCode)
	}
}
