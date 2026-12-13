import { useEffect, useRef } from "react";
import type { NodeView, NodeViewGroup } from "./types";

/* A small hand-rolled 3D scene on a 2D canvas: one node slab, one tower per
 * workload (network namespace = pod), the DaemonSet agent in the middle.
 * Canvas rather than SVG/DOM: up to ~110 pods redrawn every frame. */

type V3 = [number, number, number];
interface Cam { yaw: number; pitch: number; dist: number }

const COL = {
  ok: [0, 168, 136],
  warning: [251, 179, 21],
  critical: [220, 60, 61],
  host: [120, 132, 150],
  agent: [255, 59, 59],
  blue: [51, 140, 237],
} as const;
const rgba = (c: readonly number[], a: number) => `rgba(${c[0]},${c[1]},${c[2]},${a})`;
const shade = (c: readonly number[], k: number) => [Math.min(255, c[0] * k), Math.min(255, c[1] * k), Math.min(255, c[2] * k)];

export interface Placed {
  g: NodeViewGroup;
  x: number;
  z: number;
  w: number; // footprint half-size
  h: number; // height
}

/** rings around the agent: host first and wider, then pods by name */
export function layout(groups: NodeViewGroup[]): { placed: Placed[]; radius: number } {
  const maxRss = Math.max(1, ...groups.map((g) => g.rss_bytes));
  const height = (g: NodeViewGroup) => 0.35 + 2.6 * Math.sqrt(g.rss_bytes / maxRss);
  const placed: Placed[] = [];
  const pods = groups.filter((g) => g.kind !== "host");
  const host = groups.find((g) => g.kind === "host");
  let ring = 0;
  let idx = 0;
  let r = 4.2;
  let per = 8;
  for (const g of pods) {
    if (idx >= per) {
      ring++;
      idx = 0;
      r += 2.6;
      per = Math.floor((2 * Math.PI * r) / 2.4);
    }
    const n = Math.min(per, pods.length - placed.length + idx);
    const a = (idx / n) * Math.PI * 2 + ring * 0.37 + Math.PI / 2;
    placed.push({ g, x: Math.cos(a) * r, z: Math.sin(a) * r, w: 0.62, h: height(g) });
    idx++;
  }
  const radius = r + 2.2;
  if (host) placed.push({ g: host, x: 0, z: -radius - 1.2, w: 1.5, h: height(host) });
  return { placed, radius: radius + (host ? 2.8 : 0) };
}

export function NodeScene({
  view,
  selected,
  onSelect,
  onHover,
}: {
  view: NodeView;
  selected: string | null;
  onSelect: (id: string | null) => void;
  onHover: (h: { id: string; x: number; y: number } | null) => void;
}) {
  const canvas = useRef<HTMLCanvasElement>(null);
  const state = useRef({ view, selected, cam: { yaw: -0.6, pitch: 0.62, dist: 30 } as Cam, auto: true, pulseAt: performance.now(), lastKf: 0 });
  state.current.view = view;
  state.current.selected = selected;
  if (view.recorder.keyframes !== state.current.lastKf) {
    state.current.lastKf = view.recorder.keyframes;
    state.current.pulseAt = performance.now();
  }
  const hits = useRef<{ id: string; poly: [number, number][] }[]>([]);

  useEffect(() => {
    const cv = canvas.current!;
    const ctx = cv.getContext("2d")!;
    let raf = 0;
    let drag: { x: number; y: number; yaw: number; pitch: number } | null = null;
    let moved = false;
    const st = state.current;

    const resize = () => {
      const dpr = Math.min(2, window.devicePixelRatio || 1);
      cv.width = cv.clientWidth * dpr;
      cv.height = cv.clientHeight * dpr;
      ctx.setTransform(dpr, 0, 0, dpr, 0, 0);
    };
    resize();
    const ro = new ResizeObserver(resize);
    ro.observe(cv);

    const frame = (now: number) => {
      const W = cv.clientWidth;
      const H = cv.clientHeight;
      const { view, cam, selected } = st;
      const { placed, radius } = layout(view.groups);
      if (st.auto && !drag) cam.yaw += 0.0009;
      const fit = Math.max(14, radius * 1.8);
      const dist = Math.max(cam.dist, fit);
      // centre the scene in the space left of the workload panel (340 px)
      const side = W > 900 ? 340 : 0;
      const cx0 = (W - side) / 2;
      const f = Math.min(W - side, H) * 1.1;
      const cy0 = H * 0.58;
      const cosY = Math.cos(cam.yaw), sinY = Math.sin(cam.yaw), cosP = Math.cos(cam.pitch), sinP = Math.sin(cam.pitch);
      const proj = ([x, y, z]: V3): [number, number, number] => {
        const x1 = x * cosY - z * sinY;
        const z1 = x * sinY + z * cosY;
        const y2 = y * cosP - z1 * sinP;
        const z2 = y * sinP + z1 * cosP;
        const s = f / (dist + z2);
        return [cx0 + x1 * s, cy0 - y2 * s, z2];
      };
      const poly = (pts: V3[]) => pts.map((p) => proj(p));
      const path = (pp: [number, number, number][]) => {
        ctx.beginPath();
        pp.forEach(([x, y], i) => (i ? ctx.lineTo(x, y) : ctx.moveTo(x, y)));
        ctx.closePath();
      };

      ctx.clearRect(0, 0, W, H);

      // ---- node slab
      const R = radius;
      const slabTop: V3[] = [[-R, 0, -R], [R, 0, -R], [R, 0, R], [-R, 0, R]];
      const slabBot: V3[] = slabTop.map(([x, , z]) => [x, -0.55, z]);
      // sides (only the two facing the camera are visible after projection; draw all, back ones get covered)
      const sides = [0, 1, 2, 3].map((i) => {
        const j = (i + 1) % 4;
        const q = poly([slabTop[i], slabTop[j], slabBot[j], slabBot[i]]);
        return { q, d: (q[0][2] + q[1][2]) / 2 };
      });
      sides.sort((a, b) => b.d - a.d);
      for (const s of sides) {
        path(s.q);
        ctx.fillStyle = "#121619";
        ctx.fill();
        ctx.strokeStyle = "rgba(51,140,237,0.25)";
        ctx.lineWidth = 1;
        ctx.stroke();
      }
      const top = poly(slabTop);
      path(top);
      const gr = ctx.createRadialGradient(cx0, cy0, 10, cx0, cy0, Math.max(W, H) * 0.6);
      gr.addColorStop(0, "#14202a");
      gr.addColorStop(1, "#0d1115");
      ctx.fillStyle = gr;
      ctx.fill();
      ctx.strokeStyle = "rgba(51,140,237,0.55)";
      ctx.lineWidth = 1.2;
      ctx.stroke();
      // grid
      ctx.lineWidth = 1;
      for (let g = -Math.floor(R); g <= R; g += 1) {
        const a = g % 4 === 0 ? 0.13 : 0.05;
        ctx.strokeStyle = `rgba(120,170,220,${a})`;
        let p = poly([[g, 0, -R], [g, 0, R]]);
        ctx.beginPath(); ctx.moveTo(p[0][0], p[0][1]); ctx.lineTo(p[1][0], p[1][1]); ctx.stroke();
        p = poly([[-R, 0, g], [R, 0, g]]);
        ctx.beginPath(); ctx.moveTo(p[0][0], p[0][1]); ctx.lineTo(p[1][0], p[1][1]); ctx.stroke();
      }

      // ---- radar sweep from the agent
      const sweep = (now / 2600) * Math.PI * 2;
      const span = 0.55;
      const steps = 14;
      for (let i = 0; i < steps; i++) {
        const a0 = sweep - (span * i) / steps;
        const a1 = sweep - (span * (i + 1)) / steps;
        const q = poly([[0, 0.01, 0], [Math.cos(a0) * R * 0.98, 0.01, Math.sin(a0) * R * 0.98], [Math.cos(a1) * R * 0.98, 0.01, Math.sin(a1) * R * 0.98]]);
        path(q);
        ctx.fillStyle = rgba(COL.agent, 0.16 * (1 - i / steps));
        ctx.fill();
      }
      // range rings
      for (const rr of [R * 0.33, R * 0.66, R * 0.97]) {
        ctx.beginPath();
        for (let i = 0; i <= 72; i++) {
          const a = (i / 72) * Math.PI * 2;
          const [x, y] = proj([Math.cos(a) * rr, 0.01, Math.sin(a) * rr]);
          i ? ctx.lineTo(x, y) : ctx.moveTo(x, y);
        }
        ctx.strokeStyle = "rgba(255,59,59,0.10)";
        ctx.stroke();
      }

      // ---- keyframe pulse: agent -> every workload, once per keyframe
      const pt = (now - st.pulseAt) / 900;
      for (const p of placed) {
        const a = proj([0, 0.02, 0]);
        const b = proj([p.x, 0.02, p.z]);
        ctx.strokeStyle = p.g.health === "ok" ? "rgba(51,140,237,0.12)" : rgba(COL[p.g.health], 0.35);
        ctx.setLineDash([3, 5]);
        ctx.beginPath(); ctx.moveTo(a[0], a[1]); ctx.lineTo(b[0], b[1]); ctx.stroke();
        ctx.setLineDash([]);
        if (pt >= 0 && pt <= 1) {
          const x = a[0] + (b[0] - a[0]) * pt, y = a[1] + (b[1] - a[1]) * pt;
          ctx.fillStyle = rgba(COL.blue, 0.9 * (1 - pt * 0.6));
          ctx.beginPath(); ctx.arc(x, y, 2.2, 0, Math.PI * 2); ctx.fill();
        }
      }

      // ---- towers (painter: far to near), the agent among them at the origin
      type Item = { d: number; draw: () => void };
      const items: Item[] = [];
      const newHits: { id: string; poly: [number, number][] }[] = [];
      for (const p of placed) {
        const { g } = p;
        const base = g.kind === "host" ? COL.host : COL[g.health];
        const isSel = selected === g.id;
        const d = proj([p.x, p.h / 2, p.z])[2];
        items.push({
          d,
          draw: () => {
            const w = p.w, h = p.h;
            const c: V3[] = [
              [p.x - w, 0, p.z - w], [p.x + w, 0, p.z - w], [p.x + w, 0, p.z + w], [p.x - w, 0, p.z + w],
              [p.x - w, h, p.z - w], [p.x + w, h, p.z - w], [p.x + w, h, p.z + w], [p.x - w, h, p.z + w],
            ];
            const P = c.map(proj);
            const faces = [
              { i: [0, 1, 5, 4], k: 0.55 }, { i: [1, 2, 6, 5], k: 0.75 }, { i: [2, 3, 7, 6], k: 0.55 }, { i: [3, 0, 4, 7], k: 0.75 },
            ].map((fc) => ({ ...fc, d: fc.i.reduce((s, j) => s + P[j][2], 0) / 4 }));
            faces.sort((a, b) => b.d - a.d);
            const crit = g.health === "critical";
            const blink = crit ? 0.55 + 0.45 * Math.sin(now / 180) : 1;
            // glow footprint
            const fp = poly([[p.x - w * 1.7, 0.005, p.z - w * 1.7], [p.x + w * 1.7, 0.005, p.z - w * 1.7], [p.x + w * 1.7, 0.005, p.z + w * 1.7], [p.x - w * 1.7, 0.005, p.z + w * 1.7]]);
            path(fp);
            ctx.fillStyle = rgba(base, g.health === "ok" && g.kind !== "host" ? 0.07 : 0.16 * blink);
            ctx.fill();
            for (const fc of faces) {
              path(fc.i.map((j) => P[j]));
              ctx.fillStyle = rgba(shade(base, fc.k * 0.55), 0.92);
              ctx.fill();
              ctx.strokeStyle = rgba(base, 0.55);
              ctx.lineWidth = 1;
              ctx.stroke();
            }
            // top face: brightness by CPU use
            const cpu = Math.min(1, g.cpu_cores / Math.max(1, view.node.cpus / 4));
            const topP = [4, 5, 6, 7].map((j) => P[j]);
            path(topP);
            ctx.fillStyle = rgba(shade(base, 0.6 + 0.9 * cpu), 0.95 * blink);
            ctx.fill();
            ctx.strokeStyle = isSel ? "#ffffff" : rgba(shade(base, 1.4), 0.9);
            ctx.lineWidth = isSel ? 2 : 1;
            ctx.stroke();
            // horizontal "floor lines" on tall towers: memory scale
            ctx.strokeStyle = rgba(base, 0.18);
            for (let y = 0.5; y < h; y += 0.5) {
              const l = poly([[p.x - w, y, p.z + w], [p.x + w, y, p.z + w], [p.x + w, y, p.z - w]]);
              ctx.beginPath(); ctx.moveTo(l[0][0], l[0][1]); ctx.lineTo(l[1][0], l[1][1]); ctx.lineTo(l[2][0], l[2][1]); ctx.stroke();
            }
            if (isSel) {
              const s = poly([[p.x - w * 1.35, 0.02, p.z - w * 1.35], [p.x + w * 1.35, 0.02, p.z - w * 1.35], [p.x + w * 1.35, 0.02, p.z + w * 1.35], [p.x - w * 1.35, 0.02, p.z + w * 1.35]]);
              path(s);
              ctx.strokeStyle = "rgba(255,255,255,0.8)";
              ctx.setLineDash([4, 3]);
              ctx.stroke();
              ctx.setLineDash([]);
            }
            // label
            const lp = proj([p.x, h + 0.35, p.z]);
            ctx.font = `${g.kind === "host" ? 600 : 500} 11px Inter, system-ui, sans-serif`;
            ctx.textAlign = "center";
            ctx.fillStyle = g.health === "ok" ? "rgba(239,239,239,0.78)" : rgba(shade(base, 1.25), 1);
            const label = g.kind === "host" ? `HOST · ${view.node.hostname}` : g.name;
            ctx.fillText(label.length > 22 ? label.slice(0, 21) + "…" : label, lp[0], lp[1]);
            if (g.signals.length) {
              ctx.font = "600 10px ui-monospace, Consolas, monospace";
              ctx.fillText(`▲ ${g.signals[0].key.toUpperCase()}`, lp[0], lp[1] - 13);
            }
            // hit area: hull of the projected box
            newHits.push({ id: g.id, poly: hull(P.map(([x, y]) => [x, y] as [number, number])) });
          },
        });
      }
      // the agent: hexagonal prism with a beacon
      items.push({
        d: proj([0, 0.6, 0])[2],
        draw: () => {
          const r = 0.75, h = 1.1;
          const ring = (y: number, rr: number): V3[] => Array.from({ length: 6 }, (_, i) => [Math.cos((i / 6) * Math.PI * 2 + Math.PI / 6) * rr, y, Math.sin((i / 6) * Math.PI * 2 + Math.PI / 6) * rr]);
          const b = ring(0, r).map(proj), t = ring(h, r * 0.86).map(proj);
          const fs = Array.from({ length: 6 }, (_, i) => {
            const j = (i + 1) % 6;
            return { q: [b[i], b[j], t[j], t[i]], d: (b[i][2] + b[j][2]) / 2, k: 0.5 + 0.3 * Math.abs(Math.cos(i)) };
          }).sort((a, c) => c.d - a.d);
          for (const s of fs) {
            path(s.q);
            ctx.fillStyle = rgba(shade([60, 22, 24], s.k * 1.6), 0.97);
            ctx.fill();
            ctx.strokeStyle = "rgba(255,59,59,0.7)";
            ctx.stroke();
          }
          path(t);
          ctx.fillStyle = "#3a1214";
          ctx.fill();
          ctx.strokeStyle = "rgba(255,90,90,0.95)";
          ctx.stroke();
          // beacon
          const bp = proj([0, h + 0.25, 0]);
          const pulse = 0.5 + 0.5 * Math.sin(now / 260);
          const rg = ctx.createRadialGradient(bp[0], bp[1], 0, bp[0], bp[1], 26);
          rg.addColorStop(0, `rgba(255,59,59,${0.55 + 0.35 * pulse})`);
          rg.addColorStop(1, "rgba(255,59,59,0)");
          ctx.fillStyle = rg;
          ctx.beginPath(); ctx.arc(bp[0], bp[1], 26, 0, Math.PI * 2); ctx.fill();
          ctx.fillStyle = "#ff5252";
          ctx.beginPath(); ctx.arc(bp[0], bp[1], 3.2, 0, Math.PI * 2); ctx.fill();
          const lp = proj([0, h + 0.95, 0]);
          ctx.font = "700 10px ui-monospace, Consolas, monospace";
          ctx.textAlign = "center";
          ctx.fillStyle = "#ff6b6b";
          ctx.fillText("REWIND AGENT · DaemonSet", lp[0], lp[1]);
        },
      });
      items.sort((a, b) => b.d - a.d);
      for (const it of items) it.draw();
      hits.current = newHits.reverse(); // nearest first

      // ---- connections between workloads: arcs with moving packets
      const byId = new Map(placed.map((p) => [p.g.id, p]));
      for (const l of view.links.slice(0, 40)) {
        const a = byId.get(l.from), b = byId.get(l.to);
        if (!a || !b) continue;
        const mx = (a.x + b.x) / 2, mz = (a.z + b.z) / 2;
        const lift = 1.5 + Math.hypot(a.x - b.x, a.z - b.z) * 0.22;
        const pts: [number, number][] = [];
        for (let i = 0; i <= 24; i++) {
          const t = i / 24;
          const x = (1 - t) * (1 - t) * a.x + 2 * (1 - t) * t * mx + t * t * b.x;
          const z = (1 - t) * (1 - t) * a.z + 2 * (1 - t) * t * mz + t * t * b.z;
          const y = (1 - t) * (1 - t) * a.h + 2 * (1 - t) * t * (Math.max(a.h, b.h) + lift) + t * t * b.h;
          const q = proj([x, y, z]);
          pts.push([q[0], q[1]]);
        }
        ctx.strokeStyle = "rgba(120,190,255,0.35)";
        ctx.lineWidth = Math.min(3, 0.8 + Math.log2(1 + l.count) * 0.4);
        ctx.beginPath();
        pts.forEach(([x, y], i) => (i ? ctx.lineTo(x, y) : ctx.moveTo(x, y)));
        ctx.stroke();
        const k = Math.min(4, 1 + Math.floor(Math.log2(1 + l.count)));
        for (let j = 0; j < k; j++) {
          const t = ((now / 1400 + j / k) % 1) * 24;
          const [x, y] = pts[Math.floor(t)];
          ctx.fillStyle = "rgba(170,215,255,0.95)";
          ctx.beginPath(); ctx.arc(x, y, 1.8, 0, Math.PI * 2); ctx.fill();
        }
      }
      ctx.lineWidth = 1;
      raf = requestAnimationFrame(frame);
    };
    raf = requestAnimationFrame(frame);

    const pick = (x: number, y: number) => hits.current.find((h) => inside(h.poly, x, y))?.id ?? null;
    const down = (e: PointerEvent) => {
      drag = { x: e.clientX, y: e.clientY, yaw: st.cam.yaw, pitch: st.cam.pitch };
      moved = false;
      cv.setPointerCapture(e.pointerId);
    };
    const move = (e: PointerEvent) => {
      const r = cv.getBoundingClientRect();
      if (drag) {
        const dx = e.clientX - drag.x, dy = e.clientY - drag.y;
        if (Math.abs(dx) + Math.abs(dy) > 3) moved = true;
        st.cam.yaw = drag.yaw + dx * 0.006;
        st.cam.pitch = Math.max(0.18, Math.min(1.35, drag.pitch + dy * 0.004));
        st.auto = false;
        return;
      }
      const id = pick(e.clientX - r.left, e.clientY - r.top);
      cv.style.cursor = id ? "pointer" : "grab";
      onHover(id ? { id, x: e.clientX - r.left, y: e.clientY - r.top } : null);
    };
    const up = (e: PointerEvent) => {
      const r = cv.getBoundingClientRect();
      if (!moved) onSelect(pick(e.clientX - r.left, e.clientY - r.top));
      drag = null;
    };
    const wheel = (e: WheelEvent) => {
      e.preventDefault();
      st.cam.dist = Math.max(10, Math.min(120, st.cam.dist * (1 + Math.sign(e.deltaY) * 0.08)));
    };
    const leave = () => onHover(null);
    cv.addEventListener("pointerdown", down);
    cv.addEventListener("pointermove", move);
    cv.addEventListener("pointerup", up);
    cv.addEventListener("pointerleave", leave);
    cv.addEventListener("wheel", wheel, { passive: false });
    return () => {
      cancelAnimationFrame(raf);
      ro.disconnect();
      cv.removeEventListener("pointerdown", down);
      cv.removeEventListener("pointermove", move);
      cv.removeEventListener("pointerup", up);
      cv.removeEventListener("pointerleave", leave);
      cv.removeEventListener("wheel", wheel);
    };
  }, [onHover, onSelect]);

  return <canvas ref={canvas} className="scene-canvas" aria-label="3D view of the node, its pods and the REWIND agent" />;
}

function hull(pts: [number, number][]): [number, number][] {
  const p = [...pts].sort((a, b) => a[0] - b[0] || a[1] - b[1]);
  const cross = (o: number[], a: number[], b: number[]) => (a[0] - o[0]) * (b[1] - o[1]) - (a[1] - o[1]) * (b[0] - o[0]);
  const lo: [number, number][] = [], hi: [number, number][] = [];
  for (const q of p) { while (lo.length >= 2 && cross(lo[lo.length - 2], lo[lo.length - 1], q) <= 0) lo.pop(); lo.push(q); }
  for (const q of p.reverse()) { while (hi.length >= 2 && cross(hi[hi.length - 2], hi[hi.length - 1], q) <= 0) hi.pop(); hi.push(q); }
  return lo.slice(0, -1).concat(hi.slice(0, -1));
}

function inside(poly: [number, number][], x: number, y: number) {
  let c = false;
  for (let i = 0, j = poly.length - 1; i < poly.length; j = i++) {
    const [xi, yi] = poly[i], [xj, yj] = poly[j];
    if (yi > y !== yj > y && x < ((xj - xi) * (y - yi)) / (yj - yi) + xi) c = !c;
  }
  return c;
}
