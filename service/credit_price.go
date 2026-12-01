package service

import (
	"math"
	"slices"
	"time"

	"github.com/QuantumNous/new-api/pkg/billingexpr"
)

// 对话模型的积分消耗速率（模型积分定价设计 §7）。
//
// 只算一个数：按标准用量配比折算到每百万 token 的综合积分。配比不是按次计价，而是一份固定的 token 构成，
// 所以输入价与输出价的差异都计入。界面以标准质量档的平均值为基础速率 1x，显示成「0.45x」「3.6x」，
// 只求大概，不求精确。与扣费用同一个求值器（billingexpr），不解析表达式文本。
//
// 能自证才下发，自证不了整项缺省（不填默认值）。下列情形一律缺省：
//   - 不是纯 token 计价的对话表达式：按次、按张、任务用量；
//   - 读了请求内容（param、header）、日期（month、day、minute），或标准请求里没有的用量（图片、音频 token）。

// 标准用量配比：总输入 24000，其中缓存命中 18000、缓存写 2000、新输入 4000，输出 500
// （按测试环境近 30 天对话调用取整，设计 §7.2）。折算到每百万 token 时分母是输入与输出之和。
const (
	standardInputTokens      = 24000
	standardCacheReadTokens  = 18000
	standardCacheWriteTokens = 2000
	standardOutputTokens     = 500
)

// creditMicroPerCredit：1 micro-credit = 1e-5 积分，与云端、节点的整数口径一致。
const creditMicroPerCredit = 100000

// maxCreditMicro 取 JavaScript 安全整数的一半留出余量；超过它的价格不是正常价目，不下发。
const maxCreditMicro = 1 << 52

// 分时价取一周内的最高价（不低报）：从固定的一个周一零点起逐小时求值 168 次。
// hour、weekday 在任意时区下都被这一周覆盖；month、day、minute 不被覆盖，含它们的表达式整项缺省。
// 锚点固定，同一份库存才得到同一个摘要。
var creditRateTimeAnchor = time.Date(2026, time.January, 5, 0, 0, 0, 0, time.UTC)

const creditRateTimeSlots = 7 * 24

var (
	// 读取时刻且一周网格覆盖得了的函数。
	weekGridProbes = []string{"hour", "weekday"}
	// 网格覆盖不了的日期函数。
	uncoveredTimeProbes = []string{"month", "day", "minute"}
	// 速率无法代入的请求内容。
	requestContentProbes = []string{"param", "header"}
	// 标准请求里没有的用量：表达式一旦单独计价它们，速率必然偏低。
	unmodeledUsageVars = []string{"img", "img_cr", "img_o", "ai", "ao", "image_count"}
)

// CreditRateInput 是求一个对话模型速率所需的全部输入。
type CreditRateInput struct {
	// Expression 是该模型生效的计费表达式原文；空表示不是表达式计费，不下发。
	Expression string
	// GroupRatio 是换算用的分组倍率（积分 = 美元 × 倍率）。必须是云端账户实际所在分组的倍率。
	GroupRatio float64
}

// ComputeCreditPerMtokMicro 求每百万 token 的综合积分（micro-credit）；算不出就返回 false。
func ComputeCreditPerMtokMicro(input CreditRateInput) (int64, bool) {
	if input.Expression == "" || !(input.GroupRatio > 0) || math.IsInf(input.GroupRatio, 0) {
		return 0, false
	}
	usedVars := billingexpr.UsedVars(input.Expression)
	if usedVars == nil || !usedVars["p"] || !usedVars["c"] ||
		usesAny(usedVars, uncoveredTimeProbes) || usesAny(usedVars, requestContentProbes) || usesAny(usedVars, unmodeledUsageVars) ||
		len(billingexpr.UsedUsageKeys(input.Expression)) > 0 || billingexpr.UsesFixedPricing(input.Expression) {
		return 0, false
	}
	params := billingexpr.TokenParams{
		P:   standardInputTokens - standardCacheReadTokens - standardCacheWriteTokens,
		C:   standardOutputTokens,
		Len: standardInputTokens,
		CR:  standardCacheReadTokens,
		CC:  standardCacheWriteTokens,
	}
	// 没有单独计价的缓存读写并回「输入」，与结算时 BuildTieredTokenParams 的归一化同义。
	if !usedVars["cr"] {
		params.P += standardCacheReadTokens
	}
	if !usedVars["cc"] {
		params.P += standardCacheWriteTokens
	}

	slots := 1
	if usesAny(usedVars, weekGridProbes) {
		slots = creditRateTimeSlots
	}
	var highest float64
	for slot := range slots {
		request := billingexpr.RequestInput{}
		if slots > 1 {
			request.Now = creditRateTimeAnchor.Add(time.Duration(slot) * time.Hour)
		}
		cost, trace, err := billingexpr.RunExprWithRequest(input.Expression, params, request)
		if err != nil || trace.BillingUnit != billingexpr.BillingUnitToken || math.IsNaN(cost) || math.IsInf(cost, 0) || cost < 0 {
			return 0, false
		}
		highest = max(highest, cost)
	}
	// token 计价的表达式输出是「美元 × 百万」。先收敛到 1e-4 micro 再向上取整，
	// 浮点累加的尾差（356400.00000000006）不能多收 1 micro。
	credits := highest / 1_000_000 * input.GroupRatio
	// 折算到每百万 token：标准配比共 24500 个 token。
	credits *= 1_000_000 / float64(standardInputTokens+standardOutputTokens)
	micro := math.Ceil(math.Round(credits*creditMicroPerCredit*1e4) / 1e4)
	if math.IsNaN(micro) || micro <= 0 || micro >= maxCreditMicro {
		return 0, false
	}
	return int64(micro), true
}

func usesAny(used map[string]bool, names []string) bool {
	return slices.ContainsFunc(names, func(name string) bool { return used[name] })
}
