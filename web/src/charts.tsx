import { useEffect, useRef, useState, type ReactNode } from "react";

/** Measure the width of a container (charts are responsive). */
export function useWidth<T extends HTMLElement>(): [React.RefObject<T>, number] {
  const ref = useRef<T>(null);
  const [w, setW] = useState(800);
  useEffect(() => {
    if (!ref.current) return;
    const ro = new ResizeObserver((e) => setW(Math.max(320, e[0].contentRect.width)));
    ro.observe(ref.current);
    return () => ro.disconnect();
  }, []);
  return [ref, w];
}

function niceMax(v: number): number {
  if (v <= 0) return 1;
  const p = Math.pow(10, Math.floor(Math.log10(v)));
  for (const m of [1, 2, 2.5, 5, 10]) if (m * p >= v) return m * p;
  return 10 * p;
}

const fmtTick = (v: number) => (v >= 10000 ? `${Math.round(v / 1000)}K` : v >= 100 ? Math.round(v).toLocaleString() : String(+v.toFixed(2)));

function Tooltip({ x, y, width, children }: { x: number; y: number; width: number; children: ReactNode }) {
  const left = x + 14 + 220 > width ? x - 234 : x + 14;
  return (
    <div className="tooltip" style={{ left, top: y }}>
      {children}
    </div>
  );
}

export interface Lane<S> {
  key: string;
  label: string;
  unit: string;
  color: string; // CSS var reference
  get: (s: S) => number | null;
  fmt: (v: number) => string;
  threshold?: number;
}

export interface Marker {
  t: number;
  label: string;
}

const PAD_L = 64;
const PAD_R = 16;

/** Small-multiple line lanes sharing one time axis (seconds relative to the trigger). */
export function SignalLanes<S extends { ts_mono_ns: number; ts_wall: string }>(props: {
  samples: S[];
  lanes: Lane<S>[];
  origin: number;
  markers: Marker[];
  spans?: { from: number; to: number; label: string }[];
}) {
  const [ref, width] = useWidth<HTMLDivElement>();
  const [hover, setHover] = useState<{ i: number; x: number; y: number } | null>(null);
  const { samples, lanes, origin, markers } = props;
  const laneH = 74;
  const gap = 18;
  const top = 8;
  const axisH = 26;
  const height = top + lanes.length * (laneH + gap) + axisH;
  if (samples.length < 2) return <div ref={ref} className="empty">Not enough samples to plot.</div>;
  const t0 = (samples[0].ts_mono_ns - origin) / 1e9;
  const t1 = (samples[samples.length - 1].ts_mono_ns - origin) / 1e9;
  const plotW = width - PAD_L - PAD_R;
  const x = (t: number) => PAD_L + ((t - t0) / Math.max(1e-9, t1 - t0)) * plotW;
  const ticks: number[] = [];
  const step = niceMax((t1 - t0) / 8);
  for (let t = Math.ceil(t0 / step) * step; t <= t1; t += step) ticks.push(+t.toFixed(3));

  const onMove = (e: React.MouseEvent<SVGSVGElement>) => {
    const rect = e.currentTarget.getBoundingClientRect();
    const px = e.clientX - rect.left;
    const t = t0 + ((px - PAD_L) / plotW) * (t1 - t0);
    let best = 0;
    for (let i = 1; i < samples.length; i++)
      if (Math.abs((samples[i].ts_mono_ns - origin) / 1e9 - t) < Math.abs((samples[best].ts_mono_ns - origin) / 1e9 - t)) best = i;
    setHover({ i: best, x: px, y: Math.min(e.clientY - rect.top, height - 160) });
  };

  return (
    <div ref={ref} className="chart">
      <svg width={width} height={height} onMouseMove={onMove} onMouseLeave={() => setHover(null)} role="img" aria-label="Per-second signals around the trigger">
        {props.spans?.map((sp) => (
          <rect key={sp.label} x={x(Math.max(t0, sp.from))} y={top} width={Math.max(0, x(Math.min(t1, sp.to)) - x(Math.max(t0, sp.from)))} height={height - top - axisH} className="span-band" />
        ))}
        {lanes.map((ln, li) => {
          const y0 = top + li * (laneH + gap);
          const vals = samples.map(ln.get);
          const vmax = niceMax(Math.max(ln.threshold ?? 0, ...vals.map((v) => v ?? 0)));
          const y = (v: number) => y0 + laneH - (v / vmax) * laneH;
          let d = "";
          let pen = false;
          samples.forEach((s, i) => {
            const v = vals[i];
            if (v == null) {
              pen = false;
              return;
            }
            d += `${pen ? "L" : "M"}${x((s.ts_mono_ns - origin) / 1e9).toFixed(1)},${y(v).toFixed(1)}`;
            pen = true;
          });
          return (
            <g key={ln.key}>
              <text x={PAD_L} y={y0 - 4} className="lane-title">
                {ln.label} <tspan className="muted">({ln.unit})</tspan>
              </text>
              <line x1={PAD_L} x2={width - PAD_R} y1={y0} y2={y0} className="grid" />
              <line x1={PAD_L} x2={width - PAD_R} y1={y0 + laneH} y2={y0 + laneH} className="baseline" />
              <text x={PAD_L - 6} y={y0 + 4} className="tick" textAnchor="end">
                {fmtTick(vmax)}
              </text>
              <text x={PAD_L - 6} y={y0 + laneH} className="tick" textAnchor="end">
                0
              </text>
              {ln.threshold != null && ln.threshold <= vmax && (
                <g>
                  <line x1={PAD_L} x2={width - PAD_R} y1={y(ln.threshold)} y2={y(ln.threshold)} className="threshold" />
                  <text x={width - PAD_R} y={y(ln.threshold) - 3} className="tick" textAnchor="end">
                    trigger threshold
                  </text>
                </g>
              )}
              <path d={d} fill="none" stroke={ln.color} strokeWidth={2} strokeLinejoin="round" strokeLinecap="round" />
              {hover && vals[hover.i] != null && (
                <circle cx={x((samples[hover.i].ts_mono_ns - origin) / 1e9)} cy={y(vals[hover.i]!)} r={4} fill={ln.color} stroke="var(--surface-1)" strokeWidth={2} />
              )}
            </g>
          );
        })}
        {markers.map((m) => {
          const t = (m.t - origin) / 1e9;
          if (t < t0 || t > t1) return null;
          return (
            <g key={m.label}>
              <line x1={x(t)} x2={x(t)} y1={top} y2={height - axisH} className="marker" />
              <text x={x(t) + 4} y={height - axisH - 4} className="marker-label">
                {m.label}
              </text>
            </g>
          );
        })}
        {ticks.map((t) => (
          <text key={t} x={x(t)} y={height - 8} className="tick" textAnchor="middle">
            {t > 0 ? `+${t}` : t}s
          </text>
        ))}
        {hover && <line x1={x((samples[hover.i].ts_mono_ns - origin) / 1e9)} x2={x((samples[hover.i].ts_mono_ns - origin) / 1e9)} y1={top} y2={height - axisH} className="crosshair" />}
      </svg>
      {hover && (
        <Tooltip x={hover.x} y={hover.y} width={width}>
          <div className="tt-title">
            {((samples[hover.i].ts_mono_ns - origin) / 1e9).toFixed(1)}s · {new Date(samples[hover.i].ts_wall).toLocaleTimeString(undefined, { hour12: false })}
          </div>
          {lanes.map((ln) => {
            const v = ln.get(samples[hover.i]);
            return (
              <div key={ln.key} className="tt-row">
                <span className="swatch" style={{ background: ln.color }} />
                <span>{ln.label}</span>
                <b>{v == null ? "—" : ln.fmt(v)}</b>
              </div>
            );
          })}
        </Tooltip>
      )}
    </div>
  );
}

/** Recorded-event count lanes (bars) per bucket. Click a bar to inspect those events. */
export function EventLanes(props: {
  buckets: { t: number; counts: Record<string, number>; max: Record<string, number> }[];
  types: { key: string; label: string; color: string }[];
  bucketS: number;
  origin: number;
  markers: Marker[];
  selected?: { type: string; t: number } | null;
  onSelect: (type: string, t: number) => void;
}) {
  const [ref, width] = useWidth<HTMLDivElement>();
  const [hover, setHover] = useState<{ type: string; t: number; x: number; y: number } | null>(null);
  const { buckets, types, origin, bucketS } = props;
  const laneH = 46;
  const gap = 20;
  const axisH = 24;
  const top = 6;
  const height = top + types.length * (laneH + gap) + axisH;
  if (!buckets.length) return <div ref={ref} className="empty">No recorded events.</div>;
  const ts = buckets.map((b) => (b.t - origin) / 1e9);
  const t0 = Math.min(...ts);
  const t1 = Math.max(...ts) + bucketS;
  const plotW = width - PAD_L - PAD_R;
  const x = (t: number) => PAD_L + ((t - t0) / Math.max(1e-9, t1 - t0)) * plotW;
  const bw = Math.max(1, (bucketS / (t1 - t0)) * plotW - 2); // 2px surface gap between bars
  const ticks: number[] = [];
  const step = niceMax((t1 - t0) / 8);
  for (let t = Math.ceil(t0 / step) * step; t <= t1; t += step) ticks.push(+t.toFixed(3));
  return (
    <div ref={ref} className="chart">
      <svg width={width} height={height} role="img" aria-label="Recorded events per time bucket">
        {types.map((ty, li) => {
          const y0 = top + li * (laneH + gap);
          const vmax = niceMax(Math.max(1, ...buckets.map((b) => b.counts[ty.key] ?? 0)));
          return (
            <g key={ty.key}>
              <text x={PAD_L} y={y0 - 4} className="lane-title">
                {ty.label} <tspan className="muted">(recorded events / {bucketS}s)</tspan>
              </text>
              <line x1={PAD_L} x2={width - PAD_R} y1={y0 + laneH} y2={y0 + laneH} className="baseline" />
              <text x={PAD_L - 6} y={y0 + 8} className="tick" textAnchor="end">
                {fmtTick(vmax)}
              </text>
              {buckets.map((b) => {
                const c = b.counts[ty.key] ?? 0;
                if (!c) return null;
                const h = Math.max(2, (c / vmax) * laneH);
                const t = (b.t - origin) / 1e9;
                const sel = props.selected?.type === ty.key && props.selected.t === b.t;
                return (
                  <g key={b.t}>
                    <rect x={x(t) + 1} y={y0 + laneH - h} width={bw} height={h} rx={Math.min(2, bw / 2)} fill={ty.color} opacity={sel ? 1 : 0.85} className={sel ? "bar sel" : "bar"} />
                    {/* hit target taller than the mark */}
                    <rect
                      x={x(t)}
                      y={y0}
                      width={bw + 2}
                      height={laneH}
                      fill="transparent"
                      style={{ cursor: "pointer" }}
                      onMouseEnter={(e) => {
                        const r = (e.currentTarget.ownerSVGElement as SVGSVGElement).getBoundingClientRect();
                        setHover({ type: ty.key, t: b.t, x: e.clientX - r.left, y: e.clientY - r.top });
                      }}
                      onMouseLeave={() => setHover(null)}
                      onClick={() => props.onSelect(ty.key, b.t)}
                    />
                  </g>
                );
              })}
            </g>
          );
        })}
        {props.markers.map((m) => {
          const t = (m.t - origin) / 1e9;
          if (t < t0 || t > t1) return null;
          return <line key={m.label} x1={x(t)} x2={x(t)} y1={top} y2={height - axisH} className="marker" />;
        })}
        {ticks.map((t) => (
          <text key={t} x={x(t)} y={height - 6} className="tick" textAnchor="middle">
            {t > 0 ? `+${t}` : t}s
          </text>
        ))}
      </svg>
      {hover &&
        (() => {
          const b = buckets.find((bb) => bb.t === hover.t)!;
          const ty = types.find((tt) => tt.key === hover.type)!;
          return (
            <Tooltip x={hover.x} y={hover.y} width={width}>
              <div className="tt-title">{((hover.t - origin) / 1e9).toFixed(1)}s</div>
              <div className="tt-row">
                <span className="swatch" style={{ background: ty.color }} />
                <span>{ty.label}</span>
                <b>{b.counts[hover.type]} events</b>
              </div>
              {b.max[hover.type] > 0 && (
                <div className="tt-row">
                  <span />
                  <span>max</span>
                  <b>{b.max[hover.type].toFixed(2)} ms</b>
                </div>
              )}
              <div className="tt-hint">click to inspect</div>
            </Tooltip>
          );
        })()}
    </div>
  );
}

/** Baseline vs incident log2 histogram, normalized to share of measurements. */
export function HistCompare(props: { baseline: number[]; incident: number[]; title: string }) {
  const [ref, width] = useWidth<HTMLDivElement>();
  const [hover, setHover] = useState<{ i: number; x: number; y: number } | null>(null);
  const sb = props.baseline.reduce((a, b) => a + b, 0);
  const si = props.incident.reduce((a, b) => a + b, 0);
  let lo = props.baseline.length,
    hi = 0;
  props.baseline.forEach((v, i) => v && ((lo = Math.min(lo, i)), (hi = Math.max(hi, i))));
  props.incident.forEach((v, i) => v && ((lo = Math.min(lo, i)), (hi = Math.max(hi, i))));
  if (hi < lo) return <div ref={ref} className="empty">No measurements.</div>;
  const idx = Array.from({ length: hi - lo + 1 }, (_, k) => lo + k);
  const fb = idx.map((i) => (sb ? props.baseline[i] / sb : 0));
  const fi = idx.map((i) => (si ? props.incident[i] / si : 0));
  const height = 190;
  const bottom = 34;
  const plotW = width - PAD_L - PAD_R;
  const slot = plotW / idx.length;
  const bw = Math.max(2, (slot - 6) / 2);
  const vmax = niceMax(Math.max(...fb, ...fi));
  const y = (v: number) => height - bottom - (v / vmax) * (height - bottom - 10);
  const label = (i: number) => (i === 0 ? "<1µs" : i <= 10 ? `${2 ** i}µs` : i <= 20 ? `${(2 ** i / 1000).toFixed(0)}ms` : `${(2 ** i / 1e6).toFixed(1)}s`);
  return (
    <div ref={ref} className="chart">
      <div className="legend">
        <span>
          <i className="swatch" style={{ background: "var(--series-1)" }} />
          baseline (n={sb.toLocaleString()})
        </span>
        <span>
          <i className="swatch" style={{ background: "var(--series-2)" }} />
          incident (n={si.toLocaleString()})
        </span>
        <span className="muted">bucket upper bound · share of measurements</span>
      </div>
      <svg width={width} height={height} role="img" aria-label={props.title}>
        <line x1={PAD_L} x2={width - PAD_R} y1={height - bottom} y2={height - bottom} className="baseline" />
        <text x={PAD_L - 6} y={14} className="tick" textAnchor="end">
          {(vmax * 100).toFixed(0)}%
        </text>
        {idx.map((bi, k) => {
          const x0 = PAD_L + k * slot + 2;
          return (
            <g key={bi} onMouseEnter={(e) => {
              const r = (e.currentTarget.ownerSVGElement as SVGSVGElement).getBoundingClientRect();
              setHover({ i: k, x: e.clientX - r.left, y: e.clientY - r.top });
            }} onMouseLeave={() => setHover(null)}>
              <rect x={x0} y={10} width={slot - 2} height={height - bottom - 10} fill="transparent" />
              {fb[k] > 0 && <rect x={x0} y={y(fb[k])} width={bw} height={height - bottom - y(fb[k])} rx={2} fill="var(--series-1)" />}
              {fi[k] > 0 && <rect x={x0 + bw + 2} y={y(fi[k])} width={bw} height={height - bottom - y(fi[k])} rx={2} fill="var(--series-2)" />}
              {(k % Math.ceil(idx.length / 12) === 0) && (
                <text x={x0 + slot / 2 - 1} y={height - bottom + 14} className="tick" textAnchor="middle">
                  {label(bi)}
                </text>
              )}
            </g>
          );
        })}
      </svg>
      {hover && (
        <Tooltip x={hover.x} y={hover.y} width={width}>
          <div className="tt-title">≤ {label(idx[hover.i])}</div>
          <div className="tt-row"><span className="swatch" style={{ background: "var(--series-1)" }} /><span>baseline</span><b>{(fb[hover.i] * 100).toFixed(2)}%</b></div>
          <div className="tt-row"><span className="swatch" style={{ background: "var(--series-2)" }} /><span>incident</span><b>{(fi[hover.i] * 100).toFixed(2)}%</b></div>
        </Tooltip>
      )}
    </div>
  );
}
