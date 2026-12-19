# A2 — Predictive / Residual / Model-Based Compression of Telemetry, Traces and State Snapshots (prior art for REWIND PoC direction A)

Scope: prior art for encoding REWIND's kernel-event FIFO (fixed 104-byte records) and process/socket/cgroup keyframes as residuals against a baseline/prediction model, so "normal" periods cost ~0 bytes. Research cut-off December 2026. Some numbers come from secondary summaries; they are marked as such.

## Q1. Time-series compression (Gorilla, Chimp, Elf, ALP, Sprintz, ModelarDB, LFZip/SZ/ZFP): mechanisms, ratios, encode cost

### Takeaway
Predictive or residual coding is mature for numeric time series. Gorilla (2015) gets about 12x (1.37 B/point) from delta-of-delta plus XOR. Sprintz (2018) shows a forecast, zigzag, bit-pack and run-length-of-zero-blocks pipeline that runs in under 1 KB of memory at hundreds of MB/s to GB/s per core. Model-based (ModelarDB, error-bounded) and NLMS/neural-predictor (LFZip) compressors add lossy, error-bounded modes. All of them target dense numeric columns, not heterogeneous kernel event records.

### Cited Findings
- **Gorilla** (Pelkonen et al., VLDB 2015, PVLDB 8(12), doi 10.14778/2824032.2824078)
  - Mechanism: delta-of-delta timestamps plus XOR of consecutive float values. Facebook used it in memory over 2-hour blocks.
  - Result: average 1.37 bytes per (timestamp, value) point versus 16 bytes, a ~12x reduction. — [Crossref record](https://api.crossref.org/works/10.14778%2F2824032.2824078); figure restated in [Redis TimeSeries blog](https://redis.io/blog/redistimeseries-version-1-2-is-here/) and [Facebook Beringei post](https://engineering.fb.com/2017/02/03/core-data/beringei-a-high-performance-time-series-storage-engine/)
  - Results vary with the data: one Rust implementation (nodedb-codec) reports about 1.5 B per 16-byte sample. — [docs.rs nodedb_codec::gorilla](https://docs.rs/nodedb-codec/0.0.2/nodedb_codec/gorilla/)
- **Sprintz** (Blalock, Madden, Guttag, Proc. ACM IMWUT/UbiComp 2018, arXiv:1808.02515) — [ar5iv](https://ar5iv.arxiv.org/html/1808.02515)
  - Pipeline: the forecaster (delta or FIRE) gives a residual, which is zigzag-encoded, then bit-packed per column. Bit width per column comes from the max error in a block of 8 samples. If every column needs 0 bits, the encoder run-length-encodes consecutive all-zero blocks. Optional Huff0 entropy coding follows.
  - FIRE ("Fast Integer REgression"): online-learned AR model that predicts the next delta as α·(previous delta), with α in [-1/2, 1]. It is trained with sign-based L1 gradients, once per block.
  - FIRE vs delta: FIRE wins on 51/85 UCR datasets at 8-bit and 74/85 at 16-bit.
  - Memory: under 1 KB.
  - Speed (single thread, i7-4960HQ 2.6 GHz):
    - Decompression: over 3 GB/s without Huffman, over 500 MB/s with Huffman.
    - Compression: about 200 MB/s on the highest-ratio setting, about 600 MB/s on the fastest, and over 1 GB/s on some 16-bit settings.
    - FIRE alone: 5 GB/s encode, 6 GB/s decode.
  - Ratio: on high settings, significantly better than all baselines in rank statistics (Nemenyi test). On low settings it matches zlib/zstd. Snappy, LZ4, FastPFOR, SIMD-BP128 and Simple8b "hardly compress most datasets". On the AMPD gas/water datasets Sprintz gets over 10x, but zstd/LZ4 do better there. — [ar5iv](https://ar5iv.arxiv.org/html/1808.02515)
  - Adopted later, for example by VergeDB (CIDR 2021) for numeric columns. — [CIDR 2021 paper](https://www.vldb.org/cidrdb/papers/2021/cidr2021_paper11.pdf)
- **Elf** (erasing-based lossless float compression, arXiv:2306.16053)
  - Mechanism: erases low-order mantissa bits that decimal precision makes redundant, then XOR-encodes the result.
  - Result: best ratio on almost all of the authors' datasets. About 12.7% better than Chimp128 on non-time-series data. — [arXiv 2306.16053](https://arxiv.org/pdf/2306.16053)
- **ALP** (Afroozeh, Kuffó, Boncz, SIGMOD 2024, CWI)
  - Claims 1-2 orders of magnitude faster (de)compression than competing float schemes (Gorilla, Chimp, Elf, etc.), with an excellent ratio. It is integrated in DuckDB.
  - A reproducibility report confirmed the core claims. — [DuckDB ALP page](https://duckdb.org/library/alp/); [cwida/ALP](https://github.com/cwida/ALP); [CWI repro](https://ir.cwi.nl/pub/33334/33334.pdf)
  - A unified 2025 PVLDB benchmark (Hishida et al., vol 18 p4396) compares Chimp, Elf and ALP in one codebase. I could not extract its numbers (the PDF was not machine-readable here). — [PVLDB 18 p4396](https://www.vldb.org/pvldb/vol18/p4396-hishida.pdf)
- **ModelarDB family** (Jensen, Pedersen, Thomsen; Aalborg)
  - Mechanism: online, adaptive multi-model compression. Each segment is represented by a model (constant / linear / Gorilla fallback) within a user-defined error bound, which can be zero.
  - ModelarDB+ (ICDE 2021): up to 113x better compression and up to 13.7x faster ingestion, thanks to adaptive "GOLEMM" group models over correlated series. — [arXiv 1903.10269](https://arxiv.org/pdf/1903.10269)
  - PVLDB 17(13) 2024 (wind turbine data):
    - Lossless: up to 2x better compression and 1.2x better transfer efficiency than baseline formats.
    - Lossy: up to 4.6x better compression and 10x better transfer, or similar size with orders of magnitude less error. — [PVLDB 17 p4723](https://www.vldb.org/pvldb/vol17/p4723-abduvakhobov.pdf)
- **LFZip** (Chandak, Tatwawadi, Wen, Wang, Ojea, Weissman, DCC 2020, arXiv:1911.00208)
  - Pipeline: prediction, then a quantizer, then entropy coding (BSC). Predictors are NLMS, linear or neural networks.
  - The quantizer enforces a max-absolute-error bound. The predictor runs on reconstructed values so the decoder stays in sync.
  - Exploits cross-variable correlation; the gains are large on multivariate sets such as "gas" and "sen". — [arXiv 1911.00208](https://arxiv.org/pdf/1911.00208)
  - Speed: about 2M timesteps/s univariate for NLMS. This comes from a secondary summary, not verified. — [emergentmind summary](https://www.emergentmind.com/papers/1911.00208)
- **Prediction-based lossy compressors (SZ lineage)** — [arXiv 2111.09815](https://arxiv.org/pdf/2111.09815)
  - The literature models the trade-off between compression ratio and reconstruction quality. Example: "Improving Prediction-Based Lossy Compression Dramatically via Ratio-Quality Modeling".
  - Recent work uses a time-series foundation model as the predictor inside error-bounded compression: Cadence (arXiv 2609.06008, 2026). — [arXiv 2609.06008](https://arxiv.org/pdf/2609.06008)
- **Survey/benchmark:** "Lossless Compression of Time Series Data: A Comparative Study" (arXiv 2510.07015, 2025) uses delta coding as Sprintz's forecaster in a broad benchmark. — [arXiv 2510.07015](https://arxiv.org/pdf/2510.07015)

### Inferences
- **Sprintz is the right template for REWIND's numeric fields**, because its "all-zero residual block → run-length" path is literally "normal periods cost ~0 bytes". Its <1 KB state and per-block parameters are compatible with running in userspace next to an eBPF ring buffer, or even partially in BPF.
- **Gorilla/Chimp/Elf/ALP are float-oriented.** REWIND records are mostly integers (pid, tid, cpu, ns timestamps, byte counts, enum state codes). Integer delta + zigzag + bit-pack (Sprintz/FastPFOR style) fits better. The XOR float tricks matter only for derived rates.
- **The ModelarDB/LFZip error-bounded mode maps to a "lossy normal, lossless anomalous" policy.** The error bound could be tied to REWIND's learned quantile baselines.

### Gaps
- No verified numbers for SZ3/ZFP throughput or ratios on telemetry-like 1-D integer streams. They are designed for HPC floating-point fields; I did not fetch primary papers.
- No verified head-to-head numbers for Chimp vs Elf vs ALP. The PVLDB 2025 benchmark PDF could not be parsed.
- Gorilla's encode cost (ns/point) was not found in fetched sources.

## Q2. Trace/log compression (CLP, LogReducer, LogZip, Loghub, Tracezip, Mint, ScalaTrace, CTF/Perfetto)

### Takeaway
Log and trace compressors exploit "template (common) + variables (variable)" separation. This is the structural analogue of "prediction + residual": the template is the prediction, the parameters are the residual. They reach about 30x (CLP OSDI) to 169x (CLP at Uber), and Mint keeps about 2.7% of storage. HPC trace compressors (ScalaTrace) reach near-constant size for loops. Kernel tracers (Perfetto compact_sched) use interning plus packed varints. None of these uses a learned numeric baseline per signal.

### Cited Findings
- **CLP** (Rodrigues, Luo, Yuan, OSDI 2021, pp. 183-198) — [USENIX](https://www.usenix.org/conference/osdi21/presentation/rodrigues); [slides](https://usenix.org/system/files/osdi21_slides_rodrigues.pdf); [Uber blog](https://www.uber.com/blog/reducing-logging-cost-by-two-orders-of-magnitude-using-clp)
  - Mechanism: splits each log message into a log type (template), dictionary variables and encoded variables. It then applies zstd over columnar segments, and search runs directly on the compressed data.
  - OSDI slides, average ratio: CLP 32.20, gzip 16.38, Splunk 2.86, Elasticsearch 1.75.
  - Uber production deployment: 169x aggregate.
- **LogReducer** (Wei et al., FAST 2021) — [FAST'21 PDF](https://yangwang83.github.io/papers/fast21-wei.pdf); [DeLog arXiv 2601.15084](https://arxiv.org/html/2601.15084)
  - Parser-based. It handles numeric fields specially (delta/elastic encoding of timestamps and numbers), which is the closest log-world analogue to residual coding.
  - Result: 1.19x-5.30x better ratio than LZMA across 18 AliCloud and 16 public log types.
  - DeLog (2026) reports only about 1.1x over LZMA on its own production data (Volcano).
- **LogZip** (Liu et al., ASE 2019): iterative clustering for structure extraction. It saves about half the storage of traditional tools on average over 5 datasets (63.6 GB). — [logpai/logzip](https://github.com/logpai/logzip); [arXiv 1910.00409](https://arxiv.org/abs/1910.00409v1)
- **Loghub-based successors:** LogShrink (ICSE 2024, commonality+variability) — [ar5iv 2309.09479](https://ar5iv.labs.arxiv.org/html/2309.09479); LogPrism (2026, best on 13/16 Loghub datasets) — [arXiv 2601.17482](https://arxiv.org/html/2601.17482v1); Denum (numeric-focused log compression, 8.7%-434.7% higher ratios than baselines) — [arXiv 2408.05760](https://arxiv.org/html/2408.05760v1)
- **Mint** (Huang, Chen et al., ASPLOS 2025; Sun Yat-sen University / Alibaba) — [arXiv 2411.04605](https://arxiv.org/html/2411.04605v1)
  - Mechanism: span/trace "commonality + variability". Patterns are aggregated for all requests; parameters are kept only for sampled traces.
  - Result: storage at 2.7% and network overhead at 4.2% on average, while still capturing all requests.
  - Beats LogZip, LogReducer and CLP by 14.90-28.38 in compression ratio on 6 Alibaba subsystems (arXiv v1 numbers).
- **Tracezip** (Chen, Pu, Zheng, ISSTA 2025) — [arXiv 2502.06318](https://arxiv.org/html/2502.06318v2); [OpsPAI/TraceZip](https://github.com/OpsPAI/TraceZip)
  - Mechanism: a Span Retrieval Tree (prefix tree) shared between service and backend, so repeated key/values are sent as references. Implemented in the OpenTelemetry Collector.
  - Result: about 10%-45% gain on top of gzip/bzip2/lzma.
  - Secondary summary claims up to 6.46x; not verified.
- **ScalaTrace** (Noeth, Mueller, Schulz, de Supinski; IPDPS 2007 / JPDC) — [IPDPS'07 PDF](https://arcb.csc.ncsu.edu/~mueller/ftp/pub/mueller/papers/ipdps07.pdf); [project page](https://moss.csc.ncsu.edu/~mueller/ScalaTrace)
  - Mechanism: on-the-fly intra-node compression of MPI events into regular section descriptors (loops become an RSD), plus inter-node merging.
  - Result: "orders of magnitude smaller, if not near constant-size" traces regardless of node count. Replay works without decompression.
  - Cost: inter-node merge is O(n² log P), per the ScalaTrace-2 analysis. — [JPDC 2016](https://arcb.csc.ncsu.edu/~mueller/ftp/pub/mueller/papers/jpdc16.pdf)
- **Perfetto compact_sched** — [compact_sched.h](https://flutter.googlesource.com/third_party/perfetto/+/d06bef7807a8b90de9bce77132e188f68459a714/src/traced/probes/ftrace/compact_sched.h); [TracePacket docs](https://perfetto.dev/docs/reference/trace-packet-proto)
  - Mechanism: sched_switch/sched_waking fields are stored columnar as packed varints, with comm strings interned. The intern table is flushed with each bundle.
  - Falls back to per-event verbose encoding if the kernel's format differs.
  - No ratio number was found in fetched sources.

### Inferences
- **REWIND's fixed 104-byte records are the easy case for structure-aware coding.** The "template" is known statically per event type. A Perfetto-style columnar layout (per-field varint/delta) is the natural lossless baseline to beat before any learned model is added.
- **Mint's split (aggregate the pattern always, keep parameters only when sampled) is the closest trace-world analogue** to "normal → summary, anomalous → raw". It is applied to RPC spans, not kernel events.

### Gaps
- No primary measurement of the compression ratio of Perfetto compact_sched vs verbose ftrace, or of LTTng CTF vs zstd-compressed CTF.

## Q3. Snapshot/state compression (incremental checkpointing, delta of /proc-like tables, keyframe + predicted-frame analogy, time-travel stores)

### Takeaway
I did not find a system that explicitly applies video-codec I/P-frame prediction (keyframe plus *model-predicted* frames, with only residuals stored) to OS process/socket/cgroup tables. The established practice is keyframe + row-level delta (REWIND already does this, 12.35 → 0.42 MB, about 29x). Model-based segment compression (ModelarDB) and RSD loop folding (ScalaTrace) are the nearest "predict, don't store" mechanisms.

### Cited Findings
- ModelarDB stores each segment as model parameters when values fit within the error bound, falling back to Gorilla otherwise. This is a "predicted frame with residual fallback" in spirit. — [arXiv 1903.10269](https://arxiv.org/pdf/1903.10269); [PVLDB 17 p4723](https://www.vldb.org/pvldb/vol17/p4723-abduvakhobov.pdf)
- ScalaTrace represents repeated loop iterations with identical parameters in constant size. This is effectively a "skip frame" for repeated structure. — [ScalaTrace](https://moss.csc.ncsu.edu/~mueller/ScalaTrace)
- Sprintz's zero-block RLE means an exactly predicted interval costs only a counter. — [ar5iv](https://ar5iv.arxiv.org/html/1808.02515)

### Inferences
- **Beyond row-delta, per-column predictors help the remaining residual.** For process tables, many columns (utime, stime, rss, voluntary_ctxt_switches, socket bytes) grow monotonically at near-constant rates. Linear extrapolation per row ("motion vector" = per-process rate) should push most changed cells to residual ≈ 0, shrinking the 0.42 MB further. This is a measurable PoC hypothesis, not a published result.
- **"Time-travel" versioned stores were not surveyed in depth.** General-purpose MVCC/temporal databases store version deltas, not predicted residuals.

### Gaps
- No primary source found for: video-codec analogies applied to system state snapshots; CRIU/incremental checkpoint compression ratios; delta-encoding studies of /proc tables. A targeted search on CRIU dirty-page tracking and "temporal database delta compression" is needed.

## Q4. Semantic / approximate compression: summaries for normal periods, raw for anomalies; fidelity switched by prediction error

### Takeaway
Fidelity switching by anomaly exists in pieces. Hindsight (NSDI 2023) does retroactive, symptom-triggered collection: always record locally, report only on trigger. A 2007 Oracle/Sun patent (US7577542B2) switches telemetry resolution on detected anomaly. Autoencoder-based adaptive telemetry compression (Sensors 2023) uses reconstruction error both to compress and to flag anomalies. Using the *prediction residual magnitude itself* as the per-interval switch between "summary only" and "raw retained" inside a node flight recorder appears unpublished.

### Cited Findings
- **Hindsight** (Zhang, Xie, Anand, Vigfusson, Mace, NSDI 2023, pp. 321-339) — [USENIX](https://www.usenix.org/conference/nsdi23/presentation/zhang-lei); [arXiv 2202.05769](https://arxiv.org/pdf/2202.05769)
  - Mechanism: a "dash-cam" design for distributed tracing. Trace data goes to a local memory buffer, and only symptomatic requests are collected (high latency, errors, queues).
  - Result: nanosecond-level overhead per tracepoint; scales to millions of requests/s and GB/s of trace data per node.
  - Hindsight does no compression; it evicts non-triggered data.
- **US7577542B2:** "Method and apparatus for dynamically adjusting the resolution of telemetry signals". Collects low-resolution telemetry while normal and switches to high resolution on a detected or predicted anomaly. — [Google Patents](https://patents.google.com/patent/US7577542)
- **Autoencoder pool adaptive telemetry compression** (MDPI Sensors 23(2):1043, 2023): compression ratio up to 64% with under 1% reconstruction error. Reconstruction error is also used to detect anomalies. — [MDPI](https://www.mdpi.com/1424-8220/23/2/1043/html); [Zenodo](https://zenodo.org/records/7599705)
- **Mint** aggregates patterns for all requests and keeps variable parameters only for sampled ones: a fidelity tier by sampling decision. — [arXiv 2411.04605](https://arxiv.org/html/2411.04605v1)
- An Essex edge-IIoT paper adapts the sending interval by signal dynamics and anomaly awareness, reporting up to 60% data reduction. — [Essex repository](https://repository.essex.ac.uk/42769/1/1571184265.pdf)

### Inferences
- **REWIND already has Hindsight's half** (FIFO plus trigger). Direction A adds the compression half. The novel combination is that the *same* learned quantile baseline serves as both the trigger and the codec predictor, so prediction error doubles as anomaly score and bit-allocation signal. No source above combines these for kernel events.

### Gaps
- I did not find peer-reviewed systems that switch storage fidelity *continuously* from codec residual magnitude. Only the patent and the IoT papers were found, and my search depth here was limited (one query).

## Q5. Predictability / entropy of kernel event streams (sched_switch, block IO, tcp state)

### Takeaway
No published measurement of the entropy or compressibility of LTTng/ftrace/eBPF kernel event streams was found. This is an open gap, and REWIND could contribute a measurement.

### Cited Findings
- A targeted search returned only tracer overhead surveys (e.g. Gebai & Dagenais 2018) and unrelated execution-trace compression (ratio up to 3.25 for data-race traces). There were no kernel trace compressibility studies. — [Gebai survey](https://publications.polymtl.ca/3816/1/2018_Gebai_Survey_analysis_kernel_userspace_tracers.pdf); [arXiv 1807.08427](https://arxiv.org/pdf/1807.08427)
- Perfetto built a dedicated compact encoding for sched_switch/sched_waking. This implies these are the high-volume, highly redundant events in practice (comm strings repeat; fields are small integers). — [compact_sched.cc](https://flutter.googlesource.com/third_party/perfetto/+/6cdc068c2443741164872cdf5e789fe040d155b0/src/traced/probes/ftrace/compact_sched.cc)

### Inferences
- **Some kernel fields are highly predictable from simple context**, but this is a hypothesis to measure:
  - timestamp deltas (dense when the event rate is stable);
  - prev/next pid pairs on a CPU (Markov-predictable for steady workloads);
  - tcp state transitions (a finite-state machine);
  - block IO sector (sequential streams give a constant delta).
- **Other fields carry the real information** (residual ≫ 0): latencies, byte counts and rare event types.

### Gaps
- No measured entropy for kernel event streams. Recommended: measure empirical conditional entropy per field (H(field | same field of previous event of same type/CPU)) on REWIND captures.

## Q6. CPU cost of predictive encoding at line rate; feasibility within a 0.05-core budget

### Takeaway
Published integer predictive coders (Sprintz family) encode at about 200 MB/s to over 1 GB/s per core. At 104-byte records that is roughly 0.1-0.5 µs/record. That is comfortably within 0.05 core for event rates up to roughly 100k events/s, if encoding is done in batched userspace with simple (delta/FIRE/table-lookup) predictors. Neural/NLMS predictors (LFZip, about 2M timesteps/s, secondary source) are also feasible per scalar, but cost more per multi-field record.

### Cited Findings
- **Sprintz:**
  - Compression: about 200 MB/s (highest-ratio setting, 8-bit) to about 600 MB/s (fastest), and over 1 GB/s on some 16-bit settings.
  - FIRE predictor alone: 5 GB/s encode.
  - All figures single-thread on a 2014-era 2.6 GHz laptop CPU. — [ar5iv](https://ar5iv.arxiv.org/html/1808.02515)
- **ALP:** 1-2 orders of magnitude faster than competing float codecs (Elf, Chimp, Gorilla). — [DuckDB ALP](https://duckdb.org/library/alp/)
- **Hindsight:** nanosecond-scale per-event recording overhead with local buffering, at millions of events per second per node. — [arXiv 2202.05769](https://arxiv.org/pdf/2202.05769)
- **LFZip (NLMS):** about 2M timesteps/s univariate (secondary summary). — [emergentmind](https://www.emergentmind.com/papers/1911.00208)

### Inferences
- **Budget arithmetic:**
  - 0.05 core is 50 ms of CPU per second.
  - At R events/s, the per-event budget is 50 ms / R: 500 ns at 100k ev/s and 50 ns at 1M ev/s.
  - Sprintz-class encoding of a 104 B record costs about 0.1-0.5 µs (104 B ÷ 200-600 MB/s; my arithmetic, not a published per-record figure).
  - So it fits at ≤100k ev/s, and needs field pruning or sampling at ≥1M ev/s.
- **Encode should be batched in userspace after ring-buffer drain, not inside BPF programs.** The BPF verifier limits loops, and per-event in-kernel encoding adds latency to hot paths.

### Gaps
- No published ns/event encode figures for Gorilla/Chimp/Elf or for log/trace compressors (CLP, Tracezip) on comparable hardware. This must be measured.

---

### Novelty verdict (synthesis for the report writer)
- **Not novel:**
  - predictive/residual coding of numeric time series (Gorilla 2015, Sprintz 2018, LFZip 2020, ModelarDB 2018-2024, ALP 2024);
  - template/variable separation for logs and traces (CLP 2021, LogReducer 2021, Mint 2025, Tracezip 2025);
  - lazy, trigger-based retention (Hindsight 2023);
  - keyframe + delta snapshots.
- **Plausibly novel (no direct prior art found):**
  1. Applying model-predicted residual coding to a *heterogeneous kernel event stream plus OS-state keyframes* inside an *always-on, fixed-memory eBPF flight recorder*.
  2. Reusing the *same learned per-signal quantile baseline* as both the anomaly trigger and the codec predictor, so prediction error drives both alerting and bit allocation/fidelity.
  3. Reporting retention-seconds at fixed memory as the primary metric.
  - Caveat: the search depth for Q3 and Q4 was limited. The claim should be phrased as "to our knowledge", with targeted checks of CRIU/checkpoint literature and eBPF-observability papers (e.g. Pixie, Tetragon, Falco storage formats) before publishing.

### Concrete PoC design suggestions
- **Codec family to start from:**
  - Sprintz-style integer pipeline per field column: predictor → zigzag → per-block bit-pack (8-32 records) → RLE of all-zero blocks → optional zstd/Huff0.
  - Columnarize the 104 B records per event type (Perfetto compact_sched style) with dictionary interning of comm/cgroup ids.
- **Predictor ladder:**
  - P0: previous value (delta).
  - P1: delta-of-delta (Gorilla) for timestamps and counters.
  - P2: FIRE/NLMS online linear predictor.
  - P3: context predictor: per-(CPU, event type) last-value table; Markov next-pid table for sched_switch; FSM for tcp state.
  - P4: REWIND quantile baseline (median as prediction, quantile band as quantizer/error bound for lossy mode).
- **Keyframes:** add per-row linear extrapolation of monotone counters on top of the existing row-delta ("motion vector" = per-process rate). Store only cells whose residual is non-zero.
- **Fidelity policy:**
  - Lossless while |residual| exceeds the baseline band or a trigger fires.
  - Optionally, an error-bounded (LFZip/ModelarDB-style) or summary-only (histogram/sketch) mode while inside the band.
- **Baselines to compare:**
  - (a) raw FIFO (104 B/event);
  - (b) gzip -6 and zstd -1/-3 on 1 s / 10 s batches;
  - (c) columnar + varint + delta (no learning);
  - (d) Gorilla on numeric columns;
  - (e) proposed predictor + residual.
- **Metrics:**
  - bytes per second of history (normal vs incident windows separately);
  - encode ns/event and decode ns/event (p50/p99, single core);
  - CPU fraction at measured event rates against the 0.05-core budget;
  - retention seconds at fixed memory (e.g. 64/256 MB);
  - reconstruction error for lossy modes (max abs error, and trigger/forensic query fidelity: does the root-cause query still answer identically?);
  - fraction of all-zero residual blocks (a direct "predictability" measurement that fills the Q5 gap).
