import json,sys,statistics as st
out=sys.argv[1]
rows=[json.loads(l) for l in open(f"{out}/runs.jsonl")]
g={}
for r in rows:
    tgt,scale,load,rep=r["label"].split(",")
    g.setdefault((tgt,int(scale),load,r["method"]),[]).append(r)
S={}
print("== per keyframe section: median over reps [min-max] of each rep's p50 / p95 wall and CPU per snapshot")
print(f"{'target':8} {'scale':>6} {'load':5} {'method':11} {'records':>8} {'wall p50 us':>18} {'wall p95 us':>18} {'cpu us/snap':>20} {'syscalls':>9}  cores@1s  @5s")
for k in sorted(g):
    v=g[k]; f=lambda key:[x[key] for x in v]
    m=lambda key:st.median(f(key)); rng=lambda key:f"{m(key):8.0f} [{min(f(key)):.0f}-{max(f(key)):.0f}]"
    cpu=m("cpu_us_per_snap")
    print(f"{k[0]:8} {k[1]:>6} {k[2]:5} {k[3]:11} {st.median(f('records')):>8.0f} {rng('wall_p50_us'):>18} {rng('wall_p95_us'):>18} {rng('cpu_us_per_snap'):>20} {m('syscalls_est'):>9.0f}  {cpu/1e6:.4f}  {cpu/5e6:.4f}")
    S["|".join(map(str,k))]={"records":st.median(f("records")),"wall_p50_us":m("wall_p50_us"),"wall_p95_us":m("wall_p95_us"),"cpu_us":cpu,"syscalls":m("syscalls_est"),
       "reps":[{"p50":x["wall_p50_us"],"p95":x["wall_p95_us"],"cpu":x["cpu_us_per_snap"]} for x in v]}
print("\n== ratios (baseline method / bpf_iter), median CPU per snapshot")
for k in sorted(g):
    if k[3] in ("tasks-proc","tcp-proc","tcp-diag"):
        it=(k[0],k[1],k[2],"tasks-iter" if k[0]=="tasks" else "tcp-iter")
        if it in g:
            a=st.median([x["cpu_us_per_snap"] for x in g[k]]); b=st.median([x["cpu_us_per_snap"] for x in g[it]])
            a95=st.median([x["wall_p95_us"] for x in g[k]]); b95=st.median([x["wall_p95_us"] for x in g[it]])
            print(f"{k[0]:8} {k[1]:>6} {k[2]:5} {k[3]:10} cpu x{a/b if b else 0:5.1f}   wall p95 x{a95/b95 if b95 else 0:5.1f}")
json.dump(S,open(f"{out}/summary.json","w"),indent=1)
