package service

import (
	"math"
	"slices"

	"github.com/QuantumNous/new-api/pkg/billingexpr"
)

// 图片与视频模型的单位积分价（模型积分定价设计 §7.5）。
//
// 只算「每单位约多少积分」，不算精确价：数量取 1，分辨率取表达式里出现过的全部取值中的最高价（不低报）。
// 与扣费用同一个求值器（billingexpr），不解析表达式文本。能自证才下发，自证不了整项缺省。

// 单位闭集。新增单位须同批改合同、云端与节点。
const (
	CreditUnitImage  = "image"
	CreditUnitSecond = "second"
)

// 单位积分价允许读取的用量键：两个数量键加一个枚举键。读了其它键（mode、quality、input_images 等）
// 价格就依赖本函数没有枚举的维度，整项缺省。
const (
	usageKeySeconds    = "seconds"
	usageKeyImageCount = "image_count"
	usageKeyResolution = "resolution"
)

// maxResolutionCandidates 是分辨率候选（字符串字面量）上限，超过说明表达式不是常规的分辨率档位表，缺省。
const maxResolutionCandidates = 16

var (
	// 单位价不接受的变量：token 与缓存用量、请求内容、日期与时间函数。
	creditUnitForbiddenVars = []string{
		"p", "c", "len", "cr", "cc", "cc1h", "cc12h", "img", "img_cr", "img_o", "ai", "ao",
		"param", "header", "hour", "minute", "weekday", "month", "day",
	}
	creditUnitAllowedUsageKeys = []string{usageKeySeconds, usageKeyImageCount, usageKeyResolution}
)

// ComputeCreditPerUnitMicro 求图片（每张）或视频（每秒）的约略积分价（micro-credit）及单位；算不出返回 false。
func ComputeCreditPerUnitMicro(input CreditRateInput) (int64, string, bool) {
	if input.Expression == "" || !(input.GroupRatio > 0) || math.IsInf(input.GroupRatio, 0) {
		return 0, "", false
	}
	usedVars := billingexpr.UsedVars(input.Expression)
	usageKeys := billingexpr.UsedUsageKeys(input.Expression)
	if usedVars == nil || usageKeys == nil || usesAny(usedVars, creditUnitForbiddenVars) {
		return 0, "", false
	}
	for key := range usageKeys {
		if !slices.Contains(creditUnitAllowedUsageKeys, key) {
			return 0, "", false
		}
	}

	// 单位由表达式自证：读 seconds 是视频，读 image_count（任务用量键或对话路径变量）是图片，两者都读或都不读缺省。
	taskUsage := len(usageKeys) > 0
	bareImageCount := usedVars[usageKeyImageCount]
	var unit string
	switch {
	case usageKeys[usageKeySeconds] && !usageKeys[usageKeyImageCount] && !bareImageCount:
		unit = CreditUnitSecond
	case usageKeys[usageKeyImageCount] && !usageKeys[usageKeySeconds] && !bareImageCount:
		unit = CreditUnitImage
	case bareImageCount && !taskUsage:
		// 对话路径的按张表达式（如 fixed(0.012) * image_count）；任务用量与它不能混写，读了 u() 就不在此列。
		unit = CreditUnitImage
	default:
		return 0, "", false
	}
	// fixed() 只许在对话路径；任务用量表达式提交时就会被拒，读了 u() 又含 fixed 的表达式不是合法价目。
	if taskUsage && billingexpr.UsesFixedPricing(input.Expression) {
		return 0, "", false
	}

	// 分辨率：取表达式出现过的每个字符串字面量（不含 u("key") 的 key），再加一次「不传」，取最高价。
	candidates := make([]string, 0, 4)
	for _, literal := range billingexpr.UsedStringLiterals(input.Expression) {
		if !usageKeys[literal] {
			candidates = append(candidates, literal)
		}
	}
	if len(candidates) > maxResolutionCandidates {
		return 0, "", false
	}
	one := 1
	var highest float64
	for slot := -1; slot < len(candidates); slot++ {
		usage := map[string]any{}
		if usageKeys[usageKeySeconds] {
			usage[usageKeySeconds] = 1.0
		}
		if usageKeys[usageKeyImageCount] {
			usage[usageKeyImageCount] = 1.0
		}
		if slot >= 0 && usageKeys[usageKeyResolution] {
			usage[usageKeyResolution] = candidates[slot]
		} else if slot >= 0 {
			// 没有读分辨率的表达式，一次求值就够。
			break
		}
		cost, _, err := billingexpr.RunExprWithRequest(input.Expression, billingexpr.TokenParams{}, billingexpr.RequestInput{Usage: usage, ImageCount: &one})
		if err != nil || math.IsNaN(cost) || math.IsInf(cost, 0) || cost < 0 {
			return 0, "", false
		}
		highest = max(highest, cost)
	}

	// 任务用量表达式输出美元；对话路径输出「美元 × 百万」。积分 = 美元 × 分组倍率。
	credits := highest * input.GroupRatio
	if !taskUsage {
		credits = highest / 1_000_000 * input.GroupRatio
	}
	// 先收敛到 1e-4 micro 再向上取整，浮点累加的尾差不能多收 1 micro（同 ComputeCreditPerMtokMicro）。
	micro := math.Ceil(math.Round(credits*creditMicroPerCredit*1e4) / 1e4)
	if math.IsNaN(micro) || micro <= 0 || micro >= maxCreditMicro {
		return 0, "", false
	}
	return int64(micro), unit, true
}
