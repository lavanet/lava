package keeper

import (
	"context"

	sdk "github.com/cosmos/cosmos-sdk/types"
	"github.com/lavanet/lava/v5/utils"
	"github.com/lavanet/lava/v5/x/pairing/types"
)

func (k msgServer) MoveProviderStake(goCtx context.Context, msg *types.MsgMoveProviderStake) (*types.MsgMoveProviderStakeResponse, error) {
	ctx := sdk.UnwrapSDKContext(goCtx)

	err := k.Keeper.MoveProviderStake(ctx, msg.Creator, msg.SrcChain, msg.DstChain, msg.Amount)
	return &types.MsgMoveProviderStakeResponse{}, err
}

// MoveProviderStake moves part of a provider's self stake from one chain it is staked on to another
// chain it is staked on. The creator is the provider or its vault. A move never changes the provider's
// total stake: the amount taken from the source stake entry is the amount added to the destination one.
func (k Keeper) MoveProviderStake(ctx sdk.Context, creator, srcChain, dstChain string, amount sdk.Coin) error {
	// A move must have two different sides. With the same chain on both sides the source and the
	// destination are the same stake entry, and the entry would be credited without being debited.
	if srcChain == dstChain {
		return utils.LavaFormatWarning("cannot move provider stake", types.MoveStakeSameChainError,
			utils.LogAttr("provider", creator),
			utils.LogAttr("chain", srcChain),
		)
	}

	// the amount must be a positive amount of the staking token. A coin without an amount is checked
	// first, because the coin validation below does not expect one.
	if amount.Amount.IsNil() {
		return utils.LavaFormatWarning("cannot move provider stake: invalid amount", types.AmountCoinError,
			utils.LogAttr("provider", creator),
			utils.LogAttr("amount", "nil"),
		)
	}
	if err := utils.ValidateCoins(ctx, k.stakingKeeper.BondDenom(ctx), amount, false); err != nil {
		return utils.LavaFormatWarning("cannot move provider stake: invalid amount", err,
			utils.LogAttr("provider", creator),
			utils.LogAttr("amount", amount.String()),
		)
	}

	srcEntry, found := k.epochStorageKeeper.GetStakeEntryCurrent(ctx, srcChain, creator)
	if !found {
		return utils.LavaFormatError("provider is not staked in the source chain", nil,
			utils.LogAttr("provider", creator),
			utils.LogAttr("chain", srcChain),
		)
	}

	dstEntry, found := k.epochStorageKeeper.GetStakeEntryCurrent(ctx, dstChain, creator)
	if !found {
		return utils.LavaFormatError("provider is not staked in the destination chain", nil,
			utils.LogAttr("provider", creator),
			utils.LogAttr("chain", dstChain),
		)
	}

	// The stake entries are looked up by the creator, which can be a provider address or a vault
	// address. Both lookups must resolve to two different stake entries of the same provider.
	if srcEntry.Address != dstEntry.Address || srcEntry.Vault != dstEntry.Vault || srcEntry.Chain == dstEntry.Chain {
		return utils.LavaFormatWarning("cannot move provider stake", types.MoveStakeEntriesMismatchError,
			utils.LogAttr("creator", creator),
			utils.LogAttr("src_chain", srcEntry.Chain),
			utils.LogAttr("src_provider", srcEntry.Address),
			utils.LogAttr("src_vault", srcEntry.Vault),
			utils.LogAttr("dst_chain", dstEntry.Chain),
			utils.LogAttr("dst_provider", dstEntry.Address),
			utils.LogAttr("dst_vault", dstEntry.Vault),
		)
	}
	provider := srcEntry.Address

	// The rate limit belongs to the provider, whoever signs the move (the provider or its vault)
	if err := k.checkStakeMoveRateLimit(ctx, provider); err != nil {
		return err
	}

	if srcEntry.Stake.Amount.LT(amount.Amount) {
		return utils.LavaFormatWarning("provider stake on source chain is smaller than the amount to move", nil,
			utils.LogAttr("provider", provider),
			utils.LogAttr("chain", srcChain),
			utils.LogAttr("stake", srcEntry.Stake.String()),
			utils.LogAttr("amount", amount.String()),
		)
	}

	srcEntry.Stake = srcEntry.Stake.SubAmount(amount.Amount)
	dstEntry.Stake = dstEntry.Stake.AddAmount(amount.Amount)

	minSelfDelegation := k.dualstakingKeeper.MinSelfDelegation(ctx)
	if srcEntry.Stake.IsLT(minSelfDelegation) {
		return utils.LavaFormatError("provider will be below min stake on source chain", nil,
			utils.LogAttr("provider", provider),
			utils.LogAttr("chain", srcChain),
		)
	}

	// Update rate limiting timestamp after successful validation using helper function
	if err := k.updateStakeMoveTimestamp(ctx, provider); err != nil {
		return err
	}

	k.epochStorageKeeper.SetStakeEntryCurrent(ctx, srcEntry)
	k.epochStorageKeeper.SetStakeEntryCurrent(ctx, dstEntry)
	return k.dualstakingKeeper.AfterDelegationModified(ctx, srcEntry.Vault, provider, sdk.NewCoin(k.stakingKeeper.BondDenom(ctx), sdk.ZeroInt()), false, true)
}
