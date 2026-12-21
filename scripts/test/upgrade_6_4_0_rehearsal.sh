#!/bin/bash
# Rehearsal of the v6.4.0 upgrade (provider stake reconciliation) on a mainnet state export.
#
# What it does
#   1. Builds a single-validator localnet from an exported mainnet genesis: the whole validator set
#      is replaced by one local validator, governance voting periods are shortened, and the export's
#      application state (stake entries, delegations, metadata) is kept as it is.
#   2. Starts the chain with the OLD binary (v6.3.2), submits and passes a software-upgrade proposal
#      for v6.4.0 a few blocks ahead, and waits for the halt.
#   3. Restarts with the NEW binary (built from this branch) and lets the upgrade handler run.
#   4. Asserts, through the REST API:
#        - the provider of the 17 December 2026 incident has 5 stake entries of 100 LAVA, all frozen
#        - the upgrade block carries exactly EXPECTED_CORRECTIONS provider_stake_reconciled events
#        - the bonded pool is unchanged by the upgrade
#        - the chain produces POST_UPGRADE_BLOCKS more blocks without a panic
#        - the pairing invariant (provider-stake-backed) holds, via `lavad query ... invariants` if
#          the binary has it, otherwise by comparing every provider's entries with its delegation
#
# Usage
#   scripts/test/upgrade_6_4_0_rehearsal.sh <export.json> <lavad-new> <lavad-old> [workdir]
#
#   export.json  state export of lava-mainnet-1 made with the OLD binary:
#                  lavad export --home <mainnet home> --height <h> > export.json
#   lavad-new    lavad built from this branch (make build with TARGET_VERSION 6.4.0)
#   lavad-old    lavad v6.3.2
#   workdir      scratch directory (default: a new temp directory)
#
# The script never touches a real node: it only reads the export and runs a localnet under workdir.
# It needs: jq, curl, python3, and both lavad binaries. Run it on a machine with enough memory to
# load the mainnet state (several GB). Expect a few minutes for the import and the first block.

set -euo pipefail

EXPORT=${1:?export.json path required}
LAVAD_NEW=${2:?new lavad binary required}
LAVAD_OLD=${3:?old lavad binary (v6.3.2) required}
WORKDIR=${4:-$(mktemp -d /tmp/lava-upgrade-rehearsal.XXXXXX)}

UPGRADE_NAME="v6.4.0"
CHAIN_ID="lava-rehearsal-1"
HOME_DIR="$WORKDIR/home"
LOG="$WORKDIR/lavad.log"
RPC="http://127.0.0.1:26657"
REST="http://127.0.0.1:1317"
GASPRICE="0.00002ulava"

# the incident's provider and the expected outcome of the reconciliation
INCIDENT_PROVIDER="lava@1pjfctlp6s5uhuhml2mkd0mc4m305zx4zrxxz6f"
INCIDENT_CHAINS=(XRP XRPT SOLANA LAVA OPTM)
INCIDENT_STAKE_AFTER="100000000"   # 100 LAVA on each of the five chains
EXPECTED_CORRECTIONS=${EXPECTED_CORRECTIONS:-4}
POST_UPGRADE_BLOCKS=${POST_UPGRADE_BLOCKS:-100}
BLOCKS_AHEAD=${BLOCKS_AHEAD:-6}
FROZEN_BLOCK="9223372036854775807"

log() { echo "[$(date -u +%H:%M:%S)] $*"; }
fail() { echo "FAIL: $*" >&2; exit 1; }

for bin in "$LAVAD_NEW" "$LAVAD_OLD"; do
  [ -x "$bin" ] || fail "$bin is not executable"
done
[ -f "$EXPORT" ] || fail "$EXPORT not found"
for tool in jq curl python3; do
  command -v "$tool" >/dev/null || fail "$tool is required"
done
log "old binary: $("$LAVAD_OLD" version)   new binary: $("$LAVAD_NEW" version)   workdir: $WORKDIR"

cleanup() {
  if [ -n "${NODE_PID:-}" ] && kill -0 "$NODE_PID" 2>/dev/null; then
    kill "$NODE_PID" || true
    wait "$NODE_PID" 2>/dev/null || true
  fi
}
trap cleanup EXIT

# ---------------------------------------------------------------------------------------------
# 1. localnet from the export
# ---------------------------------------------------------------------------------------------
rm -rf "$HOME_DIR"
"$LAVAD_OLD" init rehearsal --chain-id "$CHAIN_ID" --home "$HOME_DIR" >/dev/null 2>&1
"$LAVAD_OLD" keys add alice --keyring-backend test --home "$HOME_DIR" --output json > "$WORKDIR/alice.json" 2>&1
ALICE=$("$LAVAD_OLD" keys show alice -a --keyring-backend test --home "$HOME_DIR")
ALICE_VALOPER=$("$LAVAD_OLD" keys show alice --bech val -a --keyring-backend test --home "$HOME_DIR")
log "local validator / proposer: $ALICE"

# Rewrite the export: one local validator with a dominant voting power, short governance, a funded
# proposer. Everything under app_state that is not staking/slashing/gov/bank/auth is kept verbatim,
# which is the point: pairing, epochstorage and dualstaking state are the mainnet records.
NODE_PUBKEY=$("$LAVAD_OLD" tendermint show-validator --home "$HOME_DIR")
python3 - "$EXPORT" "$HOME_DIR/config/genesis.json" "$ALICE" "$ALICE_VALOPER" "$NODE_PUBKEY" "$CHAIN_ID" <<'PY'
import json, sys
export, out, alice, valoper, pubkey, chain_id = sys.argv[1:7]
g = json.load(open(export))
g["chain_id"] = chain_id
g["initial_height"] = "1"
app = g["app_state"]
pk = json.loads(pubkey)

# the one local validator, bonded with more than every mainnet validator together
bonded = sum(int(v["tokens"]) for v in app["staking"]["validators"] if v["status"] == "BOND_STATUS_BONDED")
local_tokens = bonded * 3 + 1
app["staking"]["validators"] = [{
    "operator_address": valoper, "consensus_pubkey": pk, "jailed": False, "status": "BOND_STATUS_BONDED",
    "tokens": str(local_tokens), "delegator_shares": f"{local_tokens}.000000000000000000",
    "description": {"moniker": "rehearsal", "identity": "", "website": "", "security_contact": "", "details": ""},
    "unbonding_height": "0", "unbonding_time": "1970-01-01T00:00:00Z",
    "commission": {"commission_rates": {"rate": "0.100000000000000000", "max_rate": "0.200000000000000000", "max_change_rate": "0.010000000000000000"}, "update_time": "1970-01-01T00:00:00Z"},
    "min_self_delegation": "1", "unbonding_on_hold_ref_count": "0", "unbonding_ids": []}]
app["staking"]["last_validator_powers"] = [{"address": valoper, "power": str(local_tokens // 10**6)}]
app["staking"]["last_total_power"] = str(local_tokens // 10**6)
# the mainnet delegations are kept (the pairing/dualstaking records point at them); they are now
# delegations to validators that are not in the set, which the SDK tolerates for a localnet
app["staking"]["delegations"].append({"delegator_address": alice, "validator_address": valoper, "shares": f"{local_tokens}.000000000000000000"})
app["slashing"]["signing_infos"] = []
app["slashing"]["missed_blocks"] = []
g["validators"] = [{"address": "", "pub_key": pk, "power": str(local_tokens // 10**6), "name": "rehearsal"}]

# fund the proposer and add its tokens to the bonded pool and the supply
balances = app["bank"]["balances"]
funds = 10**12
balances.append({"address": alice, "coins": [{"denom": "ulava", "amount": str(funds)}]})
for s in app["bank"]["supply"]:
    if s["denom"] == "ulava":
        s["amount"] = str(int(s["amount"]) + funds + local_tokens)
app["bank"].setdefault("_rehearsal_note", "supply increased by the local validator's tokens and the proposer's funds")
app["auth"]["accounts"].append({"@type": "/cosmos.auth.v1beta1.BaseAccount", "address": alice, "pub_key": None, "account_number": "0", "sequence": "0"})

# governance that passes in seconds
params = app["gov"].get("params") or app["gov"].get("voting_params")
app["gov"]["params"] = {**app["gov"].get("params", {}),
    "min_deposit": [{"denom": "ulava", "amount": "10000000"}], "max_deposit_period": "60s",
    "voting_period": "20s", "expedited_voting_period": "10s", "quorum": "0.000000000000000001",
    "threshold": "0.500000000000000000", "veto_threshold": "0.334000000000000000",
    "expedited_threshold": "0.667000000000000000", "expedited_min_deposit": [{"denom": "ulava", "amount": "10000000"}],
    "min_initial_deposit_ratio": "0.000000000000000000", "burn_vote_quorum": False, "burn_proposal_deposit_prevote": False, "burn_vote_veto": True}
app["gov"]["proposals"] = []
app["gov"]["votes"] = []
app["gov"]["deposits"] = []
json.dump(g, open(out, "w"))
print("genesis written: validators=1, bonded pool before rehearsal =", bonded)
PY

# fast blocks, open REST
sed -i 's/^timeout_commit = .*/timeout_commit = "1s"/' "$HOME_DIR/config/config.toml"
sed -i 's/^enable = false/enable = true/' "$HOME_DIR/config/app.toml"
sed -i 's/^minimum-gas-prices = .*/minimum-gas-prices = "0ulava"/' "$HOME_DIR/config/app.toml"

# record the bonded pool and the provider's entries as exported, for the assertions
BONDED_BEFORE=$(jq -r '[.app_state.staking.delegations[] | .shares | split(".")[0] | tonumber] | add' "$EXPORT")
log "bonded self/third-party delegations in the export: $BONDED_BEFORE"

start_node() {
  local bin=$1
  "$bin" start --home "$HOME_DIR" --log_level info >> "$LOG" 2>&1 &
  NODE_PID=$!
  log "started $(basename "$bin") (pid $NODE_PID)"
}
height() { curl -s "$RPC/status" | jq -r '.result.sync_info.latest_block_height // "0"'; }
wait_height() {
  local target=$1 deadline=$(( $(date +%s) + ${2:-600} ))
  while [ "$(height)" -lt "$target" ]; do
    kill -0 "$NODE_PID" 2>/dev/null || fail "node exited (see $LOG)"
    [ "$(date +%s)" -lt "$deadline" ] || fail "timed out waiting for height $target"
    sleep 1
  done
}

# ---------------------------------------------------------------------------------------------
# 2. old binary: run, propose, vote, halt
# ---------------------------------------------------------------------------------------------
start_node "$LAVAD_OLD"
wait_height 3 900
CUR=$(height)
UPGRADE_HEIGHT=$(( CUR + BLOCKS_AHEAD + 20 ))   # room for the 20 s voting period
log "chain is live at height $CUR; upgrade at $UPGRADE_HEIGHT"

"$LAVAD_OLD" tx gov submit-legacy-proposal software-upgrade "$UPGRADE_NAME" \
  --title "Upgrade to $UPGRADE_NAME" --description "provider stake reconciliation rehearsal" \
  --upgrade-height "$UPGRADE_HEIGHT" --no-validate --deposit 10000000ulava \
  --from alice --keyring-backend test --home "$HOME_DIR" --chain-id "$CHAIN_ID" --node "$RPC" \
  --gas auto --gas-adjustment 1.5 --gas-prices "$GASPRICE" -y >> "$LOG" 2>&1
sleep 3
PROPOSAL_ID=$(curl -s "$REST/cosmos/gov/v1/proposals?pagination.limit=1&pagination.reverse=true" | jq -r '.proposals[0].id')
[ -n "$PROPOSAL_ID" ] && [ "$PROPOSAL_ID" != "null" ] || fail "proposal not found"
"$LAVAD_OLD" tx gov vote "$PROPOSAL_ID" yes \
  --from alice --keyring-backend test --home "$HOME_DIR" --chain-id "$CHAIN_ID" --node "$RPC" \
  --gas auto --gas-adjustment 1.5 --gas-prices "$GASPRICE" -y >> "$LOG" 2>&1
log "proposal $PROPOSAL_ID submitted and voted"

# the old binary stops at the upgrade height
while kill -0 "$NODE_PID" 2>/dev/null; do
  H=$(height)
  if [ "$H" -ge "$UPGRADE_HEIGHT" ]; then break; fi
  sleep 2
done
STATUS=$(curl -s "$REST/cosmos/gov/v1/proposals/$PROPOSAL_ID" | jq -r '.proposal.status')
[ "$STATUS" = "PROPOSAL_STATUS_PASSED" ] || fail "proposal status is $STATUS"
grep -q "UPGRADE \"$UPGRADE_NAME\" NEEDED" "$LOG" || fail "the old binary did not halt for the upgrade (see $LOG)"
kill "$NODE_PID" 2>/dev/null || true; wait "$NODE_PID" 2>/dev/null || true
log "old binary halted at the upgrade height"

# ---------------------------------------------------------------------------------------------
# 3. new binary: the upgrade handler runs in the first block
# ---------------------------------------------------------------------------------------------
start_node "$LAVAD_NEW"
wait_height "$UPGRADE_HEIGHT" 900
log "upgrade block $UPGRADE_HEIGHT produced"
if grep -q "panic" "$LOG"; then fail "panic in the node log after the upgrade (see $LOG)"; fi
grep -q "provider stake reconciliation" "$LOG" || fail "the reconciliation did not log anything"

# ---------------------------------------------------------------------------------------------
# 4. assertions
# ---------------------------------------------------------------------------------------------
# 4a. the incident's provider: five entries of 100 LAVA, all frozen
for chain in "${INCIDENT_CHAINS[@]}"; do
  ENTRY=$(curl -s "$REST/lavanet/lava/pairing/provider/$INCIDENT_PROVIDER/$chain")
  STAKE=$(echo "$ENTRY" | jq -r '(.stakeEntries // .stake_entries)[0].stake.amount')
  APPLIED=$(echo "$ENTRY" | jq -r '(.stakeEntries // .stake_entries)[0] | (.stake_applied_block // .stakeAppliedBlock)')
  [ "$STAKE" = "$INCIDENT_STAKE_AFTER" ] || fail "$chain: stake is $STAKE, expected $INCIDENT_STAKE_AFTER"
  [ "$APPLIED" = "$FROZEN_BLOCK" ] || fail "$chain: entry is not frozen (stake_applied_block=$APPLIED)"
  log "$chain: 100 LAVA, frozen"
done

# 4b. exactly EXPECTED_CORRECTIONS reconciliation events in the upgrade block
EVENTS=$(curl -s "$RPC/block_results?height=$UPGRADE_HEIGHT" | jq '[.result.begin_block_events[]?, .result.end_block_events[]?, (.result.finalize_block_events[]? // empty)] | map(select(.type | test("provider_stake_reconciled"))) | length')
[ "$EVENTS" = "$EXPECTED_CORRECTIONS" ] || fail "found $EVENTS provider_stake_reconciled events in block $UPGRADE_HEIGHT, expected $EXPECTED_CORRECTIONS"
log "$EVENTS providers reconciled in the upgrade block"
grep "provider stake reconciled" "$LOG" | sed 's/^/    /'

# 4c. bonded tokens unchanged: the sum of all delegations is what the export held
BONDED_AFTER=$(curl -s "$REST/cosmos/staking/v1beta1/delegations/$ALICE" >/dev/null; curl -s "$REST/cosmos/staking/v1beta1/pool" | jq -r '.pool.bonded_tokens')
log "bonded pool after the upgrade: $BONDED_AFTER (export delegations $BONDED_BEFORE + local validator)"
python3 - "$WORKDIR/alice.json" "$BONDED_AFTER" "$BONDED_BEFORE" "$HOME_DIR/config/genesis.json" <<'PY'
import json, sys
after, before = int(sys.argv[2]), int(sys.argv[3])
g = json.load(open(sys.argv[4]))
local = int(g["app_state"]["staking"]["validators"][0]["tokens"])
expected = before + local
assert after == expected, f"bonded pool {after} != export delegations {before} + local validator {local} = {expected}"
print("bonded pool unchanged by the upgrade")
PY

# 4d. every provider's entries add up to its vault's delegation
python3 - "$REST" <<'PY'
import json, sys, urllib.request
rest = sys.argv[1]
def get(path):
    with urllib.request.urlopen(rest + path, timeout=120) as r:
        return json.load(r)
metadata = get("/lavanet/lava/epochstorage/provider_metadata/")
metadata = metadata.get("MetaData") or metadata.get("meta_data") or metadata.get("metaData") or []
bad = checked = 0
for m in metadata:
    provider, vault = m["provider"], m["vault"]
    recorded = 0
    for chain in m["chains"]:
        r = get(f"/lavanet/lava/pairing/provider/{provider}/{chain}")
        for e in (r.get("stakeEntries") or r.get("stake_entries") or []):
            amount = int(e["stake"]["amount"])
            assert amount > 0, f"non-positive stake for {provider} on {chain}"
            recorded += amount
    d = get(f"/lavanet/lava/dualstaking/delegator_providers/{vault}?with_pending=false")
    self_del = sum(int(x["amount"]["amount"]) for x in d.get("delegations", []) if x["provider"] == provider)
    checked += 1
    if self_del != recorded:
        bad += 1
        print(f"NOT BACKED: {provider} recorded {recorded} self delegation {self_del}")
assert bad == 0, f"{bad} providers are not backed after the upgrade"
print(f"{checked} providers checked: every one is backed by its self delegation")
PY

# 4e. the chain keeps running
wait_height $(( UPGRADE_HEIGHT + POST_UPGRADE_BLOCKS )) 1200
if grep -q "panic" "$LOG"; then fail "panic within $POST_UPGRADE_BLOCKS blocks after the upgrade (see $LOG)"; fi
log "$POST_UPGRADE_BLOCKS blocks after the upgrade, no panic"

echo
echo "REHEARSAL PASSED: $UPGRADE_NAME on the export $EXPORT (log: $LOG)"
