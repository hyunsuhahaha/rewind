import json, sys, collections
out = sys.argv[1]
rows = [json.loads(l) for l in open(out + "/indicators.jsonl")]
scen = []
for r in rows:
    if r["label"] not in scen: scen.append(r["label"])
comps = ["process", "socket", "sched", "memory", "slab", "disk", "netstat", "cgroup", "kmsg", "interrupts", "limits"]
reps = collections.defaultdict(list)
for r in rows: reps[r["label"]].append(r)

print("== A. expected (cause-naming) indicators: fired in how many reps")
for s in scen:
    rs = reps[s]; exp = rs[0]["expect"]
    cells = []
    for e in exp:
        n = sum(1 for r in rs if any(f"{i['component']}.{i['name']}" == e and i["fired"] for i in r["indicators"]))
        vals = [next((i for i in r["indicators"] if f"{i['component']}.{i['name']}" == e), None) for r in rs]
        v = " / ".join(f"{x['value']:.3g} (base {x['baseline']:.3g})" if x else "n/a" for x in vals)
        cells.append(f"{e} {n}/{len(rs)} [{v}]")
    ok = all(sum(1 for r in rs if any(f"{i['component']}.{i['name']}" == e and i['fired'] for i in r['indicators'])) == len(rs) for e in exp[:1])
    print(f"{s:<18} {'PASS' if ok else 'MISS'}  " + "; ".join(cells))

print("\n== B. component x scenario: indicators fired (all reps / any rep). * = component holds an expected indicator")
print(f"{'':<18}" + "".join(f"{c:>11}" for c in comps))
for s in scen:
    rs = reps[s]; exp = rs[0]["expect"]
    line = f"{s:<18}"
    for c in comps:
        per = [{i["name"] for i in r["indicators"] if i["component"] == c and i["fired"]} for r in rs]
        allr = set.intersection(*per) if per else set()
        anyr = set.union(*per) if per else set()
        mark = "*" if any(e.startswith(c + ".") for e in exp) else " "
        cell = f"{len(allr)}/{len(anyr)}{mark}" if anyr else f"-{mark}"
        line += f"{cell:>11}"
    print(line)

print("\n== C. unexpected indicators that fired in every rep (secondary effects or noise)")
for s in scen:
    rs = reps[s]; exp = set(rs[0]["expect"])
    per = [{f"{i['component']}.{i['name']}" for i in r["indicators"] if i["fired"]} for r in rs]
    extra = sorted(set.intersection(*per) - exp) if per else []
    print(f"{s:<18} {', '.join(extra) or '-'}")

print("\n== D. per component: scenarios where it named the cause (an expected indicator fired in every rep)")
for c in comps:
    named = []
    for s in scen:
        rs = reps[s]
        for e in rs[0]["expect"]:
            if e.startswith(c + ".") and all(any(f"{i['component']}.{i['name']}" == e and i["fired"] for i in r["indicators"]) for r in rs):
                named.append(s); break
    print(f"{c:<11} {', '.join(named) or '-'}")
kd = [(r["label"], i["detail"]) for r in rows for i in r["indicators"] if i.get("detail") and i["fired"]]
if kd:
    print("\n== E. details (kmsg lines / slab cache)")
    seen = set()
    for s, d in kd:
        if (s, d[:80]) in seen: continue
        seen.add((s, d[:80])); print(f"{s:<18} {d[:200]}")
