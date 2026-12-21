package keeper_test

import (
	"math/big"
	"testing"

	"cosmossdk.io/math"
	sdk "github.com/cosmos/cosmos-sdk/types"
	"github.com/lavanet/lava/v5/testutil/common"
	epochstoragetypes "github.com/lavanet/lava/v5/x/epochstorage/types"
	"github.com/lavanet/lava/v5/x/pairing/keeper"
	"github.com/stretchr/testify/require"
)

// validatorAddr returns the operator address of the tester's validator
func (ts *tester) validatorAddr() sdk.ValAddress {
	validator, _ := ts.GetAccount(common.VALIDATOR, 0)
	return sdk.ValAddress(validator.Addr)
}

// TestReconcileProvidersStake_Idempotent verifies that a second run of the reconciliation on a
// corrected state changes nothing
func TestReconcileProvidersStake_Idempotent(t *testing.T) {
	ts := newTester(t)
	SetupForSingleProviderTests(ts, 3, 4, 0)
	_, provider := ts.GetAccount(common.PROVIDER, 0)
	_, other := ts.GetAccount(common.PROVIDER, 2)
	ts.addUnbackedStake(provider, SpecName(1), math.NewInt(1000*testStake))
	ts.addUnbackedStake(other, SpecName(3), math.NewInt(7))
	ts.AdvanceEpoch()

	corrections, failed := ts.Keepers.Pairing.ReconcileProvidersStake(ts.Ctx)
	require.Empty(t, failed)
	require.Len(t, corrections, 2)
	ts.requireStakeBacked(provider)
	ts.requireStakeBacked(other)
	afterFirst := ts.Keepers.Epochstorage.GetAllStakeEntriesCurrent(ts.Ctx)

	corrections, failed = ts.Keepers.Pairing.ReconcileProvidersStake(ts.Ctx)
	require.Empty(t, failed)
	require.Empty(t, corrections)
	require.Equal(t, afterFirst, ts.Keepers.Epochstorage.GetAllStakeEntriesCurrent(ts.Ctx))

	// and again after an epoch, when the entries have been applied
	ts.AdvanceEpoch()
	corrections, failed = ts.Keepers.Pairing.ReconcileProvidersStake(ts.Ctx)
	require.Empty(t, failed)
	require.Empty(t, corrections)
}

// TestReconcileProvidersStake_UnderRecorded_Untouched verifies that a provider whose self delegation
// is larger than its recorded stake is never scaled up
func TestReconcileProvidersStake_UnderRecorded_Untouched(t *testing.T) {
	ts := newTester(t)
	SetupForSingleProviderTests(ts, 1, 3, 0)
	_, provider := ts.GetAccount(common.PROVIDER, 0)
	ts.AdvanceEpoch()

	// record less than what is bonded
	entries := ts.providerEntries(provider)
	ts.setStake(provider, SpecName(1), entries[SpecName(1)].Stake.Amount.QuoRaw(2))
	before := ts.providerEntries(provider)
	require.True(t, ts.providerRecordedStake(provider).LT(ts.providerSelfDelegation(provider)))

	corrections, failed := ts.Keepers.Pairing.ReconcileProvidersStake(ts.Ctx)
	require.Empty(t, failed)
	require.Empty(t, corrections)
	require.Equal(t, before, ts.providerEntries(provider))
	_, broken := keeper.ProviderStakeBackedInvariant(ts.Keepers.Pairing)(ts.Ctx)
	require.True(t, broken, "an under-recorded provider is still reported by the invariant, it is just not the reconciliation's job")
}

// TestReconcileProvidersStake_UnbondingIgnored verifies that tokens in the unbonding queue do not
// count as backing: the reconciliation uses the bonded self delegation only, exactly as in
// the mainnet provider's state on 17 December (500 LAVA bonded, 24,500 LAVA unbonding)
func TestReconcileProvidersStake_UnbondingIgnored(t *testing.T) {
	ts := newTester(t)
	chains := 2
	SetupForSingleProviderTests(ts, 1, chains, 0)
	acc, provider := ts.GetAccount(common.PROVIDER, 0)
	vault := acc.GetVaultAddr()
	minSelfDelegation := ts.Keepers.Dualstaking.MinSelfDelegation(ts.Ctx).Amount
	ts.AdvanceEpoch()

	// inflate, then unbond almost everything that was really staked: the unbonded amount leaves
	// the stake entries and the delegation alike, so the inflated remainder stays recorded
	ts.addUnbackedStake(provider, SpecName(0), math.NewInt(50*testStake))
	for i := 0; i < chains; i++ {
		// as on mainnet: the stake entry is lowered by the real tokens, the inflation stays in it
		entry := ts.providerEntries(provider)[SpecName(i)]
		newStake := entry.Stake.Amount.Int64() - (testStake - minSelfDelegation.Int64())
		require.NoError(t, ts.StakeProvider(vault, provider, ts.Spec(SpecName(i)), newStake))
	}
	ts.AdvanceEpoch()

	bonded := ts.providerSelfDelegation(provider)
	require.Equal(t, minSelfDelegation.MulRaw(int64(chains)).String(), bonded.String())
	unbonding, found := ts.Keepers.StakingKeeper.GetUnbondingDelegation(ts.Ctx, sdk.MustAccAddressFromBech32(vault), ts.validatorAddr())
	require.True(t, found)
	require.NotEmpty(t, unbonding.Entries)
	require.True(t, ts.providerRecordedStake(provider).GT(bonded))

	corrections, failed := ts.Keepers.Pairing.ReconcileProvidersStake(ts.Ctx)
	require.Empty(t, failed)
	require.Len(t, corrections, 1)
	require.Equal(t, bonded.String(), corrections[0].SelfDelegation.String())
	ts.requireStakeBacked(provider)
	require.Equal(t, bonded.String(), ts.providerRecordedStake(provider).String())

	// the unbonding queue is not touched
	unbondingAfter, found := ts.Keepers.StakingKeeper.GetUnbondingDelegation(ts.Ctx, sdk.MustAccAddressFromBech32(vault), ts.validatorAddr())
	require.True(t, found)
	require.Equal(t, unbonding, unbondingAfter)
}

func isFrozen(entry epochstoragetypes.StakeEntry) bool { return entry.IsFrozen() }

// TestReconcileProvidersStake_FrozenStaysFrozen verifies that a frozen or jailed entry of a corrected
// provider keeps its freeze and jail state through the correction
func TestReconcileProvidersStake_FrozenStaysFrozen(t *testing.T) {
	ts := newTester(t)
	SetupForSingleProviderTests(ts, 1, 3, 0)
	_, provider := ts.GetAccount(common.PROVIDER, 0)
	ts.AdvanceEpoch()

	// chain 0 is frozen by the provider, chain 1 is jailed
	_, err := ts.TxPairingFreezeProvider(provider, SpecName(0))
	require.NoError(t, err)
	jailed, found := ts.Keepers.Epochstorage.GetStakeEntryCurrent(ts.Ctx, SpecName(1), provider)
	require.True(t, found)
	jailed.Jails = 3
	jailed.JailEndTime = ts.Ctx.BlockTime().Unix() + 24*3600
	jailed.Freeze()
	ts.Keepers.Epochstorage.SetStakeEntryCurrent(ts.Ctx, jailed)
	ts.AdvanceEpoch()

	ts.addUnbackedStake(provider, SpecName(2), math.NewInt(10*testStake))
	before := ts.providerEntries(provider)
	require.True(t, isFrozen(before[SpecName(0)]))
	require.True(t, isFrozen(before[SpecName(1)]))
	require.False(t, isFrozen(before[SpecName(2)]))

	corrections, failed := ts.Keepers.Pairing.ReconcileProvidersStake(ts.Ctx)
	require.Empty(t, failed)
	require.Len(t, corrections, 1)
	ts.requireStakeBacked(provider)

	after := ts.providerEntries(provider)
	for _, chain := range []string{SpecName(0), SpecName(1)} {
		require.True(t, isFrozen(after[chain]), "chain %s", chain)
		require.Equal(t, before[chain].StakeAppliedBlock, after[chain].StakeAppliedBlock)
		require.Equal(t, before[chain].Jails, after[chain].Jails)
		require.Equal(t, before[chain].JailEndTime, after[chain].JailEndTime)
		require.True(t, after[chain].Stake.Amount.LTE(before[chain].Stake.Amount))
	}
	require.Equal(t, uint64(3), after[SpecName(1)].Jails)
}

// TestScaleStakesDown_RemainderCappedAtOriginal verifies the hand-out of the rounding remainder:
// an entry never receives more than its original stake, the results add up to the target exactly,
// and entries that round to nothing stay at zero
func TestScaleStakesDown_RemainderCappedAtOriginal(t *testing.T) {
	tests := []struct {
		name   string
		stakes []string
		target string
	}{
		{"small entries already at cap", []string{"1", "1", "1000000000000"}, "999999999999"},
		{"all small but one", []string{"1", "1", "1", "1", "1000000000000"}, "999999999990"},
		{"tiny target", []string{"1", "1", "1000000000000"}, "3"},
		{"target below number of entries", []string{"7", "7", "7", "7", "7"}, "2"},
		{"remainder larger than the small entries", []string{"2", "3", "5", "1000"}, "1001"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			stakes := bigInts(t, tt.stakes...)
			total := sumBigInts(stakes)
			target := bigInts(t, tt.target)[0]
			require.True(t, target.Cmp(total) < 0)

			scaled, err := keeper.ScaleStakesDown(stakes, total, target)
			require.NoError(t, err)
			require.Len(t, scaled, len(stakes))
			require.Equal(t, target.String(), sumBigInts(scaled).String())
			for i := range scaled {
				require.True(t, scaled[i].Sign() >= 0)
				require.True(t, scaled[i].Cmp(stakes[i]) <= 0, "entry %d grew: %s -> %s", i, stakes[i], scaled[i])
				// never off by more than one unit from the exact share
				exact := new(big.Int).Mul(target, stakes[i])
				exact.Quo(exact, total)
				require.True(t, new(big.Int).Sub(scaled[i], exact).Cmp(big.NewInt(1)) <= 0)
			}
		})
	}
}

// TestReconcileProvidersStake_SelfVaulted verifies the correction of a provider whose vault is its
// own address, which the chain allows
func TestReconcileProvidersStake_SelfVaulted(t *testing.T) {
	ts := newTester(t)
	spec0 := ts.spec
	spec0.Index = SpecName(0)
	ts.AddSpec(spec0.Index, spec0)
	spec1 := ts.spec
	spec1.Index = SpecName(1)
	ts.AddSpec(spec1.Index, spec1)

	self, _ := ts.AddAccount("self", 0, 100*testBalance)
	provider := self.Addr.String()
	require.NoError(t, ts.StakeProvider(provider, provider, spec0, testStake))
	require.NoError(t, ts.StakeProvider(provider, provider, spec1, testStake))
	ts.AdvanceEpoch()

	metadata, err := ts.Keepers.Epochstorage.GetMetadata(ts.Ctx, provider)
	require.NoError(t, err)
	require.Equal(t, provider, metadata.Vault)
	ts.requireStakeBacked(provider)

	ts.addUnbackedStake(provider, SpecName(1), math.NewInt(300*testStake))
	ts.AdvanceEpoch()
	require.True(t, ts.providerRecordedStake(provider).GT(ts.providerSelfDelegation(provider)))

	corrections, failed := ts.Keepers.Pairing.ReconcileProvidersStake(ts.Ctx)
	require.Empty(t, failed)
	require.Len(t, corrections, 1)
	require.Equal(t, provider, corrections[0].Provider)
	require.Equal(t, provider, corrections[0].Vault)
	ts.requireStakeBacked(provider)
	require.Equal(t, math.NewInt(2*testStake).String(), ts.providerRecordedStake(provider).String())

	// a same-chain move by the self-vaulted provider is rejected like any other
	before := ts.providerEntries(provider)
	_, err = ts.TxPairingMoveStake(provider, SpecName(1), SpecName(1), testStake/2)
	require.Error(t, err)
	require.Equal(t, before, ts.providerEntries(provider))
}
