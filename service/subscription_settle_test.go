package service

import (
	"context"
	"fmt"
	"math"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/model"
	relaycommon "github.com/QuantumNous/new-api/relay/common"
	"github.com/QuantumNous/new-api/relaykit/dto"
	"github.com/QuantumNous/new-api/relaykit/types"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func setupSubscriptionSettleTables(t *testing.T) {
	t.Helper()
	truncate(t)
	require.NoError(t, model.DB.AutoMigrate(&model.SubscriptionPlan{}, &model.SubscriptionPreConsumeRecord{}, &model.WalletPreConsumeRecord{}))
	t.Cleanup(func() {
		model.DB.Exec("DELETE FROM wallet_pre_consume_records")
		model.DB.Exec("DELETE FROM subscription_pre_consume_records")
		model.DB.Exec("DELETE FROM subscription_plans")
		_ = model.PurgeSubscriptionPlanCache()
	})
}

func seedSubscriptionPlanAndInstance(t *testing.T, userID int, total int64, used int64, allowWalletOverflow bool, endOffset time.Duration) *model.UserSubscription {
	t.Helper()
	plan := &model.SubscriptionPlan{
		Title:               fmt.Sprintf("Plan-%d", total),
		DurationUnit:        model.SubscriptionDurationDay,
		DurationValue:       1,
		TotalAmount:         total,
		QuotaResetPeriod:    model.SubscriptionResetNever,
		AllowWalletOverflow: common.GetPointer(allowWalletOverflow),
		Enabled:             true,
	}
	require.NoError(t, model.DB.Create(plan).Error)

	now := model.GetDBTimestamp()
	sub := &model.UserSubscription{
		UserId:              userID,
		PlanId:              plan.Id,
		AmountTotal:         total,
		AmountUsed:          used,
		StartTime:           now,
		EndTime:             now + int64(endOffset.Seconds()),
		Status:              "active",
		AllowWalletOverflow: allowWalletOverflow,
	}
	require.NoError(t, model.DB.Create(sub).Error)
	return sub
}

func newBillingTestContext(t *testing.T) *gin.Context {
	t.Helper()
	gin.SetMode(gin.TestMode)
	c, _ := gin.CreateTestContext(httptest.NewRecorder())
	c.Request = httptest.NewRequest(http.MethodPost, "/v1/chat/completions", nil)
	return c
}

func TestSettleUserSubscriptionDelta(t *testing.T) {
	setupSubscriptionSettleTables(t)

	const userID = 901
	seedUser(t, userID, 0)

	t.Run("finite plan caps overrun and floors refund", func(t *testing.T) {
		sub := seedSubscriptionPlanAndInstance(t, userID, 100, 0, false, time.Hour)

		steps := []struct {
			name        string
			delta       int64
			wantApplied int64
			wantUsed    int64
		}{
			{name: "normal charge", delta: 40, wantApplied: 40, wantUsed: 40},
			{name: "overrun capped at total", delta: 75, wantApplied: 60, wantUsed: 100},
			{name: "full plan avoids int64 overflow", delta: math.MaxInt64, wantApplied: 0, wantUsed: 100},
			{name: "refund clamped at zero", delta: -500, wantApplied: -100, wantUsed: 0},
			{name: "zero delta is no-op", delta: 0, wantApplied: 0, wantUsed: 0},
		}

		for _, tc := range steps {
			applied, err := model.SettleUserSubscriptionDelta(sub.Id, tc.delta)
			require.NoError(t, err, tc.name)
			assert.Equal(t, tc.wantApplied, applied, tc.name)
			assert.Equal(t, tc.wantUsed, getSubscriptionUsed(t, sub.Id), tc.name)
		}
	})

	t.Run("unlimited plan saturates at MaxInt64 without overflow", func(t *testing.T) {
		sub := seedSubscriptionPlanAndInstance(t, userID, 0, math.MaxInt64-10, false, time.Hour)

		applied, err := model.SettleUserSubscriptionDelta(sub.Id, 100)
		require.NoError(t, err)
		assert.Equal(t, int64(10), applied)
		assert.Equal(t, int64(math.MaxInt64), getSubscriptionUsed(t, sub.Id))

		applied, err = model.SettleUserSubscriptionDelta(sub.Id, 1)
		require.NoError(t, err)
		assert.Zero(t, applied)
		assert.Equal(t, int64(math.MaxInt64), getSubscriptionUsed(t, sub.Id))
	})

	t.Run("invalid subscription id returns error", func(t *testing.T) {
		for _, id := range []int{0, -1} {
			applied, err := model.SettleUserSubscriptionDelta(id, 10)
			require.Error(t, err)
			assert.Zero(t, applied)
		}
	})
}

func TestBillingSessionSubscriptionSettleOverrunSwitchesPlanAndRejects(t *testing.T) {
	setupSubscriptionSettleTables(t)

	const (
		userID            = 902
		tokenID           = 902
		tokenInitialQuota = 40_000_000
		planTotal         = int64(15_000_000)
		preConsume        = 5_000
		actualQuota       = 2_250_375
		fullDelta         = int64(actualQuota - preConsume)
		requestsPerPlan   = 7
		lastAppliedDelta  = planTotal - int64(requestsPerPlan-1)*int64(actualQuota) - int64(preConsume)
	)

	// 两份套餐都不许动钱包：钱包有余额也不得被扣，盖不住的差额只记日志。
	const walletQuota = 500
	seedUser(t, userID, walletQuota)
	seedToken(t, tokenID, userID, "sk-sub-overrun-switch", tokenInitialQuota)
	subA := seedSubscriptionPlanAndInstance(t, userID, planTotal, 0, false, time.Hour)
	subB := seedSubscriptionPlanAndInstance(t, userID, planTotal, 0, false, 2*time.Hour)

	runRequest := func(seq int) (*relaycommon.RelayInfo, *types.NewAPIError) {
		c := newBillingTestContext(t)
		info := &relaycommon.RelayInfo{
			RequestId:       fmt.Sprintf("req-sub-overrun-%d", seq),
			UserId:          userID,
			TokenId:         tokenID,
			TokenKey:        "sk-sub-overrun-switch",
			OriginModelName: "test-model",
			UserSetting: dto.UserSetting{
				BillingPreference:   "subscription_first",
				QuotaWarningEnabled: common.GetPointer(false),
			},
		}
		if apiErr := PreConsumeBilling(c, preConsume, info); apiErr != nil {
			return info, apiErr
		}
		require.NoError(t, SettleBilling(c, info, actualQuota))
		return info, nil
	}

	// Requests 1..7 exhaust subscription A; request 7 caps at planTotal.
	for i := range requestsPerPlan {
		info, apiErr := runRequest(i + 1)
		require.Nil(t, apiErr, "request %d should succeed on sub A", i+1)
		assert.Equal(t, subA.Id, info.SubscriptionId)
		if i < requestsPerPlan-1 {
			assert.Equal(t, int64(actualQuota), info.FundingSubscriptionPart)
			assert.Zero(t, info.FundingWalletPart)
		} else {
			assert.Equal(t, int64(preConsume)+lastAppliedDelta, info.FundingSubscriptionPart)
			assert.Zero(t, info.FundingWalletPart)
			require.NoError(t, info.Billing.Settle(actualQuota), "repeated settle must be idempotent")
			assert.Equal(t, walletQuota, getUserQuota(t, userID))
		}
	}
	assert.Equal(t, planTotal, getSubscriptionUsed(t, subA.Id))
	assert.Zero(t, getSubscriptionUsed(t, subB.Id))

	// Requests 8..14 automatically switch to subscription B and exhaust it.
	for i := range requestsPerPlan {
		info, apiErr := runRequest(requestsPerPlan + i + 1)
		require.Nil(t, apiErr, "request %d should succeed on sub B", requestsPerPlan+i+1)
		assert.Equal(t, subB.Id, info.SubscriptionId)
		if i == requestsPerPlan-1 {
			assert.Zero(t, info.FundingWalletPart)
		}
	}
	assert.Equal(t, planTotal, getSubscriptionUsed(t, subB.Id))

	// Request 15 is rejected at pre-consume because both plans are full and wallet overflow is disabled.
	assert.Equal(t, walletQuota, getUserQuota(t, userID))
	_, apiErr := runRequest(2*requestsPerPlan + 1)
	require.NotNil(t, apiErr)
	assert.Equal(t, http.StatusForbidden, apiErr.StatusCode)
	assert.Equal(t, types.ErrorCodeInsufficientUserQuota, apiErr.GetErrorCode())

	// Token quota still accounts for the full actual cost of all 14 completed requests.
	assert.Equal(t, tokenInitialQuota-2*requestsPerPlan*actualQuota, getTokenRemainQuota(t, tokenID))
}

func TestPostConsumeQuotaRejectsSubscriptionOverrun(t *testing.T) {
	setupSubscriptionSettleTables(t)

	const (
		userID      = 903
		tokenID     = 903
		tokenRemain = 10_000
	)
	seedUser(t, userID, 0)
	seedToken(t, tokenID, userID, "sk-sub-strict-post", tokenRemain)
	sub := seedSubscriptionPlanAndInstance(t, userID, 100, 90, false, time.Hour)

	info := &relaycommon.RelayInfo{
		UserId:         userID,
		TokenId:        tokenID,
		TokenKey:       "sk-sub-strict-post",
		BillingSource:  BillingSourceSubscription,
		SubscriptionId: sub.Id,
	}

	// PostConsumeQuota backs Realtime PreWssConsumeQuota and must stay strict.
	err := PostConsumeQuota(info, 25, 0, false)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "subscription used exceeds total")
	assert.Equal(t, int64(90), getSubscriptionUsed(t, sub.Id))
	assert.Zero(t, info.SubscriptionPostDelta)
	assert.Equal(t, tokenRemain, getTokenRemainQuota(t, tokenID))
}

func TestRecalculateTaskQuota_SubscriptionOverrunCapsPlan(t *testing.T) {
	setupSubscriptionSettleTables(t)
	ctx := context.Background()

	const (
		userID      = 904
		tokenID     = 904
		channelID   = 904
		preConsumed = 50
		actualQuota = 200
		tokenRemain = 500
	)

	seedUser(t, userID, 0)
	seedToken(t, tokenID, userID, "sk-sub-task-overrun", tokenRemain)
	seedChannel(t, channelID)
	sub := seedSubscriptionPlanAndInstance(t, userID, 1000, 950, false, time.Hour)
	seedChargedAccounting(t, userID, channelID, tokenID, preConsumed, 1)

	task := makeTask(userID, channelID, preConsumed, tokenID, BillingSourceSubscription, sub.Id)
	require.NoError(t, model.DB.Create(task).Error)

	RecalculateTaskQuota(ctx, task, actualQuota, common.NewMessage("subscription overrun settle"))

	assert.Equal(t, int64(1000), getSubscriptionUsed(t, sub.Id))
	assert.Equal(t, actualQuota, task.Quota)
	assert.Equal(t, actualQuota, getTaskQuota(t, task.ID))
	assert.Equal(t, tokenRemain-(actualQuota-preConsumed), getTokenRemainQuota(t, tokenID))
	usedQuota, requestCount := getUserUsageAccounting(t, userID)
	assert.Equal(t, actualQuota, usedQuota)
	assert.Equal(t, 1, requestCount)
	assert.Equal(t, int64(actualQuota), getChannelUsedQuota(t, channelID))

	log := getLastLog(t)
	require.NotNil(t, log)
	assert.Equal(t, model.LogTypeConsume, log.Type)
	assert.Equal(t, actualQuota-preConsumed, log.Quota)
}

// 剩余额度取自预扣快照；并发请求先用掉后，结算须按真实剩余封顶、其余转钱包，不能整笔拒绝。
func TestBillingSessionSettleSpillsConcurrentlyUsedSubscriptionToWallet(t *testing.T) {
	setupSubscriptionSettleTables(t)

	const userID, tokenID = 905, 905
	seedUser(t, userID, 1000)
	seedToken(t, tokenID, userID, "sk-sub-stale-snapshot", 10_000)
	sub := seedSubscriptionPlanAndInstance(t, userID, 100, 0, true, time.Hour)
	newInfo := func(id string) *relaycommon.RelayInfo {
		return &relaycommon.RelayInfo{
			RequestId: id, UserId: userID, TokenId: tokenID, TokenKey: "sk-sub-stale-snapshot", OriginModelName: "test-model",
			UserSetting: dto.UserSetting{BillingPreference: "subscription_first", QuotaWarningEnabled: common.GetPointer(false)},
		}
	}
	first, second := newInfo("req-stale-1"), newInfo("req-stale-2")
	c := newBillingTestContext(t)
	require.Nil(t, PreConsumeBilling(c, 10, first))
	require.Nil(t, PreConsumeBilling(c, 10, second))
	require.NoError(t, SettleBilling(c, second, 80))
	require.NoError(t, SettleBilling(c, first, 60))

	assert.Equal(t, int64(100), getSubscriptionUsed(t, sub.Id))
	assert.Equal(t, int64(20), first.FundingSubscriptionPart)
	assert.Equal(t, int64(40), first.FundingWalletPart)
	assert.Equal(t, 960, getUserQuota(t, userID))
}

// 结算时上游消耗已经发生：钱包不够就扣成负数，不再报错漏收；欠额期间新请求照常被拒。
func TestBillingSessionSettleOverdrawsWallet(t *testing.T) {
	setupSubscriptionSettleTables(t)

	const userID, tokenID = 906, 906
	seedUser(t, userID, 50)
	seedToken(t, tokenID, userID, "sk-overdraw", 10_000)
	c := newBillingTestContext(t)
	newInfo := func(id string) *relaycommon.RelayInfo {
		return &relaycommon.RelayInfo{
			RequestId: id, UserId: userID, TokenId: tokenID, TokenKey: "sk-overdraw", OriginModelName: "test-model",
			UserSetting: dto.UserSetting{BillingPreference: "wallet_only", QuotaWarningEnabled: common.GetPointer(false)},
		}
	}

	info := newInfo("req-overdraw-1")
	require.Nil(t, PreConsumeBilling(c, 10, info))
	require.NoError(t, SettleBilling(c, info, 120))
	assert.Equal(t, -70, getUserQuota(t, userID))
	assert.Equal(t, int64(120), info.FundingWalletPart)
	assert.Equal(t, 10_000-120, getTokenRemainQuota(t, tokenID))

	apiErr := PreConsumeBilling(c, 1, newInfo("req-overdraw-2"))
	require.NotNil(t, apiErr)
	assert.Equal(t, types.ErrorCodeInsufficientUserQuota, apiErr.GetErrorCode())
	assert.Equal(t, -70, getUserQuota(t, userID))

	// 欠额用户的退还也要到账，哪怕退完仍为负。
	require.NoError(t, model.AdjustWalletPreConsume("req-overdraw-1", userID, -20))
	assert.Equal(t, -50, getUserQuota(t, userID))
	require.NoError(t, model.RefundWalletPreConsume("req-overdraw-1"))
	assert.Equal(t, 50, getUserQuota(t, userID))
}

// 偏好不许动钱包时，结算只扣满订阅，预扣直接拒绝，两者都不碰钱包。
func TestSubscriptionOnlyOverrunLeavesWalletAlone(t *testing.T) {
	setupSubscriptionSettleTables(t)

	const userID, tokenID = 907, 907
	seedUser(t, userID, 1000)
	seedToken(t, tokenID, userID, "sk-sub-only", 10_000)
	sub := seedSubscriptionPlanAndInstance(t, userID, 100, 0, true, time.Hour)
	c := newBillingTestContext(t)
	info := &relaycommon.RelayInfo{
		RequestId: "req-sub-only", UserId: userID, TokenId: tokenID, TokenKey: "sk-sub-only", OriginModelName: "test-model",
		UserSetting: dto.UserSetting{BillingPreference: "subscription_only", QuotaWarningEnabled: common.GetPointer(false)},
	}
	require.Nil(t, PreConsumeBilling(c, 10, info))
	require.Error(t, info.Billing.Reserve(150))
	assert.Equal(t, int64(10), getSubscriptionUsed(t, sub.Id), "被拒的追加预扣不得留下半笔")

	require.NoError(t, SettleBilling(c, info, 150))
	assert.Equal(t, int64(100), getSubscriptionUsed(t, sub.Id))
	assert.Equal(t, 1000, getUserQuota(t, userID))
}

// 异步任务补扣同样遵守主人的计费偏好。
func TestTaskSettlementHonorsBillingPreference(t *testing.T) {
	for _, tc := range []struct {
		preference string
		wantWallet int
	}{{"subscription_only", 20}, {"subscription_first", -80}} {
		t.Run(tc.preference, func(t *testing.T) {
			setupSubscriptionSettleTables(t)
			const userID = 908
			seedUser(t, userID, 20)
			setting, err := common.Marshal(dto.UserSetting{BillingPreference: tc.preference})
			require.NoError(t, err)
			require.NoError(t, model.DB.Model(&model.User{}).Where("id = ?", userID).Update("setting", string(setting)).Error)
			sub := seedSubscriptionPlanAndInstance(t, userID, 100, 0, true, time.Hour)
			reserved, err := model.PreConsumeCombined("req-task-pref", userID, 50, model.CombinedPreConsumeOptions{AllowSubscription: true})
			require.NoError(t, err)
			task := &model.Task{UserId: userID, PrivateData: model.TaskPrivateData{
				RequestId: "req-task-pref", SubscriptionId: sub.Id, FundingSubscriptionPart: reserved.SubscriptionPart,
			}}
			require.NoError(t, taskAdjustFunding(task, 150))
			assert.Equal(t, int64(100), getSubscriptionUsed(t, sub.Id))
			assert.Equal(t, tc.wantWallet, getUserQuota(t, userID))
		})
	}
}

// 预扣时没动过订阅的请求（预估为 0，或先用钱包），结算时订阅还有额度就不该让钱包欠账。
func TestSettlementUsesSubscriptionBeforeOverdrawing(t *testing.T) {
	for _, tc := range []struct {
		name, preference            string
		wallet, preConsume, actual  int
		wantWallet, wantWalletAfter int
		wantSubscription            int64
	}{
		{"零预扣先扣订阅", "subscription_first", 0, 0, 60, 0, 0, 60},
		{"零预扣超出订阅才欠账", "subscription_first", 20, 0, 150, -30, 20, 100},
		{"先用钱包且钱包够", "wallet_first", 80, 10, 70, 10, 80, 0},
		{"先用钱包不够转订阅", "wallet_first", 30, 10, 70, 20, 30, 60},
		{"只用钱包不碰订阅", "wallet_only", 30, 10, 70, -40, 30, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			setupSubscriptionSettleTables(t)
			const userID, tokenID = 909, 909
			seedUser(t, userID, tc.wallet)
			seedToken(t, tokenID, userID, "sk-zero-pre", 10_000)
			sub := seedSubscriptionPlanAndInstance(t, userID, 100, 0, true, time.Hour)
			c := newBillingTestContext(t)
			info := &relaycommon.RelayInfo{
				RequestId: "req-zero-pre", UserId: userID, TokenId: tokenID, TokenKey: "sk-zero-pre", OriginModelName: "test-model",
				UserSetting: dto.UserSetting{BillingPreference: tc.preference, QuotaWarningEnabled: common.GetPointer(false)},
			}
			require.Nil(t, PreConsumeBilling(c, tc.preConsume, info))
			require.NoError(t, SettleBilling(c, info, tc.actual))
			assert.Equal(t, tc.wantSubscription, getSubscriptionUsed(t, sub.Id))
			assert.Equal(t, tc.wantWallet, getUserQuota(t, userID))
			assert.Equal(t, int64(tc.actual), info.FundingSubscriptionPart+info.FundingWalletPart)

			require.NoError(t, model.RefundCombinedPreConsume("req-zero-pre"))
			assert.Zero(t, getSubscriptionUsed(t, sub.Id))
			assert.Equal(t, tc.wantWalletAfter, getUserQuota(t, userID))
		})
	}
}
