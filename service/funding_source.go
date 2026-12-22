package service

import (
	"errors"
	"time"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/model"
)

// ---------------------------------------------------------------------------
// FundingSource — 资金来源（订阅池 + 永久钱包的组合）
// ---------------------------------------------------------------------------

// FundingSource 抽象一次请求的预扣、结算与退还。
//
// 唯一实现是 CreditFunding：它同时持有订阅池与永久钱包两条分配，
// 因为同一个请求必须允许拆分扣减——不能因为订阅池不足以覆盖整次预扣，
// 就把整次请求改扣钱包而遗留零碎订阅额度。
type FundingSource interface {
	// Source 返回资金来源标识：wallet / subscription / composite
	Source() string
	// PreConsume 预扣 amount 额度
	PreConsume(amount int) error
	// Settle 根据差额调整（正数补扣，负数退还）
	Settle(delta int) error
	// Refund 退还全部预扣
	Refund() error
	// Reserve 在请求发出后追加预扣（流式输出超出预估时使用）
	Reserve(delta int) error
	// RollbackReserve 回滚一次失败的 Reserve
	RollbackReserve(delta int)
	// HasReservation 表示当前是否仍有需要退还的预扣
	HasReservation() bool
	// Allocation 返回两个资金池上的实际扣减明细
	Allocation() (subscriptionPart int64, walletPart int64)
	// SubscriptionSnapshot 返回订阅池状态，供请求日志展示
	SubscriptionSnapshot() SubscriptionFundingSnapshot
}

// SubscriptionFundingSnapshot 是订阅池在本次请求中的状态快照。
type SubscriptionFundingSnapshot struct {
	SubscriptionId  int
	PreConsumed     int64
	AmountTotal     int64
	AmountUsedAfter int64
	PlanId          int
	PlanTitle       string
}

// CreditFunding 是组合资金来源：先按偏好顺序拆分预扣，再按反向顺序退还。
type CreditFunding struct {
	requestId string
	userId    int
	options   model.CombinedPreConsumeOptions

	subscriptionPart int64
	walletPart       int64
	subscriptionId   int

	amountTotal     int64
	amountUsedAfter int64
	planId          int
	planTitle       string
}

func (f *CreditFunding) Source() string {
	switch {
	case f.subscriptionPart > 0 && f.walletPart > 0:
		return BillingSourceComposite
	case f.subscriptionPart > 0:
		return BillingSourceSubscription
	default:
		return BillingSourceWallet
	}
}

func (f *CreditFunding) PreConsume(amount int) error {
	if amount <= 0 {
		return nil
	}
	result, err := model.PreConsumeCombined(f.requestId, f.userId, int64(amount), f.options)
	if err != nil {
		return err
	}
	f.applyAllocation(result)
	return nil
}

func (f *CreditFunding) applyAllocation(result *model.CombinedPreConsumeResult) {
	f.subscriptionPart = result.SubscriptionPart
	f.walletPart = result.WalletPart
	f.subscriptionId = result.SubscriptionId
	f.amountTotal = result.AmountTotal
	f.amountUsedAfter = result.AmountUsedAfter
	if result.SubscriptionId > 0 {
		if planInfo, err := model.GetSubscriptionPlanInfoByUserSubscriptionId(result.SubscriptionId); err == nil && planInfo != nil {
			f.planId = planInfo.PlanId
			f.planTitle = planInfo.PlanTitle
		}
	}
}

// Settle 按「补扣先订阅后钱包、退还先钱包后订阅」的反向分配调整两个池。
func (f *CreditFunding) Settle(delta int) error {
	if delta == 0 {
		return nil
	}
	if delta > 0 {
		return f.chargeMore(int64(delta), true)
	}
	return f.giveBack(int64(-delta))
}

// chargeMore 追加扣减：先订阅池（若仍有剩余），再钱包。
//
// settling 区分两种时机：请求发出前的追加预扣必须有足额余额，不足即拒绝；请求完成后的
// 结算不能拒绝，钱包不足时扣成负数。偏好不许动钱包时，预扣拒绝，结算只扣满订阅并记日志。
func (f *CreditFunding) chargeMore(amount int64, settling bool) error {
	remainingSubscription := int64(0)
	if f.subscriptionId > 0 && f.amountTotal > 0 && f.amountTotal > f.amountUsedAfter {
		remainingSubscription = f.amountTotal - f.amountUsedAfter
	} else if f.subscriptionId > 0 && f.amountTotal == 0 {
		// amount_total = 0 是存量的不限量语义。
		remainingSubscription = amount
	}
	subscriptionDelta := int64(0)
	if f.options.AllowSubscription && remainingSubscription > 0 {
		subscriptionDelta = remainingSubscription
		if subscriptionDelta > amount {
			subscriptionDelta = amount
		}
	}
	walletDelta := amount - subscriptionDelta

	if subscriptionDelta > 0 {
		if f.subscriptionPart == 0 {
			// 本次请求原先没动订阅池，无幂等记录可调整；整笔转钱包，
			// 避免创建一条来源不明的补扣记录。
			walletDelta = amount
			subscriptionDelta = 0
		} else {
			// 剩余额度取自预扣时的快照，并发请求可能已经用掉；没扣到的部分转钱包。
			applied, err := model.AdjustSubscriptionPreConsume(f.requestId, subscriptionDelta)
			if err != nil {
				return err
			}
			f.subscriptionPart += applied
			f.amountUsedAfter += subscriptionDelta
			walletDelta = amount - applied
		}
	}
	if walletDelta <= 0 {
		return nil
	}
	if settling {
		if f.subscriptionPart == 0 && f.options.AllowSubscription {
			// 预扣时没动过订阅（如预估为 0、先用钱包）：订阅还有额度就不该让钱包欠账。
			if f.options.PreferWallet {
				err := f.reserveWallet(walletDelta)
				if err == nil {
					f.walletPart += walletDelta
					return nil
				}
				if !errors.Is(err, model.ErrWalletQuotaInsufficient) {
					return err
				}
			}
			charged, err := model.ChargeSubscriptionAtSettlement(f.requestId, f.userId, walletDelta)
			if err != nil {
				return err
			}
			if charged.SubscriptionPart > 0 {
				charged.WalletPart = f.walletPart
				f.applyAllocation(charged)
				walletDelta -= charged.SubscriptionPart
			}
			if walletDelta == 0 {
				return nil
			}
		}
		if !f.options.AllowWallet {
			common.SysLog(common.LogText("subscription %d exhausted at settlement, %d quota of the final delta uncovered", f.subscriptionId, walletDelta))
			return nil
		}
		if err := model.SettleWalletPreConsume(f.requestId, f.userId, walletDelta); err != nil {
			return err
		}
		f.walletPart += walletDelta
		return nil
	}
	if err := f.reserveWallet(walletDelta); err != nil {
		// 追加预扣要么整笔成功要么不动：退回刚扣的订阅部分，否则后续结算会多扣。
		if charged := amount - walletDelta; charged > 0 {
			if _, rollbackErr := model.AdjustSubscriptionPreConsume(f.requestId, -charged); rollbackErr != nil {
				logFundingError("error rolling back subscription reserve", rollbackErr)
				return err
			}
			f.subscriptionPart -= charged
			f.amountUsedAfter -= charged
		}
		return err
	}
	f.walletPart += walletDelta
	return nil
}

// reserveWallet 在请求发出前从钱包追加预扣，余额不足或偏好不许动钱包即拒绝。
func (f *CreditFunding) reserveWallet(amount int64) error {
	if !f.options.AllowWallet {
		return model.ErrWalletQuotaInsufficient
	}
	if f.walletPart == 0 {
		_, err := model.PreConsumeUserWallet(f.requestId, f.userId, amount)
		return err
	}
	return model.AdjustWalletPreConsume(f.requestId, f.userId, amount)
}

// giveBack 退还差额：先钱包，再订阅池（与分配顺序相反）。
func (f *CreditFunding) giveBack(amount int64) error {
	walletDelta := amount
	if walletDelta > f.walletPart {
		walletDelta = f.walletPart
	}
	subscriptionDelta := amount - walletDelta
	if subscriptionDelta > f.subscriptionPart {
		subscriptionDelta = f.subscriptionPart
	}
	if walletDelta > 0 {
		if err := model.AdjustWalletPreConsume(f.requestId, f.userId, -walletDelta); err != nil {
			return err
		}
		f.walletPart -= walletDelta
	}
	if subscriptionDelta > 0 {
		if _, err := model.AdjustSubscriptionPreConsume(f.requestId, -subscriptionDelta); err != nil {
			return err
		}
		f.subscriptionPart -= subscriptionDelta
		f.amountUsedAfter -= subscriptionDelta
	}
	return nil
}

func (f *CreditFunding) Reserve(delta int) error {
	if delta <= 0 {
		return nil
	}
	if f.subscriptionPart == 0 && f.walletPart == 0 {
		// 尚未预扣（信任额度旁路）：这一步就是首次预扣。
		return f.PreConsume(delta)
	}
	return f.chargeMore(int64(delta), false)
}

func (f *CreditFunding) RollbackReserve(delta int) {
	if delta <= 0 {
		return
	}
	if err := f.giveBack(int64(delta)); err != nil {
		logFundingError("error rolling back funding reserve", err)
	}
}

func (f *CreditFunding) HasReservation() bool {
	return f.subscriptionPart > 0 || f.walletPart > 0
}

func (f *CreditFunding) Allocation() (int64, int64) {
	return f.subscriptionPart, f.walletPart
}

func (f *CreditFunding) SubscriptionSnapshot() SubscriptionFundingSnapshot {
	return SubscriptionFundingSnapshot{
		SubscriptionId:  f.subscriptionId,
		PreConsumed:     f.subscriptionPart,
		AmountTotal:     f.amountTotal,
		AmountUsedAfter: f.amountUsedAfter,
		PlanId:          f.planId,
		PlanTitle:       f.planTitle,
	}
}

// Refund 退还本次请求在两个池上的全部预扣。
// 两侧都以 request_id 幂等，因此可以安全重试。
func (f *CreditFunding) Refund() error {
	if !f.HasReservation() {
		return nil
	}
	return refundWithRetry(func() error {
		return model.RefundCombinedPreConsume(f.requestId)
	})
}

// refundWithRetry 尝试多次执行退款操作以提高成功率，只能用于幂等的退款函数。
func refundWithRetry(fn func() error) error {
	if fn == nil {
		return nil
	}
	const maxAttempts = 3
	var lastErr error
	for i := range maxAttempts {
		if err := fn(); err == nil {
			return nil
		} else {
			lastErr = err
		}
		if i < maxAttempts-1 {
			time.Sleep(time.Duration(200*(i+1)) * time.Millisecond)
		}
	}
	return lastErr
}
