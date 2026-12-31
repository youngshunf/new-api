package ali

import (
	"errors"
	"fmt"
	"io"
	"net/http"

	"github.com/QuantumNous/new-api/common"
	relaycommon "github.com/QuantumNous/new-api/relay/common"
	"github.com/QuantumNous/new-api/relaykit/dto"
	"github.com/QuantumNous/new-api/relaykit/types"
	"github.com/QuantumNous/new-api/service"

	"github.com/gin-gonic/gin"
)

// Qwen-OCR's built-in tasks, which return the position of every text line, exist
// only on the native multimodal-generation endpoint. A chat completion request
// opts in with ocr_options; without it the same model stays on compatible mode.
const aliOCRTaskAdvancedRecognition = "advanced_recognition"

type AliOCRImage struct {
	Image     string `json:"image"`
	MinPixels *int   `json:"min_pixels,omitempty"`
	MaxPixels *int   `json:"max_pixels,omitempty"`
	// Always sent as false: boxes must refer to the image the client sent.
	EnableRotate bool `json:"enable_rotate"`
}

type AliOCRMessage struct {
	Role    string        `json:"role"`
	Content []AliOCRImage `json:"content"`
}

type AliOCROptions struct {
	Task string `json:"task"`
}

type AliOCRRequest struct {
	Model string `json:"model"`
	Input struct {
		Messages []AliOCRMessage `json:"messages"`
	} `json:"input"`
	Parameters struct {
		OCROptions AliOCROptions `json:"ocr_options"`
		MaxTokens  *uint         `json:"max_tokens,omitempty"`
	} `json:"parameters"`
}

type AliOCRWord struct {
	Text       string    `json:"text"`
	RotateRect []float64 `json:"rotate_rect"`
}

type AliOCRResult struct {
	WordsInfo []AliOCRWord `json:"words_info"`
}

type AliOCRResponse struct {
	Output struct {
		Choices []struct {
			FinishReason string `json:"finish_reason"`
			Message      struct {
				Content []struct {
					OCRResult *AliOCRResult `json:"ocr_result"`
				} `json:"content"`
			} `json:"message"`
		} `json:"choices"`
	} `json:"output"`
	Usage     AliUsage `json:"usage"`
	RequestId string   `json:"request_id"`
	AliError
}

func convertToOCRRequest(info *relaycommon.RelayInfo, request *dto.GeneralOpenAIRequest) (*AliOCRRequest, error) {
	var options AliOCROptions
	if err := common.Unmarshal(request.OcrOptions, &options); err != nil {
		return nil, fmt.Errorf("invalid ocr_options: %w", err)
	}
	if options.Task != aliOCRTaskAdvancedRecognition {
		return nil, fmt.Errorf("unsupported ocr_options.task %q, only %q is supported", options.Task, aliOCRTaskAdvancedRecognition)
	}
	if info.IsStream {
		return nil, errors.New("ocr_options does not support stream")
	}
	if len(request.Messages) != 1 || request.Messages[0].Role != "user" {
		return nil, errors.New("ocr_options requires exactly one user message")
	}
	parts, _ := request.Messages[0].Content.([]any)
	if len(parts) != 1 {
		return nil, errors.New("ocr_options requires exactly one image_url part and no text")
	}
	part, _ := parts[0].(map[string]any)
	if part == nil || part["type"] != dto.ContentTypeImageURL {
		return nil, errors.New("ocr_options requires exactly one image_url part and no text")
	}
	url, err := parseURLField(part, dto.ContentTypeImageURL)
	if err != nil {
		return nil, err
	}
	image := AliOCRImage{Image: url}
	object := part[dto.ContentTypeImageURL].(map[string]any)
	for name, target := range map[string]**int{"min_pixels": &image.MinPixels, "max_pixels": &image.MaxPixels} {
		value, present := object[name]
		if !present {
			continue
		}
		number, ok := value.(float64)
		if !ok || number <= 0 || number != float64(int(number)) {
			return nil, fmt.Errorf("image_url.%s must be a positive integer", name)
		}
		pixels := int(number)
		*target = &pixels
	}

	aliReq := &AliOCRRequest{Model: info.UpstreamModelName}
	aliReq.Input.Messages = []AliOCRMessage{{Role: "user", Content: []AliOCRImage{image}}}
	aliReq.Parameters.OCROptions = options
	if limit := request.GetMaxTokens(); limit > 0 {
		aliReq.Parameters.MaxTokens = &limit
	}
	return aliReq, nil
}

func AliOCRHandler(c *gin.Context, resp *http.Response, info *relaycommon.RelayInfo) (*types.NewAPIError, *dto.Usage) {
	responseBody, err := io.ReadAll(resp.Body)
	service.CloseResponseBodyGracefully(resp)
	if err != nil {
		return types.NewOpenAIError(err, types.ErrorCodeReadResponseBodyFailed, http.StatusInternalServerError), nil
	}

	var aliResponse AliOCRResponse
	if err = common.Unmarshal(responseBody, &aliResponse); err != nil {
		return types.NewOpenAIError(err, types.ErrorCodeBadResponseBody, http.StatusInternalServerError), nil
	}
	if aliResponse.Code != "" {
		return types.WithOpenAIError(types.OpenAIError{
			Message: aliResponse.Message,
			Type:    aliResponse.Code,
			Param:   aliResponse.RequestId,
			Code:    aliResponse.Code,
		}, http.StatusInternalServerError), nil
	}
	// An answer without a recognition result must not look like an image that
	// contains no text. A truncated answer may carry none: it is passed on as
	// "length" with empty content, because the tokens were spent.
	var finishReason string
	var result *AliOCRResult
	if choices := aliResponse.Output.Choices; len(choices) > 0 {
		finishReason = choices[0].FinishReason
		if len(choices[0].Message.Content) > 0 {
			result = choices[0].Message.Content[0].OCRResult
		}
	}
	var content []byte
	if result != nil {
		if result.WordsInfo == nil {
			result.WordsInfo = []AliOCRWord{}
		}
		if content, err = common.Marshal(result); err != nil {
			return types.NewError(err, types.ErrorCodeBadResponseBody), nil
		}
	} else if finishReason != "length" {
		// Another channel would be billed for the same unusable answer.
		return types.NewOpenAIError(errors.New("upstream returned no ocr_result"), types.ErrorCodeBadResponseBody, http.StatusInternalServerError, types.ErrOptionWithSkipRetry()), nil
	}

	usage := dto.Usage{
		PromptTokens:     max(aliResponse.Usage.InputTokens, 0),
		CompletionTokens: max(aliResponse.Usage.OutputTokens, 0),
	}
	if usage.PromptTokens == 0 {
		usage.PromptTokens = info.GetEstimatePromptTokens()
	}
	usage.PromptTokensDetails.ImageTokens = max(aliResponse.Usage.ImageTokens, 0)
	usage.TotalTokens = usage.PromptTokens + usage.CompletionTokens

	response := dto.OpenAITextResponse{
		Id:      aliResponse.RequestId,
		Object:  "chat.completion",
		Created: common.GetTimestamp(),
		Model:   info.UpstreamModelName,
		Choices: []dto.OpenAITextResponseChoice{{
			Message:      dto.Message{Role: "assistant", Content: string(content)},
			FinishReason: finishReason,
		}},
		Usage: usage,
	}
	jsonResponse, err := common.Marshal(response)
	if err != nil {
		return types.NewError(err, types.ErrorCodeBadResponseBody), nil
	}
	service.IOCopyBytesGracefully(c, resp, jsonResponse)
	return nil, &usage
}
