package billingexpr_test

import (
	"testing"

	"github.com/QuantumNous/new-api/pkg/billingexpr"
	"github.com/stretchr/testify/assert"
)

func TestUsedUsageKeysExtractsLiteralCallsAndSkipsDynamicArguments(t *testing.T) {
	expression := `tier("base", u(" seconds ") * 0.4 + (u("clips") > 0 ? u("clips") * 0.1 : 0)) + (u(header("usage-key")) == nil ? 0 : 0)`

	keys := billingexpr.UsedUsageKeys(expression)

	assert.Equal(t, map[string]bool{"seconds": true, "clips": true}, keys)
}

func TestUsedUsageKeysReturnsNilForEmptyOrInvalidExpressions(t *testing.T) {
	assert.Nil(t, billingexpr.UsedUsageKeys(""))
	assert.Nil(t, billingexpr.UsedUsageKeys(`tier("broken",`))
}

func TestUsedStringLiteralsListsEveryLiteralSortedAndDeduplicated(t *testing.T) {
	expression := `u("resolution") == "720P" ? tier("720P", u("seconds") * 0.1) : (u("resolution") == "1080P" ? tier("1080P", u("seconds") * 0.2) : tier("base", u("seconds") * 0.3))`

	literals := billingexpr.UsedStringLiterals(expression)

	assert.Equal(t, []string{"1080P", "720P", "base", "resolution", "seconds"}, literals)
	literals[0] = "changed"
	assert.Equal(t, "1080P", billingexpr.UsedStringLiterals(expression)[0], "返回的是副本，不污染缓存")
}

func TestUsedStringLiteralsReturnsNilForEmptyOrInvalidExpressions(t *testing.T) {
	assert.Nil(t, billingexpr.UsedStringLiterals(""))
	assert.Nil(t, billingexpr.UsedStringLiterals(`tier("broken",`))
}
