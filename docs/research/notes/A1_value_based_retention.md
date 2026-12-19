# A1. Value-, surprise-, or anomaly-aware retention/eviction for in-memory trace/telemetry buffers (prior art for REWIND direction A)

Scope: prior art for replacing REWIND's FIFO rolling buffer (120 s / 32 MiB, 104-byte sched/block/tcp records plus keyframes stored as row deltas) with "evict the unsurprising first" (direction A). Researched December 2026. The publication year is noted for each item.

---

## Q1. Which tracing, logging, or observability systems decide WHAT to keep by information value rather than age?

### Takeaway
Distributed tracing has a mature line of work on keeping data by its value, mainly from the Mace group: weighted sampling (2018), Sifter (SoCC'19), and Hindsight (NSDI'23). Mint (ASPLOS'25) and Tracezip (ISSTA'25) reduce volume by commonality instead. In all of these, value is a property of a *whole request/trace*. The decision is made at the export or sampling point, not inside a local always-on ring buffer. The closest system architecturally is Hindsight, and its local buffer still evicts by **LRU age among untriggered traces**, not by value.

### Cited Findings
**Hindsight: "The Benefit of Hindsight: Tracing Edge-Cases in Distributed Systems"** (Zhang, Xie, Anand, Vigfusson, Mace; NSDI 2023, pp. 321–339) — [USENIX](https://www.usenix.org/conference/nsdi23/presentation/zhang-lei), [arXiv 2202.05769](https://ar5iv.labs.arxiv.org/html/2202.05769)
- **Mechanism: retroactive sampling.** Every request is traced into a local buffer, and data is ingested only when a trigger fires. Each request leaves "breadcrumbs" in the agent on every machine it visits. A coordinator follows those breadcrumbs to collect the trace from all nodes — [USENIX](https://www.usenix.org/conference/nsdi23/presentation/zhang-lei)
- **Buffer:** a fixed, pre-allocated shared-memory pool (default 1 GB) split into 32 kB buffers, each holding one trace. Experiments also use 10 MB and 100 MB pools — [arXiv](https://ar5iv.labs.arxiv.org/html/2202.05769)
- **Eviction policy:** when the index exceeds 80% of the pool, the agent evicts the **least-recently-used *untriggered* trace**. Triggered traces are protected from eviction. Under overload, agents drop the lowest-priority triggers, chosen by consistent hashing of traceId so every agent drops the same ones. Reporting and eviction use weighted fair sharing across triggerIds, with per-trigger rate limits — [arXiv](https://ar5iv.labs.arxiv.org/html/2202.05769)
- **History ("event horizon"):** about 1 minute for a 1 GB pool. In the 2-service benchmark at 330 MB/s, the measured horizon was 5.2 s. With a 10 MB pool, coherence is about 100% at no trigger delay, 58% at 500 ms, and under 20% at 600 ms. With 100 MB it stays above 90% up to 3 s of delay and falls under 20% by 6.4 s — [arXiv](https://ar5iv.labs.arxiv.org/html/2202.05769)
- **Overhead:** about 8 ns per tracepoint and 70–230 ns per begin/end. Write throughput reaches 55 GB/s aggregate. Tracing 100% of requests at more than 200 MB/s per node costs under 3.5%. In the 2-service benchmark, throughput fell 0.9% at 0.3 cores — [arXiv](https://ar5iv.labs.arxiv.org/html/2202.05769)
- **Edge-case capture (93-service Alibaba topology, 1% edge cases):** Hindsight captured 99–100% at every tested throughput using up to 2.6 MB/s of network. Head sampling at 1% captured about 1%. Async tail sampling captured about 100% at 1k r/s but only 28% at 3k r/s, used up to 78 MB/s, and 98.8% of its captures were incoherent — [arXiv](https://ar5iv.labs.arxiv.org/html/2202.05769)

**Sifter: "Sifter: Scalable Sampling for Distributed Traces, without Feature Engineering"** (Las-Casas, Papakerashvili, Anand, Mace; SoCC 2019, Santa Cruz, pp. 312–324) — [MSR page](https://www.microsoft.com/en-us/research/?p=920223)
- **Mechanism:** a model learns common-case behavior from N-length paths in the trace stream. Its **prediction loss is the measure of how surprising a trace is.** Each loss is compared against the losses of the k most recent traces. The lowest-loss trace gets sampling probability about 0 and the highest gets the highest probability. If all losses are equal, sampling falls back to uniform. The model is updated on *every* trace, sampled or not, so it stays an unbiased model of the common case — [Sifter explainer blog](https://jivimberg.github.io/blog/2021/07/28/sifter-scalable-sampling-for-distributed-traces/), [MSR](https://www.microsoft.com/en-us/research/?p=920223)
- **Claims:** biases toward anomalous and outlier executions, robust to noisy and heterogeneous traces, scalable, and adapts to workload change — [MSR](https://www.microsoft.com/en-us/research/?p=920223)
- **Later critique:** a 2025 study found that tail-based biased samplers (Perch, Sifter, TraceMesh) cover more than 80% of abnormal traces but keep less than 1% of normal traces. That leaves almost no baseline for comparison during diagnosis. A separate paper notes that loss-based methods can still give anomalous traces low absolute probabilities, so some anomalies go unsampled — [Trace Sampling 2.0, arXiv 2509.13852](https://arxiv.org/pdf/2509.13852); [SampleHST, arXiv 2210.04595](https://arxiv.org/pdf/2210.04595)
- **Predecessor:** "Weighted Sampling of Execution Traces: Capturing More Needles and Less Hay" (Las-Casas, Mace, Guedes, Fonseca; SoCC 2018) — [MSR](https://www.microsoft.com/en-us/research/?p=920196)

**Mint: "Mint: Cost-Efficient Tracing with All Requests Collection via Commonality and Variability Analysis"** (Huang et al.; ASPLOS 2025, DOI 10.1145/3669940.3707287; arXiv 2411.04605) — [arXiv](https://arxiv.org/html/2411.04605v1)
- **Mechanism:** Mint replaces the "1 or 0" keep/drop sampling decision. Each trace is split into a **common pattern**, which is aggregated, and **variable parameters**, which are filtered. Every request keeps a coarse record, and only the variable part is withheld from the backend — [arXiv](https://arxiv.org/html/2411.04605v1)
- **Results:** captures all traces while cutting trace storage to an average of 2.7% and network overhead to an average of 4.2%. Deployed at Alibaba — [arXiv](https://arxiv.org/abs/2411.04605v1)
- Venue note: sources disagree on whether this was the 29th or 30th ASPLOS. The DOI places it in the 2025 proceedings — [OpenAlex](https://api.openalex.org/works/doi:10.1145%2F3669940.3707287)

**Tracezip: "Tracezip: Efficient Distributed Tracing via Trace Compression"** (Chen, Pu, Zheng; ISSTA 2025) — [arXiv 2502.06318](https://arxiv.org/html/2502.06318v2), [ISSTA](https://conf.researchr.org/details/issta-2025/issta-2025-papers/19/Tracezip-Efficient-Distributed-Tracing-via-Trace-Compression)
- **Mechanism:** a Span Retrieval Tree, a prefix-tree-like structure shared by services and the backend, deduplicates repeated key-values across spans. Built into the OpenTelemetry Collector — [arXiv](https://arxiv.org/html/2502.06318v2)
- **Results:** about 10–45% gain on top of gzip, bzip2, or lzma, with a few MB of overhead. This is lossless redundancy removal, not value-based eviction — [arXiv](https://arxiv.org/html/2502.06318v2)

**Canopy** (Kaldor et al., Facebook; SOSP 2017) — [PDF](https://cs.brown.edu/~jcmace/papers/kaldor2017canopy.pdf), [Morning Paper summary](https://blog.acolyer.org/2017/11/22/canopy-an-end-to-end-performance-tracing-and-analysis-system/)
- Sampling is driven by user configuration: token buckets and policies pushed through Configerator. Facebook reported about 1B traces/day, while one summary cites 1.3B/day. It is not a value or surprise model — [Morning Paper](https://blog.acolyer.org/2017/11/22/canopy-an-end-to-end-performance-tracing-and-analysis-system/), [Meta blog](https://research.facebook.com/blog/2017/10/facebook-sosp-papers-present-real-world-solutions-to-complex-system-challenges/)

**OpenTelemetry Collector `tail_sampling` processor (production)**
- Spans are buffered for `decision_wait` (default 30 s in the Alloy docs), then policies decide. `num_traces` caps how many traces are held in memory. When `block_on_overflow=false`, **old traces are evicted to make room, which is FIFO by age**. A `decision_cache` remembers decisions for longer than the span data is kept — [Grafana Alloy docs](https://grafana.com/docs/alloy/latest/reference/components/otelcol.processor.tail_sampling/)
- Elastic reports upstream changes that cut tail-sampling memory by up to 65%, plus Pebble disk-backed storage so `decision_wait`/`num_traces` can grow without OOM — [Elastic Observability Labs](https://www.elastic.co/observability-labs/blog/tail-sampling-memory-opentelemetry)
- Vendor guidance is to set `decision_wait` near p99 latency and `num_traces` near peak traffic — [Datadog blog](https://www.datadoghq.com/blog/control-trace-volume-with-opentelemetry-tail-based-sampling)

**Log reduction**
- Grafana Adaptive Logs clusters lines into patterns and recommends drop rates for patterns that were rarely *queried* over the past 15 days. This is driven by query value, not novelty — [Grafana docs](https://grafana.com/docs/grafana-cloud/adaptive-telemetry/adaptive-logs/introduction/)
- Rare log templates are about 20% of templates but less than 0.01% of messages, so value-aware dropping of frequent templates removes very little diagnostic signal — [TRAIL, arXiv 2609.25261](https://arxiv.org/pdf/2609.25261)

**Single-process flight recorders (FIFO baselines)**
- Go 1.25 `runtime/trace` FlightRecorder takes `MinAge` (default 10 s) and `MaxBytes` (default 10 MiB) as hints, and MaxBytes overrides MinAge. The window is purely age/size based — [Go source](https://go.dev/src/runtime/trace/flightrecorder.go), [Go blog](https://go.dev/blog/flight-recorder)
- In an old Linux ftrace ring-buffer patch, `record_disabled` was set "if an anomaly is detected." That preserves history by **freezing the buffer** rather than evicting selectively, which is the same as REWIND's current freeze-on-trigger — [LKML](https://lkml.iu.edu/hypermail/linux/kernel/0811.1/01226.html)

### Inferences
- "Surprise = model prediction loss" (Sifter) maps directly onto direction A. The differences are the unit of value (an event window or entity delta in REWIND vs a trace in Sifter) and the operation (eviction inside a fixed buffer vs an export sampling probability).
- Hindsight shows that local, always-on, trigger-retroactive buffering is accepted at NSDI. Its eviction is still age-based (LRU), so value-based eviction in its pool is unclaimed. It also reports retention as an "event horizon" and coherence vs trigger delay, which is the right way to evaluate late triggers in REWIND.
- Mint's commonality/variability split corresponds to "keep a coarse summary of predictable data, keep full detail for the residual." That is a more defensible form of A than deleting predictable records outright.

### Gaps
- I could not fetch the Sifter PDF (the MPI-SWS link returned 404), so its numeric results (sampling bias ratios, per-trace latency) are not recorded here.
- I did not verify Pythia (SoCC'19, Ates et al., automated instrumentation search) or the full TraceMesh/Perch/SampleHST numbers.
- Mint's per-dataset numbers and its handling of buffer memory on the agent were not extracted.

---

## Q2. Multi-resolution and time-decayed fidelity retention

### Takeaway
Retention where fidelity decays with age is standard in TSDBs (Thanos downsampling) and has formal backing in stream sketches (forward decay). These schemes trade *resolution* for *age*, uniformly and without regard to content. Direction A adds content-dependent fidelity, and the two combine naturally.

### Cited Findings
- **Thanos compactor:** retention is set separately for raw, 5 m, and 1 h resolutions. 5 m blocks are created once blocks exceed 40 h and 1 h blocks once they exceed 10 days. Downsampled blocks are stored *alongside* raw data, so savings come only from shorter raw retention. If retention windows are misaligned, raw data can be deleted before its downsampled copy exists, which has caused silent data loss in practice — [Thanos docs](https://thanos.io/tip/components/compact.md/), [GitHub discussion #6293](https://github.com/thanos-io/thanos/discussions/6293), [community write-up](https://dev.to/julienlau/thanos-tsdb-how-default-configurations-can-lead-to-silent-data-loss-57jh)
- **Forward decay** (Cormode, Shkapenyuk, Srivastava, Xu; ICDE 2009): decay weights are computed forward from a fixed landmark rather than backward from "now." This covers exponential decay, landmark windows, and polynomial decay, and the authors report little or no overhead in a production stream DBMS — [Cormode pubs](https://www.cs.ox.ac.uk/people/graham.cormode/pubs/html/CormodeShkapenyukSrivastavaXu09.html)
- **Related decayed aggregates:** decayed quantiles and heavy hitters (ICDE 2008) and out-of-order decayed aggregates (PODS 2008) — [Cormode pubs](https://www.cs.ox.ac.uk/people/graham.cormode/pubs/html/CormodeKornTirthapura08PODS.html)
- **Surveillance video aging (patents, not papers):** US6813312 reduces frame rate with age, for example 25 fps → 15 fps after 60 min → 2 fps after 180 min. US7760230B2 scores stored data by importance and then deletes, compresses, archives, or keeps it, explicitly replacing rollover overwrite. A further patent describes "progressive fading" storage for surveillance video — [US6813312](https://uspto.report/patent/grant/6813312), [US7760230B2](https://patents.google.com/patent/US7760230), [progressive fading](https://image-ppubs.uspto.gov/dirsearch-public/print/downloadPdf/11941282)

### Inferences
- For REWIND, a "graceful aging" baseline (B2: keep full records for the newest T seconds, then degrade older data to per-entity counters/histograms) has to be in the PoC. It is the strongest content-agnostic competitor to A. Any benefit A claims must exceed what B2 gives.
- The patent trail suggests importance-scored overwrite instead of rollover is old industrial practice in surveillance. A cannot claim novelty for the general idea, only for its instantiation: a learned baseline over kernel events in an eBPF flight recorder.

### Gaps
- I did not fetch primary sources for RRDtool RRA consolidation, Prometheus recording rules, Ganglia, or the exponential histograms of Datar–Gionis–Indyk–Motwani (SODA 2002). These are well known but uncited here.
- I did not survey academic (non-patent) video storage work, such as content-aware surveillance storage systems.

---

## Q3. Anomaly- and novelty-aware buffering in other domains (network capture, etc.)

### Takeaway
The Time Machine (Kornexl et al. IMC'05; Maier et al. SIGCOMM'08) is the strongest and most directly analogous precedent. It uses a content-aware but very simple heuristic, a per-connection byte cutoff that exploits heavy tails. That cutoff gave about 32x longer retention for similar buffer size in simulation, and in deployment kept about 4 days in place of hours. It also adds NIDS-driven dynamic re-prioritization of suspicious hosts. The eviction *within* each storage class stays a FIFO ring.

### Cited Findings
**Time Machine v1: "Building a Time Machine for Efficient Recording and Retrieval of High-Volume Network Traffic"** (Kornexl, Paxson, Dreger, Feldmann, Sommer; IMC 2005, pp. 267–272) — [USENIX HTML](https://static.usenix.org/event/imc05/tech/full_papers/kornexl/kornexl_html/index.html)
- **Mechanism:** store only the first N bytes of each connection. Each storage class, defined by a BPF filter, has its own cutoff, a RAM ring buffer, and a disk ring buffer; data evicted from RAM spills to disk. Example class: telnet with a 10 MB cutoff — [IMC'05](https://static.usenix.org/event/imc05/tech/full_papers/kornexl/kornexl_html/index.html)
- **Heavy tail:** 12–15% of connections exceed 20 KB but carry 87–99.86% of bytes — [IMC'05](https://static.usenix.org/event/imc05/tech/full_papers/kornexl/kornexl_html/index.html)
- **Retention gain:** at LBNL in simulation, a 20 KB cutoff with 4-day retention peaks at 68 GB, about the same as bulk recording with a 3-hour timeout (64 GB). That is **about 32x longer retention at equal space.** At NERSC, mean/peak buffer volume fell from 135/344 GB to 7.7/14.9 GB. Halving the cutoff cuts memory by only 1.40–1.50x — [IMC'05](https://static.usenix.org/event/imc05/tech/full_papers/kornexl/kornexl_html/index.html)
- **Operational results:** LBNL discarded about 98% of traffic and held 3–5 days of TCP in 90 GB of disk. MWN discarded about 85%. The previous static tcpdump filter (85 terms) recorded about 4% of traffic and missed relevant data. One break-in was diagnosed from an HTTP response retained for three days that bulk recording had missed. This is anecdotal; there was no systematic forensic recall study — [IMC'05](https://static.usenix.org/event/imc05/tech/full_papers/kornexl/kornexl_html/index.html)

**Time Machine v2: "Enriching Network Security Analysis with Time Travel"** (Maier, Sommer, Dreger, Feldmann, Paxson, Schneider; SIGCOMM 2008) — [PDF](https://www.icir.org/gregor/papers/sigcomm08-tm.pdf)
- 91–94% of connections are shorter than 10 KB, and 94–96% are shorter than 20 KB — [SIGCOMM'08](https://www.icir.org/gregor/papers/sigcomm08-tm.pdf)
- **MWN deployment:** 15 KB cutoff, 750 MB memory buffer, 2.1 TB disk buffer. Volume fell by about 90% from 3–6 TB/day, and average retention was 4.3 days. Retention in the memory tier is far shorter (minutes) — [SIGCOMM'08](https://www.icir.org/gregor/papers/sigcomm08-tm.pdf)
- **LBNL 2-week run:** 22.7 TB processed (155 Mbps average) was reduced to 0.6 TB by the cutoff — [SIGCOMM'08](https://www.icir.org/gregor/papers/sigcomm08-tm.pdf)
- **Value feedback:** the NIDS controls the TM dynamically. On an alert it disables the cutoff for that connection and moves the host into a "scanners" or "alarms" storage class with its own budget and retention. Over two weeks the NIDS sent 427 cutoff suspensions and moved 12,532 IPs to scanners and 592 to alarms. Scanners got a separate class so that the dominant scan noise would not shorten alarm retention — [SIGCOMM'08](https://www.icir.org/gregor/papers/sigcomm08-tm.pdf)
- **Stated loss:** a trojan download was recoverable but truncated at the 15 KB cutoff. Operators at LBNL kept running traditional bulk recording in parallel for more detail on problematic connections. The TM's cost is that data past the cutoff is gone — [SIGCOMM'08](https://www.icir.org/gregor/papers/sigcomm08-tm.pdf)
- **NIDS offload:** Bro's CPU fell from a 40% to a 28% mean when HTTP processing was offloaded to the TM — [SIGCOMM'08](https://www.icir.org/gregor/papers/sigcomm08-tm.pdf)
- The Zeek project page describes the Time Machine as BSD-licensed, with limited maintenance resources (page circa 2014) — [Zeek](https://old.zeek.org/community/time-machine.html)

### Inferences
- **The REWIND analogue of the TM cutoff is strong and cheap.** Per entity (pid, socket, cgroup), keep the first K events of each "episode" or repeated pattern, then keep only counters. A TM-style per-entity/per-pattern cutoff is a must-have PoC baseline. It is content-aware without being model-based, and it is the prior art that A must beat or explain.
- The TM's storage classes plus NIDS feedback are effectively "value-aware retention driven by an external detector." A differs by deriving value *intrinsically* (baseline-model surprise) instead of from an external alarm or a static heavy-tail heuristic.
- The TM's lesson on scan noise (give noise its own budget) applies directly to A. A noisy but "surprising" source, such as a fork storm, would otherwise take the whole budget, so the PoC needs per-class quotas.

### Gaps
- I found no academic primary sources on aircraft FDR/QAR or automotive EDR selective retention. As far as I know these are fixed-window or trigger-based (crash pulse freezes a pre/post window), but that is unverified here.
- I did not find event-camera work framed as retention. Event cameras emit only on change, which is change-based capture rather than eviction.

---

## Q4. Value-based eviction inside an always-on flight recorder or ring buffer with reported retention gains, and the risks

### Takeaway
I found **no** system or paper that evicts from a node-level, always-on kernel-event ring buffer by learned surprise and reports an X-fold history gain. The nearest pieces are:
- the Time Machine: a heuristic content cutoff in a ring buffer, about 32x retention;
- Hindsight: always-on local buffer with protected triggered data, but LRU eviction;
- Sifter: surprise-scored sampling at export.

The known risks are the same across them: unknown-unknowns that look normal, baseline drift, too little baseline data for comparison, and truncation of the actual causal payload.

### Cited Findings
- An extended web search for anomaly-aware ring-buffer eviction in always-on tracing returned only FIFO ring-buffer descriptions and freeze-on-anomaly patches. Nothing evicted by value — [LKML ring-buffer patch](https://lkml.iu.edu/hypermail/linux/kernel/0811.1/01226.html), [time-travel debugging patent describing FIFO always-on ring buffers](https://image-ppubs.uspto.gov/dirsearch-public/print/downloadPdf/10846199)
- **Risk: loss of normal baseline.** Biased samplers keep less than 1% of normal traces, which hampers comparative diagnosis — [arXiv 2509.13852](https://arxiv.org/pdf/2509.13852)
- **Risk: anomalies scored low.** Loss-based probabilities for anomalous traces can stay near 0, so anomalies are missed — [SampleHST](https://arxiv.org/pdf/2210.04595)
- **Risk: truncation of the decisive data.** The TM retained a trojan download only up to the 15 KB cutoff, and operators kept bulk recording in parallel — [SIGCOMM'08](https://www.icir.org/gregor/papers/sigcomm08-tm.pdf)
- **Risk: retention depends on load.** Hindsight's event horizon shrinks to 5.2 s at 330 MB/s, and coherence collapses when trigger delay exceeds the horizon (10 MB pool: 58% at 500 ms) — [Hindsight](https://ar5iv.labs.arxiv.org/html/2202.05769)
- **Risk: noise taking the budget.** The TM needed a separate scanner class because scanning dominates alerts — [SIGCOMM'08](https://www.icir.org/gregor/papers/sigcomm08-tm.pdf)
- **Mitigation precedent:** Sifter updates its model on all data, not just retained data, to avoid feedback bias, and falls back to uniform sampling when losses are equal — [Sifter explainer](https://jivimberg.github.io/blog/2021/07/28/sifter-scalable-sampling-for-distributed-traces/)
- **How prior work evaluated risk:** Hindsight measured coherence vs trigger delay and capture rate vs head/tail sampling. The TM measured volume reduction, retention days, and anecdotal forensic cases. Neither ran a systematic recall study on *slow-burn* incidents. All three of the following are cited earlier in this file: [Hindsight](https://ar5iv.labs.arxiv.org/html/2202.05769), [IMC'05](https://static.usenix.org/event/imc05/tech/full_papers/kornexl/kornexl_html/index.html), [SIGCOMM'08](https://www.icir.org/gregor/papers/sigcomm08-tm.pdf)

### Inferences

**Novelty verdict for direction A:** *Partially novel.*
- **Not novel:**
  - the general idea of keeping data by value or surprise instead of age (Sifter 2019, weighted sampling 2018, surveillance importance-overwrite patents);
  - content-aware reduction to extend retention in a ring buffer (Time Machine 2005/2008, about 32x);
  - commonality/variability splitting (Mint 2025).
- **Plausibly novel, with no prior instance found:**
  1. Value/surprise-ordered *eviction* (not export sampling) inside a fixed-memory, always-on, **node-level kernel-event (eBPF) flight recorder**.
  2. The unit of surprise is per-entity state deltas and event windows (sched/block/tcp) rather than distributed traces or connections.
  3. The explicit goal and evaluation is *trigger-lateness tolerance for slow-burn incidents*: causal evidence for incidents whose root cause precedes the trigger by much more than the FIFO window.
- The defensible claim is "first to apply learned-baseline surprise eviction to an eBPF node flight recorder and quantify the cause-retention gain under late triggers." It is not a general claim about value-based retention. Reviewers will ask for a comparison against Time Machine–style cutoffs and Hindsight-style LRU with protected regions.

**Suggested PoC baselines** (same memory budget, e.g. 32 MiB):
- B0: FIFO (current REWIND).
- B1: FIFO plus downsampling/graceful aging. Full fidelity for the last T seconds, then per-entity/per-event-type counters or histograms (Thanos/RRD style).
- B2: Time Machine–style per-entity or per-(entity, event-type) cutoff. Keep the first K records per episode, then counters only.
- B3: frequency/novelty heuristic with no model. Evict records whose (event type, entity class, coarse args) key is in the top-k most frequent. This is a log-template-frequency analogue.
- B4: direction A. Baseline-model surprise eviction: an EWMA or count-min per key, or a small predictor, plus a coarse summary of what was evicted (Mint-style) and a reserved random reservoir (for example 5–10%) to protect unknown-unknowns and keep a normal baseline.
- Optional B5: Hindsight-style protection. Records that touch an "interesting" entity (error, latency outlier) are pinned. Everything else is FIFO/LRU.

**Suggested metrics:**
- **Effective history horizon:** wall-clock span covered at equal memory, as mean and p5 under varied load, reported like Hindsight's event horizon.
- **Root-cause recall vs trigger lateness:** inject faults (slow memory leak, gradual disk fill, slow TCP retransmit growth, cgroup throttling creep, fork bomb, noisy neighbor) with known cause timestamps. Fire triggers 0 s to 30 min late. Measure the fraction of cause-evidence records or keyframes still present. This is the headline curve, analogous to Hindsight's coherence vs delay.
- **Diagnosis-sufficiency:** can a fixed query or a human/LLM analyst identify the root cause from the persisted dump (precision/recall per scenario)?
- **Baseline-availability:** fraction of "normal" pre-incident context retained, to compare against the abnormal data (the Sifter/biased-sampling critique).
- **Unknown-unknown robustness:** faults whose signature is "normal-looking" event types at shifted rates. Measure recall loss vs FIFO.
- **Drift robustness:** a workload phase change before the fault, to test whether a stale baseline mis-ranks surprise.
- **Overhead:** ns/event for scoring, extra memory for model/index, CPU on the userspace consumer, and dropped events under bursts.
- **Adversarial/noise budget capture:** the share of the buffer consumed by one noisy source, which shows whether per-class quotas are needed (TM scanner lesson).

### Gaps
- No published numbers exist for value-based eviction on kernel tracing workloads, so the retention multiplier for REWIND has to be measured in the PoC. The TM's about 32x (network heavy tail) should not be assumed to transfer to sched/block/tcp event streams, which may be far less heavy-tailed per entity.
- Not checked: LTTng/ftrace snapshot modes, Pixie/Hubble eBPF ring buffers, or Windows ETW/JFR for any priority-eviction options. Quick checks found only FIFO/freeze semantics.
