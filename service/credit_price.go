package service

import (
	"math"
	"slices"
	"time"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/dto"
	"github.com/QuantumNous/new-api/pkg/billingexpr"
)

// 面向用户的积分价（模型积分定价设计 §7）。
//
// 展示价与扣费必须同一段代码：这里不解析表达式文本，只用结算用的同一个求值器（billingexpr）
// 在固定用量上求值，再乘分组倍率；计费形态以求值轨迹（trace.BillingUnit）为准，不靠猜。
// 网关不判断模型是对话、语音还是向量——这些由云端按 operation 取用。
//
// 原则：能自证才下发，自证不了整项缺省（不填默认值、不冒充价格）。下列情形一律缺省：
//   - 表达式依赖请求内容（param、header）或日期（month、day、minute）：展示价在这些条件下会偏；
//   - 表达式读了标准请求里没有的用量（图片、音频 token）；
//   - 任务用量键不在已知口径内；
//   - 同一个表达式在标准请求上既可能按次又可能按 token（混合分支）。

// 标准请求（设计 §7.2）：总输入 24000，其中缓存命中 18000、缓存写 2000、新输入 4000，输出 500。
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

// 任务用量键：这三个以外的键没有展示口径，整项不下发。
const (
	usageSeconds    = "seconds"
	usageResolution = "resolution"
	usageImageCount = "image_count"
)

// 分时价取一周内的最高价（不低报）：从固定的一个周一零点起逐小时求值 168 次。
// hour、weekday 在任意时区下都被这一周覆盖；month、day、minute 不被覆盖，含它们的表达式整项缺省。
// 锚点固定，同一份库存才得到同一个摘要。
var creditPriceTimeAnchor = time.Date(2026, time.January, 5, 0, 0, 0, 0, time.UTC)

const creditPriceTimeSlots = 7 * 24

var (
	// 读取时刻且一周网格覆盖得了的函数。
	weekGridProbes = []string{"hour", "weekday"}
	// 网格覆盖不了的日期函数。
	uncoveredTimeProbes = []string{"month", "day", "minute"}
	// 展示价无法代入的请求内容。
	requestContentProbes = []string{"param", "header"}
	// 标准请求里没有的 token 类别：表达式一旦单独计价它们，展示价必然是错的 0。
	// cc1h、cc12h 不在其中：它们是缓存写的长时效变体，标准请求本来就只有短时效写，不影响价格。
	unmodeledTokenVars = []string{"img", "img_cr", "img_o", "ai", "ao"}
)

// CreditPriceInput 是求一个模型积分价所需的全部输入。
type CreditPriceInput struct {
	// Expression 是该模型生效的计费表达式原文；空表示不是表达式计费，不下发价格。
	Expression string
	// GroupRatio 是用于换算的分组倍率（积分 = 美元 × 倍率）。必须是云端账户实际所在分组的倍率。
	GroupRatio float64
	// UsageEnums 是任务用量里枚举字段的取值表（如 resolution 的各档），来自插件的用量 schema。
	UsageEnums map[string][]string
}

// ComputeCreditPrice 求一个模型的积分价；算不出就返回 nil，不填默认值。
func ComputeCreditPrice(input CreditPriceInput) *dto.LlmCreditPrice {
	if input.Expression == "" || !(input.GroupRatio > 0) || math.IsInf(input.GroupRatio, 0) {
		return nil
	}
	usedVars := billingexpr.UsedVars(input.Expression)
	if usedVars == nil || usesAny(usedVars, uncoveredTimeProbes) || usesAny(usedVars, requestContentProbes) {
		return nil
	}
	usageKeys := billingexpr.UsedUsageKeys(input.Expression)
	evaluator := creditEvaluator{
		expression:  input.Expression,
		ratio:       input.GroupRatio,
		timeVarying: usesAny(usedVars, weekGridProbes),
	}

	var price *dto.LlmCreditPrice
	switch {
	case len(usageKeys) > 0:
		// 任务用量表达式不读聊天用量：混用即不是合法的任务价，不展示。
		if billingexpr.UsesChatQuantities(input.Expression) {
			return nil
		}
		price = evaluator.taskPrice(usageKeys, input.UsageEnums)
	case usedVars["image_count"]:
		if usedVars["p"] || usedVars["c"] || usedVars["cr"] || usedVars["cc"] {
			return nil
		}
		price = evaluator.perImagePrice()
	default:
		if usesAny(usedVars, unmodeledTokenVars) {
			return nil
		}
		price = evaluator.requestOrTokenPrice(usedVars)
	}
	if price == nil {
		return nil
	}
	price.VariesBy = []string{}
	if evaluator.timeSpread {
		price.VariesBy = append(price.VariesBy, "time")
	}
	if usedVars["len"] {
		price.VariesBy = append(price.VariesBy, "context_length")
	}
	if usageKeys[usageResolution] {
		price.VariesBy = append(price.VariesBy, "resolution")
	}
	return price
}

func usesAny(used map[string]bool, names []string) bool {
	return slices.ContainsFunc(names, func(name string) bool { return used[name] })
}

// creditEvaluator 在一个表达式上反复求值。
type creditEvaluator struct {
	expression  string
	ratio       float64
	timeVarying bool
	timeSpread  bool
}

// evaluation 是一次求值的结论：积分价与求值轨迹里的计费单位。
type evaluation struct {
	micro int64
	unit  billingexpr.BillingUnit
	// cost 是求值的原始输出（未乘倍率、未取整），线性与同档判断用它，避免取整误差误杀精确价。
	cost float64
}

// requestOrTokenPrice：不带任务用量、不带张数的表达式。先在标准请求上求值，
// 由求值轨迹的计费单位判定形态：按次（fixed）还是按 token。
func (e *creditEvaluator) requestOrTokenPrice(usedVars map[string]bool) *dto.LlmCreditPrice {
	standard := billingexpr.TokenParams{
		P:   standardInputTokens - standardCacheReadTokens - standardCacheWriteTokens,
		C:   standardOutputTokens,
		Len: standardInputTokens,
		CR:  standardCacheReadTokens,
		CC:  standardCacheWriteTokens,
	}
	// 没有单独计价的缓存读写并回「输入」，与结算时 BuildTieredTokenParams 的归一化同义。
	if !usedVars["cr"] {
		standard.P += standardCacheReadTokens
	}
	if !usedVars["cc"] {
		standard.P += standardCacheWriteTokens
	}
	headline, ok := e.eval(standard, billingexpr.RequestInput{}, billingexpr.BillingUnitToken)
	if !ok {
		return nil
	}
	// 换一个很长的上下文再求一次：计费形态（按次还是按 token）必须不变，
	// 否则表达式在不同长度下两种形态并存，展示不了单一价。
	long := standard
	long.P, long.Len = standardInputTokens*100, standardInputTokens*100
	other, ok := e.eval(long, billingexpr.RequestInput{}, billingexpr.BillingUnitToken)
	if !ok || other.unit != headline.unit {
		return nil
	}
	if headline.unit == billingexpr.BillingUnitRequest {
		if usedVars["p"] || usedVars["c"] {
			return nil
		}
		line := dto.LlmCreditPriceLine{Meter: "request", CreditsMicro: headline.micro}
		return &dto.LlmCreditPrice{
			Headline: dto.LlmCreditHeadline{Meter: "request", CreditsMicro: headline.micro},
			Lines:    []dto.LlmCreditPriceLine{line},
		}
	}
	if !usedVars["p"] && !usedVars["c"] && !usedVars["cr"] && !usedVars["cc"] {
		// 求值是 token 单位，却没有任何 token 变量：只剩常数，不是一个可展示的单价。
		return nil
	}
	return e.tokenLines(usedVars, headline)
}

// tokenLines 给 token 计价的表达式补单价行。单价行用单位向量（某一项 100 万、其余为 0），
// 提示长度与输入同量取小档：Len 取与 P 一致，让以 p 作分档条件的表达式也落在小档。
func (e *creditEvaluator) tokenLines(usedVars map[string]bool, headline evaluation) *dto.LlmCreditPrice {
	const million = 1_000_000
	price := &dto.LlmCreditPrice{}
	// 单价行（每百万 token）必须与标准请求落在同一价格档：同一项在标准请求的量级上再求一次，
	// 折算成每百万的单价必须不变。变了说明价格随输入量分档（条件写在 p 或 c 上），
	// 「每百万 token」的单价与抬头会自相矛盾，整项缺省。比较的是价格而不是档名，两档同名也绕不过去。
	// 分档条件写在 len 上的表达式不受影响：两次求值的 Len 都固定在小档。
	units := []struct {
		meter    string
		used     bool
		unit     billingexpr.TokenParams
		standard billingexpr.TokenParams
		amount   float64
	}{
		{"input_1m", true, billingexpr.TokenParams{P: million, Len: 1},
			billingexpr.TokenParams{P: standardInputTokens - standardCacheReadTokens - standardCacheWriteTokens, Len: 1},
			standardInputTokens - standardCacheReadTokens - standardCacheWriteTokens},
		{"output_1m", usedVars["c"], billingexpr.TokenParams{C: million, Len: 1},
			billingexpr.TokenParams{C: standardOutputTokens, Len: 1}, standardOutputTokens},
		{"cache_read_1m", usedVars["cr"], billingexpr.TokenParams{CR: million, Len: 1},
			billingexpr.TokenParams{CR: standardCacheReadTokens, Len: 1}, standardCacheReadTokens},
		{"cache_write_1m", usedVars["cc"], billingexpr.TokenParams{CC: million, Len: 1},
			billingexpr.TokenParams{CC: standardCacheWriteTokens, Len: 1}, standardCacheWriteTokens},
	}
	for _, unit := range units {
		if !unit.used {
			continue
		}
		line, ok := e.eval(unit.unit, billingexpr.RequestInput{}, billingexpr.BillingUnitToken)
		if !ok || line.unit != billingexpr.BillingUnitToken {
			return nil
		}
		small, ok := e.eval(unit.standard, billingexpr.RequestInput{}, billingexpr.BillingUnitToken)
		if !ok || !closeCost(line.cost*unit.amount/million, small.cost) {
			return nil
		}
		price.Lines = append(price.Lines, dto.LlmCreditPriceLine{Meter: unit.meter, CreditsMicro: line.micro})
	}
	meter := "standard_call"
	if !usedVars["c"] {
		// 没有输出价的表达式（向量、语音合成、识别）：抬头就是每百万输入的价。
		meter = "input_1m"
		headline = evaluation{micro: price.Lines[0].CreditsMicro, unit: billingexpr.BillingUnitToken}
	}
	price.Headline = dto.LlmCreditHeadline{Meter: meter, CreditsMicro: headline.micro}
	return price
}

// perImagePrice：按张计价且数量由请求给出的表达式，一张的价格。
func (e *creditEvaluator) perImagePrice() *dto.LlmCreditPrice {
	one := 1
	line, ok := e.eval(billingexpr.TokenParams{}, billingexpr.RequestInput{ImageCount: &one}, billingexpr.BillingUnitToken)
	if !ok || line.unit != billingexpr.BillingUnitRequest {
		return nil
	}
	return &dto.LlmCreditPrice{
		Headline: dto.LlmCreditHeadline{Meter: "image", CreditsMicro: line.micro},
		Lines:    []dto.LlmCreditPriceLine{{Meter: "image", CreditsMicro: line.micro}},
	}
}

// taskPrice：任务用量表达式（视频每秒、按张图片）。用量键必须落在已知口径内，否则整项不下发。
func (e *creditEvaluator) taskPrice(keys map[string]bool, enums map[string][]string) *dto.LlmCreditPrice {
	for key := range keys {
		if key != usageSeconds && key != usageResolution && key != usageImageCount {
			return nil
		}
	}
	switch {
	case keys[usageSeconds] && !keys[usageImageCount]:
		return e.taskLines("video_second", usageSeconds, keys[usageResolution], enums)
	case keys[usageImageCount] && !keys[usageSeconds]:
		return e.taskLines("image", usageImageCount, keys[usageResolution], enums)
	default:
		return nil
	}
}

// taskLines 按用量键取一单位（1 秒、1 张）求价；带分辨率时逐档一行，抬头取最低档（界面写「起」）。
// 带常数项的表达式（0.1 + u("seconds") * 0.4）会把常数算进每单位价，所以再用 2 单位求一次，
// 两点线性才展示；不线性的整项缺省。
func (e *creditEvaluator) taskLines(meter, quantityKey string, byResolution bool, enums map[string][]string) *dto.LlmCreditPrice {
	variants := []string{""}
	if byResolution {
		variants = enums[usageResolution]
		if len(variants) == 0 {
			return nil
		}
	}
	price := &dto.LlmCreditPrice{}
	for _, variant := range variants {
		one, okOne := e.taskEval(quantityKey, variant, 1)
		two, okTwo := e.taskEval(quantityKey, variant, 2)
		// 2 单位价应恰为 1 单位价的两倍；不是说明有常数项，不是纯单价。
		// 用求值的原始输出比较：取整后的 micro 会让 0.13888889 这类精确价被误判成不线性。
		if !okOne || !okTwo || !closeCost(one.cost*2, two.cost) {
			return nil
		}
		line := dto.LlmCreditPriceLine{Meter: meter, CreditsMicro: one.micro}
		if variant != "" {
			name := variant
			line.Variant = &name
		}
		price.Lines = append(price.Lines, line)
	}
	headline := price.Lines[0]
	for _, line := range price.Lines[1:] {
		if line.CreditsMicro < headline.CreditsMicro {
			headline = line
		}
	}
	price.Headline = dto.LlmCreditHeadline{Meter: headline.Meter, CreditsMicro: headline.CreditsMicro}
	return price
}

func (e *creditEvaluator) taskEval(quantityKey, variant string, quantity float64) (evaluation, bool) {
	usage := map[string]any{quantityKey: quantity}
	if variant != "" {
		usage[usageResolution] = variant
	}
	return e.eval(billingexpr.TokenParams{}, billingexpr.RequestInput{Usage: usage}, "")
}

// eval 在给定用量上求值并换算成 micro-credit，同时返回求值轨迹里的计费单位。
// style 为 token 时按「美元 × 百万」换算；为空表示任务用量表达式，输出直接是美元
// （见 billingexpr 的 quotaConversion）。随时刻变化的表达式在整周网格上取最高价。
func (e *creditEvaluator) eval(params billingexpr.TokenParams, request billingexpr.RequestInput, style billingexpr.BillingUnit) (evaluation, bool) {
	slots := 1
	if e.timeVarying {
		slots = creditPriceTimeSlots
	}
	var highest, lowest float64
	var unit billingexpr.BillingUnit
	for slot := range slots {
		if e.timeVarying {
			request.Now = creditPriceTimeAnchor.Add(time.Duration(slot) * time.Hour)
		}
		cost, trace, err := billingexpr.RunExprWithRequest(e.expression, params, request)
		if err != nil || math.IsNaN(cost) || math.IsInf(cost, 0) || cost < 0 {
			return evaluation{}, false
		}
		if slot == 0 {
			unit = trace.BillingUnit
		} else if trace.BillingUnit != unit {
			// 同一表达式在不同时刻一会儿按次、一会儿按 token：展示不了单一价。
			return evaluation{}, false
		}
		if slot == 0 || cost > highest {
			highest = cost
		}
		if slot == 0 || cost < lowest {
			lowest = cost
		}
	}
	if highest != lowest {
		e.timeSpread = true
	}
	// fixed() 的输出已是「美元 × 百万」，与 token 表达式同一换算；任务用量表达式输出直接是美元。
	credits := highest * e.ratio
	if style == billingexpr.BillingUnitToken {
		credits = highest / 1_000_000 * e.ratio
	}
	// 先收敛到 1e-4 micro 再向上取整：浮点累加的尾差（356400.00000000006）不能多收 1 micro。
	micro := math.Ceil(math.Round(credits*creditMicroPerCredit*1e4) / 1e4)
	if math.IsNaN(micro) || math.IsInf(micro, 0) || micro < 0 || micro >= maxCreditMicro {
		common.SysError(common.LogText("credit price out of range, line dropped"))
		return evaluation{}, false
	}
	return evaluation{micro: int64(micro), unit: unit, cost: highest}, true
}

// closeCost 判两个求值输出是否相等：浮点累加有尾差，用相对容差，0 与 0 相等。
func closeCost(expected, actual float64) bool {
	return math.Abs(expected-actual) <= 1e-9*math.Max(1, math.Max(math.Abs(expected), math.Abs(actual)))
}
