package types

import (
	"testing"

	"cosmossdk.io/math"
	sdk "github.com/cosmos/cosmos-sdk/types"
	legacyerrors "github.com/cosmos/cosmos-sdk/types/errors"
	"github.com/lavanet/lava/v5/testutil/sample"
	commontypes "github.com/lavanet/lava/v5/utils/common/types"
	"github.com/stretchr/testify/require"
)

func TestMsgMoveProviderStake_ValidateBasic(t *testing.T) {
	amount := sdk.NewCoin(commontypes.TokenDenom, math.NewInt(100))

	tests := []struct {
		name string
		msg  MsgMoveProviderStake
		err  error
	}{
		{
			name: "valid move",
			msg:  MsgMoveProviderStake{Creator: sample.AccAddress(), SrcChain: "LAV1", DstChain: "ETH1", Amount: amount},
		},
		{
			name: "invalid creator address",
			msg:  MsgMoveProviderStake{Creator: "invalid_address", SrcChain: "LAV1", DstChain: "ETH1", Amount: amount},
			err:  legacyerrors.ErrInvalidAddress,
		},
		{
			name: "empty source chain",
			msg:  MsgMoveProviderStake{Creator: sample.AccAddress(), SrcChain: "", DstChain: "ETH1", Amount: amount},
			err:  legacyerrors.ErrInvalidRequest,
		},
		{
			name: "empty destination chain",
			msg:  MsgMoveProviderStake{Creator: sample.AccAddress(), SrcChain: "LAV1", DstChain: "", Amount: amount},
			err:  legacyerrors.ErrInvalidRequest,
		},
		{
			name: "same source and destination chain",
			msg:  MsgMoveProviderStake{Creator: sample.AccAddress(), SrcChain: "LAV1", DstChain: "LAV1", Amount: amount},
			err:  MoveStakeSameChainError,
		},
		{
			name: "zero amount",
			msg:  MsgMoveProviderStake{Creator: sample.AccAddress(), SrcChain: "LAV1", DstChain: "ETH1", Amount: sdk.NewCoin(commontypes.TokenDenom, math.ZeroInt())},
			err:  AmountCoinError,
		},
		{
			name: "negative amount",
			msg:  MsgMoveProviderStake{Creator: sample.AccAddress(), SrcChain: "LAV1", DstChain: "ETH1", Amount: sdk.Coin{Denom: commontypes.TokenDenom, Amount: math.NewInt(-100)}},
			err:  AmountCoinError,
		},
		{
			name: "missing amount",
			msg:  MsgMoveProviderStake{Creator: sample.AccAddress(), SrcChain: "LAV1", DstChain: "ETH1"},
			err:  AmountCoinError,
		},
		{
			name: "missing amount with the staking token",
			msg:  MsgMoveProviderStake{Creator: sample.AccAddress(), SrcChain: "LAV1", DstChain: "ETH1", Amount: sdk.Coin{Denom: commontypes.TokenDenom}},
			err:  AmountCoinError,
		},
		{
			name: "invalid denom",
			msg:  MsgMoveProviderStake{Creator: sample.AccAddress(), SrcChain: "LAV1", DstChain: "ETH1", Amount: sdk.Coin{Denom: "!", Amount: math.NewInt(100)}},
			err:  AmountCoinError,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			err := tt.msg.ValidateBasic()
			if tt.err != nil {
				require.ErrorIs(t, err, tt.err)
				return
			}
			require.NoError(t, err)
		})
	}
}

// a negative amount must not survive the encoding a transaction goes through and then pass validation
func TestMsgMoveProviderStake_ValidateBasic_AfterEncoding(t *testing.T) {
	msg := MsgMoveProviderStake{
		Creator:  sample.AccAddress(),
		SrcChain: "LAV1",
		DstChain: "ETH1",
		Amount:   sdk.Coin{Denom: commontypes.TokenDenom, Amount: math.NewInt(-100)},
	}
	bz, err := msg.Marshal()
	require.NoError(t, err)

	var decoded MsgMoveProviderStake
	require.NoError(t, decoded.Unmarshal(bz))
	require.True(t, decoded.Amount.Amount.IsNegative())
	require.ErrorIs(t, decoded.ValidateBasic(), AmountCoinError)
}
