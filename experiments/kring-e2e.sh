#!/bin/sh
# End-to-end check of the kernel history ring (docs/kernel-ring.md):
# start the agent in user mode, switch to kernel history (sampled, then
# full), trigger manually under load, verify the bundles.
# Needs root, kernel >= 5.12, stress-ng, curl, python3. Run from the repo.
set -eu
OUT=${OUT:-results/kring-e2e}
DIR=$(mktemp -d)
mkdir -p "$OUT"
go build -o /tmp/rewind ./cmd/rewind
/tmp/rewind agent --bundle-dir "$DIR" --listen 127.0.0.1:9090 --capture 5s --cooldown 2s --no-auto-trigger --keyframes=false --kernel-ring=on \
	--seal=false >"$OUT/agent.log" 2>&1 &
AGENT=$!
trap 'kill $AGENT 2>/dev/null || true' EXIT
for i in $(seq 50); do curl -sf localhost:9090/readyz >/dev/null && break; sleep 0.2; done
api() { curl -sf -H "Content-Type: application/json" "$@"; }
ver() { api localhost:9090/api/control | python3 -c 'import json,sys; print(json.load(sys.stdin)["controls"]["version"])'; }
hist() { api localhost:9090/api/status | python3 -c 'import json,sys; h=json.load(sys.stdin)["status"]["history_store"]; k=h["kernel"]; print(h["store"],h["record"],"full=",h["recording_full"],"slots",k["slots_per_cpu"],"records",k["records"],"retained_s",round(k["min_retained_s"],2),round(k["max_retained_s"],2),"seen/s",round(h["seen_per_s"]),"emitted/s",round(h["emitted_per_s"]),"max_mb",h["max_kernel_mb"])'; }
patch() { api -X PATCH localhost:9090/api/control -d "{\"base_version\":$(ver),\"actor\":\"e2e\",\"reason\":\"test\",\"history\":$1}"; echo; }
trig() {
	stress-ng --cpu "$(nproc)" --cpu-method matrixprod -t 6s --quiet &
	SP=$!
	sleep 3
	api -X POST localhost:9090/api/trigger -d "{\"note\":\"$1\"}"; echo
	wait $SP
	for i in $(seq 60); do
		n=$(api localhost:9090/api/status | python3 -c 'import json,sys; d=json.load(sys.stdin); print(len([x for x in d["status"]["incidents"] or [] if x.get("state")=="persisted"]))' 2>/dev/null || echo 0)
		[ "$n" -ge "$2" ] && break; sleep 0.5
	done
}
echo "== user"; hist
trig user 1
echo "== kernel sampled 8MiB"; patch '{"store":"kernel","record":"sampled","kernel_mb":8}'; sleep 3; hist
trig kernel-sampled 2
echo "== kernel full"; patch '{"record":"full"}'; sleep 3; hist
trig kernel-full 3
echo "== resize 2MiB"; patch '{"kernel_mb":2}'; sleep 2; hist
echo "== full without kernel store (expect error)"; api -X PATCH localhost:9090/api/control -d "{\"base_version\":$(ver),\"actor\":\"e2e\",\"reason\":\"t\",\"history\":{\"store\":\"user\",\"record\":\"full\"}}" || echo "rejected"
echo "== auto"; patch '{"record":"auto","kernel_mb":32}'; sleep 3; hist
echo "== back to user"; patch '{"store":"user","record":"sampled"}'; hist
api localhost:9090/api/incidents | python3 -c '
import json,sys
for x in sorted(json.load(sys.stdin), key=lambda x: x["created_at"]):
    print(x["id"], "events", x["events"], "pre_s", round(x["pre_seconds"],1), "post_s", round(x["post_seconds"],1), "loss", x["event_loss"])'
for b in "$DIR"/*/; do
	[ -f "$b/manifest.json" ] || continue
	echo "== bundle $(basename "$b")"
	/tmp/rewind verify "$b" | python3 -c "import json,sys; r=json.load(sys.stdin); print(\"verify ok:\", r[\"ok\"], [c for c in r.get(\"checks\",[]) if not c.get(\"ok\",True)])"
	python3 - "$b" <<'PY'
import json,sys,os
b=sys.argv[1]
m=json.load(open(os.path.join(b,"manifest.json")))
cs=json.load(open(os.path.join(b,"capture-stats.json")))
kr=cs.get("kernel_ring")
print("note:", m["trigger"].get("note"), "end:", cs["end_reason"], "evicted_before_freeze:", m["loss"]["history_evicted_before_freeze"])
if kr:
    print("  kernel_ring", kr["record"], "pre", {k:kr["pre"][k] for k in ("records","overwritten","late_dropped","incomplete","wait_ns","read_ns")})
    print("  post", {k:kr["post"][k] for k in ("records","overwritten","late_dropped","incomplete")} if kr.get("post") else None, "post_before_swap", kr["post_before_swap"])
PY
done
cp "$DIR"/control-audit.jsonl "$OUT/" 2>/dev/null || true
