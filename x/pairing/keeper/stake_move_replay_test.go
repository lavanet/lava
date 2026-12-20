package keeper_test

import (
	"encoding/json"
	"os"
	"testing"

	"cosmossdk.io/math"
	"github.com/lavanet/lava/v5/testutil/common"
	pairingtypes "github.com/lavanet/lava/v5/x/pairing/types"
	"github.com/stretchr/testify/require"
)

// mainnetSameChainMoves is the record of the 48 same-chain stake moves of 17 December 2026 on
// lava-mainnet-1, in block order. They were all executed by v6.3.1.
type mainnetSameChainMoves struct {
	Vault    string `json:"vault"`
	Provider string `json:"provider"`
	Moves    []struct {
		Height      int64  `json:"height"`
		Time        string `json:"time"`
		TxHash      string `json:"txhash"`
		Code        int    `json:"code"`
		SrcChain    string `json:"src_chain"`
		DstChain    string `json:"dst_chain"`
		AmountUlava int64  `json:"amount_ulava"`
	} `json:"moves"`
}

const (
	mainnetReplayStakePerChain int64 = 5_000_000_000      // 5,000 LAVA, what the provider staked on each chain
	mainnetReplayRecordedStake int64 = 27_558_100_000_000 // 27,558,100 LAVA, what v6.3.1 recorded afterwards
)

func loadMainnetSameChainMoves(t *testing.T) mainnetSameChainMoves {
	data, err := os.ReadFile("testdata/mainnet_same_chain_moves_2026-12-17.json")
	require.NoError(t, err)
	var moves mainnetSameChainMoves
	require.NoError(t, json.Unmarshal(data, &moves))
	require.Len(t, moves.Moves, 48)
	for _, move := range moves.Moves {
		require.Equal(t, move.SrcChain, move.DstChain, "every recorded move is a same-chain move")
		require.Zero(t, move.Code, "every recorded move was executed on mainnet")
	}
	return moves
}

// mainnetReplayChains are the chains the provider staked on, in the order it staked them
var mainnetReplayChains = []string{"XRP", "XRPT", "SOLANA", "LAVA", "OPTM"}

// TestMoveStake_MainnetReplay_2026_12_17 replays the 48 same-chain stake moves of 17 December 2026,
// signed by the vault exactly as on mainnet, and verifies that every one of them is now rejected
// and that the provider's recorded stake stays what it really staked
func TestMoveStake_MainnetReplay_2026_12_17(t *testing.T) {
	moves := loadMainnetSameChainMoves(t)

	ts := newTester(t)
	for _, chain := range mainnetReplayChains {
		spec := ts.spec
		spec.Index = chain
		ts.AddSpec(spec.Index, spec)
	}
	acc, provider := ts.AddAccount(common.PROVIDER, 0, 10*mainnetReplayStakePerChain)
	vault := acc.GetVaultAddr()
	require.NotEqual(t, provider, vault)
	for _, chain := range mainnetReplayChains {
		require.NoError(t, ts.StakeProvider(vault, provider, ts.Spec(chain), mainnetReplayStakePerChain))
	}
	ts.AdvanceEpoch()

	before := ts.providerEntries(provider)
	require.Len(t, before, len(mainnetReplayChains))
	staked := math.NewInt(mainnetReplayStakePerChain * int64(len(mainnetReplayChains)))
	require.Equal(t, staked.String(), ts.providerRecordedStake(provider).String())
	ts.requireStakeBacked(provider)

	for i, move := range moves.Moves {
		_, err := ts.TxPairingMoveStake(vault, move.SrcChain, move.DstChain, move.AmountUlava)
		require.ErrorIs(t, err, pairingtypes.MoveStakeSameChainError, "move %d (%s, block %d) must be rejected", i, move.TxHash, move.Height)
		require.Equal(t, before, ts.providerEntries(provider), "move %d must not touch the stake entries", i)
		ts.requireStakeBacked(provider)

		// the moves of one chain were sent over several blocks; the rejection must not depend on timing
		if i%7 == 6 {
			ts.AdvanceBlock()
		}
	}

	require.Equal(t, staked.String(), ts.providerRecordedStake(provider).String())
	require.NotEqual(t, math.NewInt(mainnetReplayRecordedStake).String(), ts.providerRecordedStake(provider).String())
	require.Equal(t, before, ts.providerEntries(provider))

	// the rate limit never recorded a move, because no move was accepted
	metadata, err := ts.Keepers.Epochstorage.GetMetadata(ts.Ctx, provider)
	require.NoError(t, err)
	require.Zero(t, metadata.LastStakeMove)
}

// v631MoveProviderStake is the stake move of v6.3.1 reduced to its arithmetic on the recorded
// stakes: the source and the destination entries are read as two separate copies, the amount is
// subtracted from one and added to the other, and both copies are written, the destination last.
// It is kept here only to document what the replayed moves did on mainnet.
func v631MoveProviderStake(stakes map[string]int64, src, dst string, amount int64) {
	srcEntry := stakes[src]
	dstEntry := stakes[dst]
	srcEntry -= amount
	dstEntry += amount
	stakes[src] = srcEntry
	stakes[dst] = dstEntry
}

// TestMoveStake_MainnetReplay_2026_12_17_OldArithmetic documents the bug: the arithmetic of v6.3.1
// applied to the same 48 moves, with the 24,500 LAVA the provider then unbonded, records 27,558,100 LAVA
// against 500 LAVA of real stake
func TestMoveStake_MainnetReplay_2026_12_17_OldArithmetic(t *testing.T) {
	moves := loadMainnetSameChainMoves(t)

	stakes := map[string]int64{}
	for _, chain := range mainnetReplayChains {
		stakes[chain] = mainnetReplayStakePerChain
	}
	for _, move := range moves.Moves {
		v631MoveProviderStake(stakes, move.SrcChain, move.DstChain, move.AmountUlava)
	}
	// on each chain the provider then lowered its stake by 4,900 LAVA (restaking 100), which the
	// chain recorded correctly: the tokens went to unbonding and the entry lost the same amount
	for _, chain := range mainnetReplayChains {
		stakes[chain] -= 4_900_000_000
	}

	total := int64(0)
	for _, stake := range stakes {
		total += stake
	}
	require.Equal(t, mainnetReplayRecordedStake, total)

	// the same arithmetic on two different chains conserves the total
	stakes = map[string]int64{"A": mainnetReplayStakePerChain, "B": mainnetReplayStakePerChain}
	v631MoveProviderStake(stakes, "A", "B", 4_900_000_000)
	require.Equal(t, 2*mainnetReplayStakePerChain, stakes["A"]+stakes["B"])
}
