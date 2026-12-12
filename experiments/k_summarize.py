import json, sys, statistics as st, collections
out = sys.argv[1]
rows = [json.loads(l) for l in open(out + "/runs.jsonl")]
by = collections.defaultdict(list)
for r in rows:
    by[(r["component"], r["label"])].append(r)
labels = []
for r in rows:
    if r["label"] not in labels: labels.append(r["label"])
comps = []
for r in rows:
    if r["component"] not in comps: comps.append(r["component"])
print("== per-collection CPU us, median over reps of per-rep p50 [min-max]; wall p95 us; json bytes")
print(f"{'component':<12}" + "".join(f"{l:>30}" for l in labels) + f"{'json B':>10}")
for c in comps:
    line = f"{c:<12}"
    jb = 0
    for l in labels:
        v = by.get((c, l), [])
        if not v:
            line += f"{'-':>30}"; continue
        cpu = [x["cpu_us_p50"] for x in v]; w95 = [x["wall_us_p95"] for x in v]
        err = sum(x["errors"] for x in v)
        cell = f"{st.median(cpu):.0f} [{min(cpu):.0f}-{max(cpu):.0f}] w95 {st.median(w95):.0f}" + (" ERR" if err else "")
        line += f"{cell:>30}"
        jb = v[-1]["json_bytes"]
    print(line + f"{jb:>10}")
errs = {(r["component"], r["last_error"]) for r in rows if r["errors"]}
for c, e in sorted(errs):
    print(f"error {c}: {e}")
