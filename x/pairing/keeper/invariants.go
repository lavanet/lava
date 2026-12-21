package keeper

import (
	"fmt"

	"cosmossdk.io/math"
	sdk "github.com/cosmos/cosmos-sdk/types"
	"github.com/lavanet/lava/v5/x/pairing/types"
)

const providerStakeBackedInvariantName = "provider-stake-backed"

// RegisterInvariants registers the pairing module's invariants
func RegisterInvariants(ir sdk.InvariantRegistry, k Keeper) {
	ir.RegisterRoute(types.ModuleName, providerStakeBackedInvariantName, ProviderStakeBackedInvariant(k))
}

// ProviderStakeBackedInvariant checks that every provider's stake entries hold a positive stake
// and add up to the delegation of the provider's vault to it, i.e. that no provider has recorded
// stake that no bonded tokens back. This is the condition the same-chain stake move of v6.3.1 broke.
func ProviderStakeBackedInvariant(k Keeper) sdk.Invariant {
	return func(ctx sdk.Context) (string, bool) {
		recorded := map[string]math.Int{}
		vaults := map[string]string{}
		providers := []string{}
		msg := ""
		broken := false

		for _, entry := range k.epochStorageKeeper.GetAllStakeEntriesCurrent(ctx) {
			if entry.Stake.Amount.IsNil() || !entry.Stake.Amount.IsPositive() {
				msg += fmt.Sprintf("provider %s has a non-positive stake on chain %s: %s\n", entry.Address, entry.Chain, entry.Stake.String())
				broken = true
				continue
			}
			if _, found := recorded[entry.Address]; !found {
				providers = append(providers, entry.Address)
				recorded[entry.Address] = math.ZeroInt()
				vaults[entry.Address] = entry.Vault
			}
			if vaults[entry.Address] != entry.Vault {
				msg += fmt.Sprintf("provider %s has entries with different vaults: %s and %s\n", entry.Address, vaults[entry.Address], entry.Vault)
				broken = true
			}
			recorded[entry.Address] = recorded[entry.Address].Add(entry.Stake.Amount)
		}

		for _, provider := range providers {
			selfDelegation := math.ZeroInt()
			if delegation, found := k.dualstakingKeeper.GetDelegation(ctx, provider, vaults[provider]); found {
				selfDelegation = delegation.Amount.Amount
			}
			if !recorded[provider].Equal(selfDelegation) {
				msg += fmt.Sprintf("provider %s records %s of stake but its vault %s has delegated %s to it\n",
					provider, recorded[provider].String(), vaults[provider], selfDelegation.String())
				broken = true
			}
		}

		return sdk.FormatInvariant(types.ModuleName, providerStakeBackedInvariantName, msg), broken
	}
}
