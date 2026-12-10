package controller

import (
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/constant"
	"github.com/QuantumNous/new-api/i18n"
	"github.com/QuantumNous/new-api/middleware"
	"github.com/QuantumNous/new-api/model"
	pluginruntime "github.com/QuantumNous/new-api/pkg/jsplugin"
	"github.com/QuantumNous/new-api/relay"
	relaycommon "github.com/QuantumNous/new-api/relay/common"
	"github.com/QuantumNous/new-api/relaykit/dto"
	"github.com/QuantumNous/new-api/service"
	"github.com/QuantumNous/new-api/setting/ratio_setting"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// 视频建单被上游 429 限流时，重发只能换到别的渠道：同一渠道毫秒级连发只会加重限流
// （实测 agnes 渠道 143 条 429 集中在 50 秒内，同一请求被连续重试十几次）。
// 有后备渠道就换；只有这一个渠道时直接把 429 返回给调用方，不在同渠道上重试。
func TestTaskSubmissionRateLimitNeverRetriesSameChannel(t *testing.T) {
	gin.SetMode(gin.TestMode)
	service.InitHttpClient()
	require.NoError(t, i18n.Init())

	user, _ := setupResponsesWSRequestTest(t)
	database := model.DB
	require.NoError(t, database.AutoMigrate(&model.Task{}))
	previousRetries, previousErrorLog, previousLogConsume, previousBatchUpdate := common.RetryTimes, constant.ErrorLogEnabled, common.LogConsumeEnabled, common.BatchUpdateEnabled
	common.RetryTimes, constant.ErrorLogEnabled, common.LogConsumeEnabled, common.BatchUpdateEnabled = 4, true, true, false
	previousPrices := ratio_setting.ModelPrice2JSONString()
	require.NoError(t, ratio_setting.UpdateModelPriceByJSONString(`{"limited-video-1":0.01}`))
	t.Cleanup(func() {
		common.RetryTimes, constant.ErrorLogEnabled, common.LogConsumeEnabled, common.BatchUpdateEnabled = previousRetries, previousErrorLog, previousLogConsume, previousBatchUpdate
		require.NoError(t, ratio_setting.UpdateModelPriceByJSONString(previousPrices))
	})
	require.NoError(t, database.Model(user).Update("quota", 1_000_000).Error)
	plugin, err := pluginruntime.DefaultRegistry.Register(`export const meta = {apiVersion: 1, key: "limited-video", name: "Video", version: "1.0.0", author: {name: "Test"}, models: ["limited-video-1"], fetchMode: "per_task"};
export function buildSubmitRequest(ctx) { return {url: ctx.baseUrl + "/submit", method: "POST", body: {prompt: ctx.requestBody.prompt}}; }
export function parseSubmitResponse() { return {taskId: "up-1"}; }
export function buildQueryRequest(ctx) { return {url: ctx.baseUrl + "/query"}; }
export function parseTaskResult() { return {status: "SUCCESS"}; }`, pluginruntime.Options{})
	require.NoError(t, err)
	t.Cleanup(func() { _ = pluginruntime.DefaultRegistry.Unregister(plugin.Meta.Key) })

	for _, tc := range []struct {
		name            string
		withBackup      bool
		wantStatus      int
		wantBackupCalls int
	}{
		{"有后备渠道时换渠道重发", true, http.StatusOK, 1},
		{"只有一个渠道时直接返回 429", false, http.StatusTooManyRequests, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			require.NoError(t, database.Where("1 = 1").Delete(&model.Channel{}).Error)
			require.NoError(t, database.Where("1 = 1").Delete(&model.Ability{}).Error)
			primaryCalls, backupCalls := 0, 0
			primary := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				primaryCalls++
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(http.StatusTooManyRequests)
				_, _ = io.WriteString(w, `{"code":"rate_limit_exceeded","message":"请求过于频繁"}`)
			}))
			defer primary.Close()
			backup := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				backupCalls++
				w.Header().Set("Content-Type", "application/json")
				_, _ = io.WriteString(w, `{}`)
			}))
			defer backup.Close()
			addChannel := func(name, baseURL string, priority int64) model.Channel {
				channel := model.Channel{Type: constant.ChannelTypeTaskPlugin, Name: name, Key: "sk-test", BaseURL: &baseURL, Status: common.ChannelStatusEnabled, Models: "limited-video-1", Group: "default"}
				channel.SetSetting(dto.ChannelSettings{TaskPluginKey: "limited-video"})
				require.NoError(t, database.Create(&channel).Error)
				require.NoError(t, database.Create(&model.Ability{ChannelId: channel.Id, Model: "limited-video-1", Group: "default", Enabled: true, Priority: &priority}).Error)
				return channel
			}
			channel := addChannel("limited-primary", primary.URL, 20)
			if tc.withBackup {
				addChannel("limited-backup", backup.URL, 0)
			}

			recorder := httptest.NewRecorder()
			c, _ := gin.CreateTestContext(recorder)
			c.Request = httptest.NewRequest(http.MethodPost, "/v1/tasks/limited-video", strings.NewReader(`{"model":"limited-video-1","prompt":"a cat"}`))
			c.Request.Header.Set("Content-Type", "application/json")
			c.Params = gin.Params{{Key: "key", Value: "limited-video"}}
			common.SetContextKey(c, constant.ContextKeyUserId, user.Id)
			common.SetContextKey(c, constant.ContextKeyUserGroup, "default")
			common.SetContextKey(c, constant.ContextKeyUsingGroup, "default")
			common.SetContextKey(c, constant.ContextKeyTokenGroup, "default")
			common.SetContextKey(c, constant.ContextKeyUserQuota, 1_000_000)
			middleware.PrepareTaskPluginSubmit()(c)
			require.False(t, c.IsAborted(), recorder.Body.String())
			require.Nil(t, middleware.SetupContextForSelectedChannel(c, &channel, "limited-video-1"))
			billing := &reservingBilling{nativeRouteBilling{userID: user.Id}}
			relayInfo := &relaycommon.RelayInfo{
				UserId: user.Id, UserGroup: "default", UsingGroup: "default", UserQuota: 1_000_000, TokenGroup: "default",
				OriginModelName: "limited-video-1", Billing: billing,
				TaskRelayInfo: &relaycommon.TaskRelayInfo{PublicTaskID: "task_" + tc.name},
			}

			outcome, taskErr := executeTaskSubmissionWith(c, relayInfo, relay.RelayTaskSubmit)
			if taskErr != nil {
				respondTaskSubmissionError(c, taskErr)
			} else {
				presentTaskSubmission(c, outcome)
			}

			require.Equal(t, tc.wantStatus, recorder.Code, recorder.Body.String())
			assert.Equal(t, 1, primaryCalls, "被限流的渠道同一请求只能打一次")
			assert.Equal(t, tc.wantBackupCalls, backupCalls)
		})
	}
}
