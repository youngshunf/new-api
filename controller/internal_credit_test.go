package controller

import (
	"bytes"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strconv"
	"strings"
	"testing"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/dto"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// putCreditOperationBody 走真实路由提交一条履约请求；用例的请求都停在字段校验，不触库。
func putCreditOperationBody(t *testing.T, body map[string]any) dto.InternalErrorResponse {
	t.Helper()
	raw, err := common.Marshal(body)
	require.NoError(t, err)
	gin.SetMode(gin.TestMode)
	router := gin.New()
	router.PUT("/api/internal/v1/credit-operations/:event_id", PutCreditOperation)
	req := httptest.NewRequest(http.MethodPut,
		"/api/internal/v1/credit-operations/01a22b63-47bb-7001-ae68-0c0ac11f6206", bytes.NewReader(raw))
	recorder := httptest.NewRecorder()
	router.ServeHTTP(recorder, req)
	require.Equal(t, http.StatusBadRequest, recorder.Code, recorder.Body.String())
	var response dto.InternalErrorResponse
	require.NoError(t, common.Unmarshal(recorder.Body.Bytes(), &response))
	return response
}

// 云端按 CreditOperationRequest 发请求，入口必须认得结构体里的每个字段、收得下最大的结转清单。
// 结转的两个字段曾漏进白名单：升档发放全部 400，而旧订阅此时已经回收，用户的套餐积分整个丢掉。
func TestPutCreditOperationAcceptsTheWholeRequestContract(t *testing.T) {
	// 过了入口之后，缺 newapi_user_id 由领域校验拒绝；据此判定请求没有在入口被挡下。
	const reachedValidation = "newapi_user_id must be a positive integer"

	t.Run("every declared field", func(t *testing.T) {
		body := map[string]any{}
		request := reflect.TypeFor[dto.CreditOperationRequest]()
		for i := range request.NumField() {
			name, _, _ := strings.Cut(request.Field(i).Tag.Get("json"), ",")
			body[name] = nil
		}
		assert.Equal(t, reachedValidation, putCreditOperationBody(t, body).Message)
	})

	t.Run("largest carry source list", func(t *testing.T) {
		// 缩席升档时每个新席位都带上全部旧席位，上限 1000 条。
		sources := make([]string, 0, 1000)
		for seat := 1; seat <= 1000; seat++ {
			sources = append(sources, "01a22b62-1a4b-7000-8efd-dfdb509f3e6d:"+strconv.Itoa(seat))
		}
		body := map[string]any{"carry_from_external_subscription_ids": sources, "carry_split_count": 999}
		assert.Equal(t, reachedValidation, putCreditOperationBody(t, body).Message)
	})

	t.Run("misspelled field stays rejected", func(t *testing.T) {
		response := putCreditOperationBody(t, map[string]any{"credit_amout": "1"})
		assert.Equal(t, "unknown field(s): credit_amout", response.Message)
	})
}
