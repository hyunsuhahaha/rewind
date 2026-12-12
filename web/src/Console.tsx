import { useCallback, useEffect, useMemo, useState } from "react";
import { getJSON } from "./api";

// ---------------------------------------------------------------- types

export interface Controls {
  version: number;
  sources: Record<string, boolean>;
  auto_trigger: boolean;
  triggers: Record<string, boolean>;
  keyframes: boolean;
  keyframe_every_s: number;
  components: Record<string, string>;
}
interface ControlView {
  controls: Controls;
  warnings: string[];
  mutable: boolean;
  auth: string;
}
interface Change {
  version: number;
  ts_wall: string;
  actor: string;
  reason: string;
  changes: string[];
  warnings?: string[];
}
type Patch = Partial<Omit<Controls, "version">>;

// What each switch costs and buys, from the experiments (docs/state-snapshot.md,
// docs/optimization.md). Shown next to the switch so the operator decides with data.
const SOURCE_INFO: Record<string, string> = {
  sched: "run-queue latency (sched_wakeup/switch) · highest event rate",
  block: "block request latency",
  tcp_retransmit: "TCP retransmissions",
  tcp_state: "TCP state transitions · needed to rebuild socket tables between keyframes",
};
export const COMPONENT_INFO: Record<string, { what: string; cost: string }> = {
  sched: { what: "/proc/stat + schedstat: per-CPU busy/iowait, run-queue wait, forks, ctx switches", cost: "0.25 ms" },
  memory: { what: "meminfo + vmstat: available, reclaim scans, alloc stalls, major faults, OOM kills", cost: "0.17 ms" },
  slab: { what: "slabinfo: which kernel cache grew (dentry, inode, kmalloc-*)", cost: "2.0 ms, p95 8.7 ms under load" },
  disk: { what: "diskstats: per-device util, queue, await, in-flight", cost: "0.18 ms" },
  netstat: { what: "snmp/netstat/dev/softnet: retrans, timeouts, listen overflows, drops", cost: "0.26 ms" },
  cgroup: { what: "cgroup v2 tree: CPU throttling, memory events/OOM, pids, per-cgroup PSI", cost: "BPF iterator 2.1 ms @1,141 cgroups (files: 141 ms)" },
  kmsg: { what: "kernel log since last keyframe, warning or worse (OOM, hung task, I/O error)", cost: "0.01 ms" },
  interrupts: { what: "/proc/interrupts + softirqs: busiest IRQ lines", cost: "0.27 ms" },
  limits: { what: "file handles, conntrack, task count vs limits; key sysctls", cost: "0.36 ms" },
};
const MODES = ["off", "keyframe", "trigger"] as const;

function diffControls(a: Controls, b: Controls): string[] {
  const out: string[] = [];
  for (const k of Object.keys(b.sources)) if (a.sources[k] !== b.sources[k]) out.push(`source ${k}: ${a.sources[k]} → ${b.sources[k]}`);
  if (a.auto_trigger !== b.auto_trigger) out.push(`auto_trigger: ${a.auto_trigger} → ${b.auto_trigger}`);
  for (const k of Object.keys(b.triggers)) if (a.triggers[k] !== b.triggers[k]) out.push(`trigger ${k}: ${a.triggers[k]} → ${b.triggers[k]}`);
  if (a.keyframes !== b.keyframes) out.push(`keyframes: ${a.keyframes} → ${b.keyframes}`);
  if (a.keyframe_every_s !== b.keyframe_every_s) out.push(`keyframe_every_s: ${a.keyframe_every_s} → ${b.keyframe_every_s}`);
  for (const k of Object.keys(b.components)) if (a.components[k] !== b.components[k]) out.push(`component ${k}: ${a.components[k]} → ${b.components[k]}`);
  return out;
}

function toPatch(a: Controls, b: Controls): Patch {
  const p: Patch = {};
  const pick = <V,>(x: Record<string, V>, y: Record<string, V>) => {
    const o: Record<string, V> = {};
    for (const k of Object.keys(y)) if (x[k] !== y[k]) o[k] = y[k];
    return Object.keys(o).length ? o : undefined;
  };
  const s = pick(a.sources, b.sources);
  if (s) p.sources = s;
  const t = pick(a.triggers, b.triggers);
  if (t) p.triggers = t;
  const c = pick(a.components, b.components);
  if (c) p.components = c;
  if (a.auto_trigger !== b.auto_trigger) p.auto_trigger = b.auto_trigger;
  if (a.keyframes !== b.keyframes) p.keyframes = b.keyframes;
  if (a.keyframe_every_s !== b.keyframe_every_s) p.keyframe_every_s = b.keyframe_every_s;
  return p;
}

// ---------------------------------------------------------------- control panel

export function ControlPanel({
  view,
  apply,
  history,
  title,
  readOnlyNote,
}: {
  view: ControlView;
  apply: (patch: Patch, actor: string, reason: string) => Promise<string | null>;
  history: Change[];
  title: string;
  readOnlyNote?: string;
}) {
  const [draft, setDraft] = useState<Controls>(view.controls);
  const [actor, setActor] = useState(() => localStorage.getItem("rewind.actor") ?? "");
  const [reason, setReason] = useState("");
  const [busy, setBusy] = useState(false);
  const [msg, setMsg] = useState<{ ok: boolean; text: string } | null>(null);
  useEffect(() => setDraft(view.controls), [view.controls.version]); // eslint-disable-line react-hooks/exhaustive-deps
  const diff = useMemo(() => diffControls(view.controls, draft), [view.controls, draft]);
  const locked = !view.mutable;

  const submit = async () => {
    setBusy(true);
    setMsg(null);
    localStorage.setItem("rewind.actor", actor);
    const err = await apply(toPatch(view.controls, draft), actor, reason);
    setBusy(false);
    if (err) setMsg({ ok: false, text: err });
    else {
      setMsg({ ok: true, text: `applied ${diff.length} change${diff.length > 1 ? "s" : ""}` });
      setReason("");
    }
  };

  const Toggle = ({ on, onChange, label }: { on: boolean; onChange: (v: boolean) => void; label: string }) => (
    <button role="switch" aria-checked={on} aria-label={label} disabled={locked} className={`switch ${on ? "on" : ""}`} onClick={() => onChange(!on)}>
      <span />
    </button>
  );

  return (
    <div className="ctl">
      <div className="card-head">
        <h2>{title}</h2>
        <span className="overline">
          controls v{view.controls.version} · changes {view.auth === "token" ? "need the bearer token" : "accepted from loopback only"}
        </span>
      </div>
      {locked && <div className="banner">{readOnlyNote ?? "Read-only: this client may not change controls."}</div>}
      {view.warnings.length > 0 && (
        <ul className="warn-list">
          {view.warnings.map((w) => (
            <li key={w}>⚠ {w}</li>
          ))}
        </ul>
      )}

      <div className="ctl-grid">
        <section>
          <h4>Kernel event sources</h4>
          {Object.keys(draft.sources).map((k) => (
            <div className="ctl-row" key={k}>
              <Toggle on={draft.sources[k]} label={`source ${k}`} onChange={(v) => setDraft({ ...draft, sources: { ...draft.sources, [k]: v } })} />
              <div>
                <div className="mono">{k}</div>
                <div className="small muted">{SOURCE_INFO[k]}</div>
              </div>
            </div>
          ))}
          <h4>Triggers</h4>
          <div className="ctl-row">
            <Toggle on={draft.auto_trigger} label="automatic triggers" onChange={(v) => setDraft({ ...draft, auto_trigger: v })} />
            <div>
              <div className="mono">automatic</div>
              <div className="small muted">off = manual triggers only</div>
            </div>
          </div>
          {Object.keys(draft.triggers).map((k) => (
            <div className={`ctl-row sub ${draft.auto_trigger ? "" : "dim"}`} key={k}>
              <Toggle on={draft.triggers[k]} label={`trigger ${k}`} onChange={(v) => setDraft({ ...draft, triggers: { ...draft.triggers, [k]: v } })} />
              <div className="mono">{k}</div>
            </div>
          ))}
        </section>

        <section>
          <h4>State keyframes</h4>
          <div className="ctl-row">
            <Toggle on={draft.keyframes} label="keyframes" onChange={(v) => setDraft({ ...draft, keyframes: v })} />
            <div>
              <div className="mono">process + TCP socket tables</div>
              <div className="small muted">BPF iterator · every</div>
            </div>
            <select
              disabled={locked || !draft.keyframes}
              value={draft.keyframe_every_s}
              onChange={(e) => setDraft({ ...draft, keyframe_every_s: Number(e.target.value) })}
              aria-label="keyframe interval"
            >
              {[0, 1, 2, 5, 10].map((n) => (
                <option key={n} value={n}>
                  {n === 0 ? "trigger only" : `${n} s`}
                </option>
              ))}
            </select>
          </div>
          <h4>Node-state components</h4>
          {Object.keys(draft.components).map((k) => (
            <div className={`ctl-row ${draft.keyframes ? "" : "dim"}`} key={k}>
              <div className="seg" role="radiogroup" aria-label={`component ${k}`}>
                {MODES.map((m) => (
                  <button
                    key={m}
                    role="radio"
                    aria-checked={draft.components[k] === m}
                    disabled={locked}
                    className={draft.components[k] === m ? `on ${m}` : ""}
                    onClick={() => setDraft({ ...draft, components: { ...draft.components, [k]: m } })}
                  >
                    {m}
                  </button>
                ))}
              </div>
              <div>
                <div className="mono">
                  {k} {COMPONENT_INFO[k]?.cost && <span className="muted small">· {COMPONENT_INFO[k].cost}</span>}
                </div>
                <div className="small muted">{COMPONENT_INFO[k]?.what}</div>
              </div>
            </div>
          ))}
        </section>
      </div>

      <div className={`ctl-apply ${diff.length ? "dirty" : ""}`}>
        {diff.length === 0 ? (
          <span className="muted small">No pending changes.</span>
        ) : (
          <>
            <ul className="mono small">
              {diff.map((d) => (
                <li key={d}>{d}</li>
              ))}
            </ul>
            <div className="ctl-form">
              <input placeholder="who (actor)" value={actor} onChange={(e) => setActor(e.target.value)} aria-label="actor" />
              <input placeholder="why (goes to the audit log)" value={reason} onChange={(e) => setReason(e.target.value)} aria-label="reason" className="grow" />
              <button onClick={() => setDraft(view.controls)} disabled={busy}>
                Discard
              </button>
              <button className="primary" disabled={busy || locked || !actor.trim() || !reason.trim()} onClick={submit}>
                {busy ? "Applying…" : "Apply"}
              </button>
            </div>
          </>
        )}
        {msg && <div className={`small ${msg.ok ? "ok-text" : "warn-text"}`}>{msg.text}</div>}
      </div>

      <h4>Change history</h4>
      {history.length === 0 ? (
        <div className="small muted">No changes recorded.</div>
      ) : (
        <table className="tbl">
          <thead>
            <tr>
              <th>v</th>
              <th>when (UTC)</th>
              <th>who</th>
              <th>why</th>
              <th>what</th>
            </tr>
          </thead>
          <tbody>
            {history.map((h) => (
              <tr key={h.version + h.ts_wall}>
                <td className="mono">{h.version}</td>
                <td className="mono small">{h.ts_wall.replace("T", " ").slice(0, 19)}</td>
                <td>{h.actor}</td>
                <td>{h.reason}</td>
                <td className="mono small">
                  {h.changes.join(" · ")}
                  {h.warnings?.map((w) => (
                    <div key={w} className="warn-text">
                      ⚠ {w}
                    </div>
                  ))}
                </td>
              </tr>
            ))}
          </tbody>
        </table>
      )}
    </div>
  );
}

// ---------------------------------------------------------------- single agent (#/control)

export function AgentControl() {
  const [view, setView] = useState<ControlView | null>(null);
  const [hist, setHist] = useState<Change[]>([]);
  const [err, setErr] = useState("");
  const load = useCallback(() => {
    getJSON<ControlView>("/api/control").then(setView).catch((e) => setErr(String(e)));
    getJSON<Change[]>("/api/control/history").then(setHist).catch(() => {});
  }, []);
  useEffect(load, [load]);
  if (err) return <div className="card"><div className="empty">{err.includes("409") || err.includes("live") ? "NO LIVE RECORDER (serve-only mode)" : err}</div></div>;
  if (!view) return <div className="card"><div className="empty">LOADING…</div></div>;
  const apply = async (patch: Patch, actor: string, reason: string) => {
    const r = await fetch("/api/control", {
      method: "PATCH",
      headers: { "Content-Type": "application/json" },
      body: JSON.stringify({ ...patch, base_version: view.controls.version, actor, reason }),
    });
    const d = await r.json();
    load();
    return r.ok ? null : `${r.status}: ${d.error}`;
  };
  return (
    <div className="card">
      <ControlPanel view={view} apply={apply} history={hist} title={`Agent controls`} />
    </div>
  );
}

// ---------------------------------------------------------------- fleet (rewind console)

interface AgentRow {
  name: string;
  url: string;
  reachable: boolean;
  error?: string;
  latency_ms: number;
  status?: { live: boolean; status: { state: string; mode: string; governor_level: number; node: { hostname: string; kernel_release: string }; keyframes?: { method: string; store: { keyframes: number; bytes: number } } } };
  control?: ControlView;
}
interface Step {
  agent: string;
  ok: boolean;
  skipped?: boolean;
  error?: string;
}

export function Fleet() {
  const [rows, setRows] = useState<AgentRow[] | null>(null);
  const [sel, setSel] = useState<string[]>([]);
  const [focus, setFocus] = useState<string>("");
  const [hist, setHist] = useState<Change[]>([]);
  const [steps, setSteps] = useState<Step[] | null>(null);
  const load = useCallback(() => getJSON<AgentRow[]>("/api/fleet").then(setRows).catch(() => setRows([])), []);
  useEffect(() => {
    load();
    const t = setInterval(load, 5000);
    return () => clearInterval(t);
  }, [load]);
  useEffect(() => {
    if (focus) getJSON<Change[]>(`/api/fleet/${focus}/history`).then(setHist).catch(() => setHist([]));
  }, [focus, rows]);
  if (!rows) return <div className="card"><div className="empty">LOADING FLEET…</div></div>;
  const f = rows.find((r) => r.name === focus) ?? rows.find((r) => r.control);
  const targets = sel.length ? rows.filter((r) => sel.includes(r.name)).map((r) => r.name) : f ? [f.name] : [];

  const apply = async (patch: Patch, actor: string, reason: string) => {
    const r = await fetch("/api/fleet/rollout", {
      method: "POST",
      headers: { "Content-Type": "application/json" },
      body: JSON.stringify({ agents: targets, actor, reason, patch }),
    });
    const d = await r.json();
    setSteps(d.steps ?? null);
    load();
    if (r.status === 200) return null;
    return d.error ?? `rollout stopped: ${(d.steps as Step[]).find((s) => !s.ok && !s.skipped)?.error}`;
  };

  return (
    <>
      <div className="card">
        <div className="card-head">
          <h2>Fleet</h2>
          <span className="overline">
            {rows.filter((r) => r.reachable).length}/{rows.length} agents reachable · polled every 5 s · agents never connect to the console
          </span>
        </div>
        <table className="tbl fleet">
          <thead>
            <tr>
              <th aria-label="select" />
              <th>agent</th>
              <th>node</th>
              <th>state</th>
              <th>sources</th>
              <th>auto trigger</th>
              <th>keyframes</th>
              <th>components (keyframe/trigger)</th>
              <th className="num">controls</th>
              <th className="num">rtt</th>
            </tr>
          </thead>
          <tbody>
            {rows.map((r) => {
              const c = r.control?.controls;
              const st = r.status?.status;
              const comps = c ? Object.values(c.components) : [];
              return (
                <tr key={r.name} className={f?.name === r.name ? "focus" : ""} onClick={() => setFocus(r.name)}>
                  <td onClick={(e) => e.stopPropagation()}>
                    <input
                      type="checkbox"
                      checked={sel.includes(r.name)}
                      onChange={(e) => setSel(e.target.checked ? [...sel, r.name] : sel.filter((x) => x !== r.name))}
                      aria-label={`select ${r.name}`}
                    />
                  </td>
                  <td>
                    <b>{r.name}</b>
                    <div className="small muted mono">{r.url}</div>
                  </td>
                  {r.reachable ? (
                    <>
                      <td className="small">
                        {st?.node.hostname}
                        <div className="muted mono">{st?.node.kernel_release}</div>
                      </td>
                      <td>
                        <span className={`badge ${st?.state === "normal" ? "ok" : "bad"}`}>{st?.state}</span>
                        {(st?.governor_level ?? 0) > 0 && <span className="badge bad">gov L{st?.governor_level}</span>}
                      </td>
                      <td className="mono small">{c ? Object.entries(c.sources).filter(([, v]) => v).map(([k]) => k).join(" ") || "none" : "?"}</td>
                      <td>{c ? (c.auto_trigger ? "on" : <span className="warn-text">off</span>) : "?"}</td>
                      <td className="small">{c ? (c.keyframes ? `every ${c.keyframe_every_s || "trigger"}${c.keyframe_every_s ? "s" : ""}` : "off") : "?"}</td>
                      <td className="mono small">
                        {comps.filter((m) => m === "keyframe").length}/{comps.filter((m) => m === "trigger").length}
                        {(r.control?.warnings.length ?? 0) > 0 && <span className="warn-text" title={r.control!.warnings.join("\n")}> ⚠{r.control!.warnings.length}</span>}
                      </td>
                      <td className="num mono">v{c?.version}</td>
                      <td className="num mono">{r.latency_ms.toFixed(1)}ms</td>
                    </>
                  ) : (
                    <td colSpan={8} className="warn-text small">
                      unreachable: {r.error}
                    </td>
                  )}
                </tr>
              );
            })}
          </tbody>
        </table>
        <div className="small muted">
          Click a row to edit it. Tick several to roll the same change out to them in order: the console applies it to one agent at a time and stops at the first failure.
        </div>
        {steps && (
          <ol className="steps">
            {steps.map((s) => (
              <li key={s.agent} className={s.ok ? "ok-text" : s.skipped ? "muted" : "warn-text"}>
                {s.agent}: {s.ok ? "applied" : s.skipped ? "skipped" : `failed — ${s.error}`}
              </li>
            ))}
          </ol>
        )}
      </div>
      {f?.control && (
        <div className="card">
          <ControlPanel
            view={{ ...f.control, mutable: true }}
            apply={apply}
            history={hist}
            title={targets.length > 1 ? `Roll out to ${targets.length} agents: ${targets.join(" → ")}` : `${f.name} controls`}
          />
        </div>
      )}
    </>
  );
}
