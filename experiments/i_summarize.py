import json,sys,statistics as st
out=sys.argv[1]
A=[json.loads(l) for l in open(f"{out}/agent.jsonl")]
print("== A. agent CPU (cores) and RSS by keyframe interval: median [min-max] over reps")
by={}
for r in A: by.setdefault(r["cond"],[]).append(r)
base=st.median([r["cores"] for r in by.get("off",[])]) if "off" in by else None
for c in ["off","every1","every2","every5"]:
    if c not in by: continue
    v=[r["cores"] for r in by[c]]; rss=[r["rss_kb"]/1024 for r in by[c]]
    kf=by[c][-1]["kf"]; store=(kf or {}).get("store") or {}; last=(kf or {}).get("last") or {}
    d=f"  vs off {((st.median(v)/base-1)*100):+.0f}%" if base else ""
    print(f"{c:7} cores {st.median(v):.4f} [{min(v):.4f}-{max(v):.4f}]{d}  rss {st.median(rss):.1f} MB  keyframes kept {store.get('keyframes')} store {store.get('bytes',0)/2**20:.1f} MB  last wall {last.get('wall_us')} us skew {last.get('read_skew_us')} us")
print("\n== B. storage per keyframe (bytes)")
for l in open(f"{out}/encode.jsonl"):
    e=json.loads(l)
    print(f"{e['label']:7} procs {e['processes']} sockets {e['sockets']} | mem {e['mem_bytes_per_kf']:>9,} | full json {e['full_json_per_kf']:>9,} gz {e['full_gz_per_kf']:>8,} | delta json {e['delta_json_per_kf']:>8,} gz {e['delta_gz_per_kf']:>7,} | encode cpu full {e['encode_cpu_us_full']/1e3:.1f} ms delta {e['encode_cpu_us_delta']/1e3:.1f} ms (30 kf) | roundtrip {e['delta_roundtrip_ok']}")
    print(f"        120 s at 2 s = 61 keyframes: mem {61*e['mem_bytes_per_kf']/2**20:.1f} MB, bundle full gz {61*e['full_gz_per_kf']/2**20:.2f} MB vs delta gz {61*e['delta_gz_per_kf']/2**20:.2f} MB")
