#!/usr/bin/env bash
# Full experiment O: default policy (all four modes incl. no-agent baseline)
# and heavy policy (buffers full), disk and cpu faults, REPS repetitions.
# usage: o_run_all.sh BIN OUTDIR [REPS]
set -u
HERE=$(cd "$(dirname "$0")" && pwd); BIN=$1; OUT=$2; REPS=${3:-3}
{ uname -r; nproc; free -m | sed -n 2p; df -h "$(dirname "$OUT")" | tail -1; "$BIN" check 2>&1 | tail -1; date -Is; } > "$OUT.env.txt" 2>&1 || true
"$HERE/o_dynamic_seal.sh" "$BIN" "$OUT/default" "$REPS" "disk cpu" "off write raw auto"
POLICY="$HERE/o_policy_heavy.json" "$HERE/o_dynamic_seal.sh" "$BIN" "$OUT/heavy" "$REPS" "disk cpu" "write raw auto"
date -Is >> "$OUT.env.txt"
