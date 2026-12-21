package keeper_test

import (
	"fmt"
	"testing"

	"cosmossdk.io/math"
	sdk "github.com/cosmos/cosmos-sdk/types"
	"github.com/lavanet/lava/v5/testutil/common"
	"github.com/lavanet/lava/v5/utils"
	epochstoragetypes "github.com/lavanet/lava/v5/x/epochstorage/types"
	pairingtypes "github.com/lavanet/lava/v5/x/pairing/types"
	"github.com/stretchr/testify/require"
)

// eventsOf returns the attributes of every event of the given lava event name in the context
func eventsOf(ctx sdk.Context, name string) []map[string]string {
	found := []map[string]string{}
	for _, event := range ctx.EventManager().Events() {
		if event.Type != utils.EventPrefix+name {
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

// entriesOf returns the current stake entries of a provider, in store order
func (ts *tester) entriesOf(provider string) []epochstoragetypes.StakeEntry {
	entries := []epochstoragetypes.StakeEntry{}
	for _, entry := range ts.Keepers.Epochstorage.GetAllStakeEntriesCurrent(ts.Ctx) {
		if entry.Address == provider {
			entries = append(entries, entry)
		}
	}
	return entries
}

// TestReconcileProvidersStake_DuplicateChainInMetadata_LeftUnchanged verifies that a provider whose
// metadata lists a chain twice, so that another staked chain goes unlisted while the counts match,
// is skipped with a failure and left as it was, while the other providers are still corrected
func TestReconcileProvidersStake_DuplicateChainInMetadata_LeftUnchanged(t *testing.T) {
	ts := newTester(t)
	SetupForSingleProviderTests(ts, 2, 2, 0)
	_, broken := ts.GetAccount(common.PROVIDER, 0)
	_, other := ts.GetAccount(common.PROVIDER, 1)
	ts.AdvanceEpoch()

	// both providers carry unbacked stake
	ts.addUnbackedStake(broken, SpecName(0), math.NewInt(10*testStake))
	ts.addUnbackedStake(other, SpecName(1), math.NewInt(10*testStake))

	// the broken provider's metadata lists chain 0 twice and chain 1 not at all
	metadata, err := ts.Keepers.Epochstorage.GetMetadata(ts.Ctx, broken)
	require.NoError(t, err)
	require.Len(t, metadata.Chains, 2)
	metadata.Chains = []string{SpecName(0), SpecName(0)}
	ts.Keepers.Epochstorage.SetMetadata(ts.Ctx, metadata)

	before := ts.entriesOf(broken)
	require.Len(t, before, 2)

	ts.Ctx = ts.Ctx.WithEventManager(sdk.NewEventManager())
	corrections, failures := ts.Keepers.Pairing.ReconcileProvidersStake(ts.Ctx)

	require.Len(t, failures, 1)
	require.Equal(t, broken, failures[0].Provider)
	require.Contains(t, failures[0].Reason, "more than once")
	require.Equal(t, before, ts.entriesOf(broken), "the provider must be left exactly as it was")

	require.Len(t, corrections, 1)
	require.Equal(t, other, corrections[0].Provider)
	ts.requireStakeBacked(other)

	failed := eventsOf(ts.Ctx, pairingtypes.ProviderStakeReconcileFailedEventName)
	require.Len(t, failed, 1)
	require.Equal(t, broken, failed[0]["provider"])
	require.Contains(t, failed[0]["reason"], "more than once")
}

// failingEpochstorage stands in for the epochstorage keeper and fails on purpose when a chosen
// stake entry is written
type failingEpochstorage struct {
	pairingtypes.EpochstorageKeeper
	failOnProvider string
	failOnChain    string
}

func (f failingEpochstorage) SetStakeEntryCurrent(ctx sdk.Context, entry epochstoragetypes.StakeEntry) {
	if entry.Address == f.failOnProvider && entry.Chain == f.failOnChain {
		panic(fmt.Sprintf("store failure on chain %s", entry.Chain))
	}
	f.EpochstorageKeeper.SetStakeEntryCurrent(ctx, entry)
}

// TestReconcileProvidersStake_FailureMidCorrection_LeftUnchanged verifies that an unexpected failure
// in the middle of a provider's correction, after some of its entries were already rewritten, leaves
// the provider exactly as it was, is reported with its cause, and does not stop the other providers
func TestReconcileProvidersStake_FailureMidCorrection_LeftUnchanged(t *testing.T) {
	ts := newTester(t)
	SetupForSingleProviderTests(ts, 2, 3, 0)
	_, broken := ts.GetAccount(common.PROVIDER, 0)
	_, other := ts.GetAccount(common.PROVIDER, 1)
	ts.AdvanceEpoch()

	// the broken provider carries unbacked stake on every chain, so every entry is rewritten in store
	// order: the write of the second chain fails after the first was already written
	for i := 0; i < 3; i++ {
		ts.addUnbackedStake(broken, SpecName(i), math.NewInt(10*testStake))
	}
	ts.addUnbackedStake(other, SpecName(2), math.NewInt(10*testStake))

	before := ts.entriesOf(broken)
	require.Len(t, before, 3)
	recordedBefore := ts.providerRecordedStake(broken)

	keeper := ts.Keepers.Pairing.WithEpochStorageKeeper(failingEpochstorage{
		EpochstorageKeeper: &ts.Keepers.Epochstorage,
		failOnProvider:     broken,
		failOnChain:        before[1].Chain,
	})

	ts.Ctx = ts.Ctx.WithEventManager(sdk.NewEventManager())
	corrections, failures := keeper.ReconcileProvidersStake(ts.Ctx)

	require.Len(t, failures, 1)
	require.Equal(t, broken, failures[0].Provider)
	require.Contains(t, failures[0].Reason, "unexpected failure")
	require.Contains(t, failures[0].Reason, "store failure on chain "+before[1].Chain)

	// nothing of the partial correction reached the state
	require.Equal(t, before, ts.entriesOf(broken))
	require.Equal(t, recordedBefore.String(), ts.providerRecordedStake(broken).String())

	// the other provider was still corrected
	require.Len(t, corrections, 1)
	require.Equal(t, other, corrections[0].Provider)
	ts.requireStakeBacked(other)

	failed := eventsOf(ts.Ctx, pairingtypes.ProviderStakeReconcileFailedEventName)
	require.Len(t, failed, 1)
	require.Equal(t, broken, failed[0]["provider"])
	require.Contains(t, failed[0]["reason"], "store failure")

	reconciled := eventsOf(ts.Ctx, pairingtypes.ProviderStakeReconciledEventName)
	require.Len(t, reconciled, 1)
	require.Equal(t, other, reconciled[0]["provider"])
}

// TestReconcileProvidersStake_RemovedChainsNamed verifies that the reconciled event names the chains
// whose stake entry was removed
func TestReconcileProvidersStake_RemovedChainsNamed(t *testing.T) {
	ts := newTester(t)
	SetupForSingleProviderTests(ts, 1, 3, 0)
	_, provider := ts.GetAccount(common.PROVIDER, 0)
	ts.AdvanceEpoch()

	// two entries without a positive stake are removed, the third is kept
	ts.setStake(provider, SpecName(0), math.ZeroInt())
	ts.setStake(provider, SpecName(2), math.ZeroInt())

	ts.Ctx = ts.Ctx.WithEventManager(sdk.NewEventManager())
	corrections, failures := ts.Keepers.Pairing.ReconcileProvidersStake(ts.Ctx)
	require.Empty(t, failures)
	require.Len(t, corrections, 1)
	require.ElementsMatch(t, []string{SpecName(0), SpecName(2)}, corrections[0].RemovedChains)

	reconciled := eventsOf(ts.Ctx, pairingtypes.ProviderStakeReconciledEventName)
	require.Len(t, reconciled, 1)
	require.Equal(t, SpecName(0)+","+SpecName(2), reconciled[0]["removed_chains"])
	require.Equal(t, "2", reconciled[0]["removed_count"])
}
