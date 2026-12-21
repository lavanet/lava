package keeper_test

import (
	"testing"
	"time"

	"cosmossdk.io/math"
	"github.com/lavanet/lava/v5/testutil/common"
	"github.com/lavanet/lava/v5/x/pairing/keeper"
	pairingtypes "github.com/lavanet/lava/v5/x/pairing/types"
	"github.com/stretchr/testify/require"
)

type stakeMove struct {
	src, dst string
	amount   int64
}

// bulkMoveStake sends several stake moves as one transaction, the way the distribute-provider-stake
// CLI command does: the messages run in order on one branch of the state, and the branch is written
// only if every message succeeds. The error of the first failing message is returned.
func (ts *tester) bulkMoveStake(creator string, moves []stakeMove) error {
	return ts.inTx(func() error {
		for _, move := range moves {
			if _, err := ts.TxPairingMoveStake(creator, move.src, move.dst, move.amount); err != nil {
				return err
			}
		}
		return nil
	})
}

// TestMoveStake_Bulk_SameChainInside_RejectsWholeTx verifies the bulk (distribute) path: one
// same-chain move inside a batch of legal moves fails the whole transaction, a legal batch may name
// a chain twice, and a batch counts as one move for the 24 hour rate limit
func TestMoveStake_Bulk_SameChainInside_RejectsWholeTx(t *testing.T) {
	ts := newTester(t)
	SetupForSingleProviderTests(ts, 1, 4, 0)
	acc, provider := ts.GetAccount(common.PROVIDER, 0)
	vault := acc.GetVaultAddr()
	ts.AdvanceEpoch()
	before := ts.providerEntries(provider)

	// (a) three legal moves and one same-chain move: nothing is written
	for _, signer := range []string{provider, vault} {
		err := ts.bulkMoveStake(signer, []stakeMove{
			{SpecName(0), SpecName(1), testStake / 4},
			{SpecName(1), SpecName(2), testStake / 4},
			{SpecName(2), SpecName(3), testStake / 4},
			{SpecName(3), SpecName(3), testStake / 4},
		})
		require.ErrorIs(t, err, pairingtypes.MoveStakeSameChainError)
		require.Equal(t, before, ts.providerEntries(provider))
		ts.requireStakeBacked(provider)

		// the rejected batch did not consume the rate limit
		metadata, err := ts.Keepers.Epochstorage.GetMetadata(ts.Ctx, provider)
		require.NoError(t, err)
		require.Zero(t, metadata.LastStakeMove)
	}

	// (b) a legal batch where the same chain is the destination twice, and a source later
	err := ts.bulkMoveStake(vault, []stakeMove{
		{SpecName(0), SpecName(1), testStake / 4},
		{SpecName(2), SpecName(1), testStake / 4},
		{SpecName(1), SpecName(3), testStake / 2},
	})
	require.NoError(t, err)
	ts.requireStakeBacked(provider)
	after := ts.providerEntries(provider)
	require.Equal(t, testStake-testStake/4, after[SpecName(0)].Stake.Amount.Int64())
	require.Equal(t, testStake, after[SpecName(1)].Stake.Amount.Int64())
	require.Equal(t, testStake-testStake/4, after[SpecName(2)].Stake.Amount.Int64())
	require.Equal(t, testStake+testStake/2, after[SpecName(3)].Stake.Amount.Int64())

	// (c) the batch was recorded once, and a second batch one second later is refused as a whole
	metadata, err := ts.Keepers.Epochstorage.GetMetadata(ts.Ctx, provider)
	require.NoError(t, err)
	require.Equal(t, uint64(ts.Ctx.BlockTime().UTC().Unix()), metadata.LastStakeMove)

	ts.AdvanceBlock(time.Second)
	err = ts.bulkMoveStake(provider, []stakeMove{
		{SpecName(3), SpecName(0), testStake / 4},
		{SpecName(3), SpecName(2), testStake / 4},
	})
	require.Error(t, err)
	require.Equal(t, after, ts.providerEntries(provider))

	// 24 hours later a batch is allowed again
	ts.AdvanceTimeHours(keeper.STAKE_MOVE_WINDOW)
	err = ts.bulkMoveStake(provider, []stakeMove{
		{SpecName(3), SpecName(0), testStake / 4},
		{SpecName(3), SpecName(2), testStake / 4},
	})
	require.NoError(t, err)
	ts.requireStakeBacked(provider)
}

// TestMoveStake_RateLimit_Boundary verifies the edges of the 24 hour window: a move one second
// before the window closes is refused, a move exactly at the window is allowed
func TestMoveStake_RateLimit_Boundary(t *testing.T) {
	ts := newTester(t)
	SetupForSingleProviderTests(ts, 1, 2, 0)
	acc, provider := ts.GetAccount(common.PROVIDER, 0)
	vault := acc.GetVaultAddr()
	ts.AdvanceEpoch()

	_, err := ts.TxPairingMoveStake(provider, SpecName(0), SpecName(1), testStake/10)
	require.NoError(t, err)
	firstMove := ts.Ctx.BlockTime()

	// one second before the window closes, with a block at that exact time
	ts.AdvanceBlock(keeper.STAKE_MOVE_WINDOW - time.Second)
	require.Equal(t, firstMove.Add(keeper.STAKE_MOVE_WINDOW-time.Second).Unix(), ts.Ctx.BlockTime().Unix())
	before := ts.providerEntries(provider)
	_, err = ts.TxPairingMoveStake(vault, SpecName(1), SpecName(0), testStake/20)
	require.Error(t, err)
	require.Equal(t, before, ts.providerEntries(provider))

	// exactly at the window
	ts.AdvanceBlock(time.Second)
	require.Equal(t, firstMove.Add(keeper.STAKE_MOVE_WINDOW).Unix(), ts.Ctx.BlockTime().Unix())
	_, err = ts.TxPairingMoveStake(vault, SpecName(1), SpecName(0), testStake/20)
	require.NoError(t, err)
	ts.requireStakeBacked(provider)
}

// TestMoveStake_MetadataRemovedMidway_Rejected verifies that a provider whose metadata disappears
// is refused, and not treated as a fresh provider with no rate limit
func TestMoveStake_MetadataRemovedMidway_Rejected(t *testing.T) {
	ts := newTester(t)
	SetupForSingleProviderTests(ts, 1, 2, 0)
	acc, provider := ts.GetAccount(common.PROVIDER, 0)
	vault := acc.GetVaultAddr()
	ts.AdvanceEpoch()

	_, err := ts.TxPairingMoveStake(provider, SpecName(0), SpecName(1), testStake/10)
	require.NoError(t, err)
	ts.requireStakeBacked(provider)
	before := ts.providerEntries(provider)

	require.NoError(t, ts.Keepers.Epochstorage.RemoveMetadata(ts.Ctx, provider))
	ts.AdvanceTimeHours(2 * keeper.STAKE_MOVE_WINDOW)

	for _, signer := range []string{provider, vault} {
		_, err = ts.TxPairingMoveStake(signer, SpecName(1), SpecName(0), testStake/20)
		require.Error(t, err)
		require.Equal(t, before, ts.providerEntries(provider))
	}
	require.Equal(t, before[SpecName(0)].Stake.Amount.Add(before[SpecName(1)].Stake.Amount).String(), ts.providerRecordedStake(provider).String())
	require.Equal(t, math.NewInt(2*testStake).String(), ts.providerRecordedStake(provider).String())
}
