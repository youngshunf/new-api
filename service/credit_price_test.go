package service

import (
	"testing"
	"time"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/pkg/billingexpr"
	"github.com/QuantumNous/new-api/relaykit/dto"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// 价目取自测试网关当前的真实公式（2026-12-01 从 /api/pricing 读出），分组倍率 180。
const (
	rateSonnetExpr   = `tier("base", p * 2 + c * 10 + cr * 0.1 + cc * 2.5 + cc1h * 4)`
	rateHaikuExpr    = `len <= 100000 ? tier("standard", p * 0.1 + c * 0.5 + cr * 0.01 + cc * 0.125 + cc1h * 0.2) : tier("long_context", p * 0.5 + c * 2.5 + cr * 0.05 + cc * 0.625 + cc1h * 1)`
	rateDeepSeekExpr = `weekday("Asia/Shanghai") >= 1 && weekday("Asia/Shanghai") <= 5 && ((hour("Asia/Shanghai") >= 9 && hour("Asia/Shanghai") < 12) || (hour("Asia/Shanghai") >= 14 && hour("Asia/Shanghai") < 18)) ? tier("peak", p * 0.3 + cr * 0.006 + c * 1.2) : tier("off_peak", p * 0.15 + cr * 0.003 + c * 0.6)`
)

const rateGroupRatio = 180.0

func rateOf(t *testing.T, expression string) int64 {
	t.Helper()
	micro, ok := ComputeCreditPerMtokMicro(CreditRateInput{Expression: expression, GroupRatio: rateGroupRatio})
	require.True(t, ok, "表达式应能算出速率")
	return micro
}

// 速率必须与同一用量的实际扣费同源：用结算同一条路径（BuildTieredTokenParams + TryTieredSettle）
// 对标准配比结算，再折算到每百万 token 比较。
func TestCreditRateEqualsActualSettlement(t *testing.T) {
	// 标准配比：总输入 24000、缓存命中 18000、缓存写 2000、输出 500。
	usage := &dto.Usage{PromptTokens: 24000, CompletionTokens: 500}
	usage.PromptTokensDetails.CachedTokens = 18000
	usage.PromptTokensDetails.CachedCreationTokens = 2000

	for name, expression := range map[string]string{"sonnet": rateSonnetExpr, "haiku": rateHaikuExpr} {
		t.Run(name, func(t *testing.T) {
			info := makeRelayInfo(expression, rateGroupRatio, 24000, 500)
			ok, quota, _ := TryTieredSettle(info, BuildTieredTokenParams(usage, false, billingexpr.UsedVars(expression)))
			require.True(t, ok)
			// quota 的最小单位是 1/500000 积分；一次标准请求的积分折算到每百万 token（24500 个）。
			perMtokMicro := float64(quota) / common.QuotaPerUnit * 100000 * 1_000_000 / 24500
			// 折算放大了取整误差（约 40 倍），容许 40 micro。
			assert.InDelta(t, perMtokMicro, float64(rateOf(t, expression)), 40)
		})
	}
}

func TestCreditRateKnownPrices(t *testing.T) {
	// Sonnet：4000 × 2 + 500 × 10 + 18000 × 0.1 + 2000 × 2.5 = 19800 美元·微 → 0.0198 美元 × 180 = 3.564 积分，
	// 折算每百万 token（24500 个）= 3.564 × 1e6 / 24500 ≈ 145.4694 积分。
	assert.Equal(t, int64(14546939), rateOf(t, rateSonnetExpr))
	// Haiku 标准配比落在 100000 以内的标准档：1080 美元·微 → 0.1944 积分 → 每百万 token ≈ 7.9347 积分。
	assert.Equal(t, int64(793470), rateOf(t, rateHaikuExpr))
}

// 综合价同时计入输入与输出：输出价高的模型，综合价高于「只看输入价折算」的结果；
// 反过来，只给输入价的表达式（向量、语音合成、识别）没有输出，整项缺省，不拿输入价冒充综合价。
func TestCreditRateCountsOutputPriceNotJustInput(t *testing.T) {
	cheapInput := `tier("base", p * 1 + c * 10)` // 输出价是输入价的 10 倍
	flat := `tier("base", p * 1 + c * 1)`        // 输入输出同价
	assert.Greater(t, rateOf(t, cheapInput), rateOf(t, flat))
}

// 分时价取一周里的最高价（高峰），低于它的非高峰价不能被取到。
func TestCreditRateTimeVaryingUsesPeak(t *testing.T) {
	// 缓存写没有单独计价，2000 token 并回输入（4000 + 2000），与结算归一化一致。
	params := billingexpr.TokenParams{P: 6000, C: 500, Len: 24000, CR: 18000}
	peak := time.Date(2026, time.January, 7, 10, 0, 0, 0, time.FixedZone("CST", 8*3600)) // 周三 10:00 北京时间
	cost, trace, err := billingexpr.RunExprWithRequest(rateDeepSeekExpr, params, billingexpr.RequestInput{Now: peak})
	require.NoError(t, err)
	require.Equal(t, "peak", trace.MatchedTier)
	// 同一个高峰价：一次标准配比的积分，折算到每百万 token（24500 个）。
	peakPerMtok := cost / 1_000_000 * rateGroupRatio * 100000 * 1_000_000 / 24500
	assert.InDelta(t, peakPerMtok, float64(rateOf(t, rateDeepSeekExpr)), 1)

	offPeak := time.Date(2026, time.January, 7, 3, 0, 0, 0, time.FixedZone("CST", 8*3600))
	offCost, offTrace, err := billingexpr.RunExprWithRequest(rateDeepSeekExpr, params, billingexpr.RequestInput{Now: offPeak})
	require.NoError(t, err)
	require.Equal(t, "off_peak", offTrace.MatchedTier)
	assert.Less(t, offCost, cost)
}

// 固定求值时刻只在显示求值里设置；不设置时仍读墙上时钟，扣费路径不受影响。
// 用 month() 与 day() 判：零值 Now 若被当成「第 1 年 1 月 1 日」，这里会给出 1 与 1。
func TestRequestNowZeroKeepsWallClock(t *testing.T) {
	now := time.Now().UTC()
	cost, _, err := billingexpr.RunExprWithRequest(`tier("t", float(month("UTC") * 100 + day("UTC")))`, billingexpr.TokenParams{}, billingexpr.RequestInput{})
	require.NoError(t, err)
	after := time.Now().UTC() // 跨零点的瞬间可能差一天，调用前后两个时刻都接受
	assert.Contains(t, []float64{float64(int(now.Month())*100 + now.Day()), float64(int(after.Month())*100 + after.Day())}, cost)

	pinned := time.Date(2026, time.March, 4, 17, 30, 0, 0, time.UTC)
	cost, _, err = billingexpr.RunExprWithRequest(`tier("t", float(hour("UTC") * 100 + minute("UTC") + weekday("UTC") * 10000))`, billingexpr.TokenParams{}, billingexpr.RequestInput{Now: pinned})
	require.NoError(t, err)
	assert.Equal(t, float64(3*10000+17*100+30), cost) // 周三（3）、17 点 30 分
}

// 不是纯 token 计价的对话表达式，或依赖请求内容、日期、标准请求里没有的用量：整项缺省。
func TestCreditRateOmittedWhenNotComputable(t *testing.T) {
	for name, input := range map[string]CreditRateInput{
		"没有表达式":         {Expression: "", GroupRatio: rateGroupRatio},
		"没有分组倍率":        {Expression: rateSonnetExpr, GroupRatio: 0},
		"负倍率":           {Expression: rateSonnetExpr, GroupRatio: -1},
		"编译不过":          {Expression: `tier("x", p *`, GroupRatio: rateGroupRatio},
		"按次":            {Expression: `tier("request", fixed(0.00075))`, GroupRatio: rateGroupRatio},
		"按次与按 token 混合": {Expression: `len <= 32000 ? tier("short", fixed(0.01)) : tier("long", p * 2 + c * 8)`, GroupRatio: rateGroupRatio},
		"任务用量":          {Expression: `tier("base", u("seconds") * 0.4)`, GroupRatio: rateGroupRatio},
		"只有输入价（向量、语音合成、识别）": {Expression: `tier("base", p * 11.111111)`, GroupRatio: rateGroupRatio},
		"音频 token":   {Expression: `tier("base", p * 1 + c * 2 + ai * 3.81 + ao * 15.11)`, GroupRatio: rateGroupRatio},
		"图片输入 token": {Expression: `tier("base", p * 5 + img * 8 + c * 30)`, GroupRatio: rateGroupRatio},
		"token 乘张数":  {Expression: `tier("base", p * 2 + c * 8) * image_count`, GroupRatio: rateGroupRatio},
		"按月分时":       {Expression: `month("UTC") == 12 ? tier("a", p * 4 + c * 10) : tier("b", p * 2 + c * 10)`, GroupRatio: rateGroupRatio},
		"半点窗口":       {Expression: `hour("UTC") == 9 && minute("UTC") >= 30 ? tier("a", p * 4 + c * 10) : tier("b", p * 2 + c * 10)`, GroupRatio: rateGroupRatio},
		"请求头倍率":      {Expression: `(tier("base", p * 5 + c * 25)) * (has(header("anthropic-beta"), "fast-mode") ? 6 : 1)`, GroupRatio: rateGroupRatio},
	} {
		t.Run(name, func(t *testing.T) {
			_, ok := ComputeCreditPerMtokMicro(input)
			assert.False(t, ok)
		})
	}
}
