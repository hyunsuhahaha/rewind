import { useCallback, useEffect, useMemo, useState } from "react";
import { fmtBytes, fmtNum, fmtUs, fmtWall, getJSON, postJSON } from "./api";
import { EventLanes, HistCompare, SignalLanes, type Lane } from "./charts";
import type { Analysis, Candidate, Detail, EventRow, Evidence, Sample, Summary, Timeline } from "./types";

const TYPE_META: Record<string, { label: string; color: string }> = {
  sched_latency: { label: "CPU run-queue latency", color: "var(--series-1)" },
  block_latency: { label: "Block I/O latency", color: "var(--series-2)" },
  tcp_retransmit: { label: "TCP retransmit", color: "var(--series-3)" },
  tcp_state: { label: "TCP state change", color: "var(--series-4)" },
};

function useHash(): string {
  const [h, setH] = useState(location.hash);
  useEffect(() => {
    const f = () => setH(location.hash);
    window.addEventListener("hashchange", f);
    return () => window.removeEventListener("hashchange", f);
  }, []);
  return h;
}

export default function App() {
  const hash = useHash();
  const m = hash.match(/^#\/incident\/([0-9a-f-]{36})/);
  return (
    <div className="app">
      <header className="top">
        <a href="#/" className="brand">
          REWIND <span className="muted">infrastructure flight recorder</span>
        </a>
        <LiveStatus />
      </header>
      <main>{m ? <IncidentView id={m[1]} /> : <IncidentList />}</main>
    </div>
  );
}

// ---------------------------------------------------------------- live status

interface LiveResp {
  live: boolean;
  status?: {
    state: string;
    mode: string;
    governor_level: number;
    oldest_event_age_seconds: number;
    rolling: { ring_bytes: number; ring_events: number; budget_bytes: number; owned_by_incident_bytes: number };
    userspace_events_received: number;
    node: { hostname: string; kernel_release: string };
  };
}

function LiveStatus() {
  const [s, setS] = useState<LiveResp | null>(null);
  const [msg, setMsg] = useState("");
  useEffect(() => {
    let alive = true;
    const load = () => getJSON<LiveResp>("/api/status").then((v) => alive && setS(v)).catch(() => alive && setS(null));
    load();
    const t = setInterval(load, 2000);
    return () => {
      alive = false;
      clearInterval(t);
    };
  }, []);
  if (!s) return <div className="live off">agent unreachable</div>;
  if (!s.live || !s.status) return <div className="live off">serve-only (no live recorder)</div>;
  const st = s.status;
  const trigger = async () => {
    const note = prompt("Manual trigger note (optional)") ?? "";
    const r = await postJSON<{ accepted: boolean; reason?: string; incident_id?: string }>("/api/trigger", { note });
    setMsg(r.data.accepted ? `incident ${r.data.incident_id?.slice(0, 8)} capturing` : r.data.reason ?? "rejected");
    setTimeout(() => setMsg(""), 6000);
  };
  return (
    <div className="live">
      <span className={`state state-${st.state}`}>{st.state}</span>
      <span>{st.mode}</span>
      {st.governor_level > 0 && <span className="warn-text">governor L{st.governor_level}</span>}
      <span title="rolling history held in memory">
        history {st.oldest_event_age_seconds.toFixed(0)}s · {fmtBytes(st.rolling.ring_bytes)}/{fmtBytes(st.rolling.budget_bytes)}
      </span>
      <span className="muted">{st.node.hostname}</span>
      <button onClick={trigger}>Manual trigger</button>
      {msg && <span className="toast">{msg}</span>}
    </div>
  );
}

// ---------------------------------------------------------------- list

function OriginBadge({ origin }: { origin: string }) {
  return origin === "live-kernel" ? <span className="badge live-data">● live kernel data</span> : <span className="badge synthetic">▲ {origin} data</span>;
}

function StatusBadge({ status }: { status: string }) {
  return status === "complete" ? <span className="badge ok">✓ complete</span> : <span className="badge bad">! {status}</span>;
}

function IncidentList() {
  const [list, setList] = useState<Summary[] | null>(null);
  const [err, setErr] = useState("");
  useEffect(() => {
    const load = () => getJSON<Summary[]>("/api/incidents").then(setList).catch((e) => setErr(String(e)));
    load();
    const t = setInterval(load, 5000);
    return () => clearInterval(t);
  }, []);
  if (err) return <div className="error">{err}</div>;
  if (!list) return <div className="empty">Loading…</div>;
  return (
    <section>
      <h1>Incidents</h1>
      <p className="muted">Each incident is an immutable evidence bundle: events recorded before the trigger, during adaptive capture, per-second baselines, and a rule-based analysis.</p>
      {list.length === 0 ? (
        <div className="empty">No incidents yet. Triggers fire on PSI / latency / retransmit thresholds, or use “Manual trigger”.</div>
      ) : (
        <table className="tbl">
          <thead>
            <tr>
              <th>Triggered</th>
              <th>Node</th>
              <th>Trigger</th>
              <th>Evidence range</th>
              <th className="num">Events</th>
              <th className="num">Event loss</th>
              <th className="num">Size</th>
              <th>Status</th>
              <th>Top candidate</th>
            </tr>
          </thead>
          <tbody>
            {list.map((s) => (
              <tr key={s.id} className="clickable" onClick={() => (location.hash = `#/incident/${s.id}`)}>
                <td>{fmtWall(s.trigger_wall)}</td>
                <td>{s.node}</td>
                <td>
                  <code>{s.trigger_type}</code>
                </td>
                <td>
                  −{s.pre_seconds.toFixed(1)}s / +{s.post_seconds.toFixed(1)}s
                </td>
                <td className="num">{fmtNum(s.events)}</td>
                <td className="num">{s.event_loss > 0 ? <span className="warn-text">⚠ {fmtNum(s.event_loss)}</span> : "0"}</td>
                <td className="num">{fmtBytes(s.bytes)}</td>
                <td>
                  <StatusBadge status={s.status} /> <OriginBadge origin={s.data_origin} />
                </td>
                <td>{s.top_candidate ?? "—"}</td>
              </tr>
            ))}
          </tbody>
        </table>
      )}
    </section>
  );
}

// ---------------------------------------------------------------- detail

function EvidenceList({ items, empty }: { items: Evidence[]; empty: string }) {
  if (!items.length) return <div className="muted small">{empty}</div>;
  return (
    <ul className="evidence">
      {items.map((e, i) => (
        <li key={i}>
          <span className={`tag ${e.kind}`}>{e.kind}</span> {e.text}
          {e.ref && <span className="ref"> · {e.ref}</span>}
        </li>
      ))}
    </ul>
  );
}

const VERDICT: Record<string, { icon: string; cls: string; label: string }> = {
  supported: { icon: "●", cls: "v-supported", label: "supported" },
  weak: { icon: "◐", cls: "v-weak", label: "weak" },
  not_supported: { icon: "○", cls: "v-none", label: "not supported" },
};

function CandidateCard({ c, open }: { c: Candidate; open: boolean }) {
  const v = VERDICT[c.verdict];
  return (
    <details className="card candidate" open={open}>
      <summary>
        <span className={`verdict ${v.cls}`}>
          {v.icon} {v.label}
        </span>
        <b>{c.title}</b>
        <span className="muted"> · score {c.score}</span>
      </summary>
      <div className="cols">
        <div>
          <h4>Supporting evidence</h4>
          <EvidenceList items={c.supporting} empty="none" />
        </div>
        <div>
          <h4>Contradicting evidence</h4>
          <EvidenceList items={c.contradicting} empty="none recorded" />
        </div>
      </div>
      {c.entities && c.entities.length > 0 && (
        <div className="entities">
          <h4>Entities</h4>
          {c.entities.map((e) => (
            <span key={e.key + e.label + JSON.stringify(e.values)} className="chip" title={JSON.stringify(e.values)}>
              {e.kind}: {e.label} <span className="muted">{String(e.values.role ?? "")}</span>
            </span>
          ))}
        </div>
      )}
      <h4>Next diagnostics</h4>
      <ul className="small">
        {c.next_steps.map((s) => (
          <li key={s}>{s}</li>
        ))}
      </ul>
    </details>
  );
}

type Tab = "cpu" | "disk" | "network";

function IncidentView({ id }: { id: string }) {
  const [d, setD] = useState<Detail | null>(null);
  const [err, setErr] = useState("");
  const [tl, setTl] = useState<Timeline | null>(null);
  const [verify, setVerify] = useState<{ ok: boolean; checks: { name: string; ok: boolean; detail: string }[] } | null>(null);
  const [sel, setSel] = useState<{ type: string; t: number } | null>(null);
  const [tab, setTab] = useState<Tab>("cpu");
  const [showTable, setShowTable] = useState(false);

  useEffect(() => {
    getJSON<Detail>(`/api/incidents/${id}`).then(setD).catch((e) => setErr(String(e)));
    getJSON<Timeline>(`/api/incidents/${id}/timeline?bucket_ms=1000`).then(setTl).catch(() => {});
  }, [id]);

  useEffect(() => {
    if (!d?.analysis) return;
    const c = d.analysis.candidates[0];
    if (c && c.verdict !== "not_supported") setTab(c.category as Tab);
  }, [d]);

  if (err) return <div className="error">{err}</div>;
  if (!d) return <div className="empty">Loading…</div>;
  const m = d.manifest;
  const a = d.analysis;
  const samples = d.metrics?.samples ?? [];
  const origin = m.trigger.ts_mono_ns;
  const markers = [
    { t: m.trigger.ts_mono_ns, label: "trigger" },
    { t: m.observation.post.to_mono_ns, label: "capture end" },
  ];
  const trig = m.trigger;
  const thr = (name: string) => (trig.type === name ? trig.threshold : undefined);
  const lanes: Lane<Sample>[] = [
    { key: "cpu", label: "CPU pressure (PSI some)", unit: "%", color: "var(--series-1)", get: (s) => s.psi_cpu_some_pct, fmt: (v) => `${v.toFixed(1)}%`, threshold: thr("cpu_psi") },
    { key: "runq", label: "Runnable tasks per CPU", unit: "tasks", color: "var(--series-1)", get: (s) => s.runnable_per_cpu ?? null, fmt: (v) => v.toFixed(2), threshold: thr("cpu_saturation") },
    { key: "sched", label: "Run-queue delay p99 (≤)", unit: "ms", color: "var(--series-1)", get: (s) => (s.sched_delay.count ? s.sched_delay.p99_le_us / 1000 : null), fmt: (v) => `${v.toFixed(2)} ms`, threshold: trig.type === "sched_latency" ? trig.threshold / 1000 : undefined },
    { key: "io", label: "I/O pressure (PSI some)", unit: "%", color: "var(--series-2)", get: (s) => s.psi_io_some_pct, fmt: (v) => `${v.toFixed(1)}%`, threshold: thr("io_psi") },
    { key: "blk", label: "Block latency p99 (≤)", unit: "ms", color: "var(--series-2)", get: (s) => (s.block_latency.count ? s.block_latency.p99_le_us / 1000 : null), fmt: (v) => `${v.toFixed(2)} ms`, threshold: trig.type === "block_latency" ? trig.threshold / 1000 : undefined },
    { key: "dq", label: "Disk queue depth (busiest disk)", unit: "req", color: "var(--series-2)", get: (s) => (s.disk_device ? s.disk_queue_depth : null), fmt: (v) => v.toFixed(1), threshold: thr("disk_queue") },
    { key: "retx", label: "TCP retransmits", unit: "/s", color: "var(--series-3)", get: (s) => s.tcp_retransmit_events / Math.max(0.001, s.interval_s), fmt: (v) => v.toFixed(1), threshold: thr("tcp_retransmit") },
    { key: "util", label: "CPU utilization", unit: "%", color: "var(--series-4)", get: (s) => s.cpu_util * 100, fmt: (v) => `${v.toFixed(0)}%` },
  ];
  const typesPresent = Object.keys(TYPE_META).filter((k) => (tl?.totals[k] ?? 0) > 0);

  return (
    <section>
      <div className="crumbs">
        <a href="#/">Incidents</a> / <code>{id}</code>
      </div>
      <div className="head">
        <div>
          <h1>
            {trig.type} <span className="muted">on {m.node.hostname}</span>
          </h1>
          <div className="meta">
            <StatusBadge status={m.status} /> <OriginBadge origin={m.data_origin} />
            <span>triggered {fmtWall(trig.ts_wall)}</span>
            <span>
              {trig.manual ? `manual${trig.note ? `: “${trig.note}”` : ""}` : `${trig.signal} = ${trig.observed.toFixed(2)} ${trig.unit} ≥ ${trig.threshold} for ${trig.consecutive_windows} windows`}
            </span>
            <span>kernel {m.node.kernel_release}</span>
          </div>
        </div>
        <div className="actions">
          <button onClick={() => getJSON<typeof verify>(`/api/incidents/${id}/verify`).then(setVerify)}>Verify evidence</button>
          <a className="button" href={`/api/incidents/${id}/export`}>
            Export bundle
          </a>
        </div>
      </div>
      {m.errors && m.errors.length > 0 && <div className="error">Bundle errors: {m.errors.join("; ")}</div>}
      {verify && (
        <div className={`card verify ${verify.ok ? "ok" : "bad"}`}>
          <b>{verify.ok ? "✓ Evidence verified" : "✗ Verification failed"}</b>
          <ul className="small">
            {verify.checks.map((c) => (
              <li key={c.name}>
                {c.ok ? "✓" : "✗"} <code>{c.name}</code> <span className="muted">{c.detail}</span>
              </li>
            ))}
          </ul>
        </div>
      )}

      <div className="stats">
        <Stat label="Pre-incident evidence" value={`${m.observation.pre.seconds.toFixed(1)} s`} sub={`${fmtNum(m.observation.pre.events)} events actually kept`} />
        <Stat label="Post-trigger capture" value={`${m.observation.post.seconds.toFixed(1)} s`} sub={`${fmtNum(m.observation.post.events)} events · ${m.observation.capture_end_reason.replaceAll("_", " ")}`} />
        <Stat
          label="Kernel event loss"
          value={fmtNum(Object.values(m.loss.kernel_ringbuf_lost ?? {}).reduce((x, y) => x + y, 0))}
          sub={`userspace dropped ${fmtNum(m.loss.userspace_dropped + m.loss.post_budget_dropped)}`}
          warn={Object.values(m.loss.kernel_ringbuf_lost ?? {}).some((v) => v > 0)}
        />
        <Stat label="Related signals" value={String((m.related_signals?.length ?? 0) + (d.late_signals?.length ?? 0))} sub="triggers folded into this incident" />
      </div>

      {a && <Verdict a={a} />}

      <div className="card">
        <div className="card-head">
          <h2>Signals around the trigger</h2>
          <button className="ghost" onClick={() => setShowTable(!showTable)}>
            {showTable ? "Hide table" : "Table view"}
          </button>
        </div>
        <p className="muted small">Per-second samples from in-kernel histograms/counters and PSI. These include measurements that Normal Mode did not record as individual events. Shaded: window with recorded pre-incident events.</p>
        <SignalLanes samples={samples} lanes={lanes} origin={origin} markers={markers} spans={[{ from: (m.observation.pre.from_mono_ns - origin) / 1e9, to: (m.observation.pre.to_mono_ns - origin) / 1e9, label: "pre" }]} />
        {showTable && <SampleTable samples={samples} origin={origin} />}
      </div>

      <div className="card">
        <h2>Recorded events</h2>
        <p className="muted small">Raw events in the bundle, bucketed per second. Click a bar to inspect the original evidence.</p>
        {tl ? (
          <EventLanes
            buckets={tl.buckets.map((b) => ({ t: b.t_mono_ns, counts: b.counts, max: b.max_ms }))}
            types={typesPresent.map((k) => ({ key: k, ...TYPE_META[k] }))}
            bucketS={tl.bucket_ms / 1000}
            origin={origin}
            markers={markers}
            selected={sel}
            onSelect={(type, t) => setSel({ type, t })}
          />
        ) : (
          <div className="empty">Loading timeline…</div>
        )}
        {tl && (
          <div className="small muted">
            Totals from raw events:{" "}
            {Object.entries(tl.totals).map(([k, v]) => (
              <span key={k} className="chip">
                {k} {fmtNum(v)}
              </span>
            ))}{" "}
            · manifest: pre {fmtNum(m.observation.pre.events)} + post {fmtNum(m.observation.post.events)} ={" "}
            {fmtNum(m.observation.pre.events + m.observation.post.events)}
            {Object.values(tl.totals).reduce((x, y) => x + y, 0) === m.observation.pre.events + m.observation.post.events ? " ✓ consistent" : " ✗ mismatch"}
          </div>
        )}
        <EventBrowser id={id} sel={sel} bucketMs={tl?.bucket_ms ?? 1000} origin={origin} onClear={() => setSel(null)} />
      </div>

      {a && (
        <div className="card">
          <div className="tabs" role="tablist">
            {(["cpu", "disk", "network"] as Tab[]).map((t) => (
              <button key={t} role="tab" aria-selected={tab === t} className={tab === t ? "tab active" : "tab"} onClick={() => setTab(t)}>
                {t === "cpu" ? "CPU scheduling" : t === "disk" ? "Disk I/O" : "Network"}
              </button>
            ))}
          </div>
          {tab === "cpu" && <CPUTab a={a} />}
          {tab === "disk" && <DiskTab a={a} />}
          {tab === "network" && <NetTab a={a} />}
        </div>
      )}

      {a && (
        <div className="cols">
          <div className="card">
            <h2>Data coverage</h2>
            <ul className="small">
              <li>
                pre {a.coverage.pre_seconds}s ({fmtNum(a.coverage.pre_events)} events) · post {a.coverage.post_seconds}s ({fmtNum(a.coverage.post_events)} events)
              </li>
              <li>
                baseline samples {a.coverage.baseline_samples} · incident samples {a.coverage.incident_samples}
              </li>
              <li>
                kernel lost {fmtNum(a.coverage.kernel_lost)} · userspace dropped {fmtNum(a.coverage.userspace_dropped)} · filtered/sampled out by policy {fmtNum(a.coverage.sampled_out_or_filtered)}
              </li>
              {a.coverage.notes.map((n) => (
                <li key={n}>{n}</li>
              ))}
              {(m.loss.notes ?? []).map((n) => (
                <li key={n} className="muted">
                  {n}
                </li>
              ))}
            </ul>
          </div>
          <div className="card">
            <h2>Observation limits</h2>
            <ul className="small">
              {a.limitations.map((l) => (
                <li key={l}>{l}</li>
              ))}
            </ul>
          </div>
        </div>
      )}

      <div className="card">
        <h2>Trigger &amp; related signals</h2>
        <table className="tbl small">
          <thead>
            <tr>
              <th>When</th>
              <th>Type</th>
              <th>Observed / threshold</th>
              <th>Scope (hint, not cause)</th>
              <th>Policy</th>
            </tr>
          </thead>
          <tbody>
            {[{ ...trig, _r: "trigger" }, ...(m.related_signals ?? []).map((t) => ({ ...t, _r: "related" })), ...(d.late_signals ?? []).map((t) => ({ ...t, _r: "late" }))].map((t) => (
              <tr key={t.trigger_id}>
                <td>
                  {fmtWall(t.ts_wall)} <span className="muted">{t._r}</span>
                </td>
                <td>
                  <code>{t.type}</code>
                </td>
                <td>{t.manual ? "manual" : `${t.observed.toFixed(2)} / ${t.threshold} ${t.unit}`}</td>
                <td>
                  {t.scope?.kind}
                  {(t.scope?.items ?? []).slice(0, 3).map((it) => (
                    <span key={it.key} className="chip">
                      {it.label}
                    </span>
                  ))}
                </td>
                <td>
                  <code>{t.policy_version}</code>
                </td>
              </tr>
            ))}
          </tbody>
        </table>
      </div>

      <details className="card">
        <summary>
          <b>Bundle files &amp; capture statistics</b>
        </summary>
        <table className="tbl small">
          <thead>
            <tr>
              <th>File</th>
              <th className="num">Bytes</th>
              <th className="num">Events</th>
              <th>SHA-256</th>
            </tr>
          </thead>
          <tbody>
            {m.files.map((f) => (
              <tr key={f.name}>
                <td>
                  <code>{f.name}</code>
                </td>
                <td className="num">{fmtNum(f.bytes)}</td>
                <td className="num">{f.events != null ? fmtNum(f.events) : ""}</td>
                <td>
                  <code className="small">{f.sha256}</code>
                </td>
              </tr>
            ))}
          </tbody>
        </table>
        <pre className="json">{JSON.stringify(d.capture_stats, null, 2)}</pre>
      </details>
    </section>
  );
}

function Stat({ label, value, sub, warn }: { label: string; value: string; sub: string; warn?: boolean }) {
  return (
    <div className="stat">
      <div className="stat-label">{label}</div>
      <div className={`stat-value ${warn ? "warn-text" : ""}`}>
        {warn && "⚠ "}
        {value}
      </div>
      <div className="stat-sub">{sub}</div>
    </div>
  );
}

function Verdict({ a }: { a: Analysis }) {
  return (
    <div className="card">
      <div className="card-head">
        <h2>Investigation</h2>
        <span className="muted small">{a.engine_version} · rule-based, no ground truth used</span>
      </div>
      <p className={`summary ${a.verdict === "unknown" ? "unknown" : ""}`}>{a.summary}</p>
      {a.candidates.map((c, i) => (
        <CandidateCard key={c.id} c={c} open={i === 0 && c.verdict !== "not_supported"} />
      ))}
    </div>
  );
}

function SampleTable({ samples, origin }: { samples: Sample[]; origin: number }) {
  return (
    <div className="scroll">
      <table className="tbl small">
        <thead>
          <tr>
            <th className="num">t (s)</th>
            <th className="num">CPU PSI %</th>
            <th className="num">sched p99 ≤</th>
            <th className="num">IO PSI %</th>
            <th className="num">block p99 ≤</th>
            <th className="num">retx/s</th>
            <th className="num">CPU util</th>
            <th>mode</th>
          </tr>
        </thead>
        <tbody>
          {samples.map((s) => (
            <tr key={s.ts_mono_ns}>
              <td className="num">{((s.ts_mono_ns - origin) / 1e9).toFixed(1)}</td>
              <td className="num">{s.psi_cpu_some_pct.toFixed(1)}</td>
              <td className="num">{s.sched_delay.count ? fmtUs(s.sched_delay.p99_le_us) : "—"}</td>
              <td className="num">{s.psi_io_some_pct.toFixed(1)}</td>
              <td className="num">{s.block_latency.count ? fmtUs(s.block_latency.p99_le_us) : "—"}</td>
              <td className="num">{s.tcp_retransmit_events}</td>
              <td className="num">{(s.cpu_util * 100).toFixed(0)}%</td>
              <td>{s.mode}</td>
            </tr>
          ))}
        </tbody>
      </table>
    </div>
  );
}

function valueOf(e: EventRow): string {
  if (e.type === "sched_latency") return `${((e.delay_ns ?? 0) / 1e6).toFixed(3)} ms wait (${e.sched_kind})`;
  if (e.type === "block_latency") return `${((e.latency_ns ?? 0) / 1e6).toFixed(3)} ms ${e.op} ${fmtBytes(e.bytes ?? 0)} on ${e.dev}`;
  if (e.type === "tcp_retransmit") return `${e.saddr}:${e.sport} → ${e.daddr}:${e.dport} (${e.state})`;
  if (e.type === "tcp_state") return `${e.saddr}:${e.sport} → ${e.daddr}:${e.dport} ${e.state} → ${e.new_state}`;
  return "";
}

function EventBrowser({ id, sel, bucketMs, origin, onClear }: { id: string; sel: { type: string; t: number } | null; bucketMs: number; origin: number; onClear: () => void }) {
  const [type, setType] = useState("");
  const [pid, setPid] = useState("");
  const [sortBy, setSortBy] = useState("value");
  const [page, setPage] = useState(0);
  const [data, setData] = useState<{ total_matched: number; events: EventRow[] } | null>(null);
  const [detail, setDetail] = useState<Record<string, unknown> | null>(null);
  const range = useMemo(() => (sel ? { from: sel.t, to: sel.t + bucketMs * 1e6 - 1 } : null), [sel, bucketMs]);
  useEffect(() => {
    if (sel) {
      setType(sel.type);
      setPage(0);
    }
  }, [sel]);
  const load = useCallback(() => {
    const q = new URLSearchParams({ limit: "50", offset: String(page * 50), sort: sortBy });
    if (type) q.set("type", type);
    if (pid) q.set("pid", pid);
    if (range) {
      q.set("from", String(range.from));
      q.set("to", String(range.to));
    }
    getJSON<{ total_matched: number; events: EventRow[] }>(`/api/incidents/${id}/events?${q}`).then(setData);
  }, [id, type, pid, range, page, sortBy]);
  useEffect(load, [load]);
  return (
    <div className="browser">
      <div className="filters">
        <select value={type} onChange={(e) => (setType(e.target.value), setPage(0))} aria-label="event type">
          <option value="">all types</option>
          {Object.entries(TYPE_META).map(([k, v]) => (
            <option key={k} value={k}>
              {v.label}
            </option>
          ))}
        </select>
        <input placeholder="pid" value={pid} onChange={(e) => (setPid(e.target.value.replace(/\D/g, "")), setPage(0))} aria-label="pid filter" />
        <select value={sortBy} onChange={(e) => setSortBy(e.target.value)} aria-label="sort">
          <option value="value">largest latency first</option>
          <option value="">time order</option>
        </select>
        {range && (
          <span className="chip">
            time bucket {((range.from - origin) / 1e9).toFixed(0)}s…{((range.to - origin) / 1e9).toFixed(0)}s{" "}
            <button className="ghost" onClick={onClear} title="clear time filter">
              ×
            </button>
          </span>
        )}
        <span className="muted small">{data ? `${fmtNum(data.total_matched)} matching events` : ""}</span>
      </div>
      {data && (
        <table className="tbl small">
          <thead>
            <tr>
              <th>phase</th>
              <th>time</th>
              <th>type</th>
              <th className="num">cpu</th>
              <th>pid / comm</th>
              <th>measurement</th>
            </tr>
          </thead>
          <tbody>
            {data.events.map((e) => (
              <tr key={e.phase + e.seq} className="clickable" onClick={() => getJSON<Record<string, unknown>>(`/api/incidents/${id}/events/${e.phase}/${e.seq}`).then(setDetail)}>
                <td>{e.phase}</td>
                <td>{fmtWall(e.ts_wall)}</td>
                <td>
                  <span className="swatch" style={{ background: TYPE_META[e.type]?.color }} /> {e.type}
                </td>
                <td className="num">{e.cpu}</td>
                <td>
                  {e.pid} <b>{e.comm}</b>
                </td>
                <td>{valueOf(e)}</td>
              </tr>
            ))}
          </tbody>
        </table>
      )}
      <div className="pager">
        <button disabled={page === 0} onClick={() => setPage(page - 1)}>
          ‹ prev
        </button>
        <span className="muted small">page {page + 1}</span>
        <button disabled={!data || (page + 1) * 50 >= data.total_matched} onClick={() => setPage(page + 1)}>
          next ›
        </button>
      </div>
      {detail && (
        <div className="drawer" role="dialog" aria-label="event evidence">
          <div className="card-head">
            <h3>Original evidence</h3>
            <button className="ghost" onClick={() => setDetail(null)}>
              close
            </button>
          </div>
          <pre className="json">{JSON.stringify(detail, null, 2)}</pre>
        </div>
      )}
    </div>
  );
}

function CPUTab({ a }: { a: Analysis }) {
  const c = a.details.cpu;
  return (
    <div>
      <h3>Run-queue latency distribution</h3>
      <HistCompare baseline={c.sched_hist_baseline} incident={c.sched_hist_incident} title="run-queue latency histogram" />
      <div className="cols">
        <div>
          <h3>Most delayed tasks (recorded events)</h3>
          <table className="tbl small">
            <thead>
              <tr>
                <th>pid</th>
                <th>comm</th>
                <th className="num">events</th>
                <th className="num">mean ms</th>
                <th className="num">max ms</th>
                <th className="num">preempted</th>
              </tr>
            </thead>
            <tbody>
              {(c.delayed_tasks ?? []).map((t) => (
                <tr key={t.pid + t.comm}>
                  <td>{t.pid}</td>
                  <td>{t.comm}</td>
                  <td className="num">{fmtNum(t.events)}</td>
                  <td className="num">{t.mean_delay_ms}</td>
                  <td className="num">{t.max_delay_ms}</td>
                  <td className="num">{t.preempt_events}</td>
                </tr>
              ))}
            </tbody>
          </table>
        </div>
        <div>
          <h3>CPU by process name (incident vs baseline)</h3>
          <table className="tbl small">
            <thead>
              <tr>
                <th>comm</th>
                <th className="num">procs</th>
                <th className="num">incident cores</th>
                <th className="num">baseline cores</th>
                <th></th>
              </tr>
            </thead>
            <tbody>
              {(c.top_cpu_by_name ?? []).map((p) => (
                <tr key={p.comm}>
                  <td>{p.comm}</td>
                  <td className="num">{p.max_procs}</td>
                  <td className="num">{p.mean_cores}</td>
                  <td className="num">{p.baseline_mean_cores}</td>
                  <td>{(c.new_cpu_consumers ?? []).some((n) => n.comm === p.comm) && <span className="chip">new vs baseline</span>}</td>
                </tr>
              ))}
            </tbody>
          </table>
          <p className="muted small">Correlation only: high CPU use during the window does not prove a process caused the delay.</p>
        </div>
      </div>
    </div>
  );
}

function DiskTab({ a }: { a: Analysis }) {
  const d = a.details.disk;
  return (
    <div>
      <h3>Block request latency distribution</h3>
      <HistCompare baseline={d.block_hist_baseline} incident={d.block_hist_incident} title="block latency histogram" />
      <div className="cols">
        <div>
          <h3>Devices (recorded requests)</h3>
          <table className="tbl small">
            <thead>
              <tr>
                <th>dev</th>
                <th className="num">requests</th>
                <th className="num">p50 ms</th>
                <th className="num">p99 ms</th>
                <th className="num">max ms</th>
                <th className="num">R / W</th>
                <th className="num">written</th>
              </tr>
            </thead>
            <tbody>
              {(d.devices ?? []).map((v) => (
                <tr key={v.dev}>
                  <td>{v.dev}</td>
                  <td className="num">{fmtNum(v.events)}</td>
                  <td className="num">{v.p50_ms}</td>
                  <td className="num">{v.p99_ms}</td>
                  <td className="num">{v.max_ms}</td>
                  <td className="num">
                    {fmtNum(v.reads)} / {fmtNum(v.writes)}
                  </td>
                  <td className="num">{fmtBytes(v.write_bytes)}</td>
                </tr>
              ))}
            </tbody>
          </table>
        </div>
        <div>
          <h3>Observed issuers</h3>
          <table className="tbl small">
            <thead>
              <tr>
                <th>pid</th>
                <th>comm</th>
                <th>seen at</th>
                <th className="num">requests</th>
                <th className="num">bytes</th>
              </tr>
            </thead>
            <tbody>
              {(d.issuers ?? []).map((i) => (
                <tr key={i.pid + i.comm + i.issuer_src}>
                  <td>{i.pid}</td>
                  <td>{i.comm}</td>
                  <td>rq_{i.issuer_src}</td>
                  <td className="num">{fmtNum(i.events)}</td>
                  <td className="num">{fmtBytes(i.bytes)}</td>
                </tr>
              ))}
            </tbody>
          </table>
          <p className="muted small">Block-layer context is not a reliable owner: rq_issue is often a kworker or plug flusher.</p>
        </div>
      </div>
    </div>
  );
}

function NetTab({ a }: { a: Analysis }) {
  const n = a.details.network;
  return (
    <div className="cols">
      <div>
        <h3>Connections with retransmits</h3>
        <table className="tbl small">
          <thead>
            <tr>
              <th>connection</th>
              <th>family</th>
              <th className="num">retx</th>
              <th>first → last</th>
            </tr>
          </thead>
          <tbody>
            {(n.connections ?? []).map((c) => (
              <tr key={c.connection}>
                <td>
                  <code>{c.connection}</code>
                </td>
                <td>{c.family}</td>
                <td className="num">{fmtNum(c.retransmits)}</td>
                <td>
                  {fmtWall(c.first_wall)} → {fmtWall(c.last_wall)}
                </td>
              </tr>
            ))}
          </tbody>
        </table>
        {!(n.connections ?? []).length && <div className="muted small">No retransmits recorded.</div>}
      </div>
      <div>
        <h3>Remote endpoints</h3>
        <table className="tbl small">
          <thead>
            <tr>
              <th>remote</th>
              <th className="num">retx</th>
              <th className="num">connections</th>
            </tr>
          </thead>
          <tbody>
            {(n.endpoints ?? []).map((e) => (
              <tr key={e.remote}>
                <td>
                  <code>{e.remote}</code>
                </td>
                <td className="num">{fmtNum(e.retransmits)}</td>
                <td className="num">{e.connections}</td>
              </tr>
            ))}
          </tbody>
        </table>
        <h3>TCP state transitions</h3>
        <div>
          {Object.entries(n.state_transitions ?? {})
            .sort((x, y) => y[1] - x[1])
            .slice(0, 12)
            .map(([k, v]) => (
              <span key={k} className="chip">
                {k} <b>{fmtNum(v)}</b>
              </span>
            ))}
        </div>
        <p className="muted small">Retransmit pid/comm is the interrupted context (timer/softirq), not the socket owner.</p>
      </div>
    </div>
  );
}
