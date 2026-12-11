package service

import (
	"time"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/model"
)

const (
	// 每天清一次过期的 Relay lease 令牌。
	relayLeaseCleanupInterval = 24 * time.Hour
	// 到期后再留一天才物理删除，期间撤销墓碑继续挡住同一 lease 身份的重复签发。
	relayLeaseCleanupGrace = 24 * time.Hour
)

// StartRelayLeaseCleanup 定时物理删除已过期的 Relay lease 令牌（含撤销墓碑）。
// 令牌有效期 7 天、续期提前 1 天，仍在使用的节点不会走到过期；过期的只剩离线节点与被回收的测试账户。
// 只有主节点执行。
func StartRelayLeaseCleanup() {
	if !common.IsMasterNode {
		return
	}
	go func() {
		cleanupRelayLeases(time.Now())
		ticker := time.NewTicker(relayLeaseCleanupInterval)
		defer ticker.Stop()
		for now := range ticker.C {
			cleanupRelayLeases(now)
		}
	}()
}

func cleanupRelayLeases(now time.Time) {
	deleted, err := model.DeleteExpiredRelayLeases(now.Add(-relayLeaseCleanupGrace).Unix())
	if err != nil {
		common.SysError(common.LogText("failed to delete expired relay leases: %s", err.Error()))
		return
	}
	if deleted > 0 {
		common.SysLog(common.LogText("expired relay leases removed: count=%d", deleted))
	}
}
