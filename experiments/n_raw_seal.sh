#!/usr/bin/env bash
# Experiment N: incident persistence cost, current path vs raw seal.
#   write        bundle.Write at incident time (decode+JSON+gzip+fsync+keyframe replay+analysis)
#   seal / sealz bundle.Seal at incident time (raw bytes, one fsync; sealz = DEFLATE level 1)
#   mat / matz   bundle.Materialize later (the deferred part of the same work)
# Each mode runs in its own process (cmd/sealbench). Run on a local
# filesystem (not /mnt/c). Usage: n_raw_seal.sh BIN OUTDIR [REPS] [HOG]
#   HOG>0 runs that many busy loops during every measurement (CPU contention)
set -euo pipefail
BIN=${1:?sealbench binary}; OUT=${2:?output dir}; REPS=${3:-5}; HOG=${4:-0}
mkdir -p "$OUT"; RES="$OUT/results.jsonl"; : > "$RES"
WORK=$(mktemp -d); trap 'rm -rf "$WORK"; [ -n "${HOGS:-}" ] && kill $HOGS 2>/dev/null || true' EXIT
HOGS=""
if [ "$HOG" -gt 0 ]; then for i in $(seq "$HOG"); do (while :; do :; done) & HOGS="$HOGS $!"; done; fi
run() { "$BIN" -label "rep=$1 hog=$HOG" "${@:2}" >> "$RES"; }
for rep in $(seq "$REPS"); do
  for order in a b; do
    d=$WORK/$rep$order; rm -rf "$d"; mkdir -p "$d/w" "$d/s" "$d/z"
    if [ $order = a ]; then
      run $rep -mode write -dir "$d/w"; run $rep -mode seal -dir "$d/s"; run $rep -mode sealz -dir "$d/z"
    else
      run $rep -mode sealz -dir "$d/z"; run $rep -mode seal -dir "$d/s"; run $rep -mode write -dir "$d/w"
    fi
    run $rep -mode materialize -dir "$d/s" -label "rep=$rep hog=$HOG src=seal"
    run $rep -mode materialize -dir "$d/z" -label "rep=$rep hog=$HOG src=sealz"
    rm -rf "$d"
  done
done
echo "wrote $RES"
