package keeper

import (
	"fmt"
	"math/big"
	"runtime/debug"
	"strings"

	"cosmossdk.io/math"
	sdk "github.com/cosmos/cosmos-sdk/types"
	"github.com/lavanet/lava/v5/utils"
	epochstoragetypes "github.com/lavanet/lava/v5/x/epochstorage/types"
	"github.com/lavanet/lava/v5/x/pairing/types"
)

// A provider's self stake is recorded twice: as the stake of its stake entries (one per chain, used
// for pairing), and as the delegation of its vault to the provider (the tokens that are actually
// bonded). The stake, unstake, delegation and (from v6.4.0) stake move paths are meant to keep the
// two equal:
//
//	sum of the provider's stake entries == the vault's delegation to the provider
//
// with every stake entry holding a positive stake. Other paths may still leave the entries above the
// delegation, so this is not an invariant the chain enforces on every change (see
// ProviderStakeBackedInvariant). ReconcileProvidersStake restores it once, at the upgrade, for
// providers whose stake entries add up to more than the vault's delegation, i.e. providers with
// recorded stake that no bonded tokens back, and for providers with a stake entry that does not hold
// a positive stake.

// ProviderStakeCorrection describes the correction ReconcileProvidersStake applied to one provider
type ProviderStakeCorrection struct {
	Provider string
	Vault    string
	// Chains is the number of stake entries the provider had before the correction
	Chains int
	// RemovedChains are the chains whose stake entry was removed, because no stake was left for it
	RemovedChains []string
	// RecordedStake is the sum of the provider's (positive) stake entries before the correction.
	// It is a big.Int because it is not bounded by the token supply.
	RecordedStake *big.Int
	// SelfDelegation is the vault's delegation to the provider. After the correction the provider's
	// stake entries add up to it, or to RecordedStake if that was already smaller.
	SelfDelegation math.Int
}

// ProviderStakeFailure describes a provider ReconcileProvidersStake could not correct. The provider
// was left exactly as it was.
type ProviderStakeFailure struct {
	Provider string
	Reason   string
}

// ReconcileProvidersStake goes over all the staked providers and corrects the ones whose stake entries
// add up to more than their vault's delegation to them, or that have a stake entry without a
// positive stake:
//   - the stake of the provider's entries is scaled down, keeping the proportions between the
//     chains, so that it adds up to the vault's delegation.
//   - a stake entry that is left without stake is removed. This covers entries that did not hold a
//     positive stake to begin with, and all the entries of a provider whose vault has no delegation to it.
//   - the share of each remaining entry in the delegations of other delegators is recalculated, and
//     entries that end below the minimum stake of their spec are frozen, exactly as on any other
//     stake change.
//
// All other providers are not touched. Stake is never increased and no tokens move: bonded tokens
// and delegations stay as they are.
//
// It is meant for an upgrade handler, so it cannot fail and never stops because of a single
// provider: a provider that cannot be corrected is left exactly as it was and is reported in
// failures, with the reason. Each failure also emits a ProviderStakeReconcileFailedEventName event,
// so the outcome can be checked from the chain's data and not only from the node logs.
func (k Keeper) ReconcileProvidersStake(ctx sdk.Context) (corrections []ProviderStakeCorrection, failures []ProviderStakeFailure) {
	logger := k.Logger(ctx).With("op", "provider-stake-reconciliation")

	defer func() {
		if r := recover(); r != nil {
			// the corrections that were already applied are complete: each one is written as a whole
			reason := fmt.Sprintf("reconciliation stopped: %v", r)
			failures = append(failures, ProviderStakeFailure{Reason: reason})
			logger.Error("provider stake reconciliation stopped", "cause", fmt.Sprint(r), "stack", string(debug.Stack()),
				"corrected", len(corrections), "failed", len(failures))
			utils.LogLavaEvent(ctx, logger, types.ProviderStakeReconcileFailedEventName,
				map[string]string{"provider": "", "reason": reason}, "Provider stake reconciliation stopped")
		}
	}()

	// group the stake entries by provider. the providers, and the entries of each provider, keep the
	// store's iteration order (sorted by chain and then by provider address), which is deterministic
	providers := []string{}
	entriesByProvider := map[string][]epochstoragetypes.StakeEntry{}
	for _, entry := range k.epochStorageKeeper.GetAllStakeEntriesCurrent(ctx) {
		if _, found := entriesByProvider[entry.Address]; !found {
			providers = append(providers, entry.Address)
		}
		entriesByProvider[entry.Address] = append(entriesByProvider[entry.Address], entry)
	}

	for _, provider := range providers {
		correction, corrected, err := k.reconcileProviderStakeAtomic(ctx, provider, entriesByProvider[provider])
		if err != nil {
			failures = append(failures, ProviderStakeFailure{Provider: provider, Reason: err.Error()})
			logger.Error("provider stake not reconciled, provider left unchanged", "provider", provider, "error", err.Error())
			utils.LogLavaEvent(ctx, logger, types.ProviderStakeReconcileFailedEventName,
				map[string]string{"provider": provider, "reason": err.Error()}, "Provider stake entries not reconciled, provider left unchanged")
			continue
		}
		if corrected {
			corrections = append(corrections, correction)
		}
	}

	logger.Info("provider stake reconciliation done", "providers", len(providers), "corrected", len(corrections), "failed", len(failures))
	return corrections, failures
}

// reconcileProviderStakeAtomic corrects a single provider on a branch of the state, and writes the
// branch only if the whole correction succeeded. Any failure leaves the provider as it was.
func (k Keeper) reconcileProviderStakeAtomic(ctx sdk.Context, provider string, entries []epochstoragetypes.StakeEntry) (correction ProviderStakeCorrection, corrected bool, err error) {
	defer func() {
		if r := recover(); r != nil {
			k.Logger(ctx).Error("provider stake correction failed unexpectedly, provider left unchanged",
				"provider", provider, "cause", fmt.Sprint(r), "stack", string(debug.Stack()))
			correction, corrected, err = ProviderStakeCorrection{}, false, fmt.Errorf("unexpected failure: %v", r)
		}
	}()

	cacheCtx, writeCache := ctx.CacheContext()
	correction, corrected, err = k.reconcileProviderStake(cacheCtx, provider, entries)
	if err != nil || !corrected {
		return ProviderStakeCorrection{}, false, err
	}

	writeCache()
	return correction, true, nil
}

// reconcileProviderStake corrects a single provider. entries are all the current stake entries of the provider.
func (k Keeper) reconcileProviderStake(ctx sdk.Context, provider string, entries []epochstoragetypes.StakeEntry) (correction ProviderStakeCorrection, corrected bool, err error) {
	bondDenom := k.stakingKeeper.BondDenom(ctx)

	metadata, err := k.epochStorageKeeper.GetMetadata(ctx, provider)
	if err != nil {
		return correction, false, fmt.Errorf("provider metadata not found: %w", err)
	}

	// the stake entries must be exactly the entries the provider's metadata lists: the same set of
	// chains on both sides, with no chain listed or staked twice
	listedChains := map[string]struct{}{}
	for _, chain := range metadata.Chains {
		if _, found := listedChains[chain]; found {
			return correction, false, fmt.Errorf("provider metadata lists chain %s more than once", chain)
		}
		listedChains[chain] = struct{}{}
	}
	stakedChains := map[string]struct{}{}
	for _, entry := range entries {
		if _, found := stakedChains[entry.Chain]; found {
			return correction, false, fmt.Errorf("provider has more than one stake entry on chain %s", entry.Chain)
		}
		stakedChains[entry.Chain] = struct{}{}
		if _, found := listedChains[entry.Chain]; !found {
			return correction, false, fmt.Errorf("provider has a stake entry on chain %s but its metadata does not list it", entry.Chain)
		}
	}
	for _, chain := range metadata.Chains {
		if _, found := stakedChains[chain]; !found {
			return correction, false, fmt.Errorf("provider metadata lists chain %s but the provider has no stake entry on it", chain)
		}
	}

	// collect the stakes. plain big.Int arithmetic is used for the recorded stake, because unlike
	// bonded tokens it is not bounded by the token supply
	recordedStake := new(big.Int)
	stakes := make([]*big.Int, len(entries))
	needsCorrection := false
	for i, entry := range entries {
		if entry.Vault != metadata.Vault {
			return correction, false, fmt.Errorf("stake entry on chain %s has vault %s but the provider's vault is %s", entry.Chain, entry.Vault, metadata.Vault)
		}
		if entry.Stake.Denom != bondDenom {
			return correction, false, fmt.Errorf("stake entry on chain %s has an invalid stake denom: %s", entry.Chain, entry.Stake.Denom)
		}

		if entry.Stake.Amount.IsNil() || !entry.Stake.Amount.IsPositive() {
			// not a valid stake: nothing of it is kept
			stakes[i] = new(big.Int)
			needsCorrection = true
			continue
		}
		stakes[i] = entry.Stake.Amount.BigInt()
		recordedStake.Add(recordedStake, stakes[i])
	}

	selfDelegation := math.ZeroInt()
	if delegation, found := k.dualstakingKeeper.GetDelegation(ctx, provider, metadata.Vault); found {
		if delegation.Amount.Denom != bondDenom || delegation.Amount.Amount.IsNil() || delegation.Amount.Amount.IsNegative() {
			return correction, false, fmt.Errorf("the vault's delegation to the provider is invalid: %s", delegation.Amount.String())
		}
		selfDelegation = delegation.Amount.Amount
	}

	if recordedStake.Cmp(selfDelegation.BigInt()) > 0 {
		needsCorrection = true
		stakes, err = scaleStakesDown(stakes, recordedStake, selfDelegation.BigInt())
		if err != nil {
			return correction, false, err
		}
	}

	if !needsCorrection {
		return correction, false, nil
	}

	correction = ProviderStakeCorrection{
		Provider:       provider,
		Vault:          metadata.Vault,
		Chains:         len(entries),
		RecordedStake:  recordedStake,
		SelfDelegation: selfDelegation,
	}

	for i, entry := range entries {
		if stakes[i].Sign() <= 0 {
			// no stake is left for this entry
			k.epochStorageKeeper.RemoveStakeEntryCurrent(ctx, entry.Chain, provider)
			correction.RemovedChains = append(correction.RemovedChains, entry.Chain)
			continue
		}

		// a corrected stake is never larger than the vault's delegation, so it always fits
		correctedStake := math.NewIntFromBigInt(stakes[i])
		if !correctedStake.Equal(entry.Stake.Amount) {
			entry.Stake = sdk.NewCoin(bondDenom, correctedStake)
			k.epochStorageKeeper.SetStakeEntryCurrent(ctx, entry)
		}
	}

	if len(correction.RemovedChains) < len(entries) {
		// same as after any other stake change: recalculate each entry's share of the delegations of
		// other delegators, and freeze the entries that are now below the minimum stake of their spec
		err = k.dualstakingKeeper.AfterDelegationModified(ctx, metadata.Vault, provider, sdk.NewCoin(bondDenom, math.ZeroInt()), false, true)
		if err != nil {
			return correction, false, err
		}
	}

	details := map[string]string{
		"provider":        provider,
		"vault":           metadata.Vault,
		"chains":          fmt.Sprint(len(entries)),
		"removed_chains":  strings.Join(correction.RemovedChains, ","),
		"removed_count":   fmt.Sprint(len(correction.RemovedChains)),
		"recorded_stake":  recordedStake.String(),
		"self_delegation": selfDelegation.String(),
	}
	utils.LogLavaEvent(ctx, k.Logger(ctx), types.ProviderStakeReconciledEventName, details, "Provider stake entries reconciled with the provider's self delegation")

	return correction, true, nil
}

// scaleStakesDown scales non-negative stakes, which add up to total, down so that they add up to
// target, keeping their proportions. Each result is the exact proportional share rounded down, and
// the few units the rounding leaves over are handed out one by one in order. The results always add
// up to target exactly, and no result is larger than the stake it replaces.
// It requires 0 <= target < total. With target 0 all the results are 0.
func scaleStakesDown(stakes []*big.Int, total, target *big.Int) ([]*big.Int, error) {
	if target.Sign() < 0 || target.Cmp(total) >= 0 {
		return nil, fmt.Errorf("cannot scale stakes down from %s to %s", total.String(), target.String())
	}

	scaled := make([]*big.Int, len(stakes))
	leftover := new(big.Int).Set(target)
	for i, stake := range stakes {
		if stake.Sign() < 0 {
			return nil, fmt.Errorf("cannot scale a negative stake: %s", stake.String())
		}
		scaled[i] = new(big.Int).Mul(target, stake)
		scaled[i].Quo(scaled[i], total)
		leftover.Sub(leftover, scaled[i])
	}

	one := big.NewInt(1)
	for i := range scaled {
		if leftover.Sign() <= 0 {
			break
		}
		if scaled[i].Cmp(stakes[i]) < 0 {
			scaled[i].Add(scaled[i], one)
			leftover.Sub(leftover, one)
		}
	}

	if leftover.Sign() != 0 {
		return nil, fmt.Errorf("scaling stakes down from %s to %s left %s unassigned", total.String(), target.String(), leftover.String())
	}
	return scaled, nil
}
