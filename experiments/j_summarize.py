import json,sys,glob,statistics as st
out=sys.argv[1]
rows=[json.loads(l) for l in open(f"{out}/eval.jsonl")]
print("== socket table at random instants vs independent ground truth (TIME_WAIT/NEW_SYN_RECV minisockets excluded)")
print("   score = matching (socket, state) / union of both tables")
by={}
for r in rows:
    iv=r["label"].split(",")[0]; by.setdefault(iv,[]).append(r)
    print(f"{r['label']:14} points {r['points']:3}  events {r['tcp_state_events']:6}  keyframe only: median {r['keyframe_only_median']:.4f} min {r['keyframe_only_min']:.4f}  | keyframe+events: median {r['with_events_median']:.4f} min {r['with_events_min']:.4f}")
print("\n== by keyframe age bucket (all reps pooled): mean score, mean wrong rows")
for iv,rs in by.items():
    pts=[p for r in rs for p in r["detail"]]
    for lo,hi in [(0,500),(500,1000),(1000,2000),(2000,3500),(3500,6000)]:
        b=[p for p in pts if lo<=p["base_age_ms"]<hi]
        if not b: continue
        print(f"{iv:9} age {lo:>4}-{hi:<4} ms  n={len(b):3}  keyframe only {st.mean(p['keyframe_only'] for p in b):.4f} ({st.mean(p['kf_only_wrong'] for p in b):6.1f} wrong)  | +events {st.mean(p['keyframe_plus_events'] for p in b):.4f} ({st.mean(p['events_wrong'] for p in b):5.1f} wrong)  truth ~{st.mean(p['truth_sockets'] for p in b):.0f} sockets")
print("\n== per-incident self-check (state-summary.json recon_check)")
for f in sorted(glob.glob(f"{out}/state-summary-*.json")):
    s=json.load(open(f)); rc=s.get("recon_check") or {}
    print(f"{f.split('state-summary-')[1][:-5]:6} match_rate {rc.get('match_rate')} compared {rc.get('compared_sockets')} only_recon {rc.get('only_reconstructed')} only_kf {rc.get('only_keyframe')} state_diff {rc.get('state_diff')} gap {rc.get('keyframe_after_trigger_ns',0)/1e6:.2f} ms base_age {rc.get('base_age_ns',0)/1e6:.0f} ms events {rc.get('events_applied')} sampled_out {rc.get('events_sampled_out',0)} lost {rc.get('events_lost',0)}")
