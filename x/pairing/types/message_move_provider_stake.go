package types

import (
	sdkerrors "cosmossdk.io/errors"
	sdk "github.com/cosmos/cosmos-sdk/types"
	legacyerrors "github.com/cosmos/cosmos-sdk/types/errors"
)

const TypeMsgMoveProviderStake = "MoveProviderStake"

var _ sdk.Msg = &MsgMoveProviderStake{}

func NewMsgMoveProviderStake(creator string, srcChain, dstChain string, amount sdk.Coin) *MsgMoveProviderStake {
	return &MsgMoveProviderStake{
		Creator:  creator,
		SrcChain: srcChain,
		DstChain: dstChain,
		Amount:   amount,
	}
}

func (msg *MsgMoveProviderStake) Route() string {
	return RouterKey
}

func (msg *MsgMoveProviderStake) Type() string {
	return TypeMsgMoveProviderStake
}

func (msg *MsgMoveProviderStake) GetSigners() []sdk.AccAddress {
	creator, err := sdk.AccAddressFromBech32(msg.Creator)
	if err != nil {
		panic(err)
	}
	return []sdk.AccAddress{creator}
}

func (msg *MsgMoveProviderStake) GetSignBytes() []byte {
	bz := ModuleCdc.MustMarshalJSON(msg)
	return sdk.MustSortJSON(bz)
}

func (msg *MsgMoveProviderStake) ValidateBasic() error {
	_, err := sdk.AccAddressFromBech32(msg.Creator)
	if err != nil {
		return sdkerrors.Wrapf(legacyerrors.ErrInvalidAddress, "invalid creator address (%s)", err)
	}

	if msg.SrcChain == "" || msg.DstChain == "" {
		return sdkerrors.Wrap(legacyerrors.ErrInvalidRequest, "source and destination chains must not be empty")
	}

	// a move from a chain to itself has nothing to move, and must never reach the stake entries
	if msg.SrcChain == msg.DstChain {
		return sdkerrors.Wrapf(MoveStakeSameChainError, "chain: %s", msg.SrcChain)
	}

	// a coin without an amount is checked first: the coin validation does not expect one. IsValid
	// then also covers a negative amount, so IsPositive is safe to call after it
	if msg.Amount.Amount.IsNil() || !msg.Amount.IsValid() || !msg.Amount.IsPositive() {
		return sdkerrors.Wrapf(AmountCoinError, "stake move amount must be a valid positive coin, got: %s", msg.Amount)
	}

	return nil
}
