import { useEffect, useMemo, useState } from "react";
import { fmtBytes, fmtNum, getJSON } from "./api";
import type { Indicator, ProcRate, SockRow, StateResp, StateSummary } from "./types";

const STATE_ORDER = ["ESTABLISHED", "CLOSE_WAIT", "SYN_SENT", "SYN_RECV", "FIN_WAIT1", "FIN_WAIT2", "LAST_ACK", "CLOSING", "TIME_WAIT", "LISTEN", "NEW_SYN_RECV", "CLOSE"];
const TCP = ["", "ESTABLISHED", "SYN_SENT", "SYN_RECV", "FIN_WAIT1", "FIN_WAIT2", "TIME_WAIT", "CLOSE", "CLOSE_WAIT", "LAST_ACK", "LISTEN", "CLOSING", "NEW_SYN_RECV"];

const rel = (t: number, t0: number) => {
  const s = (t - t0) / 1e9;
  return `${s >= 0 ? "+" : "−"}${Math.abs(s).toFixed(s > -10 && s < 10 ? 2 : 1)}s`;
};
const addr = (a: string, p: number) => (a.includes(":") ? `[${a}]:${p}` : `${a}:${p}`);

/** "Rewind" the node's process and socket tables to any instant of the incident:
 *  newest keyframe at or before the instant, plus tcp_state events since it. */
export function StatePanel({ id, t0, summary }: { id: string; t0: number; summary?: StateSummary }) {
  const [at, setAt] = useState(t0);
  const [d, setD] = useState<StateResp | null>(null);
  const [err, setErr] = useState("");
  useEffect(() => {
    const h = setTimeout(() => {
      getJSON<StateResp>(`/api/incidents/${id}/state?at=${at}`)
        .then((v) => (setD(v), setErr("")))
        .catch((e) => setErr(String(e)));
    }, 60);
    return () => clearTimeout(h);
  }, [id, at]);

  const range = useMemo(() => {
    if (!d || d.keyframes.length === 0) return null;
    const lo = Math.max(d.keyframes[0].ts_mono_ns, d.event_coverage_from_mono_ns || 0);
    const hi = d.keyframes[d.keyframes.length - 1].ts_mono_ns;
    return { lo: Math.min(lo, t0), hi: Math.max(hi, t0) };
  }, [d?.keyframes, d?.event_coverage_from_mono_ns, t0]);

  if (err && !d) return <div className="card"><h2>System state</h2><div className="empty">NO STATE KEYFRAMES IN THIS BUNDLE</div></div>;
  if (!d || !range) return <div className="card"><h2>System state</h2><div className="empty">LOADING…</div></div>;
  const pct = (t: number) => ((t - range.lo) / Math.max(1, range.hi - range.lo)) * 100;
  const jump = (dir: -1 | 1) => {
    const ks = d.keyframes.map((k) => k.ts_mono_ns);
    const next = dir > 0 ? ks.find((t) => t > at + 1) : [...ks].reverse().find((t) => t < at - 1);
    if (next) setAt(next);
  };
  const p = d.processes;
  const rc = summary?.recon_check;
  const states = Object.entries(d.sockets.states).sort((a, b) => STATE_ORDER.indexOf(a[0]) - STATE_ORDER.indexOf(b[0]));
  const conns = d.sockets.rows.filter((s) => s.state !== 10).slice(0, 40);

  return (
    <div className="card state">
      <div className="card-head">
        <h2>System state · rewind</h2>
        <span className="overline">
          {summary?.method ?? "keyframes"} · {d.keyframes.length} keyframes · every {summary ? (summary.median_interval_ns / 1e9).toFixed(1) : "?"}s · max read skew{" "}
          {summary ? (summary.max_read_skew_ns / 1e6).toFixed(1) : "?"} ms
        </span>
      </div>

      {summary?.changes && <Changes list={summary.changes} t0={t0} baseEnd={summary.baseline_end_mono_ns ?? 0} />}

      <div className="scrub">
        <div className="scrub-track">
          <div className="scrub-cov" style={{ left: `${pct(Math.max(range.lo, d.event_coverage_from_mono_ns))}%`, right: 0 }} title="tcp_state event coverage" />
          {d.keyframes.map((k) => (
            <button
              key={k.seq}
              className={`kf ${k.reason}`}
              style={{ left: `${pct(k.ts_mono_ns)}%` }}
              title={`keyframe #${k.seq} (${k.reason}) at ${rel(k.ts_mono_ns, t0)} · ${k.processes} processes · ${k.sockets} sockets`}
              onClick={() => setAt(k.ts_mono_ns)}
            />
          ))}
          <div className="scrub-t0" style={{ left: `${pct(t0)}%` }} />
          <div className="scrub-head" style={{ left: `${pct(at)}%` }} />
        </div>
        <input
          type="range"
          min={range.lo}
          max={range.hi}
          step={Math.max(1, Math.round((range.hi - range.lo) / 2000))}
          value={at}
          onChange={(e) => setAt(Number(e.target.value))}
          aria-label="instant to reconstruct"
        />
        <div className="scrub-bar">
          <button onClick={() => jump(-1)}>◀◀ keyframe</button>
          <button onClick={() => setAt(t0)}>T0</button>
          <button onClick={() => jump(1)}>keyframe ▶▶</button>
          <span className="scrub-at">
            <b>{rel(at, t0)}</b> from trigger
          </span>
          <span className="muted small">
            base keyframe #{d.recon.base_keyframe_seq} ({(d.recon.base_age_ns / 1e9).toFixed(2)} s old) + {fmtNum(d.recon.events_applied)} tcp_state events
            {d.recon.events_applied > 0 && ` (+${d.recon.sockets_added_by_events} / −${d.recon.sockets_removed_by_events} / Δ${d.recon.sockets_changed_by_events})`}
          </span>
          {d.coverage !== "complete" && <span className="badge bad">{d.coverage}</span>}
        </div>
      </div>

      <div className="cols">
        <div>
          <h4>Processes · as of keyframe #{p?.seq}</h4>
          {p ? (
            <>
              <div className="mini-kpis">
                <Mini label="processes" v={fmtNum(p.processes)} />
                <Mini label="threads" v={fmtNum(p.threads)} />
                <Mini label="running" v={fmtNum(p.running_threads)} warn={p.running_threads > 0 && p.running_threads >= p.processes / 10} />
                <Mini label="blocked (D)" v={fmtNum(p.d_threads)} warn={p.d_threads > 0} />
                <Mini label="zombies" v={fmtNum(p.zombies)} warn={p.zombies > 0} />
                <Mini label="rss total" v={fmtBytes(p.rss_bytes_total)} />
              </div>
              <ProcTable title={`Top CPU over the ${(p.rate_window_ns / 1e9).toFixed(1)} s before it`} rows={p.top_cpu ?? []} />
              <ProcTable title="Top resident memory" rows={(p.top_rss ?? []).slice(0, 5)} mem />
            </>
          ) : (
            <div className="empty">No keyframe before this instant</div>
          )}
        </div>
        <div>
          <h4>TCP sockets · reconstructed</h4>
          <div className="chips">
            {states.map(([k, v]) => (
              <span key={k} className={`chip st-${k}`}>
                {k} <b>{fmtNum(v)}</b>
              </span>
            ))}
          </div>
          {(p?.listen_backlog?.length ?? 0) > 0 && (
            <div className="small warn-text">
              ⚠ accept queue backlog: {p!.listen_backlog!.map((s) => `${addr(s.src, s.sport)} ${s.recv_q}/${s.send_q}`).join(" · ")}
            </div>
          )}
          <div className="scroll">
            <table className="tbl">
              <thead>
                <tr>
                  <th>state</th>
                  <th>local → remote</th>
                  <th className="num">send-q</th>
                  <th className="num">recv-q</th>
                  <th className="num">rtt</th>
                </tr>
              </thead>
              <tbody>
                {conns.map((s: SockRow) => (
                  <tr key={(s.sk ?? 0) + addr(s.src, s.sport) + addr(s.dst, s.dport)}>
                    <td>
                      <span className={`st st-${TCP[s.state]}`}>{TCP[s.state]}</span>
                      {s.source === "event" && <span className="tag inference" title="state changed after the keyframe (from tcp_state events); queues/rtt are as of the keyframe">evt</span>}
                    </td>
                    <td className="mono">
                      {addr(s.src, s.sport)} → {addr(s.dst, s.dport)}
                    </td>
                    <td className="num">{fmtNum(s.send_q)}</td>
                    <td className="num">{fmtNum(s.recv_q)}</td>
                    <td className="num">{s.srtt_us ? `${(s.srtt_us / 1000).toFixed(2)}ms` : "—"}</td>
                  </tr>
                ))}
              </tbody>
            </table>
          </div>
          <div className="small muted">
            {fmtNum(d.sockets.total)} sockets · sorted by queued bytes · showing {conns.length} connections
          </div>
        </div>
      </div>

      {rc && (
        <div className={`recon ${rc.match_rate >= 0.99 ? "ok" : "bad"}`}>
          <b>Reconstruction self-check at T0:</b> rebuilt from keyframe #{rc.base_keyframe_seq} + {fmtNum(rc.events_applied)} events, compared with keyframe #
          {rc.compared_keyframe_seq} read {(rc.keyframe_after_trigger_ns / 1e6).toFixed(2)} ms after the trigger: {fmtNum(rc.match)}/{fmtNum(rc.compared_sockets)} sockets match (
          {(rc.match_rate * 100).toFixed(2)}%)
          {rc.compared_sockets - rc.match > 0 && ` · ${rc.only_reconstructed} only rebuilt, ${rc.only_keyframe} only read, ${rc.state_diff} state differs`}
          {rc.excluded_minisockets > 0 && ` · ${fmtNum(rc.excluded_minisockets)} TIME_WAIT/SYN_RECV minisockets excluded (no events exist for them)`}
        </div>
      )}
    </div>
  );
}

function Mini({ label, v, warn }: { label: string; v: string; warn?: boolean }) {
  return (
    <div className={`mini ${warn ? "warn" : ""}`}>
      <div className="kpi-label">{label}</div>
      <div className="mini-v">{v}</div>
    </div>
  );
}

function ProcTable({ title, rows, mem }: { title: string; rows: ProcRate[]; mem?: boolean }) {
  return (
    <>
      <div className="small muted" style={{ marginTop: 10 }}>
        {title}
      </div>
      {rows.length === 0 ? (
        <div className="small muted">none ≥ 0.01 cores</div>
      ) : (
        <table className="tbl">
          <thead>
            <tr>
              <th>pid</th>
              <th>name</th>
              <th>state</th>
              <th className="num">threads (R/D)</th>
              <th className="num">{mem ? "rss" : "cores"}</th>
            </tr>
          </thead>
          <tbody>
            {rows.map((r) => (
              <tr key={r.pid}>
                <td className="mono">{r.pid}</td>
                <td className="mono">{r.comm}</td>
                <td>{r.state}</td>
                <td className="num">
                  {r.threads} ({r.running_threads}/{r.d_threads})
                </td>
                <td className="num">{mem ? fmtBytes(r.rss_bytes) : r.cores.toFixed(2)}</td>
              </tr>
            ))}
          </tbody>
        </table>
      )}
    </>
  );
}

const fmtV = (v: number) => (Math.abs(v) >= 100 ? v.toFixed(0) : Math.abs(v) >= 10 ? v.toFixed(1) : v.toFixed(2));

/** Node-state indicators at the trigger vs the pre-incident baseline. */
function Changes({ list, t0, baseEnd }: { list: Indicator[]; t0: number; baseEnd: number }) {
  const [all, setAll] = useState(false);
  const fired = list.filter((i) => i.fired);
  const shown = all ? list : fired;
  return (
    <div className="changes">
      <div className="changes-head">
        <b>What changed</b>
        <span className="muted small">
          {" "}
          node state at the trigger vs the baseline before {rel(baseEnd, t0)} · {fired.length} of {list.length} indicators out of their normal range
        </span>
        <button className="link" onClick={() => setAll(!all)}>
          {all ? "only changed" : "show all"}
        </button>
      </div>
      {shown.length === 0 ? (
        <div className="small muted">No component indicator left its baseline range.</div>
      ) : (
        <table className="tbl">
          <thead>
            <tr>
              <th>component</th>
              <th>indicator</th>
              <th className="num">at trigger</th>
              <th className="num">baseline</th>
              <th>detail</th>
            </tr>
          </thead>
          <tbody>
            {shown.map((i) => (
              <tr key={i.component + i.name} className={i.fired ? "fired" : ""}>
                <td className="mono">{i.component}</td>
                <td className="mono">
                  {i.fired && <span className="warn-text">▲ </span>}
                  {i.name}
                </td>
                <td className="num mono">
                  {fmtV(i.value)} <span className="muted">{i.unit}</span>
                </td>
                <td className="num mono muted">{fmtV(i.baseline)}</td>
                <td className="small muted">{i.detail}</td>
              </tr>
            ))}
          </tbody>
        </table>
      )}
    </div>
  );
}
