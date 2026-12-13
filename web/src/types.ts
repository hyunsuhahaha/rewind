export interface Summary {
  id: string;
  status: string;
  data_origin: string;
  created_at: string;
  node: string;
  trigger_type: string;
  trigger_wall: string;
  pre_seconds: number;
  post_seconds: number;
  events: number;
  event_loss: number;
  bytes: number;
  top_candidate?: string;
  top_title?: string;
  top_verdict?: string;
  top_category?: string;
  top_score?: number;
  verdict?: string;
  error?: string;
}

export interface HistSummary {
  count: number;
  p50_le_us: number;
  p90_le_us: number;
  p99_le_us: number;
  max_le_us: number;
  mean_us: number;
  buckets?: number[];
}

export interface Sample {
  ts_mono_ns: number;
  ts_wall: string;
  interval_s: number;
  mode: string;
  cpu_util: number;
  cpu_steal: number;
  runnable_per_cpu: number;
  disk_queue_depth: number;
  disk_util: number;
  disk_iops: number;
  disk_device?: string;
  psi_cpu_some_pct: number;
  psi_io_some_pct: number;
  psi_io_full_pct: number;
  psi_mem_some_pct: number;
  sched_delay: HistSummary;
  block_latency: HistSummary;
  tcp_retransmit_events: number;
  tcp_state_events: number;
  tcp_retrans_ratio: number;
  kernel_sources: Record<string, { seen: number; filtered: number; sampled_out: number; emitted: number; lost: number }>;
  top_cpu?: { pid: number; comm: string; cores: number }[];
}

export interface Trigger {
  trigger_id: string;
  ts_mono_ns: number;
  ts_wall: string;
  type: string;
  signal: string;
  observed: number;
  threshold: number;
  unit: string;
  consecutive_windows: number;
  policy_version: string;
  manual: boolean;
  note?: string;
  scope: { kind: string; basis: string; items: { key: string; label: string; value: number; events: number }[] | null };
}

export interface Window {
  from_mono_ns: number;
  to_mono_ns: number;
  from_wall: string;
  to_wall: string;
  seconds: number;
  events: number;
}

export interface Manifest {
  incident_id: string;
  status: string;
  data_origin: string;
  created_at: string;
  agent_version: string;
  schema_version: string;
  event_schema_version: string;
  node: { node_id: string; hostname: string; kernel_release: string; boot_id: string; num_cpu: number };
  trigger: Trigger;
  related_signals: Trigger[];
  observation: { pre: Window; post: Window; capture_end_reason: string };
  files: { name: string; bytes: number; sha256: string; events?: number }[];
  loss: {
    kernel_ringbuf_lost: Record<string, number>;
    kernel_policy_filtered: Record<string, number>;
    kernel_sampled_out: Record<string, number>;
    userspace_dropped: number;
    post_budget_dropped: number;
    truncated_pre_events: number;
    truncated_post_events: number;
    notes: string[] | null;
  };
  errors?: string[];
}

export interface Evidence {
  kind: "fact" | "inference";
  text: string;
  ref?: string;
}

export interface Candidate {
  id: string;
  title: string;
  category: string;
  verdict: "supported" | "weak" | "not_supported";
  score: number;
  supporting: Evidence[];
  contradicting: Evidence[];
  entities: { kind: string; key: string; label: string; values: Record<string, unknown> }[] | null;
  next_steps: string[];
}

export interface Analysis {
  verdict: string;
  summary: string;
  engine_version: string;
  candidates: Candidate[];
  facts: Evidence[];
  coverage: {
    pre_seconds: number;
    post_seconds: number;
    pre_events: number;
    post_events: number;
    baseline_samples: number;
    incident_samples: number;
    kernel_lost: number;
    userspace_dropped: number;
    sampled_out_or_filtered: number;
    notes: string[];
  };
  limitations: string[];
  additional_diagnostics: string[];
  details: {
    cpu: {
      delayed_tasks: { pid: number; comm: string; events: number; max_delay_ms: number; mean_delay_ms: number; preempt_events: number }[] | null;
      top_cpu_processes: { pid: number; comm: string; mean_cores: number }[] | null;
      top_cpu_by_name: { comm: string; max_procs: number; mean_cores: number; baseline_mean_cores: number; first_seen_wall: string }[] | null;
      new_cpu_consumers: { comm: string; max_procs: number; mean_cores: number; baseline_mean_cores: number; first_seen_wall: string }[] | null;
      per_cpu_recorded_events: Record<string, number> | null;
      sched_hist_baseline: number[];
      sched_hist_incident: number[];
    };
    disk: {
      devices: { dev: string; events: number; p50_ms: number; p99_ms: number; max_ms: number; reads: number; writes: number; read_bytes: number; write_bytes: number }[] | null;
      issuers: { pid: number; comm: string; issuer_src: string; events: number; bytes: number }[] | null;
      block_hist_baseline: number[];
      block_hist_incident: number[];
    };
    network: {
      connections: { connection: string; family: string; remote: string; retransmits: number; first_wall: string; last_wall: string }[] | null;
      endpoints: { remote: string; retransmits: number; connections: number }[] | null;
      state_transitions: Record<string, number> | null;
    };
    signals: { name: string; unit: string; baseline_median: number; incident_median: number; incident_peak: number }[];
  };
}

export interface Detail {
  id: string;
  manifest: Manifest;
  capture_stats?: Record<string, unknown>;
  analysis?: Analysis;
  metrics?: { note: string; samples: Sample[] | null };
  late_signals: Trigger[] | null;
  state_summary?: StateSummary;
}

export interface EventRow {
  phase: "pre" | "post";
  seq: number;
  ts_mono_ns: number;
  ts_wall: string;
  type: string;
  cpu: number;
  pid: number;
  tid: number;
  comm: string;
  task_start_ns: number;
  cgroup_id: number;
  pid_semantics: string;
  delay_ns?: number;
  sched_kind?: string;
  latency_ns?: number;
  dev?: string;
  op?: string;
  bytes?: number;
  issuer_src?: string;
  family?: string;
  saddr?: string;
  daddr?: string;
  sport?: number;
  dport?: number;
  state?: string;
  new_state?: string;
}

export interface TimelineBucket {
  t_mono_ns: number;
  counts: Record<string, number>;
  max_ms: Record<string, number>;
}

export interface Timeline {
  bucket_ms: number;
  trigger_mono_ns: number;
  freeze_mono_ns: number;
  buckets: TimelineBucket[];
  totals: Record<string, number>;
}

export interface SockRow {
  sk?: number;
  family: number;
  state: number;
  src: string;
  sport: number;
  dst: string;
  dport: number;
  send_q: number;
  recv_q: number;
  srtt_us?: number;
  total_retrans?: number;
  cwnd?: number;
  uid: number;
  full: boolean;
  source?: string;
}

export interface ProcRate {
  pid: number;
  comm: string;
  state: string;
  cores: number;
  rss_bytes: number;
  threads: number;
  running_threads: number;
  d_threads: number;
}

export interface StateView {
  seq: number;
  reason: string;
  ts_mono_ns: number;
  read_skew_ns: number;
  rate_window_ns: number;
  processes: number;
  threads: number;
  running_threads: number;
  d_threads: number;
  zombies: number;
  rss_bytes_total: number;
  sockets: number;
  socket_states: Record<string, number>;
  top_cpu: ProcRate[] | null;
  top_rss: ProcRate[] | null;
  listen_backlog: SockRow[] | null;
}

export interface ReconInfo {
  at_mono_ns: number;
  base_keyframe_seq: number;
  base_age_ns: number;
  events_applied: number;
  sockets_added_by_events: number;
  sockets_removed_by_events: number;
  sockets_changed_by_events: number;
}

export interface StateResp {
  at_mono_ns: number;
  keyframes: { seq: number; ts_mono_ns: number; reason: string; read_skew_ns: number; processes: number; sockets: number }[];
  event_coverage_from_mono_ns: number;
  tcp_state_events: number;
  recon: ReconInfo;
  coverage: string;
  sockets: { total: number; states: Record<string, number>; rows: SockRow[]; truncated: boolean };
  processes: StateView | null;
}

export interface ReconCheck extends ReconInfo {
  compared_keyframe_seq: number;
  keyframe_after_trigger_ns: number;
  compared_sockets: number;
  match: number;
  only_reconstructed: number;
  only_keyframe: number;
  state_diff: number;
  excluded_minisockets: number;
  match_rate: number;
  note: string;
}

export interface Indicator {
  component: string;
  name: string;
  unit: string;
  value: number;
  baseline: number;
  fired: boolean;
  detail?: string;
}

export interface StateSummary {
  changes?: Indicator[];
  baseline_end_mono_ns?: number;
  method: string;
  keyframes: number;
  median_interval_ns: number;
  max_read_skew_ns: number;
  recon_check?: ReconCheck;
  new_processes: ProcRate[] | null;
  gone_processes: ProcRate[] | null;
}

// ---------------------------------------------------------------- live node view (GET /api/node)
export interface NodeViewSignal { key: string; text: string; severity: "warning" | "critical" }
export interface NodeViewProc { pid: number; comm: string; cpu_cores: number; rss_bytes: number; threads: number }
export interface NodeViewGroup {
  id: string;
  kind: "host" | "pod";
  name: string;
  namespace?: string;
  owner: string;
  processes: number;
  threads: number;
  d_threads: number;
  cpu_cores: number;
  rss_bytes: number;
  mem_limit_bytes?: number;
  fd_max_pct: number;
  sockets: Record<string, number>;
  listen_full: number;
  retrans_total: number;
  top: NodeViewProc[];
  signals: NodeViewSignal[];
  health: "ok" | "warning" | "critical";
}
export interface NodeView {
  ts_mono_ns: number;
  node: { hostname: string; kernel: string; cpus: number; cpu_busy_cores: number; mem_total_bytes: number; mem_used_bytes: number; processes: number; sockets: number; netns: number };
  recorder: { state: string; mode: string; governor_level: number; history_seconds: number; incident_id?: string; keyframes: number };
  agent: { pid: number; cpu_cores: number; rss_bytes: number; keyframe_wall_us: number; hooks: number; netns_walk?: { namespaces: number; setns: number; procfs: number; skipped: number } };
  groups: NodeViewGroup[];
  links: { from: string; to: string; port: number; count: number }[];
  firing: { rule: string; signal: string; consecutive_above: number }[];
  note?: string;
}
