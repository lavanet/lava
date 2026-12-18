package upgrades

import (
	sdk "github.com/cosmos/cosmos-sdk/types"
	"github.com/cosmos/cosmos-sdk/types/module"
	upgradetypes "github.com/cosmos/cosmos-sdk/x/upgrade/types"
	"github.com/lavanet/lava/v5/app/keepers"
	pairingkeeper "github.com/lavanet/lava/v5/x/pairing/keeper"
)

// providerStakeReconciler is the part of the pairing keeper the v6.4.0 upgrade uses
type providerStakeReconciler interface {
	ReconcileProvidersStake(ctx sdk.Context) (corrections []pairingkeeper.ProviderStakeCorrection, failed int)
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
// and counted in failed. It returns the number of corrected providers and the number of failures.
func reconcileProvidersStake(ctx sdk.Context, reconciler providerStakeReconciler) (corrected, failed int) {
	logger := ctx.Logger().With("upgrade", "provider-stake-reconciliation")

	corrections, failed := reconciler.ReconcileProvidersStake(ctx)
	for _, correction := range corrections {
		logger.Info("provider stake reconciled", "provider", correction.Provider, "vault", correction.Vault,
			"chains", correction.Chains, "removed_chains", len(correction.RemovedChains),
			"recorded_stake", correction.RecordedStake.String(), "self_delegation", correction.SelfDelegation.String())
	}

	if failed > 0 {
		logger.Error("provider stake reconciliation left providers uncorrected", "corrected", len(corrections), "failed", failed)
	} else {
		logger.Info("provider stake reconciliation applied", "corrected", len(corrections))
	}
	return len(corrections), failed
}
