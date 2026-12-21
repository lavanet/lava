package keeper_test

import (
	"fmt"
	"math/rand"
	"testing"
	"time"

	"cosmossdk.io/math"
	sdk "github.com/cosmos/cosmos-sdk/types"
	"github.com/lavanet/lava/v5/testutil/common"
	"github.com/lavanet/lava/v5/x/pairing/keeper"
	"github.com/stretchr/testify/require"
)

const (
	fuzzSeed       = 20261217
	fuzzIterations = 2000
	fuzzShortIters = 200
)

// requireAllProvidersBacked verifies the stake invariant for every provider, and that the pairing
// module's registered invariant agrees
func (ts *tester) requireAllProvidersBacked(opLog []string) {
	for _, entry := range ts.Keepers.Epochstorage.GetAllStakeEntriesCurrent(ts.Ctx) {
		require.True(ts.T, entry.Stake.Amount.IsPositive(), "entry %s/%s has stake %s\n%s", entry.Address, entry.Chain, entry.Stake, fuzzLog(opLog))
		require.False(ts.T, entry.DelegateTotal.Amount.IsNegative(), "entry %s/%s has delegate total %s\n%s", entry.Address, entry.Chain, entry.DelegateTotal, fuzzLog(opLog))
	}
	for i := range ts.Accounts(common.PROVIDER) {
		_, provider := ts.GetAccount(common.PROVIDER, i)
		require.Equal(ts.T, ts.providerSelfDelegation(provider).String(), ts.providerRecordedStake(provider).String(),
			"provider %d is not backed\n%s", i, fuzzLog(opLog))
	}
	msg, broken := keeper.ProviderStakeBackedInvariant(ts.Keepers.Pairing)(ts.Ctx)
	require.False(ts.T, broken, "%s\n%s", msg, fuzzLog(opLog))
}

// inTx runs op as a transaction: on a branch of the state that is written only if op succeeds.
// The message servers are called directly on the tester's context, so without this a message
// that fails half way would leave its partial writes behind, which a real transaction never does.
func (ts *tester) inTx(op func() error) error {
	ctx, goCtx := ts.Ctx, ts.GoCtx
	cacheCtx, write := ctx.CacheContext()
	ts.Ctx, ts.GoCtx = cacheCtx, sdk.WrapSDKContext(cacheCtx)
	err := op()
	ts.Ctx, ts.GoCtx = ctx, goCtx
	if err == nil {
		write()
	}
	return err
}

func fuzzLog(opLog []string) string {
	start := 0
	if len(opLog) > 30 {
		start = len(opLog) - 30
	}
	out := "last operations:\n"
	for _, op := range opLog[start:] {
		out += "  " + op + "\n"
	}
	return out
}

// TestMoveStake_InvariantFuzz runs a long random sequence of stake moves (legal and illegal, signed
// by the provider or its vault), delegations, unbonds and time jumps over several providers and
// chains, and checks after every operation that every provider's stake entries are positive and
// add up to its self delegation
func TestMoveStake_InvariantFuzz(t *testing.T) {
	iterations := fuzzIterations
	if testing.Short() {
		iterations = fuzzShortIters
	}
	rng := rand.New(rand.NewSource(fuzzSeed))

	ts := newTester(t)
	providers, chains := 3, 4
	SetupForSingleProviderTests(ts, providers, chains, 0)
	delegator, _ := ts.AddAccount("del", 0, 1000*testBalance)
	minSelfDelegation := ts.Keepers.Dualstaking.MinSelfDelegation(ts.Ctx).Amount
	ts.AdvanceEpoch()
	ts.requireAllProvidersBacked(nil)

	opLog := []string{}
	accepted := map[string]int{}
	for i := 0; i < iterations; i++ {
		acc, provider := ts.GetAccount(common.PROVIDER, rng.Intn(providers))
		vault := acc.GetVaultAddr()
		signer := provider
		if rng.Intn(2) == 0 {
			signer = vault
		}
		src, dst := SpecName(rng.Intn(chains)), SpecName(rng.Intn(chains))
		entries := ts.providerEntries(provider)
		srcStake := entries[src].Stake.Amount

		var op string
		var err error
		switch rng.Intn(8) {
		case 0, 1, 2: // a move that may be legal: a random amount up to the whole source stake
			amount := int64(1)
			if srcStake.GT(math.OneInt()) {
				amount = 1 + rng.Int63n(srcStake.Int64())
			}
			op = fmt.Sprintf("move %s->%s %d by %s", src, dst, amount, signerName(signer, provider))
			err = ts.inTx(func() error { _, e := ts.TxPairingMoveStake(signer, src, dst, amount); return e })
		case 3: // a same-chain move with a doubling-style amount, like the 17 December moves
			amount := srcStake.Int64() - minSelfDelegation.Int64()
			if amount <= 0 {
				amount = 1
			}
			op = fmt.Sprintf("same-chain move %s %d by %s", src, amount, signerName(signer, provider))
			err = ts.inTx(func() error { _, e := ts.TxPairingMoveStake(signer, src, src, amount); return e })
			require.Error(t, err, "%s must be rejected\n%s", op, fuzzLog(opLog))
		case 4: // more than the source stake
			amount := srcStake.Int64() + 1 + rng.Int63n(testStake)
			op = fmt.Sprintf("oversized move %s->%s %d by %s", src, dst, amount, signerName(signer, provider))
			err = ts.inTx(func() error { _, e := ts.TxPairingMoveStake(signer, src, dst, amount); return e })
			require.Error(t, err, "%s must be rejected\n%s", op, fuzzLog(opLog))
		case 5: // a third-party delegation
			amount := 1 + rng.Int63n(testStake)
			op = fmt.Sprintf("delegate %d to provider %s", amount, provider[:12])
			err = ts.inTx(func() error {
				_, e := ts.TxDualstakingDelegate(delegator.Addr.String(), provider, sdk.NewInt64Coin(ts.TokenDenom(), amount))
				return e
			})
		case 6: // the vault unbonds part of the self delegation
			amount := 1 + rng.Int63n(testStake/4)
			op = fmt.Sprintf("vault unbonds %d from provider %s", amount, provider[:12])
			err = ts.inTx(func() error {
				_, e := ts.TxDualstakingUnbond(vault, provider, sdk.NewInt64Coin(ts.TokenDenom(), amount))
				return e
			})
		case 7: // time passes
			hours := time.Duration(rng.Intn(31)) * time.Hour
			op = fmt.Sprintf("advance %s", hours)
			if hours == 0 {
				ts.AdvanceBlock()
			} else {
				ts.AdvanceTimeHours(hours)
			}
		}
		if err == nil {
			accepted[op[:4]]++
		}
		opLog = append(opLog, fmt.Sprintf("%d: %s -> %v", i, op, err))
		ts.requireAllProvidersBacked(opLog)
	}

	// the sequence exercised the legal move path, not only rejections
	require.Greater(t, accepted["move"], 0, "no legal move was accepted in %d iterations", iterations)
	require.Greater(t, accepted["dele"], 0)
	require.Greater(t, accepted["vaul"], 0)
}

func signerName(signer, provider string) string {
	if signer == provider {
		return "provider"
	}
	return "vault"
}

// TestProviderStakeBackedInvariant verifies the registered invariant on a consistent state and on
// a state with an inflated stake entry
func TestProviderStakeBackedInvariant(t *testing.T) {
	ts := newTester(t)
	SetupForSingleProviderTests(ts, 2, 3, 0)
	_, provider := ts.GetAccount(common.PROVIDER, 0)
	ts.AdvanceEpoch()
	invariant := keeper.ProviderStakeBackedInvariant(ts.Keepers.Pairing)

	msg, broken := invariant(ts.Ctx)
	require.False(t, broken, msg)

	// a legal move keeps the invariant
	_, err := ts.TxPairingMoveStake(provider, SpecName(0), SpecName(1), testStake/2)
	require.NoError(t, err)
	msg, broken = invariant(ts.Ctx)
	require.False(t, broken, msg)

	// an entry inflated without bonded tokens breaks it
	ts.addUnbackedStake(provider, SpecName(2), math.NewInt(4900))
	msg, broken = invariant(ts.Ctx)
	require.True(t, broken)
	require.Contains(t, msg, provider)

	// the reconciliation restores it
	corrections, failed := ts.Keepers.Pairing.ReconcileProvidersStake(ts.Ctx)
	require.Empty(t, failed)
	require.Len(t, corrections, 1)
	msg, broken = invariant(ts.Ctx)
	require.False(t, broken, msg)

	// a non-positive stake breaks it too
	ts.setStake(provider, SpecName(2), math.ZeroInt())
	_, broken = invariant(ts.Ctx)
	require.True(t, broken)
}
