# B: Observer effect of production monitoring/tracing, and resource-aware ("counter-cyclical") observation during incidents

Scope: prior art for REWIND PoC direction B. During an incident the observer must not spend the saturated resource (CPU incident: memory-only sealing; disk incident: zero disk writes; network incident: no export), with a measurable bound "extra use of saturated resource <= epsilon". Researched 2026-12-19. Primary sources were preferred. Anything I could not open in this session is marked and listed under Gaps.

## Q1. Real incidents where observability/telemetry caused or amplified outages

### Takeaway
Two recent primary postmortems show observability itself causing or worsening a major outage. In OpenAI's Dec 2024 outage a new telemetry service took down the Kubernetes control plane (it caused the outage). In Cloudflare's Nov 2025 outage, debugging and observability systems burned CPU during the incident and raised CDN latency (they amplified it). The Cloudflare case matches REWIND's failure mode most closely: work that the observer does at failure time spends the resource that is already stressed.

### Cited Findings
- **OpenAI, 11 Dec 2024.** All OpenAI services were badly degraded or fully unavailable from 3:16 PM to 7:38 PM PST. The cause was a new telemetry service, deployed at 3:12 PM PST to collect detailed Kubernetes control-plane metrics. Its configuration made every node in each cluster run resource-intensive Kubernetes API operations, and the cost of those operations "scaled with the size of the cluster". Thousands of nodes doing this at once overwhelmed the API servers and took down the control plane in most large clusters. — [OpenAI status write-up](https://status.openai.com/incidents/ctrsv3lwd797/write-up)
  - **Why testing missed it:** the problem only appeared above a certain cluster size. Staging was too small, and testing did not measure API-server load before rollout. — [OpenAI write-up](https://status.openai.com/incidents/ctrsv3lwd797/write-up)
  - **Why it got worse and lasted longer:** node DNS caches hid the failure for about 20 minutes. When the cache entries expired, DNS load added further pressure on the control plane. Engineers also could not reach the API servers to remove the faulty service, because the overloaded control plane was the very thing they needed. Remediations: phased rollouts that monitor control-plane health, fault-injection testing, break-glass control-plane access, less data-plane dependence on Kubernetes DNS, and dynamic rate limiters. — [OpenAI write-up](https://status.openai.com/incidents/ctrsv3lwd797/write-up); secondary coverage: [TechCrunch 2024-12-13](https://techcrunch.com/2024/12/13/openai-blames-its-massive-chatgpt-outage-on-a-new-telemetry-service), [Simon Willison](https://simonwillison.net/2024/Dec/13/openai-postmortem/), [ahmet.im analysis](https://ahmet.im/blog/openai-kubernetes-incident/)
  - Secondary sources disagree on rollout and merge times (2:23 / 2:51 / 3:12 PM). The primary write-up says 3:12 PM.
- **Cloudflare, 18 Nov 2025.** The postmortem says "we observed significant increases in latency of responses from our CDN during the impact period". It attributes this to "large amounts of CPU being consumed by our debugging and observability systems", which automatically enhance uncaught errors with extra debugging information. One remediation item is "Eliminating the ability for core dumps or other error reports to overwhelm system resources". — [Cloudflare blog](https://blog.cloudflare.com/18-november-2025-outage/)
- **Datadog, 8 Mar 2023 (contrast case).** This is Datadog's own large outage, but the agent was not the cause. An unsupervised systemd security update triggered a network-stack interaction that removed connectivity to roughly 50–60% of production Kubernetes nodes. Cite it as an incident at an observability vendor, not as one caused by observability. — [Datadog engineering blog](https://datadoghq.com/blog/engineering/2023-03-08-deep-dive-into-platform-level-recovery)
- **Logging agents: only weak evidence.**
  - An Elastic Agent user reported the agent writing 36 GB of its own logs in 2 months and filling the disk. Elastic staff called it a bug. This is a forum thread, not a postmortem. — [Elastic discuss](https://discuss.elastic.co/t/elastic-agent-filling-up-disk-space-with-logs-disaster/276668)
  - A Flexera vendor advisory describes agent CPU and memory spikes "where logging an error results in another error such as when the filesystem containing log files is full". This is exactly the feedback loop a disk-saturation incident would trigger. — [Flexera KB](https://community.flexera.com/s/article/agent-processes-may-encounter-cpu-and-memory-usage-spikes-in-a-situation-where-logging-an-error-results-in-another-error-such-as-when-the-filesystem-containing-log-files-is-full-IOK-2033395)

### Inferences
- **OpenAI: always-on cost that grows with scale.** The observer's load grew with cluster size, which is a scaling failure of always-on observation. It is the fleet-level version of REWIND's k3s result (-58% HTTP throughput caused by sched_switch hooks).
- **Cloudflare: cost that peaks during the incident.** Error-enrichment and core-dump paths use the most CPU exactly while errors are being thrown. This is pro-cyclical observation, the same shape as REWIND's current design: on trigger, budget goes from 5k/s to 40k/s and the node then serializes with JSON + gzip + fsync. The Cloudflare remediation item is the closest industrial statement of B's principle found, but it is a one-line action item with no mechanism and no bound.
- **Recovery path.** In both cases the observer, or the thing it depended on, sat on the critical recovery path. B should also guarantee that the observer never blocks operator recovery (for example, no lock contention and no API-server calls during the incident).

### Gaps
- I found no verified primary postmortem of a Datadog, Fluentd, or Fluent Bit agent consuming CPU or disk and causing a customer outage. The search hits were AI-written dev.to posts and training "incident replay" wikis (grokdatum), which I excluded as unreliable.
- I did not fetch Roblox's Oct 2021 Consul postmortem (monitoring depended on the failing system) or Slack's Jan 2021 postmortem. Both are commonly cited for observability circular dependencies but were not verified here.

## Q2. Overhead control for tracing/profiling (sampling under budgets; eBPF costs)

### Takeaway
The classic systems (Dapper, GWP, Parca, Pixie) keep overhead low by sampling at a fixed or target rate, chosen offline or per workload. None of them makes the sampling rate drop as host stress rises. The closest design to REWIND is Hindsight (NSDI'23), a "dash-cam" that records locally and persists or ships data on a trigger. Its cost model concerns steady-state overhead, not the cost of the trigger path under saturation.

### Cited Findings
- **Dapper (Google, 2010): non-adaptive sampling vs. web-search impact.** — [Dapper paper PDF](https://static.googleusercontent.com/media/research.google.com/en//archive/papers/dapper-2010-1.pdf)

  | Sampling rate | Latency change | Throughput change |
  |---|---|---|
  | 1/1 | +16.3% | −1.48% |
  | 1/2 | +9.40% | −0.73% |
  | 1/4 | +6.38% | −0.30% |
  | 1/8 | +4.12% | −0.23% |
  | 1/16 | +2.12% | −0.08% |
  | 1/1024 | −0.20% (within noise) | −0.06% |

  Measurement error was 2.5% for latency and 0.15% for throughput.
- **Dapper: other costs and controls** (same paper).
  - The daemon "never uses more than 0.3% of one core" and is run "at the lowest possible priority in the kernel scheduler in case CPU contention arises within a heavily-loaded host machine".
  - Spans average 426 bytes. Trace data is under 0.01% of production network traffic.
  - Log writes are coalesced and asynchronous, but "can have a perceptible impact on high-throughput application performance".
  - Adaptive sampling is parameterized by "a desired rate of sampled traces per unit time", so high-traffic workloads lower their sampling probability. The probability used is recorded with each trace.
  - A second round of sampling controls repository size (more than 1 TB/day).
- **Google-Wide Profiling (Ren et al., IEEE Micro 2010).** Continuous fleet profiling with "negligible overhead". The abstract gives no figure. — [Google Research pub36575](https://research.google/pubs/pub36575/)
- **Hindsight (Zhang, Xie, Anand, Vigfusson, Mace; NSDI'23).** "Retroactive sampling": trace data is always generated into local buffers and persisted or shipped only when a programmatic trigger fires. The paper explicitly uses a dash-cam analogy.
  - Reported overhead: nanosecond-level per event, scaling to GB/s per node and millions of requests per second.
  - Triggers are best-effort: a missed trigger means a lost trace. — [USENIX NSDI'23](https://www.usenix.org/conference/nsdi23/presentation/zhang-lei); [PDF](https://people.mpi-sws.org/~jcmace/papers/zhang2023hindsight.pdf); [arXiv 2202.05769](https://arxiv.org/pdf/2202.05769)
- **Parca Agent.** Samples stacks via eBPF at 19 Hz per logical CPU. 19 is prime to avoid lockstep with periodic activity, and the low fixed rate bounds overhead. — [Parca agent design](https://www.parca.dev/docs/parca-agent-design)
- **Pixie.** Profiler samples about every 10 ms ("negligible" overhead). Its blog reports that optimization cut prototype profiler CPU overhead from 1.27% to 0.31%. A "less than 5% of cluster CPU" claim appears only in a fork's README, not an official source. — [Pixie eBPF docs](https://docs.px.dev/about-pixie/pixie-ebpf/); [Pixie blog cpu-profiling-3](https://blog.px.dev/cpu-profiling-3)
- **Per-event eBPF cost (Cloudflare ebpf_exporter benchmark).** Measured against a 117 ns getpid() baseline:

  | Probe on a tracepoint | Added cost |
  |---|---|
  | Empty probe | ~15 ns (13%) |
  | Simple map increment | ~30% |
  | Complex map increment | ~82% |

  Tracepoints are cheaper than fentry, and fentry is cheaper than kprobe. — [cloudflare/ebpf_exporter benchmark](https://github.com/cloudflare/ebpf_exporter/blob/v2.4.1/benchmark)
- **Netflix "Noisy Neighbor Detection with eBPF" (Sep 2024).** Hooks sched_wakeup, sched_wakeup_new, and sched_switch to compute per-cgroup run-queue latency. Netflix built bpftop specifically to measure the CPU cost of its eBPF programs. (Seen only via secondary summaries; the original Netflix TechBlog post was not opened.) — [InfoQ summary](https://www.infoq.com/news/2024/09/ebpf-noisy-neighbors)
- **Red Hat on measuring BPF cost.** Notes that the act of measuring BPF cost can itself add significant overhead. Kernel BPF stats (run_time_ns / run_cnt) are the standard per-program accounting. — [Red Hat Developers 2022](https://developers.redhat.com/articles/2022/06/22/measuring-bpf-performance-tips-tricks-and-best-practices)

### Inferences
- **What the governor reacts to.** Dapper's adaptive sampler and REWIND's current governor both react to the observer's own throughput (traces per second, ringbuf loss). Neither reacts to host saturation of a specific resource. A resource-orthogonal policy (B) adds a different control input: which resource is saturated (PSI cpu/io/memory, NIC drops).
- **Dapper's lowest-priority daemon** is the closest classic precedent for "do not compete when the host is contended". It applies only to CPU and only through scheduler priority. It is not a bound.
- **sched_switch cost is a frequency problem.** It fires on every context switch, so cost per second ≈ (cost per event) × (switch rate). Switch rate rises sharply during CPU incidents. That makes sched_switch the clearest example of pro-cyclical cost, and it fits REWIND's k3s VirtualBox result.
- **REWIND vs. Hindsight.** Hindsight is the strongest overlap with REWIND's "always buffer, persist on trigger" design. B's delta over Hindsight would be:
  1. a trigger path that is budgeted per resource;
  2. explicitly refusing to touch the saturated resource;
  3. a measured epsilon bound.

  Hindsight does not evaluate trigger-time cost under host saturation (not confirmed from the full text; check its evaluation section).

### Gaps
- I did not verify specific numbers for Pivot Tracing (SOSP'15), Sieve, PerfCompass, bpftime, Retina, or Hubble in this session. Pivot Tracing reports low overhead for dynamic instrumentation with a "happened-before join"; check its evaluation tables directly.
- I found no published benchmark that isolates the overhead of sched_switch BPF programs as a percentage of application throughput. REWIND's k3s measurement may itself be a novel data point. Measure run_time_ns/run_cnt per program to attribute it.
- GWP sampling parameters and overhead percentages need the full IEEE Micro PDF, which was not opened.

## Q3. Systems that pick which resource the observer uses, based on system state (backpressure, rate limits, isolation)

### Takeaway
Telemetry pipelines do protect themselves:
- Fluent Bit applies memory limits and pauses, with a choice of filesystem or memory buffering.
- The OpenTelemetry Collector's memory_limiter refuses data and forces GC.
- journald and printk rate-limit messages.

These mechanisms protect the observer's own memory or queue, or cap message rates. None of them switches buffering medium based on host saturation of that medium, for example "move to memory because the disk is the incident". The choice of medium is static configuration.

### Cited Findings
- **Fluent Bit backpressure.**
  - Memory-only mode: `mem_buf_limit` stops buffering from an input until chunks flush. The limit is "permissive" and allows one write past capacity.
  - Filesystem mode: `storage.max_chunks_up` is a global cap on chunks held in memory. `storage.pause_on_chunks_overlimit` is either off (keep buffering to the filesystem) or on (stop both memory and filesystem buffering).
  - Output side: `storage.total_limit_size` discards the oldest chunk when exceeded.
  - HTTP inputs pause by accepting and immediately closing connections. — [Fluent Bit backpressure docs](https://docs.fluentbit.io/manual/administration/backpressure)
- **OpenTelemetry Collector memory_limiter.**
  - Soft limit = `limit_mib` − `spike_limit_mib`. Above it, the processor refuses data with retryable errors. Above the hard limit it also forces GC, with exponential backoff.
  - `check_interval` defaults to a suggested 1 s.
  - It should be the first processor in a pipeline. Data is lost if upstream does not retry. — [OTel Collector memorylimiterprocessor README](https://github.com/open-telemetry/opentelemetry-collector/blob/main/processor/memorylimiterprocessor/README.md)
- **Budget-driven sampling in commercial products** (Datadog ingestion budgets, Grafana Adaptive Traces). These targets are cost-oriented (bills, ingestion volume), not host-resource-oriented. — [Datadog architecture guide](https://www.datadoghq.com/architecture/optimizing-distributed-tracing-best-practices-for-remaining-within-budget-and-capturing-critical-traces/); [Grafana Adaptive Telemetry](https://grafana.com/blog/cut-costs-keep-what-you-need-adaptive-telemetry)
- **The Rust crate metrics-lib** has an adaptive sampler for "automatic load shedding and sampling to maintain performance under pressure". This is an in-process implementation of degrading under stress, not research. — [docs.rs metrics-lib adaptive.rs](https://docs.rs/metrics-lib/0.8.3/src/metrics_lib/adaptive.rs.html)

### Inferences
- **Fluent Bit already has the knobs, but they are static.** `storage.type` and `pause_on_chunks_overlimit` are exactly the levers B would switch dynamically, but today they are set in config. A Fluent Bit deployment with filesystem buffering keeps writing to disk during a disk-saturation incident. That is the counter-example to cite in REWIND's motivation.
- **memory_limiter is the reverse of B.** It protects the observer's resource (its own heap) by dropping data. B protects the application's saturated resource and accepts a degraded but sealed bundle.

### Gaps
- Not fetched this session (should be cited from their docs):
  - systemd-journald `RateLimitIntervalSec=` / `RateLimitBurst=`, and the journald behavior of keeping disk usage below `SystemMaxUse`/`SystemKeepFree`. See the man page `journald.conf(5)` at https://www.freedesktop.org/software/systemd/man/journald.conf.html.
  - Kernel `printk_ratelimit`.
  - Meta's `below` (resource monitor designed to run in its own cgroup/slice, recording to disk).
  - systemd slice resource controls (CPUWeight, IOWeight, MemoryMax).
  - Kubernetes QoS / priorityClass for DaemonSets.

  These are well known but unverified here. Notably, journald's disk-space thresholds are the nearest existing "stop writing when disk is low" rule. It is a free-space rule, not an IO-pressure (PSI) rule.
- I found no system that selects buffering medium from Linux PSI (`/proc/pressure/{cpu,io,memory}`). This was not found, not proven absent.

## Q4. Crash/incident capture designs that minimize work at failure time

### Takeaway
Crash reporters codify "do minimal, safe work at failure time and defer everything else" (Crashpad, Breakpad). The rationale is about correctness: the crashed process's state is unsafe to rely on. It is not about a resource budget. This is the closest established design pattern to B's "seal only, defer serialization", but it does not reason about which resource is saturated.

### Cited Findings
- **Crashpad iOS design doc.**
  - On other platforms, Crashpad captures exceptions and uploads minidumps out of process.
  - On iOS (forced in-process), only an intermediate dump is written at crash time. It says converting that dump "into a minidump is likely not safe to do from within a crashed process, and uploading a minidump is definitely unsafe to do at crash time". Conversion and upload are deferred to the next launch. — [Crashpad ios_overview_design.md](https://chromium.googlesource.com/crashpad/crashpad/+/HEAD/doc/ios_overview_design.md)
- **Breakpad/Chromium Linux crash dumping.** Splits "the gathering of information which is done in process" from "the external dumping which is done out of process". A separate process is needed because "a process cannot ptrace itself". — [Chromium linux crash dumping doc](https://chromium.googlesource.com/chromium/src/+/0d234deefb158366fbfc524baf6774d1765a133d/docs/linux/crash_dumping.md)
- **Crashpad fallback handler.** Pre-computes the launch command line ahead of time so that crash-time work is near zero. — [Chromium code review 2596463002](https://codereview.chromium.org/2596463002)

### Inferences
- **B's "memory-only sealing" is the Crashpad intermediate-dump pattern applied to resources.** Seal a raw ring snapshot into pre-reserved memory, then defer JSON, gzip, fsync, and analysis until the saturated resource recovers or another node pulls the data. Precomputation ("precompute at startup, do almost nothing at trigger") mirrors the Crashpad fallback-handler idea.
- **kdump** (reserved crashkernel memory, so the capture path needs no allocation from the failed kernel) is the kernel-level analogue of pre-reserved resources.

### Gaps
- Not fetched this session:
  - kdump/crashkernel documentation (https://docs.kernel.org/admin-guide/kdump/kdump.html)
  - Windows WER
  - Android tombstoned / debuggerd

  All are known designs with "reserved resources / out-of-process" properties, but unverified here.
- I found no formal definition of "safe at failure time" in the crash-reporting literature. The rationale is stated informally in design docs.

## Q5. Formal/measured observer effect and perturbation bounds; the explicit "observation cost should fall as stress rises" principle

### Takeaway
HPC tracing has a formal line of work on measurement perturbation and compensation:
- Malony, Reed & Wijshoff, IEEE TPDS 1992
- Sarukkai & Malony, PPoPP'93
- Malony & Shende's TAU overhead compensation, 2004–2007

This work models and subtracts the observer's time perturbation after the fact. It does not limit the perturbation during stress. I found no paper or system that states "observation cost should decrease as system stress increases" as a design principle with a bound. The nearest statements are Cloudflare's 2025 remediation item, Dapper's lowest-priority daemon, and Crashpad's "unsafe at crash time" guidance.

### Cited Findings
- **Trace-based overhead compensation.** Malony, Shende, and Wolf use trace replay to remove measurement overhead from event timings. They show that local perturbation spreads to other processes through interdependent events. — [ICL UTK 2005 PDF](https://hpcg.icl.utk.edu/files/publications/2005/icl-utk-235-2005.pdf); [TU Darmstadt copy](https://hlr-244.parallel.informatik.tu-darmstadt.de/pub-lists/get_attach.php?pubid=52)
- **Earlier foundations.** Malony, Reed, Wijshoff, "Performance Measurement Intrusion and Perturbation Analysis", IEEE TPDS 1992; Sarukkai & Malony, PPoPP 1993, perturbation analysis of high-level instrumentation for SPMD programs. (Cited via the papers above; the originals were not opened.) — [ICL UTK 2005 PDF](https://hpcg.icl.utk.edu/files/publications/2005/icl-utk-235-2005.pdf)
- **Profile-based compensation in TAU** (Euro-Par 2004/2005; journal version "Compensation of Measurement Overhead in Parallel Performance Profiling"). It must run online, because no post-mortem trace exists. — [Springer Euro-Par 2004](https://link.springer.com/doi/10.1007/978-3-540-27866-5_16); [Springer 2005](https://link.springer.com/doi/10.1007/11557654_72)
- **Principle statements found:**
  - Cloudflare 2025: "Eliminating the ability for core dumps or other error reports to overwhelm system resources" — [Cloudflare](https://blog.cloudflare.com/18-november-2025-outage/)
  - Dapper: lowest scheduler priority "in case CPU contention arises within a heavily-loaded host machine" — [Dapper PDF](https://static.googleusercontent.com/media/research.google.com/en//archive/papers/dapper-2010-1.pdf)

### Inferences

**Novelty verdict for B: novel as a combination and as an explicitly measured bound; not novel in its parts.**

- **Prior parts exist:**
  - local ring buffer + trigger (Hindsight, flight recorders)
  - minimal work at failure time (Crashpad, kdump)
  - self-protecting telemetry pipelines (Fluent Bit, OTel memory_limiter, journald)
  - low-priority observers (Dapper)
  - perturbation modeling (Malony/TAU)
- **Not found:**
  1. Observation policy conditioned on which host resource is saturated, steering the observer's capture, sealing, and export onto orthogonal resources.
  2. A stated, measured per-resource bound ("observer's extra use of resource R during saturation of R ≤ ε").
  3. Evaluation of an observer's trigger-time cost during the incident it is recording.
- **What to claim.** REWIND's current pro-cyclical behavior (×8 budget, immediate JSON + gzip + fsync) is the same pattern the Cloudflare 2025 postmortem identified as an amplifier. That gives B a concrete, citable motivation. Frame B as a "resource-orthogonal incident capture" contract. Claim novelty for the contract and its measurement, not for buffering or triggering.

**PoC design suggestions**

- **Fault scenarios** (each run with observer off / REWIND current / REWIND-B):
  - (a) CPU saturation: stress-ng --cpu N plus a context-switch storm (stress-ng --switch), because sched_switch cost scales with switch rate.
  - (b) Disk saturation: fio random write with O_DIRECT, and a disk-near-full case (fallocate).
  - (c) Memory pressure: stress-ng --vm with PSI memory "some" above 20%.
  - (d) Network saturation: iperf3 or tc netem loss/bandwidth cap on the export interface.
  - (e) Compound case: CPU + disk together.
- **Trigger on PSI** (`/proc/pressure/*`) to pick the "saturated resource" class. Log the decision.
- **Metrics to measure during the saturation window:**
  - Observer extra CPU-seconds: cgroup cpu.stat usage_usec for the REWIND cgroup, plus BPF run_time_ns summed over programs.
  - Observer disk bytes and IOs: cgroup io.stat rbytes/wbytes/rios/wios. Also count fsync calls via a tracepoint or strace.
  - Observer network bytes: per-cgroup netfilter accounting or a cgroup_skb BPF counter.
  - Observer memory: memory.current / memory.peak.
  - Bound check: ε_R = observer usage of R / total available R during the window. Report it as a distribution across runs, with a pass/fail threshold such as ε ≤ 1%. The B target is zero wbytes and zero fsyncs during a disk incident.
- **Application impact:** p50/p99/p999 latency and throughput deltas, observer-on minus observer-off, inside the incident window (not only steady state). Also time-to-recover after the fault is removed, so you can tell whether deferred sealing delays recovery.
- **Evidence completeness:**
  - Fraction of ground-truth fault events captured (inject known PIDs, syscalls, and file paths as markers).
  - Keyframe coverage and gap durations.
  - Ringbuf loss counts.
  - Bundle sealed successfully, yes/no.
  - Bytes eventually exported after recovery.
  - Whether the root cause is identifiable from the bundle alone.

  Compare the "×8 budget" setting against the "same or lower budget, resource-orthogonal" setting to test whether extra capture actually buys diagnostic value.
- **Steady-state and failure-path ablations:**
  - Report always-on cost separately for the sched_switch hook (on/off), given the -58% k3s result. Include per-program BPF stats so the cost can be attributed.
  - Kill or OOM the node mid-incident to test what memory-only sealing loses (the Hindsight "trigger lost" analogue). If you add peer pull, measure network bytes used only after the incident ends.

### Gaps
- I found no published "counter-cyclical observability" or "resource-orthogonal telemetry" work, but the search coverage of academic venues (SoCC, EuroSys, OSDI 2024–2026, eBPF workshop papers) was limited to general queries. Before claiming novelty, run a targeted search of ACM DL / USENIX for "self-adaptive monitoring", "feedback-controlled tracing", "overhead-aware instrumentation" and "PSI-aware".
- Dapper/GWP-style adaptive sampling papers from 2023–2026 (e.g., "Mint" low-overhead tracing, Alibaba/ByteDance tracing papers) were not checked.
