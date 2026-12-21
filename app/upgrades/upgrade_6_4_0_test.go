package upgrades

import (
	"fmt"
	"math/big"
	"testing"

	"cosmossdk.io/math"
	"github.com/cosmos/cosmos-sdk/baseapp"
	sdk "github.com/cosmos/cosmos-sdk/types"
	"github.com/cosmos/cosmos-sdk/types/module"
	moduletestutil "github.com/cosmos/cosmos-sdk/types/module/testutil"
	upgradetypes "github.com/cosmos/cosmos-sdk/x/upgrade/types"
	"github.com/lavanet/lava/v5/app/keepers"
	"github.com/lavanet/lava/v5/testutil/common"
	"github.com/lavanet/lava/v5/utils"
	epochstoragetypes "github.com/lavanet/lava/v5/x/epochstorage/types"
	pairingkeeper "github.com/lavanet/lava/v5/x/pairing/keeper"
	pairingtypes "github.com/lavanet/lava/v5/x/pairing/types"
	spectypes "github.com/lavanet/lava/v5/x/spec/types"
	"github.com/stretchr/testify/require"
)

const (
	stakeReconciliationTestStake   int64 = 100000
	stakeReconciliationTestBalance int64 = 100000000
)

// newStakeReconciliationTester returns a chain with one validator, the given number of specs, and
// the given number of providers, each staked on all the specs
func newStakeReconciliationTester(t *testing.T, providers, specs int) (*common.Tester, []spectypes.Spec) {
	ts := common.NewTester(t)

	validator, _ := ts.AddAccount(common.VALIDATOR, 0, stakeReconciliationTestBalance)
	ts.TxCreateValidator(validator, math.NewInt(stakeReconciliationTestBalance))

	chainSpecs := []spectypes.Spec{}
	for i := 0; i < specs; i++ {
		spec := common.CreateMockSpec()
		spec.Index = fmt.Sprintf("spec%d", i)
		spec.Name = spec.Index
		ts.AddSpec(spec.Index, spec)
		chainSpecs = append(chainSpecs, spec)
	}

	for i := 0; i < providers; i++ {
		acc, provider := ts.AddAccount(common.PROVIDER, i, stakeReconciliationTestBalance)
		for _, spec := range chainSpecs {
			require.NoError(t, ts.StakeProvider(acc.GetVaultAddr(), provider, spec, stakeReconciliationTestStake))
		}
	}
	ts.AdvanceEpoch()

	return ts, chainSpecs
}

func providerStakeEntries(ts *common.Tester, provider string) []epochstoragetypes.StakeEntry {
	entries := []epochstoragetypes.StakeEntry{}
	for _, entry := range ts.Keepers.Epochstorage.GetAllStakeEntriesCurrent(ts.Ctx) {
		if entry.Address == provider {
			entries = append(entries, entry)
		}
	}
	return entries
}

func providerRecordedStake(ts *common.Tester, provider string) math.Int {
	total := math.ZeroInt()
	for _, entry := range providerStakeEntries(ts, provider) {
		total = total.Add(entry.Stake.Amount)
	}
	return total
}

func runUpgrade_6_4_0(t *testing.T, ts *common.Tester) {
	encCfg := moduletestutil.MakeTestEncodingConfig()
	configurator := module.NewConfigurator(encCfg.Codec, baseapp.NewMsgServiceRouter(), baseapp.NewGRPCQueryRouter())
	handler := Upgrade_6_4_0.CreateUpgradeHandler(module.NewManager(), configurator, nil, &keepers.LavaKeepers{PairingKeeper: ts.Keepers.Pairing})
	_, err := handler(ts.Ctx, upgradetypes.Plan{Name: Upgrade_6_4_0.UpgradeName}, module.VersionMap{})
	require.NoError(t, err)
}

func TestUpgrade_6_4_0_Name(t *testing.T) {
	require.Equal(t, "v6.4.0", Upgrade_6_4_0.UpgradeName)
	require.Empty(t, Upgrade_6_4_0.StoreUpgrades.Added)
	require.Empty(t, Upgrade_6_4_0.StoreUpgrades.Deleted)
	require.Empty(t, Upgrade_6_4_0.StoreUpgrades.Renamed)
}

// TestUpgrade_6_4_0_ReconcilesProvidersStake runs the upgrade handler on a chain where one provider
// has stake entries that add up to more than its self delegation
func TestUpgrade_6_4_0_ReconcilesProvidersStake(t *testing.T) {
	ts, specs := newStakeReconciliationTester(t, 3, 3)
	acc, provider := ts.GetAccount(common.PROVIDER, 0)

	// record stake on two of the provider's chains without bonding tokens for it
	for i, unbacked := range []int64{500 * stakeReconciliationTestStake, 30 * stakeReconciliationTestStake} {
		entry, found := ts.Keepers.Epochstorage.GetStakeEntryCurrent(ts.Ctx, specs[i].Index, provider)
		require.True(t, found)
		entry.Stake = entry.Stake.AddAmount(math.NewInt(unbacked))
		ts.Keepers.Epochstorage.SetStakeEntryCurrent(ts.Ctx, entry)
	}
	recorded := providerRecordedStake(ts, provider)
	require.Equal(t, 533*stakeReconciliationTestStake, recorded.Int64())

	delegation, found := ts.Keepers.Dualstaking.GetDelegation(ts.Ctx, provider, acc.GetVaultAddr())
	require.True(t, found)
	selfDelegation := delegation.Amount.Amount
	require.Equal(t, 3*stakeReconciliationTestStake, selfDelegation.Int64())

	others := map[string][]epochstoragetypes.StakeEntry{}
	for i := 1; i < 3; i++ {
		_, other := ts.GetAccount(common.PROVIDER, i)
		others[other] = providerStakeEntries(ts, other)
	}

	runUpgrade_6_4_0(t, ts)

	// the provider's stake entries add up to its self delegation, in the proportions they had
	require.Equal(t, selfDelegation.String(), providerRecordedStake(ts, provider).String())
	entries := providerStakeEntries(ts, provider)
	require.Len(t, entries, 3)
	expected := map[string]int64{
		specs[0].Index: 3 * stakeReconciliationTestStake * 501 / 533,
		specs[1].Index: 3 * stakeReconciliationTestStake * 31 / 533,
		specs[2].Index: 3 * stakeReconciliationTestStake * 1 / 533,
	}
	for _, entry := range entries {
		require.InDelta(t, expected[entry.Chain], entry.Stake.Amount.Int64(), 1, "chain %s", entry.Chain)
	}

	// the other providers are as they were
	for other, before := range others {
		require.Equal(t, before, providerStakeEntries(ts, other))
	}

	// the upgrade can run on the corrected state again without changing it
	runUpgrade_6_4_0(t, ts)
	require.Equal(t, entries, providerStakeEntries(ts, provider))
}

// TestUpgrade_6_4_0_NothingToReconcile runs the upgrade handler on a chain where the stake entries
// of all the providers add up to their self delegations
func TestUpgrade_6_4_0_NothingToReconcile(t *testing.T) {
	ts, _ := newStakeReconciliationTester(t, 3, 2)
	before := ts.Keepers.Epochstorage.GetAllStakeEntriesCurrent(ts.Ctx)
	require.Len(t, before, 6)

	runUpgrade_6_4_0(t, ts)
	require.Equal(t, before, ts.Keepers.Epochstorage.GetAllStakeEntriesCurrent(ts.Ctx))
}

// TestUpgrade_6_4_0_NoProviders runs the upgrade handler on a chain without providers
func TestUpgrade_6_4_0_NoProviders(t *testing.T) {
	ts := common.NewTester(t)
	runUpgrade_6_4_0(t, ts)
	require.Empty(t, ts.Keepers.Epochstorage.GetAllStakeEntriesCurrent(ts.Ctx))
}

type fakeStakeReconciler struct {
	corrections []pairingkeeper.ProviderStakeCorrection
	failures    []pairingkeeper.ProviderStakeFailure
}

func (f fakeStakeReconciler) ReconcileProvidersStake(_ sdk.Context) ([]pairingkeeper.ProviderStakeCorrection, []pairingkeeper.ProviderStakeFailure) {
	return f.corrections, f.failures
}

// eventAttributes returns the attributes of the events with the given type in the context's event manager
func eventAttributes(ctx sdk.Context, eventType string) []map[string]string {
	found := []map[string]string{}
	for _, event := range ctx.EventManager().Events() {
		if event.Type != eventType {
			continue
		}
		attrs := map[string]string{}
		for _, attr := range event.Attributes {
			attrs[attr.Key] = attr.Value
		}
		found = append(found, attrs)
	}
	return found
}

// TestReconcileProvidersStake_ReportsOutcome verifies the upgrade reports what the reconciliation
// did, and that providers the reconciliation could not correct do not fail the upgrade
func TestReconcileProvidersStake_ReportsOutcome(t *testing.T) {
	ts := common.NewTester(t)
	correction := pairingkeeper.ProviderStakeCorrection{
		Provider:       "provider",
		Vault:          "vault",
		Chains:         2,
		RemovedChains:  []string{"spec1"},
		RecordedStake:  big.NewInt(1000),
		SelfDelegation: math.NewInt(10),
	}

	tests := []struct {
		name       string
		reconciler fakeStakeReconciler
	}{
		{"nothing to correct", fakeStakeReconciler{}},
		{"corrections", fakeStakeReconciler{corrections: []pairingkeeper.ProviderStakeCorrection{correction, correction}}},
		{"failures", fakeStakeReconciler{failures: []pairingkeeper.ProviderStakeFailure{{Provider: "p1", Reason: "r1"}, {Provider: "p2", Reason: "r2"}, {Provider: "p3", Reason: "r3"}}}},
		{"corrections and failures", fakeStakeReconciler{corrections: []pairingkeeper.ProviderStakeCorrection{correction}, failures: []pairingkeeper.ProviderStakeFailure{{Provider: "p1", Reason: "r1"}}}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ctx := ts.Ctx.WithEventManager(sdk.NewEventManager())
			corrected, failed := reconcileProvidersStake(ctx, tt.reconciler)
			require.Equal(t, len(tt.reconciler.corrections), corrected)
			require.Equal(t, len(tt.reconciler.failures), failed)

			// the outcome is emitted once, with both counts, so it can be read from the upgrade block
			done := eventAttributes(ctx, utils.EventPrefix+pairingtypes.ProviderStakeReconciliationDoneEventName)
			require.Len(t, done, 1)
			require.Equal(t, fmt.Sprint(corrected), done[0]["corrected"])
			require.Equal(t, fmt.Sprint(failed), done[0]["failed"])
		})
	}
}
