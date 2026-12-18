package keeper_test

import (
	"testing"
	"time"

	"cosmossdk.io/math"
	sdk "github.com/cosmos/cosmos-sdk/types"
	"github.com/lavanet/lava/v5/testutil/common"
	epochstoragetypes "github.com/lavanet/lava/v5/x/epochstorage/types"
	pairingtypes "github.com/lavanet/lava/v5/x/pairing/types"
	"github.com/stretchr/testify/require"
)

// providerEntries returns all the current stake entries of a provider, keyed by chain
func (ts *tester) providerEntries(provider string) map[string]epochstoragetypes.StakeEntry {
	entries := map[string]epochstoragetypes.StakeEntry{}
	for _, entry := range ts.Keepers.Epochstorage.GetAllStakeEntriesCurrent(ts.Ctx) {
		if entry.Address == provider {
			entries[entry.Chain] = entry
		}
	}
	return entries
}

// providerRecordedStake returns the sum of the stake of all the provider's current stake entries
func (ts *tester) providerRecordedStake(provider string) math.Int {
	total := math.ZeroInt()
	for _, entry := range ts.providerEntries(provider) {
		total = total.Add(entry.Stake.Amount)
	}
	return total
}

// providerSelfDelegation returns the delegation of the provider's vault to the provider
func (ts *tester) providerSelfDelegation(provider string) math.Int {
	metadata, err := ts.Keepers.Epochstorage.GetMetadata(ts.Ctx, provider)
	require.NoError(ts.T, err)
	delegation, found := ts.Keepers.Dualstaking.GetDelegation(ts.Ctx, provider, metadata.Vault)
	if !found {
		return math.ZeroInt()
	}
	return delegation.Amount.Amount
}

// requireStakeBacked verifies that the provider's stake entries add up to its vault's delegation to it
func (ts *tester) requireStakeBacked(provider string) {
	require.Equal(ts.T, ts.providerSelfDelegation(provider).String(), ts.providerRecordedStake(provider).String(),
		"the provider's stake entries must add up to its self delegation")
}

// TestMoveStake_SameChain_Rejected verifies that stake cannot be moved from a chain to itself,
// whoever signs the move and however it is sent, and that the attempts leave the stake as it was
func TestMoveStake_SameChain_Rejected(t *testing.T) {
	ts := newTester(t)
	SetupForSingleProviderTests(ts, 1, 2, 0)
	acc, provider := ts.GetAccount(common.PROVIDER, 0)
	before := ts.providerEntries(provider)
	require.Len(t, before, 2)
	ts.requireStakeBacked(provider)

	creators := []struct {
		name    string
		creator string
	}{
		{"signed by the provider", provider},
		{"signed by the vault", acc.GetVaultAddr()},
	}
	amounts := []int64{1, testStake / 2, testStake - 1, testStake, 10 * testStake}

	for _, tt := range creators {
		t.Run(tt.name, func(t *testing.T) {
			for _, chain := range []string{SpecName(0), SpecName(1)} {
				for _, amount := range amounts {
					// through the message server, as a transaction does
					_, err := ts.TxPairingMoveStake(tt.creator, chain, chain, amount)
					require.ErrorIs(t, err, pairingtypes.MoveStakeSameChainError)

					// directly through the keeper
					err = ts.Keepers.Pairing.MoveProviderStake(ts.Ctx, tt.creator, chain, chain, common.NewCoin(ts.BondDenom(), amount))
					require.ErrorIs(t, err, pairingtypes.MoveStakeSameChainError)
				}
			}
			require.Equal(t, before, ts.providerEntries(provider))
			ts.requireStakeBacked(provider)
		})
	}

	// the rejected attempts did not count as a stake move: a valid move is still allowed
	_, err := ts.TxPairingMoveStake(provider, SpecName(0), SpecName(1), testStake/2)
	require.NoError(t, err)
	ts.requireStakeBacked(provider)
}

// TestMoveStake_InvalidAmount_Rejected verifies that only a positive amount of the staking token can be moved
func TestMoveStake_InvalidAmount_Rejected(t *testing.T) {
	ts := newTester(t)
	SetupForSingleProviderTests(ts, 1, 2, 0)
	_, provider := ts.GetAccount(common.PROVIDER, 0)
	before := ts.providerEntries(provider)

	tests := []struct {
		name   string
		amount sdk.Coin
		// statelessValid is true when only the keeper, which knows the staking token, can reject the amount
		statelessValid bool
	}{
		{"zero amount", sdk.NewCoin(ts.BondDenom(), math.ZeroInt()), false},
		{"negative amount", sdk.Coin{Denom: ts.BondDenom(), Amount: math.NewInt(-testStake / 2)}, false},
		{"large negative amount", sdk.Coin{Denom: ts.BondDenom(), Amount: math.NewInt(-1000 * testStake)}, false},
		{"missing amount", sdk.Coin{}, false},
		{"invalid denom", sdk.Coin{Denom: "!", Amount: math.NewInt(testStake / 2)}, false},
		{"other denom", sdk.NewCoin("uother", math.NewInt(testStake/2)), true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			for _, direction := range [][2]string{{SpecName(0), SpecName(1)}, {SpecName(1), SpecName(0)}} {
				msg := &pairingtypes.MsgMoveProviderStake{Creator: provider, SrcChain: direction[0], DstChain: direction[1], Amount: tt.amount}
				if tt.statelessValid {
					require.NoError(t, msg.ValidateBasic())
				} else {
					require.Error(t, msg.ValidateBasic())
				}

				// the keeper must reject it also when the stateless validation is skipped
				_, err := ts.Servers.PairingServer.MoveProviderStake(ts.GoCtx, msg)
				require.Error(t, err)
			}
			require.Equal(t, before, ts.providerEntries(provider))
			ts.requireStakeBacked(provider)
		})
	}
}

// TestMoveStake_AmountLargerThanStake_Rejected verifies a move cannot take more than the source chain's stake,
// or leave the source chain below the minimum self delegation
func TestMoveStake_AmountLargerThanStake_Rejected(t *testing.T) {
	ts := newTester(t)
	SetupForSingleProviderTests(ts, 1, 2, 0)
	_, provider := ts.GetAccount(common.PROVIDER, 0)
	before := ts.providerEntries(provider)
	minSelfDelegation := ts.Keepers.Dualstaking.MinSelfDelegation(ts.Ctx).Amount.Int64()

	for _, amount := range []int64{testStake - minSelfDelegation + 1, testStake, testStake + 1, 1000 * testStake} {
		_, err := ts.TxPairingMoveStake(provider, SpecName(0), SpecName(1), amount)
		require.Error(t, err)
	}
	require.Equal(t, before, ts.providerEntries(provider))

	// the largest allowed move leaves exactly the minimum self delegation on the source chain
	_, err := ts.TxPairingMoveStake(provider, SpecName(0), SpecName(1), testStake-minSelfDelegation)
	require.NoError(t, err)
	after := ts.providerEntries(provider)
	require.Equal(t, minSelfDelegation, after[SpecName(0)].Stake.Amount.Int64())
	require.Equal(t, 2*testStake-minSelfDelegation, after[SpecName(1)].Stake.Amount.Int64())
	ts.requireStakeBacked(provider)
}

// TestMoveStake_ConservesTotalStake verifies that moves between chains never change the provider's
// total stake, which stays equal to its self delegation
func TestMoveStake_ConservesTotalStake(t *testing.T) {
	ts := newTester(t)
	SetupForSingleProviderTests(ts, 2, 5, 0)
	acc, provider := ts.GetAccount(common.PROVIDER, 0)
	_, otherProvider := ts.GetAccount(common.PROVIDER, 1)
	otherBefore := ts.providerEntries(otherProvider)

	delegator, _ := ts.AddAccount("del", 1, 10*testBalance)
	_, err := ts.TxDualstakingDelegate(delegator.Addr.String(), provider, sdk.NewInt64Coin(ts.TokenDenom(), testStake))
	require.NoError(t, err)

	total := ts.providerRecordedStake(provider)
	require.Equal(t, int64(5*testStake), total.Int64())
	ts.requireStakeBacked(provider)

	moves := []struct {
		creator  string
		src, dst int
		amount   int64
	}{
		{provider, 0, 1, testStake / 2},
		{acc.GetVaultAddr(), 1, 2, testStake},
		{provider, 2, 3, testStake / 3},
		{acc.GetVaultAddr(), 3, 4, 7},
		{provider, 4, 0, testStake / 10},
		{acc.GetVaultAddr(), 1, 0, 1},
	}
	for _, move := range moves {
		// all the moves are in the same block, like a redistribution of the stake in one transaction
		_, err := ts.TxPairingMoveStake(move.creator, SpecName(move.src), SpecName(move.dst), move.amount)
		require.NoError(t, err)
		require.Equal(t, total.String(), ts.providerRecordedStake(provider).String())
		ts.requireStakeBacked(provider)
	}

	// the delegations of other delegators are still fully distributed between the provider's chains
	delegateTotal := math.ZeroInt()
	for _, entry := range ts.providerEntries(provider) {
		delegateTotal = delegateTotal.Add(entry.DelegateTotal.Amount)
	}
	require.InDelta(t, testStake, delegateTotal.Int64(), 5)

	// another provider is not affected
	require.Equal(t, otherBefore, ts.providerEntries(otherProvider))
}

// TestMoveStake_RateLimit_SharedByProviderAndVault verifies that the 24 hours between stake moves are
// counted for the provider, whether a move is signed by the provider or by its vault
func TestMoveStake_RateLimit_SharedByProviderAndVault(t *testing.T) {
	signers := []struct {
		name          string
		first, second func(provider, vault string) string
	}{
		{"vault then vault", func(_, vault string) string { return vault }, func(_, vault string) string { return vault }},
		{"vault then provider", func(_, vault string) string { return vault }, func(provider, _ string) string { return provider }},
		{"provider then vault", func(provider, _ string) string { return provider }, func(_, vault string) string { return vault }},
		{"provider then provider", func(provider, _ string) string { return provider }, func(provider, _ string) string { return provider }},
	}

	for _, tt := range signers {
		t.Run(tt.name, func(t *testing.T) {
			ts := newTester(t)
			SetupForSingleProviderTests(ts, 1, 2, 0)
			acc, provider := ts.GetAccount(common.PROVIDER, 0)
			vault := acc.GetVaultAddr()
			require.NotEqual(t, provider, vault)

			_, err := ts.TxPairingMoveStake(tt.first(provider, vault), SpecName(0), SpecName(1), testStake/10)
			require.NoError(t, err)

			// the move is registered on the provider
			metadata, err := ts.Keepers.Epochstorage.GetMetadata(ts.Ctx, provider)
			require.NoError(t, err)
			require.Equal(t, uint64(ts.Ctx.BlockTime().UTC().Unix()), metadata.LastStakeMove)

			// less than 24 hours later a second move is rejected
			for _, hours := range []time.Duration{1, 11, 11} {
				ts.AdvanceTimeHours(hours * time.Hour)
				before := ts.providerEntries(provider)
				_, err = ts.TxPairingMoveStake(tt.second(provider, vault), SpecName(1), SpecName(0), testStake/20)
				require.Error(t, err)
				require.Equal(t, before, ts.providerEntries(provider))
			}

			// 24 hours after the first move it is allowed again
			ts.AdvanceTimeHours(1 * time.Hour)
			_, err = ts.TxPairingMoveStake(tt.second(provider, vault), SpecName(1), SpecName(0), testStake/20)
			require.NoError(t, err)
			ts.requireStakeBacked(provider)
		})
	}
}

// TestMoveStake_SameBlock_AllowsMultipleMovesByVault verifies that a vault can still send several
// moves in one block, which is how a redistribution of the stake between the chains is sent
func TestMoveStake_SameBlock_AllowsMultipleMovesByVault(t *testing.T) {
	ts := newTester(t)
	SetupForSingleProviderTests(ts, 1, 4, 0)
	acc, provider := ts.GetAccount(common.PROVIDER, 0)
	vault := acc.GetVaultAddr()

	for i := 0; i < 3; i++ {
		_, err := ts.TxPairingMoveStake(vault, SpecName(i), SpecName(i+1), testStake/2)
		require.NoError(t, err)
	}
	_, err := ts.TxPairingMoveStake(provider, SpecName(3), SpecName(0), testStake/2)
	require.NoError(t, err)

	require.Equal(t, int64(4*testStake), ts.providerRecordedStake(provider).Int64())
	ts.requireStakeBacked(provider)

	// the next block is rate limited
	ts.AdvanceBlock()
	_, err = ts.TxPairingMoveStake(vault, SpecName(0), SpecName(1), 1)
	require.Error(t, err)
}

// TestMoveStake_ProviderWithoutMetadata_Rejected verifies that a move is refused when the provider's
// metadata, which holds the time of its last stake move, cannot be found
func TestMoveStake_ProviderWithoutMetadata_Rejected(t *testing.T) {
	ts := newTester(t)
	SetupForSingleProviderTests(ts, 1, 2, 0)
	acc, provider := ts.GetAccount(common.PROVIDER, 0)
	before := ts.providerEntries(provider)

	require.NoError(t, ts.Keepers.Epochstorage.RemoveMetadata(ts.Ctx, provider))

	for _, creator := range []string{provider, acc.GetVaultAddr()} {
		_, err := ts.TxPairingMoveStake(creator, SpecName(0), SpecName(1), testStake/2)
		require.Error(t, err)
	}
	require.Equal(t, before, ts.providerEntries(provider))
}

// TestMoveStake_NotStakedChain_Rejected verifies both chains of a move must be chains the provider is staked on
func TestMoveStake_NotStakedChain_Rejected(t *testing.T) {
	ts := newTester(t)
	SetupForSingleProviderTests(ts, 1, 2, 0)
	_, provider := ts.GetAccount(common.PROVIDER, 0)
	before := ts.providerEntries(provider)

	_, err := ts.TxPairingMoveStake(provider, SpecName(0), "NOT_STAKED", testStake/2)
	require.Error(t, err)
	_, err = ts.TxPairingMoveStake(provider, "NOT_STAKED", SpecName(0), testStake/2)
	require.Error(t, err)

	stranger, _ := ts.AddAccount("stranger", 0, testBalance)
	_, err = ts.TxPairingMoveStake(stranger.Addr.String(), SpecName(0), SpecName(1), testStake/2)
	require.Error(t, err)

	require.Equal(t, before, ts.providerEntries(provider))
}

// TestMoveStake_EntriesOfDifferentProviders_Rejected verifies that the two stake entries of a move
// must belong to the same provider. The creator of a move is matched against both the provider
// address and the vault address of the stake entries, so an address that is one provider's address
// and another provider's vault matches stake entries of both.
func TestMoveStake_EntriesOfDifferentProviders_Rejected(t *testing.T) {
	ts := newTester(t)

	spec0 := ts.spec
	spec0.Index = SpecName(0)
	ts.AddSpec(spec0.Index, spec0)
	spec1 := ts.spec
	spec1.Index = SpecName(1)
	ts.AddSpec(spec1.Index, spec1)

	// "shared" is the provider address of the first provider, and the vault of the second provider
	vaultA, _ := ts.AddAccount("vaultA", 0, 100*testBalance)
	shared, _ := ts.AddAccount("shared", 0, 100*testBalance)
	providerB, _ := ts.AddAccount("providerB", 0, 100*testBalance)

	require.NoError(t, ts.StakeProvider(vaultA.Addr.String(), shared.Addr.String(), spec0, testStake))
	err := ts.StakeProvider(shared.Addr.String(), providerB.Addr.String(), spec1, testStake)
	if err != nil {
		// staking does not allow an address to be both a provider and another provider's vault
		t.Skipf("an address cannot be a provider and the vault of another provider: %s", err.Error())
	}
	ts.AdvanceEpoch()

	beforeA := ts.providerEntries(shared.Addr.String())
	beforeB := ts.providerEntries(providerB.Addr.String())
	require.Len(t, beforeA, 1)
	require.Len(t, beforeB, 1)

	for _, direction := range [][2]string{{SpecName(1), SpecName(0)}, {SpecName(0), SpecName(1)}} {
		_, err = ts.TxPairingMoveStake(shared.Addr.String(), direction[0], direction[1], testStake/2)
		require.ErrorIs(t, err, pairingtypes.MoveStakeEntriesMismatchError)
	}

	require.Equal(t, beforeA, ts.providerEntries(shared.Addr.String()))
	require.Equal(t, beforeB, ts.providerEntries(providerB.Addr.String()))
	ts.requireStakeBacked(shared.Addr.String())
	ts.requireStakeBacked(providerB.Addr.String())
}
