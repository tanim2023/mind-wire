// Two small SVG charts. Text uses text tokens; only marks carry series color. All labels go in via textContent.
const SVGNS = 'http://www.w3.org/2000/svg';
function svgEl(tag, attrs, parent) {
  const e = document.createElementNS(SVGNS, tag);
  for (const k in attrs) e.setAttribute(k, attrs[k]);
  if (parent) parent.appendChild(e);
  return e;
}
function niceMax(v) {
  if (v <= 0) return 1;
  const p = Math.pow(10, Math.floor(Math.log10(v))), m = v / p;
  return (m <= 1 ? 1 : m <= 2 ? 2 : m <= 5 ? 5 : 10) * p;
}
function compact(v, big) {
  if (!big) return v.toLocaleString();
  return v >= 1e6 ? (v / 1e6).toFixed(v % 1e6 ? 1 : 0) + 'M' : v >= 1e3 ? (v / 1e3).toFixed(v % 1e3 ? 1 : 0) + 'K' : String(v);
}
let chartTip;
function tipShow(ev, head, rows) {
  if (!chartTip) { chartTip = document.createElement('div'); chartTip.className = 'ctip'; document.body.appendChild(chartTip); }
  chartTip.replaceChildren();
  const h = document.createElement('div'); h.className = 'h'; h.textContent = head; chartTip.appendChild(h);
  for (const r of rows) {
    const d = document.createElement('div'); d.className = 'r';
    if (r.color) { const k = document.createElement('i'); k.className = 'k'; k.style.background = r.color; d.appendChild(k); }
    const n = document.createElement('span'); n.textContent = r.name;
    const b = document.createElement('b'); b.textContent = r.value;
    d.append(n, b); chartTip.appendChild(d);
  }
  chartTip.style.display = 'block';
  const w = chartTip.offsetWidth;
  chartTip.style.left = Math.min(ev.clientX + 14, innerWidth - w - 8) + 'px'; chartTip.style.top = ev.clientY + 14 + 'px';
}
function tipHide() { if (chartTip) chartTip.style.display = 'none'; }
function axes(svg, W, H, m, max, ticks) {
  const big = max >= 10000;
  for (let i = 0; i <= ticks; i++) {
    const v = max * i / ticks, y = m.t + (H - m.t - m.b) * (1 - i / ticks);
    svgEl('line', {x1: m.l, x2: W - m.r, y1: y, y2: y, stroke: i ? 'var(--grid)' : 'var(--baseline)', 'stroke-width': 1}, svg);
    svgEl('text', {x: m.l - 8, y: y + 4, 'text-anchor': 'end'}, svg).textContent = compact(v, big);
  }
}

// Stacked columns: rows = [{label, values:[a,b]}], series = [{name, color}]
function stackedColumns(el, rows, series) {
  el.replaceChildren();
  if (!rows.length) { el.textContent = 'No data yet.'; return; }
  const lg = document.createElement('div'); lg.className = 'clegend';
  for (const s of series) { const d = document.createElement('span'), i = document.createElement('i'); i.style.background = s.color; d.append(i, s.name); lg.appendChild(d); }
  el.appendChild(lg);
  const W = Math.max(el.clientWidth, 320), H = 220, m = {l: 48, r: 10, t: 8, b: 24};
  const svg = svgEl('svg', {viewBox: `0 0 ${W} ${H}`, height: H, role: 'img', 'aria-label': 'Tokens per day by brain'}, el);
  const max = niceMax(Math.max(...rows.map(r => r.values.reduce((a, b) => a + b, 0))));
  axes(svg, W, H, m, max, 4);
  const pw = W - m.l - m.r, ph = H - m.t - m.b, band = pw / rows.length, bw = Math.min(24, band * 0.6);
  const every = Math.ceil(rows.length / Math.max(1, Math.floor(pw / 56)));
  rows.forEach((r, i) => {
    const cx = m.l + band * (i + .5), x = cx - bw / 2;
    let y = m.t + ph;
    const live = r.values.map((v, k) => ({v, k})).filter(s => s.v > 0);
    const grp = svgEl('g', {}, svg);
    live.forEach((s, idx) => {
      let h = s.v / max * ph; const top = idx === live.length - 1;
      const gap = idx > 0 ? 2 : 0;                               // 2px surface gap between stacked segments
      const y1 = y - gap, y0 = Math.min(y1 - 1, y - h);
      const rr = top ? Math.min(4, (y1 - y0)) : 0;               // rounded data-end, square at the baseline
      svgEl('path', {fill: series[s.k].color, d: `M${x},${y1} V${y0 + rr} Q${x},${y0} ${x + rr},${y0} H${x + bw - rr} Q${x + bw},${y0} ${x + bw},${y0 + rr} V${y1} Z`}, grp);
      y -= h;
    });
    if (i % every === 0) svgEl('text', {x: cx, y: H - 6, 'text-anchor': 'middle'}, svg).textContent = r.label;
    const hit = svgEl('rect', {x: m.l + band * i, y: m.t, width: band, height: ph, fill: 'transparent', tabindex: 0}, svg);
    const show = ev => { grp.setAttribute('opacity', .75); tipShow(ev.clientX ? ev : {clientX: hit.getBoundingClientRect().x, clientY: hit.getBoundingClientRect().y}, r.tip || r.label,
      series.map((s, k) => ({name: s.name, color: s.color, value: r.values[k].toLocaleString()})).concat([{name: 'Total', value: r.values.reduce((a, b) => a + b, 0).toLocaleString()}])); };
    const hide = () => { grp.setAttribute('opacity', 1); tipHide(); };
    hit.addEventListener('pointermove', show); hit.addEventListener('pointerleave', hide);
    hit.addEventListener('focus', show); hit.addEventListener('blur', hide);
  });
}

// Line chart of one series with an average reference line: pts = [{label, v, tip}]
function lineChart(el, pts, name, color, avgLabel) {
  el.replaceChildren();
  if (pts.length < 2) { el.textContent = 'Needs at least two prompts.'; return; }
  const W = Math.max(el.clientWidth, 320), H = 220, m = {l: 48, r: 14, t: 14, b: 24};
  const svg = svgEl('svg', {viewBox: `0 0 ${W} ${H}`, height: H, role: 'img', 'aria-label': name}, el);
  const max = niceMax(Math.max(...pts.map(p => p.v)));
  axes(svg, W, H, m, max, 4);
  const pw = W - m.l - m.r, ph = H - m.t - m.b;
  const X = i => m.l + pw * i / (pts.length - 1), Y = v => m.t + ph * (1 - v / max);
  const avg = pts.reduce((a, p) => a + p.v, 0) / pts.length;
  svgEl('line', {x1: m.l, x2: W - m.r, y1: Y(avg), y2: Y(avg), stroke: 'var(--text-2)', 'stroke-width': 1.5, 'stroke-dasharray': '6 4'}, svg);
  svgEl('text', {x: m.l + 6, y: Y(avg) - 6, 'text-anchor': 'start'}, svg).textContent = avgLabel + ' ' + Math.round(avg).toLocaleString();
  const d = pts.map((p, i) => (i ? 'L' : 'M') + X(i).toFixed(1) + ',' + Y(p.v).toFixed(1)).join(' ');
  svgEl('path', {d: d + ` L${X(pts.length - 1)},${m.t + ph} L${X(0)},${m.t + ph} Z`, fill: color, opacity: .1}, svg);
  svgEl('path', {d, fill: 'none', stroke: color, 'stroke-width': 2, 'stroke-linejoin': 'round', 'stroke-linecap': 'round'}, svg);
  svgEl('circle', {cx: X(pts.length - 1), cy: Y(pts[pts.length - 1].v), r: 4, fill: color, stroke: 'var(--surface)', 'stroke-width': 2}, svg);
  svgEl('text', {x: m.l, y: H - 6, 'text-anchor': 'start'}, svg).textContent = pts[0].label;
  svgEl('text', {x: W - m.r, y: H - 6, 'text-anchor': 'end'}, svg).textContent = pts[pts.length - 1].label;
  const cross = svgEl('line', {y1: m.t, y2: m.t + ph, stroke: 'var(--baseline)', 'stroke-width': 1, visibility: 'hidden'}, svg);
  const dot = svgEl('circle', {r: 4, fill: color, stroke: 'var(--surface)', 'stroke-width': 2, visibility: 'hidden'}, svg);
  const hit = svgEl('rect', {x: m.l, y: m.t, width: pw, height: ph, fill: 'transparent'}, svg);
  hit.addEventListener('pointermove', ev => {
    const r = svg.getBoundingClientRect(), fx = (ev.clientX - r.left) * W / r.width;
    const i = Math.max(0, Math.min(pts.length - 1, Math.round((fx - m.l) / pw * (pts.length - 1)))), p = pts[i];
    cross.setAttribute('x1', X(i)); cross.setAttribute('x2', X(i)); cross.setAttribute('visibility', 'visible');
    dot.setAttribute('cx', X(i)); dot.setAttribute('cy', Y(p.v)); dot.setAttribute('visibility', 'visible');
    tipShow(ev, p.tip, [{name, color, value: p.v.toLocaleString()}]);
  });
  hit.addEventListener('pointerleave', () => { cross.setAttribute('visibility', 'hidden'); dot.setAttribute('visibility', 'hidden'); tipHide(); });
}
