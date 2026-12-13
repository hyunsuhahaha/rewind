import { useCallback, useEffect, useMemo, useState } from "react";
import { fmtBytes, fmtNum, fmtUs, fmtWallShort as fmtWall, fmtWhen, getJSON, postJSON } from "./api";
import { EventLanes, HistCompare, SignalLanes, type Lane } from "./charts";
import { StatePanel } from "./StatePanel";
import { AgentControl, Fleet } from "./Console";
import { NodeOverview } from "./NodeOverview";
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
  // the same bundle serves the agent dashboard and the fleet console
  const [fleet, setFleet] = useState<boolean | null>(null);
  useEffect(() => {
    fetch("/api/fleet").then((r) => setFleet(r.ok && (r.headers.get("content-type") ?? "").includes("json"))).catch(() => setFleet(false));
  }, []);
  if (fleet === null) return null;
  return (
    <div className="app">
      <header className="top">
        <a href="#/" className="brand" aria-label="REWIND home">
          <span className="brand-mark" aria-hidden>
            <svg width="18" height="14" viewBox="0 0 18 14">
              <path d="M8.5 1.2 1.5 7l7 5.8V1.2Z" fill="#efefef" />
              <path d="M16.5 1.2 9.5 7l7 5.8V1.2Z" fill="#dc3c3d" />
            </svg>
          </span>
          <span className="brand-text">
            <span className="brand-word">REWIND</span>
            <span className="brand-sub">{fleet ? "fleet console" : "infrastructure flight recorder"}</span>
          </span>
        </a>
        {!fleet && (
          <nav className="topnav">
            <a href="#/" className={!m && (hash === "" || hash === "#/") ? "active" : ""}>
              Node
            </a>
            <a href="#/incidents" className={m || hash === "#/incidents" ? "active" : ""}>
              Incidents
            </a>
            <a href="#/control" className={hash === "#/control" ? "active" : ""}>
              Controls
            </a>
          </nav>
        )}
        {!fleet && <LiveStatus />}
      </header>
      <main className={!fleet && !m && (hash === "" || hash === "#/") ? "main-stage" : ""}>
        {fleet ? <Fleet /> : m ? <IncidentView id={m[1]} /> : hash === "#/control" ? <AgentControl /> : hash === "#/incidents" ? <IncidentList /> : <NodeOverview />}
      </main>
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
    collection?: { ready: boolean; degraded: boolean; errors: Record<string, string>; disabled?: string[] };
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
  const label: Record<string, string> = { NORMAL: "ARMED", TRIGGERED: "REC", CAPTURING: "REC", PERSISTING: "WRITING", COOLDOWN: "COOLDOWN" };
  const fill = Math.min(24, Math.round((st.rolling.ring_bytes / Math.max(1, st.rolling.budget_bytes)) * 24));
  return (
    <div className="live">
      <span className={`rec ${st.state.toLowerCase()}`} title={`recorder state ${st.state} · mode ${st.mode}`}>
        <span className="dot" />
        {label[st.state] ?? st.state}
      </span>
      <span className="tape" title={`rolling history in memory: ${fmtBytes(st.rolling.ring_bytes)} of ${fmtBytes(st.rolling.budget_bytes)}`}>
        <span className="tape-bar" aria-hidden>
          {Array.from({ length: 24 }, (_, i) => (
            <i key={i} className={i < fill ? "on" : ""} />
          ))}
        </span>
        T−{st.oldest_event_age_seconds.toFixed(0)}s
      </span>
      {st.governor_level > 0 && <span className="gov">GOVERNOR L{st.governor_level}</span>}
      {st.collection && !st.collection.ready && (
        <span className="badge bad" title={Object.entries(st.collection.errors).map(([name, error]) => `${name}: ${error}`).join("; ")}>
          COLLECTION DEGRADED
        </span>
      )}
      {!!st.collection?.disabled?.length && <span className="muted">collection off: {st.collection.disabled.join(", ")}</span>}
      <span className="muted mono">{st.node.hostname}</span>
      <button className="mark" onClick={trigger}>
        ● MARK INCIDENT
      </button>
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

const CATEGORY: Record<string, string> = { cpu: "CPU", disk: "Disk I/O", network: "Network" };

/** pre | T0 | post on a shared scale, so incidents can be compared at a glance */
function MiniTape({ pre, post, scale }: { pre: number; post: number; scale: { pre: number; post: number } }) {
  const W = 100;
  const t0 = (scale.pre / (scale.pre + scale.post)) * W;
  const preW = (pre / (scale.pre + scale.post)) * W;
  const postW = (post / (scale.pre + scale.post)) * W;
  return (
    <div className="mini-tape">
      <svg viewBox={`0 0 ${W} 22`} preserveAspectRatio="none" aria-label={`${pre.toFixed(1)} s before, ${post.toFixed(1)} s after the trigger`}>
        <defs>
          <pattern id="hatch" width="3" height="3" patternUnits="userSpaceOnUse" patternTransform="rotate(45)">
            <rect width="3" height="3" fill="rgba(51,140,237,0.18)" />
            <line x1="0" y1="0" x2="0" y2="3" stroke="rgba(51,140,237,0.55)" strokeWidth="1" />
          </pattern>
        </defs>
        <rect x="0" y="9" width={W} height="4" rx="2" fill="#242424" />
        <rect x={t0 - preW} y="6" width={preW} height="10" rx="1.5" fill="url(#hatch)" />
        <rect x={t0} y="6" width={postW} height="10" rx="1.5" fill="var(--series-1)" />
        <rect x={t0 - 0.4} y="1" width="0.8" height="20" fill="#efefef" />
      </svg>
      <div className="lbl">
        <span>−{pre.toFixed(0)}s</span>
        <span>T0</span>
        <span>+{post.toFixed(0)}s</span>
      </div>
    </div>
  );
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
  if (!list) return <div className="empty">LOADING…</div>;
  const scale = { pre: Math.max(1, ...list.map((s) => s.pre_seconds)), post: Math.max(1, ...list.map((s) => s.post_seconds)) };
  const events = list.reduce((x, s) => x + s.events, 0);
  const loss = list.reduce((x, s) => x + s.event_loss, 0);
  const complete = list.filter((s) => s.status === "complete").length;
  const identified = list.filter((s) => s.top_verdict && s.top_verdict !== "not_supported").length;
  return (
    <section>
      <div className="log-head">
        <div>
          <div className="overline">incident log</div>
          <h1>What happened before it broke</h1>
          <p className="muted">
            Each incident is an immutable, checksummed evidence bundle: kernel events recorded <i>before</i> the trigger, an adaptive capture after it, per-second
            baselines, and a rule-based investigation that never sees ground truth.
          </p>
        </div>
      </div>
      <div className="kpis">
        <div className="kpi">
          <div className="kpi-label">incidents</div>
          <div className="kpi-value">{list.length}</div>
          <div className="kpi-sub">{identified} with a candidate cause</div>
        </div>
        <div className="kpi">
          <div className="kpi-label">events preserved</div>
          <div className="kpi-value">{fmtNum(events)}</div>
          <div className="kpi-sub">across all bundles</div>
        </div>
        <div className={`kpi ${loss > 0 ? "alert" : "okk"}`}>
          <div className="kpi-label">event loss</div>
          <div className="kpi-value">{fmtNum(loss)}</div>
          <div className="kpi-sub">{loss > 0 ? "reported, never hidden" : "kernel + userspace"}</div>
        </div>
        <div className={`kpi ${complete === list.length ? "okk" : "alert"}`}>
          <div className="kpi-label">bundles complete</div>
          <div className="kpi-value">
            {complete}/{list.length}
          </div>
          <div className="kpi-sub">atomic write, sha-256 per file</div>
        </div>
      </div>
      {list.length === 0 ? (
        <div className="empty">NO INCIDENTS YET — TRIGGERS FIRE ON SATURATION / LATENCY / RETRANSMIT SIGNALS, OR MARK ONE MANUALLY.</div>
      ) : (
        <div className="log">
          {list.map((s) => {
            const w = fmtWhen(s.trigger_wall);
            const v = s.top_verdict ?? "unknown";
            return (
              <div
                key={s.id}
                className="row"
                role="link"
                tabIndex={0}
                onClick={() => (location.hash = `#/incident/${s.id}`)}
                onKeyDown={(e) => e.key === "Enter" && (location.hash = `#/incident/${s.id}`)}
              >
                <div className="when">
                  <b>{w.time}</b>
                  <span>
                    {w.day} · .{w.ms}
                  </span>
                </div>
                <div className="trig">
                  <code>{s.trigger_type}</code>
                  <span className="host">
                    {s.node} {s.status !== "complete" && <span className="badge bad">{s.status}</span>}
                    {s.data_origin !== "live-kernel" && <span className="badge synthetic">{s.data_origin}</span>}
                  </span>
                </div>
                <MiniTape pre={s.pre_seconds} post={s.post_seconds} scale={scale} />
                <div>
                  <div className={`verdict-pill ${v}`}>
                    <span className="vdot" />
                    <span>{s.top_title ?? "—"}</span>
                  </div>
                  <div className="verdict-sub">
                    {VERDICT[v]?.label ?? v}
                    {s.top_category ? ` · ${CATEGORY[s.top_category] ?? s.top_category}` : ""}
                  </div>
                </div>
                <div className="row-meta">
                  <div>{fmtNum(s.events)} ev</div>
                  <div>{fmtBytes(s.bytes)}</div>
                  <div className={s.event_loss > 0 ? "loss" : ""}>{s.event_loss > 0 ? `⚠ ${fmtNum(s.event_loss)} lost` : "0 lost"}</div>
                </div>
              </div>
            );
          })}
        </div>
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
  unknown: { icon: "○", cls: "v-none", label: "unknown" },
};

function ScoreBar({ score }: { score: number }) {
  return (
    <span className="score" title={`evidence score ${score} (supported ≥ 4, weak ≥ 2)`}>
      <span className="score-bar" aria-hidden>
        {Array.from({ length: 6 }, (_, i) => (
          <i key={i} className={i < Math.round(score) ? "on" : ""} />
        ))}
      </span>
      {score}
    </span>
  );
}

function CandidateCard({ c, open }: { c: Candidate; open: boolean }) {
  const v = VERDICT[c.verdict];
  return (
    <details className={`card candidate ${v.cls}-row`} open={open}>
      <summary>
        <span className={`verdict ${v.cls}`}>
          <span className="vdot" />
          {v.label}
        </span>
        <span className="cand-title">{c.title}</span>
        <ScoreBar score={c.score} />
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
        <a href="#/incidents">INCIDENT LOG</a> / {id}
      </div>
      <div className="head">
        <div>
          <div className="overline">incident · {fmtWall(trig.ts_wall)}</div>
          <h1>
            <span className="trig-type">{trig.type}</span> <span className="trig-host">on {m.node.hostname}</span>
          </h1>
          <div className="meta">
            <StatusBadge status={m.status} /> <OriginBadge origin={m.data_origin} />
            <span className="mono">
              {trig.manual ? `manual${trig.note ? `: “${trig.note}”` : ""}` : `${trig.signal} = ${trig.observed.toFixed(2)} ${trig.unit} ≥ ${+trig.threshold.toFixed(3)} × ${trig.consecutive_windows} windows`}
            </span>
            <span className="sep">·</span>
            <span className="mono">kernel {m.node.kernel_release}</span>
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

      <EvidenceTape
        pre={m.observation.pre.seconds}
        post={m.observation.post.seconds}
        preEvents={m.observation.pre.events}
        postEvents={m.observation.post.events}
        endReason={m.observation.capture_end_reason}
        related={(m.related_signals ?? []).map((r) => (r.ts_mono_ns - m.trigger.ts_mono_ns) / 1e9)}
      />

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

      <StatePanel id={id} t0={m.trigger.ts_mono_ns} summary={d.state_summary} />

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
  const m = value.match(/^([\d.,−-]+)\s*(\D+)$/);
  return (
    <div className="stat">
      <div className="stat-label">{label}</div>
      <div className={`stat-value ${warn ? "warn-text" : ""}`}>
        {warn && "⚠ "}
        {m ? (
          <>
            {m[1]}
            <span className="unit">{m[2]}</span>
          </>
        ) : (
          value
        )}
      </div>
      <div className="stat-sub">{sub}</div>
    </div>
  );
}

/** The incident as a strip of tape: what was already in memory, the trigger, what was captured after.
 * Plain HTML/CSS (percent positions) so labels stay legible at any width. */
function EvidenceTape({ pre, post, preEvents, postEvents, endReason, related }: { pre: number; post: number; preEvents: number; postEvents: number; endReason: string; related: number[] }) {
  const span = pre + post || 1;
  const pct = (t: number) => ((t + pre) / span) * 100;
  const step = span > 120 ? 20 : span > 60 ? 10 : 5;
  const ticks: number[] = [];
  for (let t = -Math.floor(pre / step) * step; t <= post; t += step) ticks.push(t);
  const t0 = pct(0);
  return (
    <div className="etape" role="img" aria-label={`evidence: ${pre.toFixed(1)} s before and ${post.toFixed(1)} s after the trigger`}>
      <div className="et-heads">
        <div className="et-head" style={{ width: `${t0}%` }}>
          <b>IN MEMORY BEFORE THE TRIGGER</b>
          <span>
            {pre.toFixed(1)} s · {fmtNum(preEvents)} events
          </span>
        </div>
        <div className="et-head post" style={{ width: `${100 - t0}%` }}>
          <b>ADAPTIVE CAPTURE</b>
          <span>
            {post.toFixed(1)} s · {fmtNum(postEvents)} events · {endReason.replaceAll("_", " ")}
          </span>
        </div>
      </div>
      <div className="et-track">
        <div className="et-pre" style={{ left: 0, width: `${t0}%` }} />
        <div className="et-post" style={{ left: `${t0}%`, width: `${100 - t0}%` }} />
        <div className="et-t0" style={{ left: `${t0}%` }} />
        {related.map((t, i) => (
          <i key={i} className="et-rel" style={{ left: `${pct(Math.max(-pre, Math.min(post, t)))}%` }} title={`related signal at ${t >= 0 ? "+" : ""}${t.toFixed(1)} s`} />
        ))}
      </div>
      <div className="et-ticks">
        {ticks.map((t) => (
          <span key={t} className={t === 0 ? "zero" : ""} style={{ left: `${pct(t)}%` }}>
            {t === 0 ? "T0" : `${t > 0 ? "+" : "−"}${Math.abs(t)}s`}
          </span>
        ))}
      </div>
    </div>
  );
}

function Verdict({ a }: { a: Analysis }) {
  return (
    <div className="card">
      <div className="card-head">
        <h2>Investigation</h2>
        <span className="overline">
          {a.engine_version} · rule-based · no ground truth
        </span>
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
