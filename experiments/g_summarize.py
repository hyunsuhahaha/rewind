import csv,json,sys,statistics as st
out=sys.argv[1]
def q(h,p):
    n=sum(h); acc=0
    for i,c in enumerate(h):
        acc+=c
        if n and acc>=p*n: return 0 if i==0 else 2**(i-1)  # lower bound of log2(us) bucket
    return None
print("== agreement (same switches, both methods)")
for l in open(f"{out}/agreement.jsonl"):
    j=json.loads(l); a=j["acc"]; b=a["Both"] or 1
    print(f"{j['load']:11s} switches={a['Switches']:>9} both={a['Both']/max(a['Switches'],1)*100:5.1f}% only_tls={a['OnlyTls']} only_si={a['OnlySi']} neither={a['Neither']}"
          f" | agree(<=10us)={a['Agree']/b*100:5.1f}% si_less={a['SiLess']/b*100:5.2f}% si_more={a['SiMore']/b*100:5.2f}%"
          f" | mean tls {a['SumTlsNs']/b/1e3:.1f}us si {a['SumSiNs']/b/1e3:.1f}us"
          f" | p50 tls>={q(a['TlsLog2'],.5)} si>={q(a['SiLog2'],.5)} p99 tls>={q(a['TlsLog2'],.99)} si>={q(a['SiLog2'],.99)} us")
rows=list(csv.DictReader(open(f"{out}/cost.csv")))
print("== lru vs tls (agent backends) on the same switches")
for l in open(f"{out}/agreement.jsonl"):
    j=json.loads(l); a=j["acc"]; b=a["LtBoth"] or 1
    print(f"{j['load']:11s} both={a['LtBoth']} agree(<=1us)={a['LtAgree1us']/b*100:.3f}% mean|diff|={a['LtSumAbsdiffNs']/b:.0f}ns only_tls={a['LtOnlyTls']} only_lru={a['LtOnlyLru']}")
print("== cost: stress-ng --switch throughput (median [min-max])")
base=None
for c in ("none","si","tls"):
    v=[float(r["rate"]) for r in rows if r["cond"]==c and r["rate"]!="nan"]
    m=st.median(v); base=base or m
    print(f"{c:5s} {m:.0f} [{min(v):.0f}-{max(v):.0f}] ({(m/base-1)*100:+.1f}%)")
print("== kernel:", open(f"{out}/kernel.json").read().strip())
