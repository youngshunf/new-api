package service

import (
	"fmt"
	"strings"
	"testing"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/pkg/billingexpr"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// 价目取自设计 §5.1 的代表性公式，分组倍率 180。
const (
	unitWanExpr       = `u("resolution") == "720P" ? tier("720P", u("seconds") * 0.083333) : tier("1080P", u("seconds") * 0.138889)`
	unitQwenImageExpr = `tier("image", u("image_count") * 0.027778)`
	unitAgnesImage    = `tier("image", fixed(0.012)) * image_count`
	unitAgnesVideo    = `tier("video", u("seconds") * 0.055)`
	// 兜底（不传分辨率）分支最便宜，最贵的 4K 只在字面量里出现：只算「不传」会低报。
	unitDearOnlyByLiteral = `u("resolution") == "4K" ? tier("4k", u("seconds") * 0.3) : tier("base", u("seconds") * 0.1)`
)

func TestCreditPerUnitKnownPrices(t *testing.T) {
	for name, tc := range map[string]struct {
		expression string
		micro      int64
		unit       string
	}{
		// 1080P 是最高档：0.138889 美元 × 180 = 25.00002 积分，而不是 720P 的 14.99994。
		"wan 视频取最高分辨率档": {unitWanExpr, 2500002, CreditUnitSecond},
		"qwen 图片按张":     {unitQwenImageExpr, 500004, CreditUnitImage},
		// 对话路径的 fixed()：输出是美元 × 百万，0.012 × 180 = 2.16 积分。
		"agnes 生图 fixed 按张": {unitAgnesImage, 216000, CreditUnitImage},
		"agnes 视频按秒":        {unitAgnesVideo, 990000, CreditUnitSecond},
		// 最贵的分辨率只在字面量里：0.3 × 180 = 54，而不是兜底分支的 18。
		"只靠字面量才能找到最高价":  {unitDearOnlyByLiteral, 5400000, CreditUnitSecond},
		"不读分辨率的表达式一次求值": {`tier("base", u("seconds") * 0.1)`, 1800000, CreditUnitSecond},
	} {
		t.Run(name, func(t *testing.T) {
			micro, unit, ok := ComputeCreditPerUnitMicro(CreditRateInput{Expression: tc.expression, GroupRatio: rateGroupRatio})
			require.True(t, ok)
			assert.Equal(t, tc.micro, micro)
			assert.Equal(t, tc.unit, unit)
		})
	}
}

// 单位价必须与同一用量的实际扣费同源：用任务结算同一条路径对「1 秒、最高分辨率」或「1 张」结算。
func TestCreditPerUnitEqualsTaskSettlement(t *testing.T) {
	for name, tc := range map[string]struct {
		expression string
		usage      map[string]any
	}{
		"视频":       {unitWanExpr, map[string]any{"seconds": 1.0, "resolution": "1080P"}},
		"图片":       {unitQwenImageExpr, map[string]any{"image_count": 1.0}},
		"agnes 视频": {unitAgnesVideo, map[string]any{"seconds": 1.0}},
	} {
		t.Run(name, func(t *testing.T) {
			snap := &billingexpr.BillingSnapshot{
				ExprString: tc.expression, ExprHash: billingexpr.ExprHashString(tc.expression),
				GroupRatio: rateGroupRatio, QuotaPerUnit: common.QuotaPerUnit, ExprVersion: 1, TaskUsageBilling: true,
			}
			result, err := billingexpr.ComputeTieredQuotaWithRequest(snap, billingexpr.TokenParams{}, billingexpr.RequestInput{Usage: tc.usage})
			require.NoError(t, err)
			settledMicro := float64(result.ActualQuotaAfterGroup) / common.QuotaPerUnit * creditMicroPerCredit
			micro, _, ok := ComputeCreditPerUnitMicro(CreditRateInput{Expression: tc.expression, GroupRatio: rateGroupRatio})
			require.True(t, ok)
			// 结算取整到 1/QuotaPerUnit 积分，容许一个 quota 的误差。
			assert.InDelta(t, settledMicro, float64(micro), creditMicroPerCredit/common.QuotaPerUnit+1)
		})
	}
}

func TestCreditPerUnitOmittedWhenNotComputable(t *testing.T) {
	manyResolutions := new(strings.Builder)
	for i := range 17 {
		fmt.Fprintf(manyResolutions, `u("resolution") == "R%d" ? tier("t%d", u("seconds") * 0.1) : `, i, i)
	}
	manyResolutions.WriteString(`tier("base", u("seconds") * 0.1)`)

	for name, input := range map[string]CreditRateInput{
		"没有表达式":      {Expression: "", GroupRatio: rateGroupRatio},
		"没有分组倍率":     {Expression: unitAgnesVideo, GroupRatio: 0},
		"编译不过":       {Expression: `tier("x", u("seconds") *`, GroupRatio: rateGroupRatio},
		"读了 mode":    {Expression: `u("mode") == "pro" ? tier("a", u("seconds") * 0.2) : tier("b", u("seconds") * 0.1)`, GroupRatio: rateGroupRatio},
		"读了 quality": {Expression: `u("quality") == "hd" ? tier("a", u("image_count") * 0.2) : tier("b", u("image_count") * 0.1)`, GroupRatio: rateGroupRatio},
		"读了输入图张数":    {Expression: `tier("a", u("seconds") * 0.1 + u("input_images") * 0.01)`, GroupRatio: rateGroupRatio},
		"读了请求内容":     {Expression: `param("n") == 2 ? tier("a", fixed(0.2)) * image_count : tier("b", fixed(0.1)) * image_count`, GroupRatio: rateGroupRatio},
		"读了请求头":      {Expression: `(tier("a", fixed(0.1)) * image_count) * (has(header("x-fast"), "1") ? 2 : 1)`, GroupRatio: rateGroupRatio},
		"读了小时":       {Expression: `hour("UTC") < 8 ? tier("a", u("seconds") * 0.1) : tier("b", u("seconds") * 0.2)`, GroupRatio: rateGroupRatio},
		"token 计价":   {Expression: rateSonnetExpr, GroupRatio: rateGroupRatio},
		"秒与张都读":      {Expression: `tier("a", u("seconds") * 0.1 + u("image_count") * 0.1)`, GroupRatio: rateGroupRatio},
		"只读分辨率没有数量":  {Expression: `u("resolution") == "720P" ? tier("a", 0.1) : tier("b", 0.2)`, GroupRatio: rateGroupRatio},
		"按次没有单位":     {Expression: `tier("request", fixed(0.00075))`, GroupRatio: rateGroupRatio},
		"分辨率候选超过上限":  {Expression: manyResolutions.String(), GroupRatio: rateGroupRatio},
		"免费":         {Expression: `tier("free", u("seconds") * 0)`, GroupRatio: rateGroupRatio},
	} {
		t.Run(name, func(t *testing.T) {
			micro, unit, ok := ComputeCreditPerUnitMicro(input)
			assert.False(t, ok)
			assert.Zero(t, micro)
			assert.Empty(t, unit)
		})
	}
}

// 对话模型的速率与媒体单位价互斥：同一个表达式不会两个都有。
func TestCreditPerUnitAndRateAreMutuallyExclusive(t *testing.T) {
	for _, expression := range []string{unitWanExpr, unitQwenImageExpr, unitAgnesImage, unitAgnesVideo} {
		_, ok := ComputeCreditPerMtokMicro(CreditRateInput{Expression: expression, GroupRatio: rateGroupRatio})
		assert.False(t, ok, expression)
	}
	for _, expression := range []string{rateSonnetExpr, rateHaikuExpr, rateDeepSeekExpr} {
		_, _, ok := ComputeCreditPerUnitMicro(CreditRateInput{Expression: expression, GroupRatio: rateGroupRatio})
		assert.False(t, ok, expression)
	}
}
