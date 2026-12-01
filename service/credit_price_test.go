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
	creditSonnetExpr   = `tier("base", p * 2 + c * 10 + cr * 0.1 + cc * 2.5 + cc1h * 4)`
	creditHaikuExpr    = `len <= 100000 ? tier("standard", p * 0.1 + c * 0.5 + cr * 0.01 + cc * 0.125 + cc1h * 0.2) : tier("long_context", p * 0.5 + c * 2.5 + cr * 0.05 + cc * 0.625 + cc1h * 1)`
	creditDeepSeekExpr = `weekday("Asia/Shanghai") >= 1 && weekday("Asia/Shanghai") <= 5 && ((hour("Asia/Shanghai") >= 9 && hour("Asia/Shanghai") < 12) || (hour("Asia/Shanghai") >= 14 && hour("Asia/Shanghai") < 18)) ? tier("peak", p * 0.3 + cr * 0.006 + c * 1.2) : tier("off_peak", p * 0.15 + cr * 0.003 + c * 0.6)`
	creditTTSExpr      = `tier("base", p * 11.111111)`
	creditWanExpr      = `u("resolution") == "480P" ? tier("480P", u("seconds") * 0.041667) : u("resolution") == "720P" ? tier("720P", u("seconds") * 0.083333) : tier("1080P", u("seconds") * 0.166667)`
	creditImageExpr    = `tier("image", u("image_count") * 0.027778)`
	creditSearchExpr   = `tier("request", fixed(0.00075))`
	creditFixedImgExpr = `tier("image", fixed(0.012)) * image_count`
)

const creditGroupRatio = 180.0

// 展示价必须等于同一用量的实际扣费：用结算同一条路径（BuildTieredTokenParams + TryTieredSettle）
// 对标准请求结算，再把 quota 换成 micro-credit 比较。这是 S4 的验收判据。
func TestCreditPriceHeadlineEqualsActualSettlement(t *testing.T) {
	// 标准请求：总输入 24000、缓存命中 18000、缓存写 2000、输出 500。
	usage := &dto.Usage{PromptTokens: 24000, CompletionTokens: 500}
	usage.PromptTokensDetails.CachedTokens = 18000
	usage.PromptTokensDetails.CachedCreationTokens = 2000

	for name, expression := range map[string]string{
		"sonnet": creditSonnetExpr,
		"haiku":  creditHaikuExpr,
	} {
		t.Run(name, func(t *testing.T) {
			price := ComputeCreditPrice(CreditPriceInput{Expression: expression, GroupRatio: creditGroupRatio})
			require.NotNil(t, price)
			require.Equal(t, "standard_call", price.Headline.Meter)

			info := makeRelayInfo(expression, creditGroupRatio, 24000, 500)
			ok, quota, _ := TryTieredSettle(info, BuildTieredTokenParams(usage, false, billingexpr.UsedVars(expression)))
			require.True(t, ok)
			// quota 的最小单位是 1/500000 积分 = 0.2 micro；展示价向上取整到 micro，两者相差不到 1 micro。
			settledMicro := float64(quota) / common.QuotaPerUnit * 100000
			assert.InDelta(t, settledMicro, float64(price.Headline.CreditsMicro), 1.0)
		})
	}
}

func TestCreditPriceTokenLinesAndHeadline(t *testing.T) {
	price := ComputeCreditPrice(CreditPriceInput{Expression: creditSonnetExpr, GroupRatio: creditGroupRatio})
	require.NotNil(t, price)
	// 标准请求：新输入 4000 × 2 + 输出 500 × 10 + 命中 18000 × 0.1 + 写 2000 × 2.5 = 0.0198 美元 ×180 = 3.564 积分。
	assert.Equal(t, int64(356400), price.Headline.CreditsMicro)
	lines := map[string]int64{}
	for _, line := range price.Lines {
		assert.Nil(t, line.Variant)
		lines[line.Meter] = line.CreditsMicro
	}
	// 每百万 token 的积分：2 × 180、10 × 180、0.1 × 180、2.5 × 180（1 积分 = 100000 micro）。
	assert.Equal(t, map[string]int64{
		"input_1m":       36000000,
		"output_1m":      180000000,
		"cache_read_1m":  1800000,
		"cache_write_1m": 45000000,
	}, lines)
	assert.Empty(t, price.VariesBy)
}

func TestCreditPriceContextTiersAreMarked(t *testing.T) {
	price := ComputeCreditPrice(CreditPriceInput{Expression: creditHaikuExpr, GroupRatio: creditGroupRatio})
	require.NotNil(t, price)
	// 标准请求总输入 24000，落在 100000 以内的标准档。
	assert.Equal(t, []string{"context_length"}, price.VariesBy)
}

// 分时价取一周里的最高价，并标 time；与结算在高峰时刻的扣费一致。
func TestCreditPriceTimeVaryingUsesPeakAndIsMarked(t *testing.T) {
	price := ComputeCreditPrice(CreditPriceInput{Expression: creditDeepSeekExpr, GroupRatio: creditGroupRatio})
	require.NotNil(t, price)
	assert.Equal(t, []string{"time"}, price.VariesBy)

	// 高峰：周三 10:00 北京时间。直接用结算求值器在该时刻求同一用量；
	// 表达式没有单独计价缓存写，2000 token 并回输入（4000 + 2000），与结算归一化一致。
	peak := time.Date(2026, time.January, 7, 10, 0, 0, 0, time.FixedZone("CST", 8*3600))
	cost, trace, err := billingexpr.RunExprWithRequest(creditDeepSeekExpr,
		billingexpr.TokenParams{P: 6000, C: 500, Len: 24000, CR: 18000},
		billingexpr.RequestInput{Now: peak})
	require.NoError(t, err)
	require.Equal(t, "peak", trace.MatchedTier)
	assert.Equal(t, int64(cost/1_000_000*creditGroupRatio*100000+0.5), price.Headline.CreditsMicro)

	// 同一表达式在非高峰时刻更便宜，所以抬头确实取了较高者。
	offPeak := time.Date(2026, time.January, 7, 3, 0, 0, 0, time.FixedZone("CST", 8*3600))
	offCost, offTrace, err := billingexpr.RunExprWithRequest(creditDeepSeekExpr,
		billingexpr.TokenParams{P: 6000, C: 500, Len: 24000, CR: 18000},
		billingexpr.RequestInput{Now: offPeak})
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
	// 跨零点的瞬间可能差一天，取调用前后两个时刻都接受。
	after := time.Now().UTC()
	assert.Contains(t, []float64{float64(int(now.Month())*100 + now.Day()), float64(int(after.Month())*100 + after.Day())}, cost,
		"零值 Now 必须读到墙上时钟的月与日")

	pinned := time.Date(2026, time.March, 4, 17, 30, 0, 0, time.UTC)
	cost, _, err = billingexpr.RunExprWithRequest(`tier("t", float(hour("UTC") * 100 + minute("UTC") + weekday("UTC") * 10000))`, billingexpr.TokenParams{}, billingexpr.RequestInput{Now: pinned})
	require.NoError(t, err)
	// 周三（3）、17 点 30 分。
	assert.Equal(t, float64(3*10000+17*100+30), cost)
}

func TestCreditPriceMediaAndRequestMeters(t *testing.T) {
	t.Run("语音合成按每百万字符价，不装作对话倍率", func(t *testing.T) {
		price := ComputeCreditPrice(CreditPriceInput{Expression: creditTTSExpr, GroupRatio: creditGroupRatio})
		require.NotNil(t, price)
		assert.Equal(t, "input_1m", price.Headline.Meter)
		// 11.111111 美元 / 百万 × 180 = 1999.99998 积分 / 百万 = 199999998 micro。
		assert.Equal(t, int64(199999998), price.Headline.CreditsMicro)
	})

	t.Run("视频按秒逐档，抬头取最低档", func(t *testing.T) {
		price := ComputeCreditPrice(CreditPriceInput{
			Expression: creditWanExpr, GroupRatio: creditGroupRatio,
			UsageEnums: map[string][]string{"resolution": {"480P", "720P", "1080P"}},
		})
		require.NotNil(t, price)
		assert.Equal(t, "video_second", price.Headline.Meter)
		// 480P：0.041667 × 180 = 7.50006 积分 / 秒。
		assert.Equal(t, int64(750006), price.Headline.CreditsMicro)
		require.Len(t, price.Lines, 3)
		got := map[string]int64{}
		for _, line := range price.Lines {
			require.NotNil(t, line.Variant)
			got[*line.Variant] = line.CreditsMicro
		}
		assert.Equal(t, map[string]int64{"480P": 750006, "720P": 1499994, "1080P": 3000006}, got)
		assert.Equal(t, []string{"resolution"}, price.VariesBy)
	})

	t.Run("按张图片", func(t *testing.T) {
		price := ComputeCreditPrice(CreditPriceInput{Expression: creditImageExpr, GroupRatio: creditGroupRatio})
		require.NotNil(t, price)
		assert.Equal(t, "image", price.Headline.Meter)
		// 0.027778 × 180 = 5.00004 积分 / 张。
		assert.Equal(t, int64(500004), price.Headline.CreditsMicro)
	})

	t.Run("按次固定价的图片：一张", func(t *testing.T) {
		price := ComputeCreditPrice(CreditPriceInput{Expression: creditFixedImgExpr, GroupRatio: creditGroupRatio})
		require.NotNil(t, price)
		assert.Equal(t, "image", price.Headline.Meter)
		// fixed(0.012) 美元 × 180 = 2.16 积分。
		assert.Equal(t, int64(216000), price.Headline.CreditsMicro)
	})

	t.Run("按次计价", func(t *testing.T) {
		price := ComputeCreditPrice(CreditPriceInput{Expression: creditSearchExpr, GroupRatio: creditGroupRatio})
		require.NotNil(t, price)
		assert.Equal(t, "request", price.Headline.Meter)
		// 0.00075 × 180 = 0.135 积分。
		assert.Equal(t, int64(13500), price.Headline.CreditsMicro)
	})
}

// 算不出就整项缺省，绝不填默认值。
func TestCreditPriceOmittedWhenNotComputable(t *testing.T) {
	for name, input := range map[string]CreditPriceInput{
		"没有表达式":     {Expression: "", GroupRatio: creditGroupRatio},
		"没有分组倍率":    {Expression: creditSonnetExpr, GroupRatio: 0},
		"负倍率":       {Expression: creditSonnetExpr, GroupRatio: -1},
		"编译不过":      {Expression: `tier("x", p *`, GroupRatio: creditGroupRatio},
		"不认识的任务用量键": {Expression: `tier("x", u("mode") == "pro" ? 1 : 2)`, GroupRatio: creditGroupRatio},
		"视频缺分辨率枚举":  {Expression: creditWanExpr, GroupRatio: creditGroupRatio},
	} {
		t.Run(name, func(t *testing.T) {
			assert.Nil(t, ComputeCreditPrice(input))
		})
	}
}

// 评审高 3：按次与按 token 混合的表达式，标准请求落在按次分支时不能显示成单一的按次价。
func TestCreditPriceMixedRequestAndTokenIsOmitted(t *testing.T) {
	const mixed = `len <= 32000 ? tier("short", fixed(0.01)) : tier("long", p * 2 + c * 8)`
	assert.Nil(t, ComputeCreditPrice(CreditPriceInput{Expression: mixed, GroupRatio: creditGroupRatio}))
	// 反过来，标准请求落在 token 分支、另一半是按次分支，同样不是单一价。
	const reversed = `len <= 32000 ? tier("short", p * 2 + c * 8) : tier("long", fixed(0.01))`
	assert.Nil(t, ComputeCreditPrice(CreditPriceInput{Expression: reversed, GroupRatio: creditGroupRatio}))
}

// 评审中 1：单独计价了标准请求里没有的用量（图片、音频 token）时，价格必然是错的 0，不能下发。
func TestCreditPriceOmittedWhenPricingUnmodelledUsage(t *testing.T) {
	for name, expression := range map[string]string{
		"音频 token":   `tier("base", ai * 3.81 + ao * 15.11)`,
		"图片输入 token": `tier("base", p * 5 + img * 8 + c * 30)`,
		"token 乘张数":  `tier("base", p * 2 + c * 8) * image_count`,
		"图片缓存读":      `tier("base", p * 5 + cr * 1.25 + img_cr * 2 + c * 30)`,
	} {
		t.Run(name, func(t *testing.T) {
			assert.Nil(t, ComputeCreditPrice(CreditPriceInput{Expression: expression, GroupRatio: creditGroupRatio}))
		})
	}
}

// 评审中 2：month、day、minute 驱动的价格，一周网格覆盖不了，宁可缺省也不低报。
func TestCreditPriceOmittedForUncoveredTimeProbes(t *testing.T) {
	for name, expression := range map[string]string{
		"按月":   `month("UTC") == 12 ? tier("peak", p * 4 + c * 10) : tier("base", p * 2 + c * 10)`,
		"按日":   `day("UTC") == 1 ? tier("peak", p * 4 + c * 10) : tier("base", p * 2 + c * 10)`,
		"半点窗口": `hour("UTC") == 9 && minute("UTC") >= 30 ? tier("peak", p * 4 + c * 10) : tier("base", p * 2 + c * 10)`,
	} {
		t.Run(name, func(t *testing.T) {
			assert.Nil(t, ComputeCreditPrice(CreditPriceInput{Expression: expression, GroupRatio: creditGroupRatio}))
		})
	}
}

// 评审中 4：价格依赖请求内容（参数、头）时，展示价必然在某些请求下偏低，整项缺省。
func TestCreditPriceOmittedWhenPriceDependsOnRequestContent(t *testing.T) {
	for name, expression := range map[string]string{
		"请求头倍率": `(tier("base", p * 5 + c * 25)) * (has(header("anthropic-beta"), "fast-mode") ? 6 : 1)`,
		"参数分档":  `param("size") == "4K" ? tier("big", u("image_count") * 0.024) : tier("small", u("image_count") * 0.010)`,
	} {
		t.Run(name, func(t *testing.T) {
			assert.Nil(t, ComputeCreditPrice(CreditPriceInput{Expression: expression, GroupRatio: creditGroupRatio,
				UsageEnums: map[string][]string{"resolution": {"1K", "4K"}}}))
		})
	}
}

// 评审中 3：按分辨率分档的图片任务逐档给价，抬头取最低档，不凭分支顺序取到某一档。
func TestCreditPriceImageTaskByResolution(t *testing.T) {
	const expression = `u("resolution") == "4K" ? tier("4K", u("image_count") * 0.024) : tier("1K", u("image_count") * 0.010)`
	price := ComputeCreditPrice(CreditPriceInput{
		Expression: expression, GroupRatio: creditGroupRatio,
		UsageEnums: map[string][]string{"resolution": {"1K", "4K"}},
	})
	require.NotNil(t, price)
	assert.Equal(t, "image", price.Headline.Meter)
	require.Len(t, price.Lines, 2)
	got := map[string]int64{}
	for _, line := range price.Lines {
		require.NotNil(t, line.Variant)
		got[*line.Variant] = line.CreditsMicro
	}
	// 0.010 × 180 = 1.8 积分，0.024 × 180 = 4.32 积分。
	assert.Equal(t, map[string]int64{"1K": 180000, "4K": 432000}, got)
	assert.Equal(t, int64(180000), price.Headline.CreditsMicro)
	assert.Equal(t, []string{"resolution"}, price.VariesBy)
}

// 评审低 3：任务表达式带常数项时，每单位价不是纯单价，不展示。
func TestCreditPriceOmittedForTaskPriceWithConstant(t *testing.T) {
	assert.Nil(t, ComputeCreditPrice(CreditPriceInput{
		Expression: `tier("base", 0.1 + u("seconds") * 0.4)`, GroupRatio: creditGroupRatio}))
}

// 评审中低 1：分档条件写在 p 上时，单价行取到的是大档而抬头是小档，同一张卡自相矛盾。
// 这种价格随输入量分档、说不清「每百万」单价，整项缺省；条件写在 len 上（本网关的标准写法）则照常下发。
func TestCreditPriceTierConditionOnPromptIsOmittedButOnLenIsKept(t *testing.T) {
	const onPrompt = `p <= 200000 ? tier("standard", p * 3 + c * 15) : tier("long", p * 6 + c * 22.5)`
	assert.Nil(t, ComputeCreditPrice(CreditPriceInput{Expression: onPrompt, GroupRatio: creditGroupRatio}))

	const onLen = `len <= 200000 ? tier("standard", p * 3 + c * 15) : tier("long", p * 6 + c * 22.5)`
	price := ComputeCreditPrice(CreditPriceInput{Expression: onLen, GroupRatio: creditGroupRatio})
	require.NotNil(t, price)
	lines := map[string]int64{}
	for _, line := range price.Lines {
		lines[line.Meter] = line.CreditsMicro
	}
	// 3 美元档：3 × 180 = 540 积分每百万输入，15 × 180 = 2700 积分每百万输出。
	assert.Equal(t, int64(54000000), lines["input_1m"])
	assert.Equal(t, int64(270000000), lines["output_1m"])
	// 标准请求总输入 24000、输出 500：24000 × 3 + 500 × 15 = 79500 → 0.0795 美元 × 180 = 14.31 积分。
	assert.Equal(t, int64(1431000), price.Headline.CreditsMicro)
	assert.Equal(t, []string{"context_length"}, price.VariesBy)
}

// 复核发现：两档用同一个 tier 名时，只比档名会放行自相矛盾的单价行。按价格比较才绕不过。
func TestCreditPriceSameTierNameCannotHideTiering(t *testing.T) {
	const expression = `p <= 200000 ? tier("base", p * 3 + c * 15) : tier("base", p * 6 + c * 22.5)`
	assert.Nil(t, ComputeCreditPrice(CreditPriceInput{Expression: expression, GroupRatio: creditGroupRatio}))
}

// 复核发现：线性判定若拿取整后的 micro 比较，管理员把单价配得更精确（8 位小数）时价格会静默消失。
func TestCreditPriceExactDecimalPricesStayLinear(t *testing.T) {
	// 1 元/秒 ÷ 7.2 保留 8 位小数；0.13888889 × 180 = 25.0000002 积分，取整后 1 秒与 2 秒差 1 micro。
	seconds := ComputeCreditPrice(CreditPriceInput{
		Expression: `tier("base", u("seconds") * 0.13888889)`, GroupRatio: creditGroupRatio})
	require.NotNil(t, seconds)
	assert.Equal(t, "video_second", seconds.Headline.Meter)
	assert.Equal(t, int64(2500001), seconds.Headline.CreditsMicro)

	images := ComputeCreditPrice(CreditPriceInput{
		Expression: `tier("image", u("image_count") * 0.02777778)`, GroupRatio: creditGroupRatio})
	require.NotNil(t, images)
	assert.Equal(t, "image", images.Headline.Meter)
	assert.Equal(t, int64(500001), images.Headline.CreditsMicro)
}
