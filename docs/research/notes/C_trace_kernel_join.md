# C: Joining request-level traces with node/kernel evidence, retroactively (prior art for REWIND PoC direction C)

Scope: prior art for "app trigger (slow request) -> use request path (nodes/pods/time window) -> pull REWIND kernel evidence from those nodes -> attribute slowness to kernel causes". Notes current as of 2026-12-19. Tool budget limited: Hindsight and DeepFlow papers were read in full text (PDF extracted locally). Most other items were read from abstracts, docs, or search snippets, and are marked as such.

## Q1. Hindsight (NSDI'23): design, numbers, limitations, follow-ups

### Takeaway
Hindsight is the closest *mechanism* match to C: per-node in-memory buffers, local triggers, breadcrumbs, and a coordinator that recursively pulls one trace's data from every node it touched, all within tens of ms. But it only holds application-emitted trace data. Its own discussion section names cross-layer (kernel/network) data integration as an **open problem and "ongoing work"**. That is exactly the gap C targets.

### Cited Findings
- Citation: Lei Zhang, Zhiqiang Xie, Vaastav Anand, Ymir Vigfusson, Jonathan Mace, "The Benefit of Hindsight: Tracing Edge-Cases in Distributed Systems", NSDI 2023. Code is written in C, with the agent and coordinator at about 5.5 KLOC. — [arXiv 2202.05769](https://arxiv.org/pdf/2202.05769); [USENIX PDF](https://www.usenix.org/system/files/nsdi23-zhang-lei.pdf)
- **Core idea: "retroactive sampling".** Every request writes trace data cheaply to local memory. Data is ingested only after a trigger fires, so you avoid tail sampling's ingest cost and head sampling's blindness. — [arXiv](https://arxiv.org/pdf/2202.05769)
- **Buffer design.** Each node has a large shared-memory buffer pool (default 1 GB) divided into fixed-size buffers (default 32 kB). The client library keeps a thread-local buffer per active trace, and a tracepoint is just a memcpy into it. Applications and the agent exchange buffers via paired shared-memory queues ("available" and "complete"). This is the control/data split: the agent indexes only buffer metadata (traceId to bufferIds), never the payload, until a trigger fires. — [arXiv](https://arxiv.org/pdf/2202.05769)
- **Client API (Table 1):** begin(traceId), tracepoint(...), end(), breadcrumb(address), trigger(traceId, triggerId, lateralTraceIds...). — [arXiv](https://arxiv.org/pdf/2202.05769)
- **Breadcrumbs.** A breadcrumb is an agent address. When trace context is deserialized, the traceId and the previous node's breadcrumb go into a shared-memory breadcrumb queue, and the agent indexes them. When a request leaves a node, it carries that node's breadcrumb. Agents do nothing with breadcrumbs until a trigger fires. "Forward breadcrumbs" to a named destination are also possible. — [arXiv](https://arxiv.org/pdf/2202.05769)
- **Triggers.** Local triggers are written to a shared-memory trigger queue. The fired-trigger flag also propagates with the request (like the sampled flag), so downstream nodes learn of it immediately. An autotrigger library provides PercentileTrigger(p), CategoryTrigger, ExceptionTrigger, and TriggerSet(T,N). TriggerSet captures the N most recent traceIds as **lateral traces** (temporal provenance, e.g. which earlier requests caused a queue to back up). All tail-sampling policies can be expressed as autotriggers. — [arXiv](https://arxiv.org/pdf/2202.05769)
- **Coordinator.** A local agent forwards the trigger plus its breadcrumbs to a logically centralized coordinator. The coordinator recursively contacts the breadcrumb nodes, and each remote agent replies with its own breadcrumbs for that traceId and its lateral traces. Agents then report their slices to collectors asynchronously. Breadcrumb traversal is separate from data reporting. — [arXiv](https://arxiv.org/pdf/2202.05769)
- **Eviction and overload.** When the index exceeds 80% of pool capacity, agents evict the least-recently-used *untriggered* traceId. Triggered traces are pinned. Reporting uses per-triggerId priority queues, with weighted fair sharing and rate limits per triggerId. A "spammy" local trigger over its rate limit is dropped. Remote triggers are never rate-limited. Under overload, agents abandon the lowest-priority triggers, chosen by consistent hashing of traceId so all nodes drop the same traces and the kept ones stay coherent. — [arXiv](https://arxiv.org/pdf/2202.05769)
- **Overhead numbers.**
  - tracepoint costs 7.9–8.6 ns (about 4 ns without a timestamp).
  - begin and end cost 70–240 ns (rising with thread count due to shared-queue contention).
  - PercentileTrigger costs up to 307, 512, and 1,134 ns for p99, p99.9, and p99.99.
  - End-to-end, a 2-service MicroBricks setup peaked at 70.4k r/s versus 71.0k with no tracing (-0.9%). It generated 330 MB/s of trace data with an event horizon of 5.2 s, using 0.3 CPU cores total for agents, coordinator, and collector.
  - Jaeger tail sampling peaked at 41.4k r/s (-41.7%) and dropped 94% of data while using 4.5 cores.
  - Overall claim: under 3.5% throughput impact while tracing 100% of requests at over 200 MB/s per node, and captures 99–100% of edge cases.
  - Source: [arXiv](https://arxiv.org/pdf/2202.05769)
- **Time to evidence.** Breadcrumb traversal takes under 13 ms at about 0.1k triggers/s, and up to 86 ms under spammy triggers (1–8k triggers/s). The paper's overall claim is that it captures traces "within tens of milliseconds" of a trigger. — [arXiv](https://arxiv.org/pdf/2202.05769)
- **Event horizon.**
  - With a 10 MB pool, coherence is nearly 100% with no added trigger delay, 58% at 500 ms delay, and under 20% at 600 ms.
  - With a 100 MB pool, coherence stays above 90% up to 3 s delay and falls below 20% by 6.4 s.
  - The *global* event horizon equals the shortest horizon among participating nodes.
  - An optional trace percentage (via consistent hashing) trades coverage for a longer horizon.
  - Source: [arXiv](https://arxiv.org/pdf/2202.05769)
- **Use cases evaluated.** UC1: exceptions in DeathStarBench. UC2: tail latency via PercentileTrigger, with 10% of requests injected with 20–30 ms delay. UC3: temporal provenance in HDFS, where a QueueTrigger capturing the 10 prior lateral requests caught all 10 injected expensive createfile requests and also exposed GC-related spikes. — [arXiv](https://arxiv.org/pdf/2202.05769)
- **Failure behavior.** Trace data survives an application crash because it lives in the shared pool. If the agent crashes, breadcrumb traversal stops at that node (they suggest propagating the last N breadcrumbs). Data is lost on kernel crash or hardware failure. — [arXiv](https://arxiv.org/pdf/2202.05769)
- **Explicit cross-layer gap (§7.2).** The paper says distributed tracing only sees data visible to the application. It calls cross-layer and lower-layer issues "an open research problem", says integrating multiple telemetry sources at different levels is "a focus of our ongoing work", and notes Hindsight could act as a single ingestion point for cross-layer data. It also notes Hindsight cannot detect symptoms that arise only at lower layers, such as short-lived network congestion, unless they surface as an app-level SLO violation. It cites BufScope (NSDI'22) as a way to externalize triggers via trace IDs in packets. — [arXiv](https://arxiv.org/pdf/2202.05769)
- **Follow-up work.** A search found no 2024–2025 follow-up paper from these authors that extends Hindsight to kernel or cross-layer data. Mace's profile lists later work on fault localization (Cloud Atlas) that is not a Hindsight extension. — [alphaXiv Mace profile](https://www.alphaxiv.org/@jonathan-mace); [Semantic Scholar](https://www.semanticscholar.org/author/Jonathan-Mace/48532669)

### Inferences
- REWIND already corresponds to "Hindsight's per-node buffer pool". The missing pieces for C are the *breadcrumb/coordinator* role and a *query key* that maps (traceId, node, pid/tid/cgroup, [t0, t1]) to kernel events. C can reuse Hindsight's control/data split: index only light metadata (cgroup id, tid, timestamps) and pull payload only on trigger.
- Hindsight's event-horizon results directly bound C's design. Kernel event volume per node (sched_switch, block IO) can be much larger than app traces. REWIND's ring retention must exceed trigger latency plus path-discovery latency on *every* node in the path, and the shortest-horizon node dominates.
- Hindsight's lateral-trace idea maps naturally to kernel "lateral evidence", meaning other cgroups or processes on the same node and CPU during the window, such as the noisy neighbor that caused run-queue delay.

### Gaps
- The arXiv text was used. Figures in the NSDI camera-ready may differ slightly; not checked.
- Antipode and Blueprint (Mace group) were not researched in this pass. They are about cross-service consistency and microservice testbeds, not kernel joins, so relevance is likely low.
- Whether Hindsight's GitHub code is maintained in 2026 was not checked.

## Q2. Systems correlating traces with kernel/eBPF data

### Takeaway
Industrial and academic eBPF tracers (DeepFlow, OBI/Beyla, Coroot, Pyroscope plus OBI) already build spans from syscalls and network events, tag them with node, pod, and process IDs, and correlate them to metrics. However, they are *always-on and continuously ingesting*. Correlation is by tags and time series, not by retroactively pulling fine-grained kernel state (sched/IO/TCP events) for one triggered request. Academic kernel-plus-trace joins (LTTng plus Jaeger, Gelle et al. 2021) do per-request critical paths over kernel states, but on a single host with full-trace recording.

### Cited Findings
- **DeepFlow (SIGCOMM'23).** Shen et al., "Network-Centric Distributed Tracing with DeepFlow: Troubleshooting Your Microservices in Zero Code", SIGCOMM 2023, pp. 420–437, DOI 10.1145/3603269.3604823. — [Crossref](https://api.crossref.org/works/10.1145%2F3603269.3604823); [PDF copy](https://mmlab.snu.ac.kr/wp-content/uploads/2025/06/5BSIGCOMM27235D20Network-Centric20Distributed20Tracing20with20DeepFlow20Troubleshooting20Your20Microservices20in20Zero20Code-20250609-073054.pdf)
  - **Span construction.** eBPF hooks syscall enter and exit. Enter and exit are paired by (pid, tid), since a thread can be in only one such syscall at a time. Records include pid, tid, coroutine ID, a globally unique socket ID, five-tuple, and TCP sequence. Goroutine parent-child relations are held in a "pseudo-thread" structure. Protocols are inferred per connection, and request and response are aggregated into a session (span) using a 60 s time-slot array to handle multi-CPU reordering. — [PDF](https://mmlab.snu.ac.kr/wp-content/uploads/2025/06/5BSIGCOMM27235D20Network-Centric20Distributed20Tracing20with20DeepFlow20Troubleshooting20Your20Microservices20in20Zero20Code-20250609-073054.pdf)
  - **Implicit context propagation.** Intra-component links use systrace_id and pseudo-thread ID. Inter-component links use TCP sequence numbers (the client and server see the same seq), plus X-Request-ID and any existing trace ID. — [PDF](https://mmlab.snu.ac.kr/wp-content/uploads/2025/06/5BSIGCOMM27235D20Network-Centric20Distributed20Tracing20with20DeepFlow20Troubleshooting20Your20Microservices20in20Zero20Code-20250609-073054.pdf)
  - **Tag-based correlation.** Kubernetes tags (node, service, pod) and cloud tags (region, AZ, VPC) are injected into spans, linking traces to network and component metrics such as Prometheus. Smart-encoding injects tags as ints in phases to cut storage. — [PDF](https://mmlab.snu.ac.kr/wp-content/uploads/2025/06/5BSIGCOMM27235D20Network-Centric20Distributed20Tracing20with20DeepFlow20Troubleshooting20Your20Microservices20in20Zero20Code-20250609-073054.pdf)
  - **Results.** Hooks add 277–889 ns per syscall ABI (no more than 588 ns beyond the empty-eBPF baseline). End-to-end overhead is no more than 7%. Customers attributed 47.3% of performance issues to network infrastructure. — [PDF](https://mmlab.snu.ac.kr/wp-content/uploads/2025/06/5BSIGCOMM27235D20Network-Centric20Distributed20Tracing20with20DeepFlow20Troubleshooting20Your20Microservices20in20Zero20Code-20250609-073054.pdf)
  - **Related work it cites for kernel-based request tracing:** PreciseTracer (LOG_TRACE kernel module), Sieve (sysdig), LTTng-based work, and IntroPerf (ETW). — [PDF](https://mmlab.snu.ac.kr/wp-content/uploads/2025/06/5BSIGCOMM27235D20Network-Centric20Distributed20Tracing20with20DeepFlow20Troubleshooting20Your20Microservices20in20Zero20Code-20250609-073054.pdf)
- **OpenTelemetry eBPF Instrumentation (OBI, formerly Grafana Beyla).** It inspects executables and the OS networking layer with eBPF to produce HTTP/gRPC spans and RED metrics. It also offers automatic context propagation, network flow metrics (bytes, packets, RTT, retransmits, socket I/O), and trace context in logs. Requirements: kernel 5.8+ or RHEL 4.18+ with backports, plus BTF. It cannot see app-specific details. — [OBI docs](https://opentelemetry.io/docs/zero-code/obi/)
- **Pyroscope eBPF profiler plus OBI.** Grafana Alloy's `pyroscope.ebpf` embeds a fork of the OTel eBPF profiler. Its `obi_process_context_enabled` option (default true) correlates profiles with traces from OBI-compatible components, using pinned BPF maps under /sys/fs/bpf (`bpf_fs_root`). This is a trace-to-CPU-profile join done through shared BPF maps, but it covers on-CPU samples only. — [Alloy pyroscope.ebpf docs](https://grafana.com/docs/grafana-cloud/send-data/alloy/reference/components/pyroscope/pyroscope.ebpf)
- **Coroot.** An eBPF-based observability tool. Its CPU inspection decides a container is throttled by combining a rising `cpu_delay` (from Linux delay accounting) with throttled time, and checks whether the app's SLIs correlate with throttled_time. AI RCA is an Enterprise feature. The "over 80% of issues" claim is vendor marketing. This is service-level, time-series correlation, not per-request. — [Coroot blog: delay accounting](https://coroot.com/blog/linux-delay-accounting/); [Coroot RCA blog](https://coroot.com/blog/we-built-ai-powered-root-cause-analysis-that-actually-works/)
- **Gelle, Ezzati-Jivan, Dagenais, "Combining Distributed and Kernel Tracing for Performance Analysis of Cloud Applications", Electronics 2021.** The Jaeger client is patched to emit LTTng-UST events, and LTTng kernel traces are recorded. The output is the *critical path of a target request as a sequence of kernel states* (running, preempted, blocked on IO, and so on), viewed in Trace Compass. It was evaluated on Cassandra on a single host. The motivation: distributed tracing finds the slow service but not contention between services or requests. Related approaches noted include a Google "fake syscall" approach and a BU kernel module that adds LTTng kernel context. — [MDPI](https://mdpi.com/2079-9292/10/21/2610); [Gelle thesis 2019](https://publications.polymtl.ca/3996/1/2019_LoicGelle.pdf); [DORSAL progress report](https://amdls.dorsal.polymtl.ca/files/2019-05-06%20Progress%20Report%20Meeting.pdf)
- **BufScope (NSDI'22, Gao et al.).** Captures request-latency events along the end-to-end *network* datapath with request-level semantics. A "semantics injection" mechanism makes events captured in the network carry the victim request's ID. Built on SmartNICs and programmable switches. A buffer-based (keep recent, report on demand) design for the network layer is the analogue of C for switches and NICs instead of the host kernel. — [USENIX NSDI'22](https://www.usenix.org/conference/nsdi22/presentation/gao-kaihui); [TON extension](https://chensun-me.github.io/papers/bufscope-ton23.pdf)
- **TraceWeaver (SIGCOMM'24, Ashok et al.).** Reconstructs request traces with no app instrumentation, using request and response timestamps plus test-environment call graphs and statistical timing matching. About 90% accuracy. Relevant to C as a fallback when no trace context exists. — [PDF](https://sachin-a.github.io/papers/traceweaver-ashok-sigcomm24.pdf)
- **Nahida, "In-Band Distributed Tracing with eBPF" (arXiv 2023).** eBPF-based in-band context propagation. Only the title was seen in search, not read. — [arXiv 2311.09032](https://arxiv.org/pdf/2311.09032)
- **CrossTrace (arXiv 2025).** eBPF-based cross-thread and cross-service span correlation. Only the title was seen, not read. — [arXiv 2508.11342](https://arxiv.org/html/2508.11342v1)

### Inferences
- The *attribution keys* C needs already have proven eBPF techniques: (pid, tid) syscall pairing, socket ID or five-tuple plus TCP seq to link client and server across nodes (DeepFlow), and pinned BPF maps to share process or trace context between agents (Pyroscope plus OBI). REWIND can borrow these rather than invent new ones.
- None of the industrial tools above keeps *raw* sched/IO/TCP event streams in a ring and dumps them per request on demand. They aggregate continuously. That is the C-specific delta.

### Gaps
- Pixie, Kindling, Odigos, Datadog or New Relic trace-to-infrastructure, Google Dapper plus GWP, Facebook Canopy, vPath, Magpie, Whodunit, Stardust, and X-Trace kernel integration were **not researched in this pass** (budget). These are known older works (Magpie and vPath infer request paths from OS or VMM events), but no sources were fetched, so no claims are made.
- The exact OBI mechanism for kernel-level traceparent propagation and its "trace context association" internals were not read; the docs page only lists the features.
- DeepFlow production details on retention and on-demand queries were not checked.

## Q3. RCA papers using kernel/OS signals with traces; is any retroactive or on-demand?

### Takeaway
RCA work that combines traces with OS or hardware signals (FIRM) collects continuously and analyzes on SLO violation. Recent eBPF-for-RCA studies (2025–2026) are service-level and time-series based. One fair-baseline study found that cheap kernel counters (PSI, cgroup cpu.stat) match eBPF for *steady* CPU contention, and eBPF wins only for *sub-second transients*. No paper found does retroactive, per-request pull of fine-grained kernel events from the request's path.

### Cited Findings
- **FIRM (OSDI'20, Qiu et al.).** Uses OpenTracing spans assembled by a Tracing Coordinator, cAdvisor container metrics, and perf hardware counters (LLC hits and misses). It extracts the per-request critical path with a weighted longest-path algorithm. An SVM picks culprit instances using per-service features: Pearson correlation of the service's latency with end-to-end latency, and P99/median "congestion intensity". An RL agent then reprovisions resources. Injected anomalies cover workload, network delay, CPU, LLC, memory bandwidth, IO, and network bandwidth. Results: 93% localization accuracy, up to 16x fewer SLO violations than the Kubernetes autoscaler, and 1.7 s mitigation. Telemetry is continuous, and analysis is triggered on SLO violation over already-collected data. — [arXiv 2008.08509](https://ar5iv.labs.arxiv.org/html/2008.08509)
- **Murphy.** "Murphy: Performance Diagnosis of Distributed Cloud Applications". The prompt's EuroSys'23 attribution appears wrong; the paper is listed as **SIGCOMM 2023**. It learns a joint distribution of entity metrics from history to predict a candidate root cause's impact, and works at metric or entity level, not per request. — [PDF](https://sachin.cs.illinois.edu/papers/murphy-harsh-sigcomm23.pdf)
- **Nezha (FSE 2023).** Interpretable, fine-grained RCA down to code region and resource type, using multimodal data (traces, metrics, logs). Only a snippet was seen. — [DOI via unpaywall](https://unpaywall.org/10.1145%2F3611643.3616249)
- **"Do You Need eBPF for Microservice Root-Cause Analysis? A Fair-Baseline Study of Kernel Telemetry Sources" (Puvanendra, 2026).**
  - Setup: Online Boutique on k3s, and Sock Shop on 2-node AWS.
  - Faults: CPU contention or noisy neighbor, NetEm delay and loss, bursts, memory and IO pressure.
  - Results: for CPU contention and packet loss, PSI and per-namespace retransmit counters matched or beat eBPF. eBPF localized *sub-second* delay bursts better than 1 s `ss` polling (on one testbed only). A 100 ms netlink poller matched eBPF at about 16 pods but cost up to 6.9x more at 414 pods.
  - Sampling is periodic (5 s or 1 s); no per-request join.
  - Source: [GitHub](https://github.com/Ilakiancs/ebpf-rca-fair-baseline)
- **Landau, Barbosa, Saurabh, "eBPF-Based Instrumentation for Generalisable Diagnosis of Performance Degradation" (arXiv, May 2025).** 16 eBPF metrics across six kernel subsystems break down QoS degradation for brokers, ML inference, and databases. Application-agnostic, with no per-request correlation stated. — [arXiv 2505.13160](https://arxiv.org/abs/2505.13160)
- **AIOps Kubernetes RCA preprint (about 2026).** Combines eBPF socket and cgroup v2 PSI telemetry with tail-sampled OTel traces, metrics, and logs, and reports 80.2% AC@1. Only the listing was seen; unverified. — [ResearchGate](https://www.researchgate.net/publication/416420271_AIOps_for_Autonomous_Incident_Detection_and_Causal_Root-Cause_Analysis_in_Kubernetes_Clusters_Enterprise_Systems_Specification_and_Empirical_Telemetry_Evaluation_Specialization_Track_Site_Reliability_)
- **Google, Ardelean, Diwan, Erdman, "Performance analysis of cloud applications" (NSDI'18).** Hindsight cites it as work on *which layer to attribute a problem to*. Not read here. — [arXiv Hindsight refs](https://arxiv.org/pdf/2202.05769)

### Inferences
- The fair-baseline result matters for C's evaluation design. For *steady* cgroup throttling, a service-level `cpu.stat` or PSI join already works. C's differentiated value should be shown on (a) **transient** faults (sub-second throttling bursts, short IO stalls, retransmit bursts) that interval polling smooths away, and (b) **per-request** attribution, meaning which requests were hurt and on which hop, rather than which service.
- FIRM's "critical path, then per-hop features" pipeline is a good template for C's attribution step. Replace the SVM features with REWIND kernel facts on the critical-path hop, such as runqueue delay sum, throttled periods, IO wait, and retransmits within [span.start, span.end] for that tid or cgroup.

### Gaps
- Sage (ASPLOS'21), Seer (ASPLOS'19), Sleuth, MicroRCA, CloudRanger, PerfCompass, lprof, and Eadro were not fetched in this pass. As far as I know, none uses retroactive kernel-event pull, but this is unverified.
- No source found that does retroactive, per-request kernel-evidence pull. This is "not found", not "proven absent".

## Q4. Mechanisms to attribute kernel delays to specific requests (off-CPU, context into kernel, clock alignment)

### Takeaway
Per-request attribution is feasible by joining on (node, pid/tid or cgroup id, time interval). Proven eBPF mechanisms exist for tid-to-request mapping (DeepFlow syscall pairing, pseudo-threads) and cross-node linkage (TCP seq). Kernel-state critical paths per request were shown with LTTng. Clock alignment across nodes was not covered by any source read here.

### Cited Findings
- DeepFlow maps syscall enter and exit to request messages via (pid, tid) and coroutine pseudo-threads. It links cross-node via TCP seq and socket ID. — [DeepFlow PDF](https://mmlab.snu.ac.kr/wp-content/uploads/2025/06/5BSIGCOMM27235D20Network-Centric20Distributed20Tracing20with20DeepFlow20Troubleshooting20Your20Microservices20in20Zero20Code-20250609-073054.pdf)
- Gelle et al. emit app span boundaries as LTTng-UST events into the same per-host trace as kernel events. This yields a per-request critical path of kernel thread states (the "where did time go" decomposition C needs). — [MDPI](https://mdpi.com/2079-9292/10/21/2610)
- Pyroscope's eBPF profiler shares process or trace context with OBI via pinned BPF maps. This is a working pattern for "request context visible to another eBPF agent". — [Alloy docs](https://grafana.com/docs/grafana-cloud/send-data/alloy/reference/components/pyroscope/pyroscope.ebpf)
- Coroot uses Linux delay accounting (`cpu_delay`) plus cgroup throttled time to attribute CPU starvation to throttling at container level. — [Coroot blog](https://coroot.com/blog/linux-delay-accounting/)
- DeepFlow needed a 60 s time-slot array to handle multi-CPU event reordering. Timestamp ordering is a real engineering issue even on one node. — [DeepFlow PDF](https://mmlab.snu.ac.kr/wp-content/uploads/2025/06/5BSIGCOMM27235D20Network-Centric20Distributed20Tracing20with20DeepFlow20Troubleshooting20Your20Microservices20in20Zero20Code-20250609-073054.pdf)

### Inferences
- **Recommended C join model.** A span on node B has [t_start, t_end] plus a server tid and cgroup. Select REWIND events on node B where (tid matches, or cgroup matches) and the timestamp overlaps [t_start - ε, t_end + ε]. Then decompose span time into: on-CPU, runqueue wait (sched_wakeup to sched_switch-in), CFS-throttled (cgroup throttle periods overlapping the interval), block IO wait, and network (TCP retransmits or RTO on the socket five-tuple). The residual is "unexplained".
- **Tid-to-span mapping options, cheapest first.** (1) The app or OTel SDK records tid in span attributes (zero kernel work). (2) The eBPF uprobe or syscall-pairing approach of DeepFlow or OBI. (3) The socket five-tuple of the server-side accept/read, matched to the request's connection. For a PoC, (1) is enough.
- **Clock alignment.** Do not need cross-node alignment if every join is *per node*, using that node's own span timestamps against its own kernel timestamps. Convert CLOCK_MONOTONIC (bpf_ktime_get_ns) to wall clock once per node with a recorded offset. Use the trace's cross-node timestamps only to pick the window, with ε padding of NTP/PTP error (a few ms). This is design reasoning and was not verified against a source.

### Gaps
- No source fetched on systematic off-CPU, per-request analysis in distributed systems, beyond Gelle's critical path.
- No source fetched on clock-sync error budgets for joining eBPF timestamps across nodes.

## Q5. Gaps, novelty verdict, and PoC plan

### Takeaway
**Novelty verdict: C is novel as a combination, not in its parts.**
- Retroactive cross-node collection keyed by a request path exists for app traces (Hindsight).
- Request-ID-tagged on-demand buffering exists for the network fabric (BufScope).
- Per-request kernel-state critical paths exist on a single host with always-on recording (Gelle et al. 2021).
- eBPF trace plus infrastructure correlation exists continuously and at service level (DeepFlow, OBI, Coroot, Pyroscope).

No source found does: (app trigger) → (request path) → (on-demand pull of *raw, fine-grained kernel events* from only those nodes' flight-recorder rings) → (per-request, per-hop kernel cause attribution). Hindsight's own paper calls cross-layer integration open, ongoing work. The novelty claim should be framed as "Hindsight-style retroactive collection extended to kernel evidence with per-request attribution". Before submission, check for any 2024–2026 Mace-group or other follow-up that has closed this (none found here).

### Cited Findings
- Hindsight §7.2 explicitly lists cross-layer telemetry as open and as ongoing work. — [arXiv](https://arxiv.org/pdf/2202.05769)
- Existing eBPF RCA evidence shows the benefit of eBPF concentrates on sub-second transients. — [fair-baseline repo](https://github.com/Ilakiancs/ebpf-rca-fair-baseline)
- FIRM-style continuous collection plus analysis on SLO violation is the main non-retroactive alternative baseline. — [FIRM](https://ar5iv.labs.arxiv.org/html/2008.08509)

### Inferences — minimal PoC plan
- **Topology.** 3 nodes, as VMs or network namespaces with separate cgroups (netns only is acceptable if each "node" runs its own REWIND instance or a per-netns filter). Chain: frontend (A) → service (B) → storage or DB (C), OTel-instrumented with an HTTP/gRPC client, and the tid and cgroup id recorded as span attributes.
- **App trigger.** A Hindsight-style PercentileTrigger (p99) or a fixed threshold at the frontend. On fire, emit {traceId, root span window}.
- **Path discovery, 2 options.**
  - (a) Simple: query the trace backend (Jaeger or Tempo) for the trace's spans, giving (service.node, pid/tid, cgroup, t_start, t_end) per hop. Simple, but it depends on head or tail sampling having kept the trace.
  - (b) Hindsight-like: each service records (traceId, tid, cgroup, t) into a tiny per-node map (breadcrumb index), and the trigger fans out via a coordinator. This option is better aligned with the retroactive claim.
- **Evidence pull API on each REWIND node.** `POST /evidence {cgroup_ids[], tids[], t_start, t_end, kinds:[sched,throttle,blkio,tcp]}`. It returns filtered raw events plus a summarized breakdown, and pins the matching ring segment (the Hindsight "triggered ⇒ not evictable" rule).
- **Fault injection with ground truth:**
  1. cgroup CPU throttling on B (cpu.max quota burst, e.g. 50 ms every few seconds).
  2. A noisy neighbor on B's CPUs causing run-queue latency.
  3. Block IO stall on C (fio or dm-delay).
  4. Packet loss or retransmits on the A→B link (tc netem, burst).
  5. Control: an app-level sleep (pure app cause, so the expected answer is "kernel-unexplained").
  - Use both steady and **sub-second transient** variants.
- **Metrics:**
  - Attribution accuracy: top-1 (node, cause-type) versus injected ground truth, and the fraction of span latency explained.
  - Time-to-evidence: trigger → evidence available, split into path discovery and pull.
  - Bytes pulled per trigger versus continuous-shipping cost.
  - Evidence survival versus trigger delay: the event-horizon curve, analogous to Hindsight Fig. 4b.
  - Steady-state overhead: p50/p99 latency and throughput with and without REWIND, and agent CPU and memory.
- **Baselines:**
  - Service-level time-series join: cgroup cpu.stat, PSI, and retransmit counters polled at 1 s against the slow trace's window (the "no eBPF" fair baseline).
  - Always-ship eBPF (DeepFlow, OBI, or Coroot-style aggregate metrics).
  - Trace-only critical path (FIRM-style, no kernel data). This shows *where*, not *why*.
- **Expected story to test (hypothesis, not a result).** For steady faults, the polled baselines are close. For transient faults and per-request questions ("which requests were hit, on which hop, by what"), C should win at far fewer bytes than always-ship.

### Gaps
- Several named systems were not researched in this pass (see the Q2 and Q3 gaps). A final novelty claim needs a targeted check of 2024–2026 NSDI, OSDI, EuroSys, and SoCC proceedings for "retroactive", "cross-layer", and "kernel" combined with tracing.
- REWIND's actual ring retention (event horizon) under realistic sched_switch rates was not measured here, and it is the main feasibility risk.
