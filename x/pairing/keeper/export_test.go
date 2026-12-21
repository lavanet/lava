package keeper

import "github.com/lavanet/lava/v5/x/pairing/types"

// exported for the tests of the keeper_test package
var ScaleStakesDown = scaleStakesDown

// WithEpochStorageKeeper returns a copy of the keeper that uses the given epochstorage keeper. It lets
// the tests stand in for the store with a wrapper that fails on purpose.
func (k Keeper) WithEpochStorageKeeper(epochStorageKeeper types.EpochstorageKeeper) Keeper {
	k.epochStorageKeeper = epochStorageKeeper
	return k
}
