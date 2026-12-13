import { useCallback, useEffect, useMemo, useState } from "react";
import { fmtBytes, fmtNum, fmtUs, getJSON } from "./api";
import { NodeScene } from "./NodeScene";
import type { NodeView, NodeViewGroup } from "./types";

const HEALTH_LABEL = { ok: "OK", warning: "WARN", critical: "CRIT" } as const;
const HEALTH_ICON = { ok: "●", warning: "▲", critical: "■" } as const;
const STATE_LABEL: Record<string, string> = { NORMAL: "ARMED", TRIGGERED: "REC", CAPTURING: "REC", PERSISTING: "WRITING", COOLDOWN: "COOLDOWN" };
const SOCK_ORDER = ["ESTABLISHED", "LISTEN", "CLOSE_WAIT", "TIME_WAIT", "SYN_SENT", "SYN_RECV", "FIN_WAIT2", "FIN_WAIT1", "LAST_ACK"];

export function NodeOverview() {
  const [v, setV] = useState<NodeView | null>(null);
  const [err, setErr] = useState("");
  const [sel, setSel] = useState<string | null>(null);
  const [hover, setHover] = useState<{ id: string; x: number; y: number } | null>(null);

  useEffect(() => {
    let alive = true;
    const load = () =>
      getJSON<NodeView>("/api/node")
        .then((x) => {
          if (!alive) return;
          setV(x);
          setErr("");
        })
        .catch((e) => alive && setErr(String(e.message ?? e)));
    load();
    const t = setInterval(load, 2000);
    return () => {
      alive = false;
      clearInterval(t);
    };
  }, []);

  const onSelect = useCallback((id: string | null) => setSel(id), []);
  const onHover = useCallback((h: { id: string; x: number; y: number } | null) => setHover(h), []);
  const byId = useMemo(() => new Map((v?.groups ?? []).map((g) => [g.id, g])), [v]);

  if (!v) {
    return (
      <div className="stage stage-empty">
        <div className="muted">{err ? `node view unavailable: ${err}` : "connecting to the agent…"}</div>
      </div>
    );
  }
  const selected = sel ? byId.get(sel) ?? null : null;
  const hovered = hover ? byId.get(hover.id) : undefined;
  const pods = v.groups.filter((g) => g.kind === "pod");
  const alerts = v.groups.flatMap((g) => g.signals.map((s) => ({ g, s }))).sort((a, b) => (a.s.severity === b.s.severity ? 0 : a.s.severity === "critical" ? -1 : 1));
  const recording = ["TRIGGERED", "CAPTURING", "PERSISTING"].includes(v.recorder.state);
  const memPct = v.node.mem_total_bytes ? (v.node.mem_used_bytes / v.node.mem_total_bytes) * 100 : 0;
  const cpuPct = (v.node.cpu_busy_cores / Math.max(1, v.node.cpus)) * 100;

  return (
    <div className={`stage ${recording ? "recording" : ""}`}>
      <NodeScene view={v} selected={sel} onSelect={onSelect} onHover={onHover} />
      <div className="scanlines" aria-hidden />

      {/* node */}
      <section className="hud hud-tl">
        <div className="hud-kicker">NODE</div>
        <div className="hud-title mono">{v.node.hostname}</div>
        <div className="hud-sub mono">linux {v.node.kernel}</div>
        <Meter label="CPU" pct={cpuPct} text={`${v.node.cpu_busy_cores.toFixed(2)} / ${v.node.cpus} cores`} />
        <Meter label="MEM" pct={memPct} text={`${fmtBytes(v.node.mem_used_bytes)} / ${fmtBytes(v.node.mem_total_bytes)}`} />
        <div className="hud-stats">
          <Stat k="workloads" v={fmtNum(pods.length)} />
          <Stat k="processes" v={fmtNum(v.node.processes)} />
          <Stat k="tcp sockets" v={fmtNum(v.node.sockets)} />
        </div>
      </section>

      {/* recorder + its own cost */}
      <section className="hud hud-tr">
        <div className="hud-kicker">FLIGHT RECORDER</div>
        <div className={`rec-big ${recording ? "on" : ""}`}>
          <span className="dot" />
          {STATE_LABEL[v.recorder.state] ?? v.recorder.state}
          {v.recorder.governor_level > 0 && <span className="gov">GOV L{v.recorder.governor_level}</span>}
        </div>
        <div className="hud-sub">
          rolling history <b className="mono">T−{v.recorder.history_seconds.toFixed(0)}s</b> · keyframe #{fmtNum(v.recorder.keyframes)}
        </div>
        {v.recorder.incident_id && (
          <a className="hud-link" href={`#/incident/${v.recorder.incident_id}`}>
            incident {v.recorder.incident_id.slice(0, 8)} →
          </a>
        )}
        <div className="hud-kicker" style={{ marginTop: 12 }}>
          OBSERVATION COST
        </div>
        <div className="hud-stats">
          <Stat k="agent cpu" v={`${(v.agent.cpu_cores * 100).toFixed(1)}%`} hint="of one core, from the agent's own task in the keyframe" />
          <Stat k="agent rss" v={fmtBytes(v.agent.rss_bytes)} />
          <Stat k="keyframe" v={fmtUs(v.agent.keyframe_wall_us)} hint="wall time to read processes, sockets and node state" />
        </div>
        <div className="hud-sub mono">
          {v.agent.hooks} kernel hooks
          {v.agent.netns_walk && ` · ${v.agent.netns_walk.namespaces} netns (${v.agent.netns_walk.setns} setns, ${v.agent.netns_walk.procfs} procfs${v.agent.netns_walk.skipped ? `, ${v.agent.netns_walk.skipped} gone` : ""})`}
        </div>
      </section>

      {/* workloads */}
      <aside className="hud hud-r">
        {selected ? (
          <Detail g={selected} onClose={() => setSel(null)} />
        ) : (
          <>
            <div className="hud-kicker">WORKLOADS · one per network namespace</div>
            <div className="wl-list">
              {[...v.groups]
                .sort((a, b) => rank(b) - rank(a) || b.cpu_cores - a.cpu_cores)
                .map((g) => (
                  <button key={g.id} className={`wl ${g.health}`} onClick={() => setSel(g.id)}>
                    <span className="wl-ico" aria-label={HEALTH_LABEL[g.health]}>
                      {HEALTH_ICON[g.health]}
                    </span>
                    <span className="wl-name">
                      {g.kind === "host" ? "host" : g.name}
                      {g.namespace && <span className="muted"> · {g.namespace}</span>}
                    </span>
                    <span className="wl-num mono">{g.cpu_cores.toFixed(2)}c</span>
                    <span className="wl-num mono">{fmtBytes(g.rss_bytes)}</span>
                  </button>
                ))}
            </div>
          </>
        )}
      </aside>

      {/* legend + live feed */}
      <section className="hud hud-bl">
        <div className="legend">
          <span><i className="lg-tower" /> height = memory (RSS)</span>
          <span><i className="lg-top" /> top glow = CPU</span>
          <span><i className="lg ok" />ok</span>
          <span><i className="lg warning" />warning</span>
          <span><i className="lg critical" />critical</span>
          <span><i className="lg-arc" /> live TCP connections</span>
          <span><i className="lg-pulse" /> keyframe read</span>
        </div>
      </section>
      <section className="hud hud-bc">
        {v.firing.length === 0 && alerts.length === 0 ? (
          <span className="feed-quiet">● all quiet · {pods.length} workloads under observation</span>
        ) : (
          <div className="feed">
            {v.firing.map((f) => (
              <span key={f.rule} className="feed-item trig">
                ◉ trigger {f.rule} ({f.signal}) above threshold ×{f.consecutive_above}
              </span>
            ))}
            {alerts.slice(0, 6).map(({ g, s }) => (
              <button key={g.id + s.key} className={`feed-item ${s.severity}`} onClick={() => setSel(g.id)}>
                {s.severity === "critical" ? "■" : "▲"} {g.kind === "host" ? "host" : g.name}: {s.text}
              </button>
            ))}
          </div>
        )}
      </section>

      {hovered && hover && !selected && (
        <div className="scene-tip" style={{ left: hover.x + 16, top: hover.y + 12 }}>
          <b>{hovered.kind === "host" ? `host · ${v.node.hostname}` : hovered.name}</b>
          <div className="mono">
            {hovered.processes} proc · {hovered.cpu_cores.toFixed(2)} cores · {fmtBytes(hovered.rss_bytes)}
          </div>
          {hovered.signals.map((s) => (
            <div key={s.key} className={s.severity}>
              {s.severity === "critical" ? "■" : "▲"} {s.text}
            </div>
          ))}
        </div>
      )}
      {v.note && <div className="scene-note">{v.note}</div>}
    </div>
  );
}

const rank = (g: NodeViewGroup) => (g.health === "critical" ? 2 : g.health === "warning" ? 1 : 0);

function Meter({ label, pct, text }: { label: string; pct: number; text: string }) {
  const p = Math.max(0, Math.min(100, pct));
  const cls = p >= 90 ? "critical" : p >= 75 ? "warning" : "";
  return (
    <div className="meter">
      <span className="meter-k">{label}</span>
      <span className="meter-bar">
        {Array.from({ length: 20 }, (_, i) => (
          <i key={i} className={i < Math.round(p / 5) ? `on ${cls}` : ""} />
        ))}
      </span>
      <span className="meter-v mono">{text}</span>
    </div>
  );
}

function Stat({ k, v, hint }: { k: string; v: string; hint?: string }) {
  return (
    <div className="stat" title={hint}>
      <div className="stat-v mono">{v}</div>
      <div className="stat-k">{k}</div>
    </div>
  );
}

function Detail({ g, onClose }: { g: NodeViewGroup; onClose: () => void }) {
  const total = Object.values(g.sockets).reduce((a, b) => a + b, 0);
  const states = SOCK_ORDER.filter((s) => g.sockets[s]).concat(Object.keys(g.sockets).filter((s) => !SOCK_ORDER.includes(s)));
  return (
    <div className="detail">
      <div className="detail-head">
        <div>
          <div className="hud-kicker">{g.kind === "host" ? "HOST NETWORK NAMESPACE" : `POD · netns ${g.id}`}</div>
          <div className="hud-title">{g.kind === "host" ? "host" : g.name}</div>
          {g.namespace && <div className="hud-sub">namespace {g.namespace}</div>}
        </div>
        <button className="ghost" onClick={onClose} aria-label="close">
          ✕
        </button>
      </div>
      <div className={`health-pill ${g.health}`}>
        {HEALTH_ICON[g.health]} {HEALTH_LABEL[g.health]}
      </div>
      {g.signals.length > 0 && (
        <ul className="sig">
          {g.signals.map((s) => (
            <li key={s.key} className={s.severity}>
              {s.severity === "critical" ? "■" : "▲"} {s.text}
            </li>
          ))}
        </ul>
      )}
      <div className="hud-stats">
        <Stat k="cpu" v={`${g.cpu_cores.toFixed(2)}c`} />
        <Stat k="rss" v={fmtBytes(g.rss_bytes)} />
        <Stat k="threads" v={fmtNum(g.threads)} />
        <Stat k="fd max" v={`${g.fd_max_pct.toFixed(0)}%`} />
      </div>
      {g.mem_limit_bytes ? <Meter label="LIMIT" pct={(g.rss_bytes / g.mem_limit_bytes) * 100} text={`of ${fmtBytes(g.mem_limit_bytes)}`} /> : null}
      <div className="hud-kicker" style={{ marginTop: 10 }}>
        TCP SOCKETS · {fmtNum(total)}
      </div>
      <div className="sockbars">
        {states.map((s) => (
          <div key={s} className="sockbar">
            <span className="mono">{s}</span>
            <span className="sb-track">
              <i className={s === "CLOSE_WAIT" || s === "SYN_SENT" ? "warn" : ""} style={{ width: `${Math.max(2, (g.sockets[s] / Math.max(1, total)) * 100)}%` }} />
            </span>
            <span className="mono">{fmtNum(g.sockets[s])}</span>
          </div>
        ))}
        {total === 0 && <div className="muted">no TCP sockets</div>}
      </div>
      <div className="hud-kicker" style={{ marginTop: 10 }}>
        TOP PROCESSES
      </div>
      <table className="tbl small">
        <tbody>
          {g.top.map((p) => (
            <tr key={p.pid}>
              <td className="mono">{p.pid}</td>
              <td>{p.comm}</td>
              <td className="mono num">{p.cpu_cores.toFixed(2)}c</td>
              <td className="mono num">{fmtBytes(p.rss_bytes)}</td>
            </tr>
          ))}
        </tbody>
      </table>
      <p className="muted small-note">Live signals from the last keyframe, not a diagnosis. The cause is ranked on an incident bundle.</p>
    </div>
  );
}
