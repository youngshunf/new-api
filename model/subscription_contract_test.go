package model

import (
	"os"
	"path/filepath"
	"strconv"
	"testing"
	"time"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/dto"

	"github.com/glebarez/sqlite"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"gorm.io/driver/mysql"
	"gorm.io/driver/postgres"
	"gorm.io/gorm"
	"gorm.io/gorm/schema"
)

// 固定周期口径：30 天 = 2592000 秒，年付 = 12 × 30 天 = 360 天。
// 这些用例用「把合同起点往前挪」的方式覆盖时间边界，等价于冻结时钟。

const day = int64(24 * 3600)

func activateContract(t *testing.T, eventId string, userId int, extId string, credits string, startAt int64, cycleCount *int) *UserSubscription {
	t.Helper()
	req := &dto.CreditOperationRequest{
		OperationType:          CreditOperationSubscriptionActivate,
		NewApiUserId:           userId,
		ExternalSubscriptionId: extId,
		CreditAmount:           credits,
		StartAt:                time.Unix(startAt, 0).UTC().Format(time.RFC3339),
		CycleSeconds:           CycleSecondsFixed,
	}
	if cycleCount != nil {
		endAt := time.Unix(startAt+int64(*cycleCount)*CycleSecondsFixed, 0).UTC().Format(time.RFC3339)
		req.EndAt = &endAt
		req.CycleCount = cycleCount
	}
	outcome, err := ExecuteCreditOperation(eventId, req)
	require.Nil(t, err)
	require.Equal(t, CreditOperationStatusSucceeded, outcome.Operation.Status)

	var sub UserSubscription
	require.NoError(t, DB.Where("external_subscription_id = ?", extId).First(&sub).Error)
	return &sub
}

func reloadSubscription(t *testing.T, id int) UserSubscription {
	t.Helper()
	var sub UserSubscription
	require.NoError(t, DB.Where("id = ?", id).First(&sub).Error)
	return sub
}

func runSubscriptionMaintenance(t *testing.T) {
	t.Helper()
	_, err := ExpireDueSubscriptions(500)
	require.NoError(t, err)
	_, err = ActivateDueSubscriptions(500)
	require.NoError(t, err)
	_, err = ResetDueSubscriptions(500)
	require.NoError(t, err)
}

func TestMonthlyContractExpiresWithoutResetting(t *testing.T) {
	truncateTables(t)
	seedCreditUser(t, 8001, 0)
	now := GetDBTimestamp()
	one := 1

	// 第 29 天 23:59:59：尚未到期，额度照常可用。
	almost := activateContract(t, "evt-m1", 8001, "contract-monthly-a", "100", now-(30*day-1), &one)
	runSubscriptionMaintenance(t)
	reloaded := reloadSubscription(t, almost.Id)
	assert.Equal(t, SubscriptionStatusActive, reloaded.Status)
	assert.Equal(t, int64(0), reloaded.AmountUsed)

	// 第 30 天整：先到期并清空剩余额度，不执行重置。
	seedCreditUser(t, 8002, 0)
	expired := activateContract(t, "evt-m2", 8002, "contract-monthly-b", "100", now-30*day, &one)
	runSubscriptionMaintenance(t)
	reloadedExpired := reloadSubscription(t, expired.Id)
	assert.Equal(t, SubscriptionStatusExpired, reloadedExpired.Status)
	assert.Equal(t, reloadedExpired.AmountTotal, reloadedExpired.AmountUsed, "到期必须显式清空剩余额度")
}

func TestYearlyContractResetsEveryCycleAndStopsAtContractEnd(t *testing.T) {
	truncateTables(t)
	seedCreditUser(t, 8003, 0)
	now := GetDBTimestamp()
	twelve := 12

	// 第 30 天：清零并重置为完整一期额度。
	sub := activateContract(t, "evt-y1", 8003, "contract-yearly", "1000", now-30*day, &twelve)
	require.NoError(t, DB.Model(&UserSubscription{}).Where("id = ?", sub.Id).Update("amount_used", 400*500000).Error)
	runSubscriptionMaintenance(t)
	afterReset := reloadSubscription(t, sub.Id)
	assert.Equal(t, SubscriptionStatusActive, afterReset.Status)
	assert.Equal(t, int64(0), afterReset.AmountUsed, "第 30 天必须清零重置")
	assert.Equal(t, int64(1000*500000), afterReset.AmountTotal, "重置只恢复一期额度，不叠加")
	assert.Equal(t, now, afterReset.LastResetTime, "周期锚点推进到当前期起点")
	assert.Equal(t, now+30*day, afterReset.NextResetTime, "下一次重置在 30 天后")
}

func TestYearlyContractDoesNotResetOnItsFinalDay(t *testing.T) {
	truncateTables(t)
	seedCreditUser(t, 8004, 0)
	now := GetDBTimestamp()
	twelve := 12

	sub := activateContract(t, "evt-y2", 8004, "contract-yearly-end", "1000", now-360*day, &twelve)
	require.NoError(t, DB.Model(&UserSubscription{}).Where("id = ?", sub.Id).Update("amount_used", 100*500000).Error)
	runSubscriptionMaintenance(t)

	final := reloadSubscription(t, sub.Id)
	assert.Equal(t, SubscriptionStatusExpired, final.Status)
	assert.Equal(t, final.AmountTotal, final.AmountUsed, "第 360 天清零过期")
	assert.Equal(t, int64(0), final.NextResetTime, "不得发生第 13 次重置")
}

// 停机跨过多个周期时只推进到当前应处周期并清零一次，不累加漏掉月份的额度。
func TestResetCatchUpAcrossMultipleCyclesGrantsOneCycleOnly(t *testing.T) {
	truncateTables(t)
	seedCreditUser(t, 8005, 0)
	now := GetDBTimestamp()
	twelve := 12

	sub := activateContract(t, "evt-y3", 8005, "contract-downtime", "1000", now-95*day, &twelve)
	require.NoError(t, DB.Model(&UserSubscription{}).Where("id = ?", sub.Id).Update("amount_used", 900*500000).Error)
	runSubscriptionMaintenance(t)

	caught := reloadSubscription(t, sub.Id)
	assert.Equal(t, int64(0), caught.AmountUsed)
	assert.Equal(t, int64(1000*500000), caught.AmountTotal)
	assert.Equal(t, now-95*day+90*day, caught.LastResetTime, "锚点落在包含当下的那一期起点")
	assert.Equal(t, now-95*day+120*day, caught.NextResetTime)
}

func TestFreeContractHasNoCommercialExpiryButStillResets(t *testing.T) {
	truncateTables(t)
	seedCreditUser(t, 8006, 0)
	now := GetDBTimestamp()

	sub := activateContract(t, "evt-free", 8006, "contract-free", "100", now-31*day, nil)
	assert.Equal(t, int64(0), sub.EndTime, "免费档无商业到期")
	assert.Equal(t, int64(0), int64(sub.CycleCount), "免费档 cycle_count 为空（无限期循环）")
	assert.Equal(t, CycleSecondsFixed, sub.CycleSeconds, "免费档仍必须有周期长度")

	require.NoError(t, DB.Model(&UserSubscription{}).Where("id = ?", sub.Id).Update("amount_used", 80*500000).Error)
	runSubscriptionMaintenance(t)

	reloaded := reloadSubscription(t, sub.Id)
	assert.Equal(t, SubscriptionStatusActive, reloaded.Status, "免费档不因时间到期")
	assert.Equal(t, int64(0), reloaded.AmountUsed, "免费档每 30 天清零重置")
}

func TestScheduledContractCannotBeConsumedBeforeItStarts(t *testing.T) {
	truncateTables(t)
	seedCreditUser(t, 8007, 0)
	now := GetDBTimestamp()
	one := 1

	future := activateContract(t, "evt-sched", 8007, "contract-future", "100", now+10*day, &one)
	assert.Equal(t, SubscriptionStatusScheduled, future.Status)

	subscriptionRemaining, walletRemaining, err := AvailableCreditQuota(8007)
	require.NoError(t, err)
	assert.Equal(t, int64(0), subscriptionRemaining, "未来合同不得提前计入可用额度")
	assert.Equal(t, int64(0), walletRemaining)

	_, preErr := PreConsumeCombined("req-future", 8007, 1000, CombinedPreConsumeOptions{AllowSubscription: true, AllowWallet: true})
	require.Error(t, preErr, "未来合同不得被提前消费")
}

// 同时刻「旧合同到期 → 新合同激活」必须串行，不得出现两个可用订阅池。
func TestActivationSupersedesPreviousContract(t *testing.T) {
	truncateTables(t)
	seedCreditUser(t, 8008, 0)
	now := GetDBTimestamp()
	one := 1

	old := activateContract(t, "evt-old", 8008, "contract-old", "100", now-10*day, &one)
	fresh := activateContract(t, "evt-new", 8008, "contract-new", "200", now, &one)

	assert.Equal(t, SubscriptionStatusActive, fresh.Status)
	supersededOld := reloadSubscription(t, old.Id)
	assert.Equal(t, SubscriptionStatusExpired, supersededOld.Status)
	assert.Equal(t, supersededOld.AmountTotal, supersededOld.AmountUsed, "被顶替的合同剩余额度清零")

	active, err := CountActiveCloudContracts(8008)
	require.NoError(t, err)
	assert.Equal(t, int64(1), active)
}

func TestRepeatedActivateReturnsTheSameProjection(t *testing.T) {
	truncateTables(t)
	seedCreditUser(t, 8009, 0)
	now := GetDBTimestamp()
	one := 1

	first := activateContract(t, "evt-dup-1", 8009, "contract-dup", "100", now, &one)

	// 换一个 event_id 重复 activate 同一份合同：返回原投影，不重复发额度。
	second := activateContract(t, "evt-dup-2", 8009, "contract-dup", "100", now, &one)
	assert.Equal(t, first.Id, second.Id)

	var count int64
	require.NoError(t, DB.Model(&UserSubscription{}).Where("user_id = ?", 8009).Count(&count).Error)
	assert.Equal(t, int64(1), count)
}

func TestSubscriptionExpireOperationZeroesRemainingAndIsIdempotent(t *testing.T) {
	truncateTables(t)
	seedCreditUser(t, 8010, 0)
	now := GetDBTimestamp()
	one := 1

	sub := activateContract(t, "evt-exp-setup", 8010, "contract-expire", "100", now, &one)
	require.NoError(t, DB.Model(&UserSubscription{}).Where("id = ?", sub.Id).Update("amount_used", 30*500000).Error)

	outcome, err := ExecuteCreditOperation("evt-exp-1", &dto.CreditOperationRequest{
		OperationType:          CreditOperationSubscriptionExpire,
		NewApiUserId:           8010,
		ExternalSubscriptionId: "contract-expire",
	})
	require.Nil(t, err)
	assert.Equal(t, CreditOperationStatusSucceeded, outcome.Operation.Status)
	assert.Equal(t, "70", outcome.Operation.AppliedCredits, "回执是本次被清空的剩余额度")

	closed := reloadSubscription(t, sub.Id)
	assert.Equal(t, SubscriptionStatusExpired, closed.Status)
	assert.Equal(t, closed.AmountTotal, closed.AmountUsed)

	// 换一个 event_id 再次过期：幂等，不重复回收。
	again, err := ExecuteCreditOperation("evt-exp-2", &dto.CreditOperationRequest{
		OperationType:          CreditOperationSubscriptionExpire,
		NewApiUserId:           8010,
		ExternalSubscriptionId: "contract-expire",
	})
	require.Nil(t, err)
	assert.Equal(t, "0", again.Operation.AppliedCredits)
}

// 积分包永久有效：订阅的 reset / expire 都不得触碰永久钱包。
func TestWalletIsUntouchedBySubscriptionResetAndExpiry(t *testing.T) {
	truncateTables(t)
	seedCreditUser(t, 8011, 0)
	now := GetDBTimestamp()
	twelve := 12

	_, err := ExecuteCreditOperation("evt-pack", walletGrantRequest(8011, "50"))
	require.Nil(t, err)
	require.Equal(t, 50*500000, walletQuotaOf(t, 8011))

	sub := activateContract(t, "evt-pack-sub", 8011, "contract-pack", "100", now-30*day, &twelve)
	require.NoError(t, DB.Model(&UserSubscription{}).Where("id = ?", sub.Id).Update("amount_used", 60*500000).Error)
	runSubscriptionMaintenance(t)
	assert.Equal(t, 50*500000, walletQuotaOf(t, 8011), "订阅重置不得改变永久钱包")

	_, expireErr := ExecuteCreditOperation("evt-pack-expire", &dto.CreditOperationRequest{
		OperationType:          CreditOperationSubscriptionExpire,
		NewApiUserId:           8011,
		ExternalSubscriptionId: "contract-pack",
	})
	require.Nil(t, expireErr)
	assert.Equal(t, 50*500000, walletQuotaOf(t, 8011), "订阅过期不得改变永久钱包")
}

// withContractDatabase 把全局库换成指定方言的真实数据库，用独立表前缀并在结束后删表。
func withContractDatabase(t *testing.T, dialect string) {
	t.Helper()
	var driver gorm.Dialector
	switch dialect {
	case "sqlite":
		driver = sqlite.Open(filepath.Join(t.TempDir(), "carry.db"))
	case "mysql":
		dsn := os.Getenv("TEST_MYSQL_DSN")
		if dsn == "" {
			t.Skip("TEST_MYSQL_DSN is not configured")
		}
		driver = mysql.Open(dsn)
	case "postgres":
		dsn := os.Getenv("TEST_POSTGRES_DSN")
		if dsn == "" {
			t.Skip("TEST_POSTGRES_DSN is not configured")
		}
		driver = postgres.Open(dsn)
	}
	prefix := "carry_" + strconv.FormatInt(time.Now().UnixNano(), 36) + "_"
	db, err := gorm.Open(driver, &gorm.Config{NamingStrategy: schema.NamingStrategy{TablePrefix: prefix, IdentifierMaxLength: 63}})
	require.NoError(t, err)
	sqlDB, err := db.DB()
	require.NoError(t, err)
	sqlDB.SetMaxOpenConns(1)
	previousDB, previousType := DB, common.MainDatabaseType()
	DB = db
	common.SetMainDatabaseType(common.DatabaseType(dialect))
	initCol()
	tables := []any{&User{}, &SubscriptionPlan{}, &UserSubscription{}, &CreditOperation{}}
	t.Cleanup(func() {
		assert.NoError(t, db.Migrator().DropTable(tables...))
		DB = previousDB
		common.SetMainDatabaseType(previousType)
		initCol()
		assert.NoError(t, sqlDB.Close())
	})
	require.NoError(t, db.AutoMigrate(tables...))
}

func contractQuota(credits int64) int64 { return credits * int64(common.QuotaPerUnit) }

// activateWithCarry 按真实命令激活一条带结转来源的月度合同，返回投影与回执的发放积分。
func activateWithCarry(t *testing.T, eventId string, userId int, extId string, credits string, sources ...string) (UserSubscription, string) {
	t.Helper()
	return activateCarrying(t, eventId, userId, extId, credits, 0, sources)
}

func activateCarrying(t *testing.T, eventId string, userId int, extId string, credits string, split int, sources []string) (UserSubscription, string) {
	t.Helper()
	now := GetDBTimestamp()
	one := 1
	endAt := time.Unix(now+CycleSecondsFixed, 0).UTC().Format(time.RFC3339)
	req := &dto.CreditOperationRequest{
		OperationType:                    CreditOperationSubscriptionActivate,
		NewApiUserId:                     userId,
		ExternalSubscriptionId:           extId,
		CreditAmount:                     credits,
		StartAt:                          time.Unix(now, 0).UTC().Format(time.RFC3339),
		EndAt:                            &endAt,
		CycleSeconds:                     CycleSecondsFixed,
		CycleCount:                       &one,
		CarryFromExternalSubscriptionIds: sources,
		CarrySplitCount:                  split,
	}
	outcome, err := ExecuteCreditOperation(eventId, req)
	require.Nil(t, err)
	require.Equal(t, CreditOperationStatusSucceeded, outcome.Operation.Status)

	// 同一事件重放返回原回执，不重复结转。
	replayed, err := ExecuteCreditOperation(eventId, req)
	require.Nil(t, err)
	require.Equal(t, outcome.Operation.AppliedCredits, replayed.Operation.AppliedCredits)

	var sub UserSubscription
	require.NoError(t, DB.Where("external_subscription_id = ?", extId).First(&sub).Error)
	return sub, outcome.Operation.AppliedCredits
}

func setUsedQuota(t *testing.T, id int, used int64) {
	t.Helper()
	require.NoError(t, DB.Model(&UserSubscription{}).Where("id = ?", id).Update("amount_used", used).Error)
}

// 升档结转：新合同首期预置「旧合同本期已用 × 本期剩余时间比例」，下一周期照常整额重置。
func TestUpgradeCarriesUsedQuotaAcrossDatabases(t *testing.T) {
	for _, dialect := range []string{"sqlite", "mysql", "postgres"} {
		t.Run(dialect, func(t *testing.T) {
			withContractDatabase(t, dialect)
			one := 1
			// 允许数据库时钟与断言之间走过几秒。
			tolerance := float64(contractQuota(1) / 100)

			// 旧合同过半、用掉 400：先收到过期命令（回收 100），再激活新合同。
			seedCreditUser(t, 8101, 0)
			old := activateContract(t, "evt-c1-old", 8101, "carry-old-expired", "500", GetDBTimestamp()-15*day, &one)
			// 多用 1 quota：回收额是 6 位小数的积分串，结转必须读得回来。
			setUsedQuota(t, old.Id, contractQuota(400)+1)
			_, expireErr := ExecuteCreditOperation("evt-c1-expire", &dto.CreditOperationRequest{
				OperationType:          CreditOperationSubscriptionExpire,
				NewApiUserId:           8101,
				ExternalSubscriptionId: "carry-old-expired",
			})
			require.Nil(t, expireErr)
			upgraded, granted := activateWithCarry(t, "evt-c1-new", 8101, "carry-new-a", "1200", "carry-old-expired")
			assert.Equal(t, contractQuota(1200), upgraded.AmountTotal, "总额不能缩小")
			assert.InDelta(t, contractQuota(200), upgraded.AmountUsed, tolerance, "400 × 剩余一半")
			grantedQuota, parseErr := common.ParseCreditAmountToQuota(granted)
			require.NoError(t, parseErr)
			assert.Equal(t, upgraded.AmountTotal-upgraded.AmountUsed, grantedQuota, "回执是实际到账额度")

			// 下一周期整额重置，结转只占首期。
			require.NoError(t, DB.Model(&UserSubscription{}).Where("id = ?", upgraded.Id).Updates(map[string]any{
				"start_time": upgraded.StartTime - 30*day, "last_reset_time": upgraded.LastResetTime - 30*day,
				"next_reset_time": upgraded.NextResetTime - 30*day, "end_time": upgraded.EndTime + 30*day,
			}).Error)
			_, err := ResetDueSubscriptions(500)
			require.NoError(t, err)
			assert.Equal(t, int64(0), reloadSubscription(t, upgraded.Id).AmountUsed)

			// 过期命令还没到、直接激活：旧合同仍在生效，读它的实时已用量。
			seedCreditUser(t, 8102, 0)
			live := activateContract(t, "evt-c2-old", 8102, "carry-old-active", "500", GetDBTimestamp()-15*day, &one)
			setUsedQuota(t, live.Id, contractQuota(500))
			upgradedLive, _ := activateWithCarry(t, "evt-c2-new", 8102, "carry-new-b", "1200", "carry-old-active")
			assert.InDelta(t, contractQuota(250), upgradedLive.AmountUsed, tolerance)
			assert.Equal(t, SubscriptionStatusExpired, reloadSubscription(t, live.Id).Status)

			// 因时钟偏差以 scheduled 落地的新合同转为生效时，仍在首期，结转保留。
			require.NoError(t, DB.Model(&UserSubscription{}).Where("id = ?", upgradedLive.Id).Update("status", SubscriptionStatusScheduled).Error)
			_, err = ActivateDueSubscriptions(500)
			require.NoError(t, err)
			activatedLive := reloadSubscription(t, upgradedLive.Id)
			assert.Equal(t, SubscriptionStatusActive, activatedLive.Status)
			assert.Equal(t, upgradedLive.AmountUsed, activatedLive.AmountUsed)

			// 缩席升档：多个旧席位并入一个新席位；超过整期额度时记满，总额不变成 0（0 表示不限额）。
			seedCreditUser(t, 8103, 0)
			seedCreditUser(t, 8104, 0)
			seedCreditUser(t, 8105, 0)
			for _, userId := range []int{8103, 8104} {
				seat := activateContract(t, "evt-c3-"+strconv.Itoa(userId), userId, "carry-seat-"+strconv.Itoa(userId), "1000", GetDBTimestamp()-day, &one)
				setUsedQuota(t, seat.Id, contractQuota(900))
			}
			merged, mergedGrant := activateWithCarry(t, "evt-c3-new", 8105, "carry-new-c", "1000", "carry-seat-8103", "carry-seat-8104")
			assert.Equal(t, contractQuota(1000), merged.AmountTotal)
			assert.Equal(t, contractQuota(1000), merged.AmountUsed)
			assert.Equal(t, "0", mergedGrant)

			// 缩席 3 席换 2 席：总结转均分到每个新席位，不堆在某一席上被免掉。
			shrunk := []string{}
			for _, userId := range []int{8111, 8112, 8113} {
				seedCreditUser(t, userId, 0)
				extId := "carry-shrink-" + strconv.Itoa(userId)
				seat := activateContract(t, "evt-c6-"+strconv.Itoa(userId), userId, extId, "1000", GetDBTimestamp()-day, &one)
				setUsedQuota(t, seat.Id, contractQuota(600))
				shrunk = append(shrunk, extId)
			}
			for _, userId := range []int{8114, 8115} {
				seedCreditUser(t, userId, 0)
				seat, _ := activateCarrying(t, "evt-c6-new-"+strconv.Itoa(userId), userId,
					"carry-shrink-new-"+strconv.Itoa(userId), "1200", 2, shrunk)
				assert.InDelta(t, contractQuota(870), seat.AmountUsed, tolerance, "3 × 600 × 29/30 ÷ 2")
			}

			// 自然到期的旧合同本期没有剩余价值；从未投影过的来源忽略。
			seedCreditUser(t, 8106, 0)
			lapsed := activateContract(t, "evt-c4-old", 8106, "carry-old-lapsed", "500", GetDBTimestamp()-30*day, &one)
			setUsedQuota(t, lapsed.Id, contractQuota(500))
			_, err = ExpireDueSubscriptions(500)
			require.NoError(t, err)
			fresh, _ := activateWithCarry(t, "evt-c4-new", 8106, "carry-new-d", "1200", "carry-old-lapsed", "carry-never-projected")
			assert.Equal(t, int64(0), fresh.AmountUsed)

			// 周期重置到点未跑：旧用量属于上一期，不结转。
			seedCreditUser(t, 8107, 0)
			twelve := 12
			overdue := activateContract(t, "evt-c5-old", 8107, "carry-old-overdue", "500", GetDBTimestamp()-31*day, &twelve)
			setUsedQuota(t, overdue.Id, contractQuota(500))
			afterOverdue, _ := activateWithCarry(t, "evt-c5-new", 8107, "carry-new-e", "1200", "carry-old-overdue")
			assert.Equal(t, int64(0), afterOverdue.AmountUsed)
		})
	}
}

// 结转只属于激活命令，重复来源与自身来源直接拒绝。
func TestCarrySourcesAreValidated(t *testing.T) {
	base := dto.CreditOperationRequest{
		OperationType: CreditOperationSubscriptionActivate, NewApiUserId: 1, ExternalSubscriptionId: "new",
		CreditAmount: "100", StartAt: "2026-11-29T00:00:00Z", CycleSeconds: CycleSecondsFixed,
	}
	for _, sources := range [][]string{{""}, {"new"}, {"old", "old"}} {
		req := base
		req.CarryFromExternalSubscriptionIds = sources
		_, rejected := normalizeCreditOperationRequest(&req)
		assert.NotNil(t, rejected, "sources %q", sources)
	}
	expire := dto.CreditOperationRequest{
		OperationType: CreditOperationSubscriptionExpire, NewApiUserId: 1, ExternalSubscriptionId: "old",
		CarryFromExternalSubscriptionIds: []string{"other"},
	}
	_, rejected := normalizeCreditOperationRequest(&expire)
	assert.NotNil(t, rejected)

	for split, sources := range map[int][]string{1: {"old"}, -1: {"old"}, 2: nil} {
		req := base
		req.CarryFromExternalSubscriptionIds = sources
		req.CarrySplitCount = split
		_, rejected := normalizeCreditOperationRequest(&req)
		assert.NotNil(t, rejected, "split %d sources %q", split, sources)
	}
}
