package keeper_test

import (
	"encoding/json"
	"math/big"
	"os"
	"testing"

	"cosmossdk.io/math"
	sdk "github.com/cosmos/cosmos-sdk/types"
	"github.com/lavanet/lava/v5/testutil/common"
	epochstoragetypes "github.com/lavanet/lava/v5/x/epochstorage/types"
	"github.com/lavanet/lava/v5/x/pairing/keeper"
	pairingtypes "github.com/lavanet/lava/v5/x/pairing/types"
	"github.com/stretchr/testify/require"
)

func bigInts(t *testing.T, values ...string) []*big.Int {
	res := make([]*big.Int, len(values))
	for i, value := range values {
		v, ok := new(big.Int).SetString(value, 10)
		require.True(t, ok, "invalid integer: %s", value)
		res[i] = v
	}
	return res
}

func sumBigInts(values []*big.Int) *big.Int {
	sum := new(big.Int)
	for _, value := range values {
		sum.Add(sum, value)
	}
	return sum
}

// requireProportionalScaling verifies the properties of a scaling of stakes, which add up to total, down to target
func requireProportionalScaling(t *testing.T, stakes, scaled []*big.Int, total, target *big.Int) {
	require.Len(t, scaled, len(stakes))
	require.Equal(t, target.String(), sumBigInts(scaled).String(), "the scaled stakes must add up to the target")

	for i := range stakes {
		require.True(t, scaled[i].Sign() >= 0)
		require.True(t, scaled[i].Cmp(stakes[i]) <= 0, "a stake must never grow: %s -> %s", stakes[i], scaled[i])

		// the scaled stake is the exact proportional share, rounded down or up
		floor := new(big.Int).Mul(target, stakes[i])
		floor.Quo(floor, total)
		diff := new(big.Int).Sub(scaled[i], floor)
		require.True(t, diff.Sign() >= 0 && diff.Cmp(big.NewInt(1)) <= 0, "stake %d is not proportional: %s -> %s", i, stakes[i], scaled[i])
	}
}

func TestScaleStakesDown(t *testing.T) {
	tests := []struct {
		name     string
		stakes   []string
		target   string
		expected []string
	}{
		{"halves", []string{"100", "200", "300"}, "300", []string{"50", "100", "150"}},
		{"leftover goes to the first entries", []string{"1", "1", "1"}, "2", []string{"1", "1", "0"}},
		{"keeps proportions", []string{"1000000", "1", "999999"}, "1000", []string{"501", "0", "499"}},
		{"target zero", []string{"5", "7"}, "0", []string{"0", "0"}},
		{"single entry", []string{"27558100000000"}, "500000000", []string{"500000000"}},
		{"zero stake stays zero", []string{"0", "10", "0", "30"}, "4", []string{"0", "1", "0", "3"}},
		{"target one", []string{"10", "30"}, "1", []string{"1", "0"}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			stakes := bigInts(t, tt.stakes...)
			total := sumBigInts(stakes)
			target := bigInts(t, tt.target)[0]

			scaled, err := keeper.ScaleStakesDown(stakes, total, target)
			require.NoError(t, err)
			requireProportionalScaling(t, stakes, scaled, total, target)
			for i, expected := range tt.expected {
				require.Equal(t, expected, scaled[i].String(), "entry %d", i)
			}
			// the input is not modified
			require.Equal(t, tt.stakes, func() []string {
				res := make([]string, len(stakes))
				for i := range stakes {
					res[i] = stakes[i].String()
				}
				return res
			}())
		})
	}
}

func TestScaleStakesDown_InvalidInput(t *testing.T) {
	stakes := bigInts(t, "100", "200")
	total := big.NewInt(300)

	_, err := keeper.ScaleStakesDown(stakes, total, big.NewInt(300)) // nothing to scale down
	require.Error(t, err)
	_, err = keeper.ScaleStakesDown(stakes, total, big.NewInt(301)) // would scale up
	require.Error(t, err)
	_, err = keeper.ScaleStakesDown(stakes, total, big.NewInt(-1))
	require.Error(t, err)
	_, err = keeper.ScaleStakesDown(bigInts(t, "-100", "400"), total, big.NewInt(10))
	require.Error(t, err)
	_, err = keeper.ScaleStakesDown(stakes, big.NewInt(0), big.NewInt(0))
	require.Error(t, err)
}

// TestScaleStakesDown_HugeStakes verifies that stakes far beyond the token supply, and beyond what
// a 256 bit integer holds when summed, are scaled without overflowing
func TestScaleStakesDown_HugeStakes(t *testing.T) {
	huge := new(big.Int).Lsh(big.NewInt(1), 255) // 2^255
	stakes := []*big.Int{new(big.Int).Sub(huge, big.NewInt(1)), new(big.Int).Set(huge), big.NewInt(5_000_000_000), new(big.Int).Sub(huge, big.NewInt(12345))}
	total := sumBigInts(stakes)
	require.Greater(t, total.BitLen(), 256)
	target := big.NewInt(500_000_000)

	scaled, err := keeper.ScaleStakesDown(stakes, total, target)
	require.NoError(t, err)
	requireProportionalScaling(t, stakes, scaled, total, target)
	require.Equal(t, "0", scaled[2].String())
}

type mainnetReconciliationFixture struct {
	Note      string `json:"note"`
	Providers []struct {
		Provider       string   `json:"provider"`
		SelfDelegation string   `json:"self_delegation"`
		Chains         []string `json:"chains"`
		Stakes         []string `json:"stakes"`
		Expected       []string `json:"expected"`
	} `json:"providers"`
}

// TestScaleStakesDown_MainnetProviders scales the stake entries of the mainnet providers whose stake
// entries added up to more than their self delegation before v6.4.0, and compares the result with
// the values calculated independently when the fixture was created
func TestScaleStakesDown_MainnetProviders(t *testing.T) {
	data, err := os.ReadFile("testdata/mainnet_stake_reconciliation.json")
	require.NoError(t, err)
	var fixture mainnetReconciliationFixture
	require.NoError(t, json.Unmarshal(data, &fixture))
	require.Len(t, fixture.Providers, 4)

	for _, provider := range fixture.Providers {
		t.Run(provider.Provider, func(t *testing.T) {
			require.Len(t, provider.Stakes, len(provider.Chains))
			require.Len(t, provider.Expected, len(provider.Chains))

			stakes := bigInts(t, provider.Stakes...)
			total := sumBigInts(stakes)
			target := bigInts(t, provider.SelfDelegation)[0]
			require.Equal(t, 1, total.Cmp(target), "the fixture providers have more recorded stake than self delegation")

			scaled, err := keeper.ScaleStakesDown(stakes, total, target)
			require.NoError(t, err)
			requireProportionalScaling(t, stakes, scaled, total, target)
			for i, expected := range provider.Expected {
				require.Equal(t, expected, scaled[i].String(), "chain %s", provider.Chains[i])
			}
		})
	}
}

// addUnbackedStake adds stake to a provider's stake entry without bonding tokens for it, and
// recalculates the provider's entries as a stake move does. This is the state stake moves could
// create before v6.4.0.
func (ts *tester) addUnbackedStake(provider, chain string, amount math.Int) {
	entry, found := ts.Keepers.Epochstorage.GetStakeEntryCurrent(ts.Ctx, chain, provider)
	require.True(ts.T, found)
	entry.Stake = entry.Stake.AddAmount(amount)
	ts.Keepers.Epochstorage.SetStakeEntryCurrent(ts.Ctx, entry)
	err := ts.Keepers.Dualstaking.AfterDelegationModified(ts.Ctx, entry.Vault, provider, sdk.NewCoin(ts.BondDenom(), math.ZeroInt()), false, true)
	require.NoError(ts.T, err)
}

// setStake overwrites the stake of a provider's stake entry, without touching anything else
func (ts *tester) setStake(provider, chain string, amount math.Int) {
	entry, found := ts.Keepers.Epochstorage.GetStakeEntryCurrent(ts.Ctx, chain, provider)
	require.True(ts.T, found)
	entry.Stake = sdk.Coin{Denom: ts.BondDenom(), Amount: amount}
	ts.Keepers.Epochstorage.SetStakeEntryCurrent(ts.Ctx, entry)
}

// reconcileEvents returns the stake reconciliation events emitted so far
func (ts *tester) reconcileEvents() []sdk.Event {
	events := []sdk.Event{}
	for _, event := range ts.Ctx.EventManager().Events() {
		if event.Type == "lava_"+pairingtypes.ProviderStakeReconciledEventName {
			events = append(events, event)
		}
	}
	return events
}

func eventAttribute(event sdk.Event, key string) string {
	for _, attribute := range event.Attributes {
		if attribute.Key == key {
			return attribute.Value
		}
	}
	return ""
}

// TestReconcileProvidersStake_BackedStake_NothingChanges verifies that providers whose stake entries
// add up to their self delegation are not touched, whatever they did with their stake before
func TestReconcileProvidersStake_BackedStake_NothingChanges(t *testing.T) {
	ts := newTester(t)
	SetupForSingleProviderTests(ts, 3, 4, 0)

	delegator, _ := ts.AddAccount("del", 1, 100*testBalance)
	providers := []string{}
	for i := 0; i < 3; i++ {
		acc, provider := ts.GetAccount(common.PROVIDER, i)
		providers = append(providers, provider)

		_, err := ts.TxDualstakingDelegate(delegator.Addr.String(), provider, sdk.NewInt64Coin(ts.TokenDenom(), int64(i+1)*testStake))
		require.NoError(t, err)
		// move stake between the chains, increase the stake on one chain and unstake another
		_, err = ts.TxPairingMoveStake(acc.GetVaultAddr(), SpecName(0), SpecName(1), testStake/3)
		require.NoError(t, err)
		require.NoError(t, ts.StakeProvider(acc.GetVaultAddr(), provider, ts.Spec(SpecName(2)), 2*testStake))
		_, err = ts.TxPairingUnstakeProvider(acc.GetVaultAddr(), SpecName(3))
		require.NoError(t, err)
		ts.requireStakeBacked(provider)
	}
	ts.AdvanceEpoch()

	before := ts.Keepers.Epochstorage.GetAllStakeEntriesCurrent(ts.Ctx)
	eventsBefore := len(ts.reconcileEvents())

	corrections, failed := ts.Keepers.Pairing.ReconcileProvidersStake(ts.Ctx)
	require.Empty(t, corrections)
	require.Empty(t, failed)
	require.Equal(t, before, ts.Keepers.Epochstorage.GetAllStakeEntriesCurrent(ts.Ctx))
	require.Len(t, ts.reconcileEvents(), eventsBefore)
	for _, provider := range providers {
		ts.requireStakeBacked(provider)
	}
}

// TestReconcileProvidersStake_NoProviders verifies the reconciliation of a chain without providers
func TestReconcileProvidersStake_NoProviders(t *testing.T) {
	ts := newTester(t)
	corrections, failed := ts.Keepers.Pairing.ReconcileProvidersStake(ts.Ctx)
	require.Empty(t, corrections)
	require.Empty(t, failed)
}

// TestReconcileProvidersStake_UnbackedStake_ScaledDownAndFrozen is the case of a provider that
// staked the minimum on several chains, got unbacked stake recorded on all of them, and then took
// back most of what it had bonded. After the reconciliation its stake entries add up to the little
// it still has bonded, they are frozen for being below the minimum stake, and it cannot unfreeze.
func TestReconcileProvidersStake_UnbackedStake_ScaledDownAndFrozen(t *testing.T) {
	ts := newTester(t)
	chains := 5
	SetupForSingleProviderTests(ts, 2, chains, 0)
	acc, provider := ts.GetAccount(common.PROVIDER, 0)
	vault := acc.GetVaultAddr()
	_, otherProvider := ts.GetAccount(common.PROVIDER, 1)
	minSelfDelegation := ts.Keepers.Dualstaking.MinSelfDelegation(ts.Ctx).Amount.Int64()

	// record unbacked stake on every chain, a different amount on each
	for i := 0; i < chains; i++ {
		ts.addUnbackedStake(provider, SpecName(i), math.NewInt(int64(i+1)*1000*testStake))
	}
	// lower the stake of every chain by what was really staked on it, except the minimum self
	// delegation: the tokens are unbonded, and the unbacked stake stays recorded
	for i := 0; i < chains; i++ {
		entry := ts.providerEntries(provider)[SpecName(i)]
		newStake := entry.Stake.Amount.Int64() - (testStake - minSelfDelegation)
		require.NoError(t, ts.StakeProvider(vault, provider, ts.Spec(SpecName(i)), newStake))
	}
	ts.AdvanceEpoch()

	selfDelegation := ts.providerSelfDelegation(provider)
	require.Equal(t, int64(chains)*minSelfDelegation, selfDelegation.Int64())
	before := ts.providerEntries(provider)
	recorded := ts.providerRecordedStake(provider)
	require.True(t, recorded.GT(selfDelegation.MulRaw(1000)))
	for _, entry := range before {
		require.False(t, entry.IsFrozen())
	}
	otherBefore := ts.providerEntries(otherProvider)

	corrections, failed := ts.Keepers.Pairing.ReconcileProvidersStake(ts.Ctx)
	require.Empty(t, failed)
	require.Len(t, corrections, 1)
	require.Equal(t, provider, corrections[0].Provider)
	require.Equal(t, vault, corrections[0].Vault)
	require.Equal(t, chains, corrections[0].Chains)
	require.Empty(t, corrections[0].RemovedChains)
	require.Equal(t, recorded.String(), corrections[0].RecordedStake.String())
	require.Equal(t, selfDelegation.String(), corrections[0].SelfDelegation.String())

	// the stake entries add up to the self delegation, in the same proportions as before
	ts.requireStakeBacked(provider)
	after := ts.providerEntries(provider)
	require.Len(t, after, chains)
	minSpecStake := ts.spec.MinStakeProvider.Amount
	for chain, entry := range after {
		require.True(t, entry.Stake.Amount.IsPositive())
		require.True(t, entry.Stake.Amount.LT(before[chain].Stake.Amount))
		expected := selfDelegation.Mul(before[chain].Stake.Amount).Quo(recorded)
		require.True(t, entry.Stake.Amount.Sub(expected).Abs().LTE(math.OneInt()), "chain %s: %s is not the proportional share %s", chain, entry.Stake.Amount, expected)

		// what is left is below the spec's minimum stake, so the entry is frozen
		require.True(t, entry.TotalStake().LT(minSpecStake))
		require.True(t, entry.IsFrozen(), "chain %s should be frozen", chain)

		// everything but the stake and the freeze is as it was
		entry.Stake = before[chain].Stake
		entry.StakeAppliedBlock = before[chain].StakeAppliedBlock
		require.Equal(t, before[chain], entry)
	}

	// one event describes the correction
	events := ts.reconcileEvents()
	require.Len(t, events, 1)
	require.Equal(t, provider, eventAttribute(events[0], "provider"))
	require.Equal(t, vault, eventAttribute(events[0], "vault"))
	require.Equal(t, recorded.String(), eventAttribute(events[0], "recorded_stake"))
	require.Equal(t, selfDelegation.String(), eventAttribute(events[0], "self_delegation"))
	require.Equal(t, "", eventAttribute(events[0], "removed_chains"))
	require.Equal(t, "0", eventAttribute(events[0], "removed_count"))

	// the other provider is not touched
	require.Equal(t, otherBefore, ts.providerEntries(otherProvider))
	ts.requireStakeBacked(otherProvider)

	// the provider is out of the pairing from the next epoch, and cannot unfreeze with that stake
	ts.AdvanceEpoch()
	for i := 0; i < chains; i++ {
		res, err := ts.QueryPairingProviders(SpecName(i), false)
		require.NoError(t, err)
		require.Len(t, res.StakeEntry, 1)
		require.Equal(t, otherProvider, res.StakeEntry[0].Address)

		_, err = ts.TxPairingUnfreezeProvider(provider, SpecName(i))
		require.Error(t, err)
	}

	// a second run has nothing left to correct
	corrections, failed = ts.Keepers.Pairing.ReconcileProvidersStake(ts.Ctx)
	require.Empty(t, corrections)
	require.Empty(t, failed)
	require.Equal(t, after, ts.providerEntries(provider))

	// the vault can unstake and get back exactly what is still bonded
	for i := 0; i < chains; i++ {
		_, err := ts.TxPairingUnstakeProvider(vault, SpecName(i))
		require.NoError(t, err)
	}
	require.Empty(t, ts.providerEntries(provider))
	_, found := ts.Keepers.Dualstaking.GetDelegation(ts.Ctx, provider, vault)
	require.False(t, found)
}

// TestReconcileProvidersStake_KeepsStakeDistribution is the case of a long standing provider with
// delegators, whose stake entries add up to a little more than its self delegation. Its entries are
// scaled down slightly, it keeps the same share of its delegations on every chain, and stays active.
func TestReconcileProvidersStake_KeepsStakeDistribution(t *testing.T) {
	ts := newTester(t)
	chains := 4
	SetupForSingleProviderTests(ts, 1, chains, 0)
	acc, provider := ts.GetAccount(common.PROVIDER, 0)

	delegator, _ := ts.AddAccount("del", 1, 1000*testBalance)
	_, err := ts.TxDualstakingDelegate(delegator.Addr.String(), provider, sdk.NewInt64Coin(ts.TokenDenom(), 40*testStake))
	require.NoError(t, err)

	// an uneven distribution of the stake between the chains
	_, err = ts.TxPairingMoveStake(acc.GetVaultAddr(), SpecName(0), SpecName(1), testStake/2)
	require.NoError(t, err)
	_, err = ts.TxPairingMoveStake(acc.GetVaultAddr(), SpecName(2), SpecName(3), testStake/4)
	require.NoError(t, err)

	// 3% of unbacked stake, recorded on one of the chains
	selfDelegation := ts.providerSelfDelegation(provider)
	ts.addUnbackedStake(provider, SpecName(1), selfDelegation.MulRaw(3).QuoRaw(100))
	ts.AdvanceEpoch()

	before := ts.providerEntries(provider)
	recorded := ts.providerRecordedStake(provider)

	corrections, failed := ts.Keepers.Pairing.ReconcileProvidersStake(ts.Ctx)
	require.Empty(t, failed)
	require.Len(t, corrections, 1)
	require.Empty(t, corrections[0].RemovedChains)

	ts.requireStakeBacked(provider)
	after := ts.providerEntries(provider)
	delegateTotal := math.ZeroInt()
	// a stake is rounded by up to one unit, which moves the entry's share of the delegations by up
	// to the ratio between the delegations and the self delegation
	tolerance := math.NewInt(40 * testStake).Quo(selfDelegation).AddRaw(2)
	for chain, entry := range after {
		expected := selfDelegation.Mul(before[chain].Stake.Amount).Quo(recorded)
		require.True(t, entry.Stake.Amount.Sub(expected).Abs().LTE(math.OneInt()))
		require.False(t, entry.IsFrozen())

		// the chain keeps its share of the delegations of the provider's delegators
		require.True(t, entry.DelegateTotal.Amount.Sub(before[chain].DelegateTotal.Amount).Abs().LTE(tolerance),
			"chain %s: delegate total changed from %s to %s", chain, before[chain].DelegateTotal, entry.DelegateTotal)
		delegateTotal = delegateTotal.Add(entry.DelegateTotal.Amount)
	}
	require.InDelta(t, 40*testStake, delegateTotal.Int64(), float64(chains))

	// the delegations themselves are not touched
	delegation, found := ts.Keepers.Dualstaking.GetDelegation(ts.Ctx, provider, delegator.Addr.String())
	require.True(t, found)
	require.Equal(t, 40*testStake, delegation.Amount.Amount.Int64())
	metadata, err := ts.Keepers.Epochstorage.GetMetadata(ts.Ctx, provider)
	require.NoError(t, err)
	require.Equal(t, 40*testStake, metadata.TotalDelegations.Amount.Int64())
}

// TestReconcileProvidersStake_NoSelfDelegation_EntriesRemoved verifies that a provider whose vault
// has no delegation to it is left without stake entries
func TestReconcileProvidersStake_NoSelfDelegation_EntriesRemoved(t *testing.T) {
	ts := newTester(t)
	chains := 3
	SetupForSingleProviderTests(ts, 2, chains, 0)
	acc, provider := ts.GetAccount(common.PROVIDER, 0)
	vault := acc.GetVaultAddr()
	_, otherProvider := ts.GetAccount(common.PROVIDER, 1)
	otherBefore := ts.providerEntries(otherProvider)

	delegator, _ := ts.AddAccount("del", 1, 100*testBalance)
	_, err := ts.TxDualstakingDelegate(delegator.Addr.String(), provider, sdk.NewInt64Coin(ts.TokenDenom(), testStake))
	require.NoError(t, err)

	selfDelegation, found := ts.Keepers.Dualstaking.GetDelegation(ts.Ctx, provider, vault)
	require.True(t, found)
	require.NoError(t, ts.Keepers.Dualstaking.RemoveDelegation(ts.Ctx, selfDelegation))
	recorded := ts.providerRecordedStake(provider)

	corrections, failed := ts.Keepers.Pairing.ReconcileProvidersStake(ts.Ctx)
	require.Empty(t, failed)
	require.Len(t, corrections, 1)
	require.Equal(t, provider, corrections[0].Provider)
	require.Equal(t, chains, corrections[0].Chains)
	require.Len(t, corrections[0].RemovedChains, chains)
	require.Equal(t, recorded.String(), corrections[0].RecordedStake.String())
	require.True(t, corrections[0].SelfDelegation.IsZero())

	// the provider is not staked anymore
	require.Empty(t, ts.providerEntries(provider))
	_, err = ts.Keepers.Epochstorage.GetMetadata(ts.Ctx, provider)
	require.Error(t, err)
	for i := 0; i < chains; i++ {
		_, found := ts.Keepers.Epochstorage.GetStakeEntryCurrent(ts.Ctx, SpecName(i), provider)
		require.False(t, found)
		_, found = ts.Keepers.Epochstorage.GetStakeEntryCurrent(ts.Ctx, SpecName(i), vault)
		require.False(t, found)
	}
	events := ts.reconcileEvents()
	require.Len(t, events, 1)
	require.Equal(t, SpecName(0)+","+SpecName(1)+","+SpecName(2), eventAttribute(events[0], "removed_chains"))
	require.Equal(t, "3", eventAttribute(events[0], "removed_count"))

	// its delegator still has its delegation, and can take it back
	delegation, found := ts.Keepers.Dualstaking.GetDelegation(ts.Ctx, provider, delegator.Addr.String())
	require.True(t, found)
	require.Equal(t, testStake, delegation.Amount.Amount.Int64())
	_, err = ts.TxDualstakingUnbond(delegator.Addr.String(), provider, sdk.NewInt64Coin(ts.TokenDenom(), testStake))
	require.NoError(t, err)

	// the other provider is not touched
	require.Equal(t, otherBefore, ts.providerEntries(otherProvider))
}

// TestReconcileProvidersStake_NonPositiveStake_EntryRemoved verifies that a stake entry that does not
// hold a positive stake is removed, and that the provider's other entries are corrected as usual
func TestReconcileProvidersStake_NonPositiveStake_EntryRemoved(t *testing.T) {
	tests := []struct {
		name string
		// the stake of the provider's three entries, in units of testStake. the provider bonded 3 units
		stakes [3]int64
	}{
		{"negative entry and the same total", [3]int64{-4, 6, 1}},
		{"negative entry and a larger total", [3]int64{-1, 40, 2}},
		{"negative entry and a smaller total", [3]int64{-1, 1, 1}},
		{"zero entry", [3]int64{0, 2, 1}},
		{"zero entry and a larger total", [3]int64{5, 0, 5}},
		{"all entries are not positive", [3]int64{0, -1, -5}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ts := newTester(t)
			SetupForSingleProviderTests(ts, 1, 3, 0)
			_, provider := ts.GetAccount(common.PROVIDER, 0)
			selfDelegation := ts.providerSelfDelegation(provider)
			require.Equal(t, 3*testStake, selfDelegation.Int64())

			positive := math.ZeroInt()
			for i, stake := range tt.stakes {
				ts.setStake(provider, SpecName(i), math.NewInt(stake*testStake))
				if stake > 0 {
					positive = positive.Add(math.NewInt(stake * testStake))
				}
			}

			corrections, failed := ts.Keepers.Pairing.ReconcileProvidersStake(ts.Ctx)
			require.Empty(t, failed)
			require.Len(t, corrections, 1)
			require.Equal(t, positive.String(), corrections[0].RecordedStake.String())

			after := ts.providerEntries(provider)
			removed := 0
			for i, stake := range tt.stakes {
				entry, found := after[SpecName(i)]
				if stake <= 0 {
					require.False(t, found, "the entry of chain %d should have been removed", i)
					require.Contains(t, corrections[0].RemovedChains, SpecName(i))
					removed++
					continue
				}
				require.True(t, found)
				// the positive entries are scaled down only if they add up to more than the self delegation
				expected := math.NewInt(stake * testStake)
				if positive.GT(selfDelegation) {
					expected = selfDelegation.Mul(expected).Quo(positive)
				}
				require.True(t, entry.Stake.Amount.Sub(expected).Abs().LTE(math.OneInt()), "chain %d: got %s, expected %s", i, entry.Stake.Amount, expected)
			}
			require.Len(t, corrections[0].RemovedChains, removed)
			require.Len(t, after, 3-removed)
			require.True(t, ts.providerRecordedStake(provider).LTE(selfDelegation))

			if removed == 3 {
				_, err := ts.Keepers.Epochstorage.GetMetadata(ts.Ctx, provider)
				require.Error(t, err)
			} else {
				metadata, err := ts.Keepers.Epochstorage.GetMetadata(ts.Ctx, provider)
				require.NoError(t, err)
				require.Len(t, metadata.Chains, 3-removed)
			}

			// nothing is left to correct
			corrections, failed = ts.Keepers.Pairing.ReconcileProvidersStake(ts.Ctx)
			require.Empty(t, corrections)
			require.Empty(t, failed)
		})
	}
}

// TestReconcileProvidersStake_HugeRecordedStake verifies that recorded stake of any size is corrected
func TestReconcileProvidersStake_HugeRecordedStake(t *testing.T) {
	ts := newTester(t)
	SetupForSingleProviderTests(ts, 1, 3, 0)
	_, provider := ts.GetAccount(common.PROVIDER, 0)
	selfDelegation := ts.providerSelfDelegation(provider)

	// stakes close to the largest value a stake can hold. together they do not fit in such a value
	huge := math.NewIntFromBigInt(new(big.Int).Lsh(big.NewInt(1), 255))
	ts.setStake(provider, SpecName(0), huge)
	ts.setStake(provider, SpecName(1), huge.SubRaw(1))
	ts.setStake(provider, SpecName(2), huge.QuoRaw(2))

	corrections, failed := ts.Keepers.Pairing.ReconcileProvidersStake(ts.Ctx)
	require.Empty(t, failed)
	require.Len(t, corrections, 1)
	require.Greater(t, corrections[0].RecordedStake.BitLen(), 256)
	require.Empty(t, corrections[0].RemovedChains)

	ts.requireStakeBacked(provider)
	after := ts.providerEntries(provider)
	require.InDelta(t, selfDelegation.Int64()*2/5, after[SpecName(0)].Stake.Amount.Int64(), 1)
	require.InDelta(t, selfDelegation.Int64()*2/5, after[SpecName(1)].Stake.Amount.Int64(), 1)
	require.InDelta(t, selfDelegation.Int64()/5, after[SpecName(2)].Stake.Amount.Int64(), 1)
}

// TestReconcileProvidersStake_InconsistentProvider_LeftUnchanged verifies that a provider whose state
// cannot be corrected safely is left exactly as it was and reported as a failure, and that it does
// not prevent the correction of the other providers
func TestReconcileProvidersStake_InconsistentProvider_LeftUnchanged(t *testing.T) {
	tests := []struct {
		name string
		// corrupt makes the first provider's state inconsistent
		corrupt func(ts *tester, provider string)
	}{
		{"no metadata", func(ts *tester, provider string) {
			require.NoError(ts.T, ts.Keepers.Epochstorage.RemoveMetadata(ts.Ctx, provider))
		}},
		{"metadata misses a chain", func(ts *tester, provider string) {
			metadata, err := ts.Keepers.Epochstorage.GetMetadata(ts.Ctx, provider)
			require.NoError(ts.T, err)
			metadata.Chains = metadata.Chains[1:]
			ts.Keepers.Epochstorage.SetMetadata(ts.Ctx, metadata)
		}},
		{"metadata lists another chain", func(ts *tester, provider string) {
			metadata, err := ts.Keepers.Epochstorage.GetMetadata(ts.Ctx, provider)
			require.NoError(ts.T, err)
			metadata.Chains[0] = "NOT_STAKED"
			ts.Keepers.Epochstorage.SetMetadata(ts.Ctx, metadata)
		}},
		{"stake entry of another vault", func(ts *tester, provider string) {
			entry, found := ts.Keepers.Epochstorage.GetStakeEntryCurrent(ts.Ctx, SpecName(0), provider)
			require.True(ts.T, found)
			stranger, _ := ts.AddAccount("stranger", 0, testBalance)
			entry.Vault = stranger.Addr.String()
			ts.Keepers.Epochstorage.SetStakeEntryCurrent(ts.Ctx, entry)
		}},
		{"stake in another denom", func(ts *tester, provider string) {
			entry, found := ts.Keepers.Epochstorage.GetStakeEntryCurrent(ts.Ctx, SpecName(0), provider)
			require.True(ts.T, found)
			entry.Stake = sdk.NewCoin("uother", entry.Stake.Amount)
			ts.Keepers.Epochstorage.SetStakeEntryCurrent(ts.Ctx, entry)
		}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ts := newTester(t)
			SetupForSingleProviderTests(ts, 2, 3, 0)
			_, inconsistent := ts.GetAccount(common.PROVIDER, 0)
			_, consistent := ts.GetAccount(common.PROVIDER, 1)

			// both providers have unbacked stake
			ts.addUnbackedStake(inconsistent, SpecName(1), math.NewInt(50*testStake))
			ts.addUnbackedStake(consistent, SpecName(1), math.NewInt(50*testStake))
			tt.corrupt(ts, inconsistent)

			allBefore := ts.Keepers.Epochstorage.GetAllStakeEntriesCurrent(ts.Ctx)
			before := []epochstoragetypes.StakeEntry{}
			for _, entry := range allBefore {
				if entry.Address == inconsistent {
					before = append(before, entry)
				}
			}
			require.Len(t, before, 3)

			corrections, failed := ts.Keepers.Pairing.ReconcileProvidersStake(ts.Ctx)
			require.Len(t, failed, 1)
			require.Equal(t, inconsistent, failed[0].Provider)
			require.NotEmpty(t, failed[0].Reason)
			require.Len(t, corrections, 1)
			require.Equal(t, consistent, corrections[0].Provider)
			ts.requireStakeBacked(consistent)

			after := []epochstoragetypes.StakeEntry{}
			for _, entry := range ts.Keepers.Epochstorage.GetAllStakeEntriesCurrent(ts.Ctx) {
				if entry.Address == inconsistent {
					after = append(after, entry)
				}
			}
			require.Equal(t, before, after)
			require.Len(t, ts.reconcileEvents(), 1)
		})
	}
}

// TestReconcileProvidersStake_SeveralProviders verifies a run over a mix of providers: the ones
// with unbacked stake are all corrected in one run, and the others are not touched
func TestReconcileProvidersStake_SeveralProviders(t *testing.T) {
	ts := newTester(t)
	providersCount := 6
	chains := 4
	SetupForSingleProviderTests(ts, providersCount, chains, 0)

	untouched := map[string]map[string]epochstoragetypes.StakeEntry{}
	unbacked := []string{}
	for i := 0; i < providersCount; i++ {
		_, provider := ts.GetAccount(common.PROVIDER, i)
		if i%2 == 0 {
			ts.addUnbackedStake(provider, SpecName(i%chains), math.NewInt(int64(i+1)*testStake))
			unbacked = append(unbacked, provider)
		} else {
			untouched[provider] = ts.providerEntries(provider)
		}
	}

	corrections, failed := ts.Keepers.Pairing.ReconcileProvidersStake(ts.Ctx)
	require.Empty(t, failed)
	require.Len(t, corrections, len(unbacked))
	corrected := []string{}
	for _, correction := range corrections {
		corrected = append(corrected, correction.Provider)
		require.Empty(t, correction.RemovedChains)
		require.Equal(t, int64(chains)*testStake, correction.SelfDelegation.Int64())
	}
	require.ElementsMatch(t, unbacked, corrected)

	for i := 0; i < providersCount; i++ {
		_, provider := ts.GetAccount(common.PROVIDER, i)
		ts.requireStakeBacked(provider)
		if entries, ok := untouched[provider]; ok {
			require.Equal(t, entries, ts.providerEntries(provider))
		}
		for _, entry := range ts.providerEntries(provider) {
			require.False(t, entry.IsFrozen())
		}
	}
	require.Len(t, ts.reconcileEvents(), len(unbacked))
}
