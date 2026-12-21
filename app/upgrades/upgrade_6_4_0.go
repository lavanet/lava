package upgrades

import (
	"fmt"
	"strings"

	sdk "github.com/cosmos/cosmos-sdk/types"
	"github.com/cosmos/cosmos-sdk/types/module"
	upgradetypes "github.com/cosmos/cosmos-sdk/x/upgrade/types"
	"github.com/lavanet/lava/v5/app/keepers"
	"github.com/lavanet/lava/v5/utils"
	pairingkeeper "github.com/lavanet/lava/v5/x/pairing/keeper"
	pairingtypes "github.com/lavanet/lava/v5/x/pairing/types"
)

// providerStakeReconciler is the part of the pairing keeper the v6.4.0 upgrade uses
type providerStakeReconciler interface {
	ReconcileProvidersStake(ctx sdk.Context) (corrections []pairingkeeper.ProviderStakeCorrection, failures []pairingkeeper.ProviderStakeFailure)
}

// v_6_4_0 reconciles the providers' stake entries with their self delegations.
//
// From v6.4.0 a provider stake move must be between two different stake entries of the same
// provider. Before it, a move could leave a provider with stake entries that add up to more than
// the tokens its vault has bonded for it. The upgrade corrects the stake entries of such providers,
// so that every provider starts v6.4.0 with recorded stake that its self delegation backs.
func v_6_4_0(
	m *module.Manager,
	c module.Configurator,
	_ BaseAppParamManager,
	lk *keepers.LavaKeepers,
) upgradetypes.UpgradeHandler {
	return func(ctx sdk.Context, plan upgradetypes.Plan, vm module.VersionMap) (module.VersionMap, error) {
		reconcileProvidersStake(ctx, lk.PairingKeeper)
		return m.RunMigrations(ctx, c, vm)
	}
}

// reconcileProvidersStake runs the pairing keeper's stake reconciliation and logs its outcome.
// The reconciliation cannot fail the upgrade: a provider it cannot correct is left as it was, logged
// and reported. It returns the number of corrected providers and the number of failures. The outcome
// is also emitted as a provider_stake_reconciliation_done event with both counts, next to the
// per-provider events the keeper emits, so it can be checked from the upgrade block's results.
func reconcileProvidersStake(ctx sdk.Context, reconciler providerStakeReconciler) (corrected, failed int) {
	logger := ctx.Logger().With("upgrade", "provider-stake-reconciliation")

	corrections, failures := reconciler.ReconcileProvidersStake(ctx)
	for _, correction := range corrections {
		logger.Info("provider stake reconciled", "provider", correction.Provider, "vault", correction.Vault,
			"chains", correction.Chains, "removed_chains", strings.Join(correction.RemovedChains, ","),
			"recorded_stake", correction.RecordedStake.String(), "self_delegation", correction.SelfDelegation.String())
	}
	for _, failure := range failures {
		logger.Error("provider stake not reconciled, provider left unchanged", "provider", failure.Provider, "reason", failure.Reason)
	}

	if len(failures) > 0 {
		logger.Error("provider stake reconciliation left providers uncorrected", "corrected", len(corrections), "failed", len(failures))
	} else {
		logger.Info("provider stake reconciliation applied", "corrected", len(corrections))
	}

	utils.LogLavaEvent(ctx, logger, pairingtypes.ProviderStakeReconciliationDoneEventName, map[string]string{
		"corrected": fmt.Sprint(len(corrections)),
		"failed":    fmt.Sprint(len(failures)),
	}, "Provider stake reconciliation done")
	return len(corrections), len(failures)
}
