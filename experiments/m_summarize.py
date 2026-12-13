#!/usr/bin/env python3
"""Experiment M summary: detection (automatic trigger) and identification
(investigation engine) per scenario, with the shipped defaults."""
import json, sys, collections

out = sys.argv[1]
rows = [json.loads(l) for l in open(f"{out}/results.jsonl")]
# detection is decided by the bundle's own trigger, not by whether the driver
# saw the manifest inside its wait: a trigger that fired at +11.9 s but
# persisted after the 12 s wait was recorded as "manual" by the driver
for r in rows:
    if r.get("trigger_type") and r["trigger_type"] != "manual":
        r["trigger"] = "auto"
if "--last" in sys.argv:
    r = rows[-1]
    print(f"   {r['trigger']:6} {r['trigger_type']:15} +{r['latency_s']}s  top={r['top']['id']}({r['top']['verdict']})"
          f"  expected rank={r['expected_rank']} {r['expected_verdict']}  culprit_named={r.get('culprit_named')}  entities={r['entities']}")
    sys.exit(0)
by = collections.OrderedDict()
for r in rows:
    by.setdefault(r["scenario"], []).append(r)

print("== per scenario (each rep): detection, then identification")
print(f"{'scenario':18} {'detected':10} {'trigger':16} {'latency':>8}  {'top candidate':34} {'expected':22} rank verdict")
for s, rs in by.items():
    for r in rs:
        det = "auto" if r["trigger"] == "auto" else "MISSED"
        lat = f"+{r['latency_s']}s" if r["trigger"] == "auto" else "-"
        top = f"{r['top']['id']} ({r['top']['verdict']})"
        print(f"{s:18} {det:10} {r['trigger_type']:16} {lat:>8}  {top:34} {r['expected'] or '(none)':22} {r['expected_rank'] or '-':>4} {r['expected_verdict'] or '-'}")

# controls: scenarios with no expected cause (no_fault, and gap controls such
# as dns_timeout); everything else is a fault run
faults = {s: rs for s, rs in by.items() if rs[0]["expected"]}
controls = {s: rs for s, rs in by.items() if not rs[0]["expected"]}
n = sum(len(rs) for rs in faults.values())
det = sum(r["trigger"] == "auto" for rs in faults.values() for r in rs)
top1 = sum(r["expected_rank"] == 1 for rs in faults.values() for r in rs)
sup = sum(r["expected_rank"] == 1 and r["expected_verdict"] == "supported" for rs in faults.values() for r in rs)
wrong_sup = sum(bool(r["others_supported"]) for rs in faults.values() for r in rs)
print()
print("== totals over fault runs")
print(f"detected automatically         {det}/{n}")
print(f"expected cause ranked first    {top1}/{n}   (of which 'supported': {sup})")
print(f"runs with another cause also 'supported'  {wrong_sup}/{n}")
lat = sorted(r["latency_s"] for rs in faults.values() for r in rs if r["trigger"] == "auto")
if lat:
    print(f"detection latency (auto)       median {lat[len(lat)//2]} s, max {lat[-1]} s")
fb = sum(r["false_triggers_in_baseline"] for r in rows)
print(f"false triggers during baselines {fb} (over {len(rows)} baselines of the run)")
for s, nf in controls.items():
    print(f"{s} (control): auto triggers {sum(r['trigger']=='auto' for r in nf)}/{len(nf)}, verdicts {[r['verdict'] for r in nf]}, "
          f"top {[r['top']['id']+'/'+r['top']['verdict'] for r in nf]}, supported causes {[r['others_supported'] for r in nf]}")
cul = [r for rs in faults.values() for r in rs if r.get("culprit")]
if cul:
    print(f"culprit named by the expected cause  {sum(bool(r['culprit_named']) for r in cul)}/{len(cul)}")
trig = collections.Counter(r["trigger_type"] for rs in faults.values() for r in rs if r["trigger"] == "auto")
if trig:
    print(f"automatic triggers by rule     {dict(trig)}")
missed = sorted({s for s, rs in faults.items() if any(r["trigger"] != "auto" for r in rs)})
print(f"not detected in at least one rep: {', '.join(missed) or '-'}")
