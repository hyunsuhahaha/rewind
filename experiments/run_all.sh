#!/bin/bash
# Runs experiments A-D sequentially and prints a scorecard.
# Scoring uses ground truth AFTER the fact; the analyzer never sees it.
cd "$(dirname "$0")/.."
EXPS=${EXPS:-"a_cpu_contention b_disk_saturation c_tcp_loss d_observer_overload"}
[ -n "$KEEP_BUNDLES" ] || rm -rf results/bundles
for e in $EXPS; do
  rm -rf "results/$e"
  echo "=== $e"
  timeout 600 bash "experiments/$e.sh" > "/tmp/rewind-$e.out" 2>&1
  echo "exit=$?"
  sleep 5
done
python3 - <<'PY'
import json,os
print("\n=== scorecard")
for e,cat in [("a_cpu_contention","cpu"),("b_disk_saturation","disk"),("c_tcp_loss","network"),("d_observer_overload",None)]:
    d=f"results/{e}"
    try:
        s=json.load(open(f"{d}/summary.json"))
    except Exception as ex:
        print(f"{e}: NO SUMMARY ({ex})"); continue
    gt=json.load(open(f"{d}/ground_truth.json")) if os.path.exists(f"{d}/ground_truth.json") else {}
    fp=json.load(open(f"{d}/pre_injection_incidents.json")) if os.path.exists(f"{d}/pre_injection_incidents.json") else []
    top=s["candidates"][0]
    cat_of={"cpu_contention":"cpu","disk_saturation":"disk","tcp_loss":"network"}
    print(f"{e}: trigger={s['trigger']['type']} detect={gt.get('detect_latency_s')}s pre={s['pre_seconds']:.1f}s/{s['pre_events']}ev "
          f"post={s['post_seconds']:.1f}s top={top['id']}({top['verdict']}) "
          f"correct={cat is None or (cat_of.get(top['id'])==cat and top['verdict']!='not_supported')} "
          f"verify={s['verify_ok']} false_pos_before_injection={len(fp)} lost={sum(s['kernel_lost'].values())}")
PY
