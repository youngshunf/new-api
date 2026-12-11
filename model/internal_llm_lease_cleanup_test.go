package model

import (
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// 过期清理只删到期早于截止点的租约令牌（含撤销墓碑），未到期、宽限内与用户自建令牌一概保留。
func TestDeleteExpiredRelayLeasesOnlyRemovesLongExpiredLeaseTokens(t *testing.T) {
	truncateTables(t)
	seedCreditUser(t, 19101, 3_000_000)
	now := time.Now()
	issue := func(id string, expires time.Time) *Token {
		out, err := UpsertRelayLease(RelayLeaseSpec{
			ExternalLeaseId: id, NewApiUserId: 19101, CredentialGeneration: 1,
			ModelGroup: "free", ExpiredTime: expires.Unix(), Purpose: "generic", AccountingMode: "legacy",
		})
		require.Nil(t, err)
		return out.Token
	}
	live := issue("lease.live", now.Add(6*24*time.Hour))
	graced := issue("lease.graced", now.Add(-time.Hour))
	expired := issue("lease.expired", now.Add(-3*24*time.Hour))
	revoked := issue("lease.revoked-expired", now.Add(-4*24*time.Hour))
	_, revokeErr := RevokeRelayLease("lease.revoked-expired")
	require.Nil(t, revokeErr)

	// 用户自建令牌：同样早已过期，但名字没有 lease 前缀，不属于清理范围。
	userToken := &Token{UserId: 19101, Name: "my-own-key", Key: "userownedkey0000000000000000000000000000000000", Status: 1, ExpiredTime: now.Add(-10 * 24 * time.Hour).Unix(), UnlimitedQuota: true}
	require.NoError(t, DB.Create(userToken).Error)
	// 名字冒充 lease 前缀的用户令牌：没有 external_lease_id，不属于清理范围。
	lookalike := &Token{UserId: 19101, Name: "hasn-lease:lease.fake.g1", Key: "lookalikekey0000000000000000000000000000000000", Status: 1, ExpiredTime: now.Add(-10 * 24 * time.Hour).Unix(), UnlimitedQuota: true}
	require.NoError(t, DB.Create(lookalike).Error)
	neverExpires := &Token{UserId: 19101, Name: "hasn-lease:lease.never.g1", Key: "neverexpireskey00000000000000000000000000000000", Status: 1, ExpiredTime: -1, UnlimitedQuota: true}
	require.NoError(t, DB.Create(neverExpires).Error)

	deleted, err := DeleteExpiredRelayLeases(now.Add(-24 * time.Hour).Unix())
	require.NoError(t, err)
	assert.Equal(t, int64(2), deleted, "只删早于截止点的 expired 与已撤销的过期墓碑")

	exists := func(id int) bool {
		var count int64
		require.NoError(t, DB.Unscoped().Model(&Token{}).Where("id = ?", id).Count(&count).Error)
		return count > 0
	}
	assert.True(t, exists(live.Id), "未到期的保留")
	assert.True(t, exists(graced.Id), "刚过期、仍在宽限内的保留")
	assert.False(t, exists(expired.Id))
	assert.False(t, exists(revoked.Id), "撤销墓碑过了宽限也物理删除")
	assert.True(t, exists(userToken.Id), "用户自建令牌不动")
	assert.True(t, exists(lookalike.Id), "名字像 lease 但没有 external_lease_id 的不动")
	assert.True(t, exists(neverExpires.Id), "永不过期（-1）不动")
}
