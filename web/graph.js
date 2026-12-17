// MindGraph: a small force-directed view of the memory graph on a canvas.
// Color = who wrote the node (agent / mind-wire / you). Ring = in the current prompt's context.
class MindGraph {
  constructor(canvas, onClick, auto) {
    this.auto = !!auto; this.free = false;   // auto: keep every node in view until the user moves the picture
    this.c = canvas; this.g = canvas.getContext('2d'); this.onClick = onClick;
    this.nodes = []; this.edges = []; this.byId = new Map();
    this.pan = {x: 0, y: 0}; this.zoom = 1; this.alpha = 0; this.pulses = []; this.lit = new Set();
    this.hover = null; this.drag = null; this.raf = 0;
    this.pointer = null;   // where the pointer is while it is over the picture: the picture holds still for it
    this.fitting = false;  // fit() was asked for: the view moves to show everything even under the pointer
    this.sig = '';         // what setData was last given, to tell a real change from a repeat
    this.tip = document.createElement('div'); this.tip.className = 'tip'; this.tip.style.display = 'none';
    document.body.appendChild(this.tip);
    this.adj = new Map(); this.match = null; this.hudText = ''; this.sprites = new Map(); this.hidden = false;
    const host = canvas.parentElement, mk = (tag, cls, text) => { const e = document.createElement(tag); if (cls) e.className = cls; if (text) e.textContent = text; return e; };
    this.hud = host.appendChild(mk('div', 'ghud'));            // read-out: nodes, connections, zoom
    const ctl = host.appendChild(mk('div', 'gctl'));
    for (const [t, title, fn] of [['+', 'Zoom in', () => this.zoomBy(1.3)], ['−', 'Zoom out', () => this.zoomBy(1 / 1.3)], ['⤢', 'Show everything', () => this.fit()]]) {
      const b = ctl.appendChild(mk('button', '', t)); b.title = title; b.type = 'button'; b.addEventListener('click', fn);
    }
    new ResizeObserver(() => this.resize()).observe(canvas);
    this.theme(); this.bind(); this.resize();
  }
  theme() {
    const s = getComputedStyle(document.documentElement), v = n => s.getPropertyValue(n).trim();
    this.glow = v('--glow') === '1';
    this.col = {agent: v('--s1'), mindwire: v('--s2'), user: v('--s3'), text: v('--text'), text2: v('--text-2'),
      surface: v('--surface'), grid: v('--grid'), base: v('--baseline'), accent: v('--accent'), mono: v('--mono'),
      recalled: v('--m-recalled'), skill: v('--m-skill'), found: v('--m-found'), updated: v('--m-updated'), added: v('--m-added')};
    this.sprites.clear();
    this.kick(0.01);
  }
  resize() {
    const r = this.c.getBoundingClientRect(), d = window.devicePixelRatio || 1;
    this.hidden = !r.width;
    if (this.hidden) return;
    this.w = r.width; this.h = r.height;
    this.c.width = r.width * d; this.c.height = r.height * d;
    this.g.setTransform(d, 0, 0, d, 0, 0);
    cancelAnimationFrame(this.raf); this.raf = 0;   // a frame requested while the tab was hidden may never run
    this.kick(0.05);
  }
  setData(nodes, edges) {
    // A reload that changes nothing (the side graph is fetched again after every tool call) must not set the
    // picture moving: that would pull the nodes away from the pointer and undo the user's zoom.
    const sig = nodes.map(n => n.id + ':' + (n.how || '') + (n.looked ? '+' : '') + ':' + n.status + ':' + n.title).join('|') + '#' + edges.map(e => e.src + '>' + e.dst + ':' + e.rel).join('|');
    if (sig === this.sig) {
      for (const n of nodes) { const o = this.byId.get(n.id); if (o) Object.assign(o, n, {deg: o.deg, r: o.r}); }
      return;
    }
    this.sig = sig;
    const old = this.byId; this.byId = new Map();
    const ids = new Set(nodes.map(n => n.id));
    this.edges = edges.filter(e => ids.has(e.src) && ids.has(e.dst));
    const deg = new Map();
    this.adj = new Map();
    const link = (a, b) => { if (!this.adj.has(a)) this.adj.set(a, new Set()); this.adj.get(a).add(b); };
    for (const e of this.edges) { deg.set(e.src, (deg.get(e.src) || 0) + 1); deg.set(e.dst, (deg.get(e.dst) || 0) + 1); link(e.src, e.dst); link(e.dst, e.src); }
    let added = 0;
    this.nodes = nodes.map(n => {
      const o = old.get(n.id), d = deg.get(n.id) || 0;
      const m = Object.assign(o || {x: 0, y: 0, vx: 0, vy: 0, fresh: true}, n, {deg: d, r: (this.auto ? 7 : 5) + Math.min(d, 7) * 1.1});
      this.byId.set(n.id, m);
      return m;
    });
    for (const n of this.nodes) if (n.fresh) {   // new node: start next to a neighbour, or on a ring around the centre
      n.fresh = false; added++;
      const e = this.edges.find(e => (e.src === n.id && !this.byId.get(e.dst).fresh) || (e.dst === n.id && !this.byId.get(e.src).fresh));
      const nb = e && this.byId.get(e.src === n.id ? e.dst : e.src);
      const a = Math.random() * 6.283, rad = nb ? 40 : 60 + Math.sqrt(this.nodes.length) * 14 * Math.random();
      n.x = (nb ? nb.x : 0) + Math.cos(a) * rad; n.y = (nb ? nb.y : 0) + Math.sin(a) * rad;
    }
    this.free = false;
    this.kick(added ? Math.max(0.5, this.alpha) : 0.1);
  }
  pulse(id, who) { this.pulses.push({id, who, t: performance.now()}); this.kick(0.02); }
  light(ids) { this.lit = new Set(ids); for (const id of ids) this.pulse(id, 'lit'); this.kick(0.02); }
  kick(a) { this.alpha = Math.max(this.alpha, a); if (!this.raf) this.raf = requestAnimationFrame(() => this.frame()); }

  frame() {
    this.raf = 0;
    const now = performance.now();
    this.pulses = this.pulses.filter(p => now - p.t < 1600);   // before drawing: an expired pulse would draw at full strength
    if (this.hidden) return;   // not on screen: no physics, no drawing until resize() sees it again
    if (this.alpha > 0.004) this.tick();
    else this.fitting = false;
    // ease the view towards showing every node, but not while the pointer is over the picture: then the view holds
    // still, so what is under the pointer stays there (unless fit() was asked for)
    if (this.auto && !this.free && (!this.pointer || this.fitting) && this.nodes.length && this.w) {
      let x0 = 1e9, x1 = -1e9, y0 = 1e9, y1 = -1e9;
      for (const n of this.nodes) { x0 = Math.min(x0, n.x); x1 = Math.max(x1, n.x); y0 = Math.min(y0, n.y); y1 = Math.max(y1, n.y); }
      const z = Math.min(1.8, (this.w - 130) / Math.max(x1 - x0, 1), (this.h - 80) / Math.max(y1 - y0, 1));
      this.zoom += (z - this.zoom) * 0.15;
      this.pan.x += (-(x0 + x1) / 2 * this.zoom - this.pan.x) * 0.15; this.pan.y += (-(y0 + y1) / 2 * this.zoom - 6 - this.pan.y) * 0.15;
    }
    if (this.pointer && !this.drag) this.point(this.pointer);   // nodes moved: what is under the pointer may have changed
    this.draw();
    if (this.alpha > 0.004 || this.pulses.length) this.raf = requestAnimationFrame(() => this.frame());
  }
  tick() {
    const N = this.nodes, a = this.alpha, C = 300, cells = new Map(), key = (cx, cy) => (cx + 1e5) * 2e5 + (cy + 1e5);
    for (let i = 0; i < N.length; i++) {
      const p = N[i]; p.cx = Math.floor(p.x / C); p.cy = Math.floor(p.y / C);
      const k = key(p.cx, p.cy); let b = cells.get(k);
      if (!b) cells.set(k, b = []);
      b.push(i);
    }
    for (let i = 0; i < N.length; i++) {
      const p = N[i];
      for (let ox = -1; ox <= 1; ox++) for (let oy = -1; oy <= 1; oy++) {
        const b = cells.get(key(p.cx + ox, p.cy + oy));
        if (!b) continue;
        for (const j of b) {
          if (j <= i) continue;
          const q = N[j]; let dx = p.x - q.x, dy = p.y - q.y, d2 = dx * dx + dy * dy;
          if (d2 < 1) { dx = Math.random() - .5; dy = Math.random() - .5; d2 = 1; }
          if (d2 > 90000) continue;
          const f = 1400 / Math.max(d2, 250) * a;   // capped, so two nodes that start close are not thrown out of sight
          p.vx += dx * f; p.vy += dy * f; q.vx -= dx * f; q.vy -= dy * f;
        }
      }
      const pull = this.auto && N.length <= 14 ? 0.06 : 0.012;   // the small picture keeps loose nodes close together
      p.vx -= p.x * pull * a; p.vy -= p.y * pull * a;
    }
    for (const e of this.edges) {
      const p = this.byId.get(e.src), q = this.byId.get(e.dst);
      const dx = q.x - p.x, dy = q.y - p.y, d = Math.sqrt(dx * dx + dy * dy) || 1, f = (d - 78) / d * 0.12 * a;
      p.vx += dx * f; p.vy += dy * f; q.vx -= dx * f; q.vy -= dy * f;
    }
    for (const p of N) {
      if ((this.drag && this.drag.node === p) || p === this.hover) { p.vx = p.vy = 0; continue; }   // held, or pointed at: it stays put
      p.vx *= 0.82; p.vy *= 0.82; p.x += p.vx; p.y += p.vy;
    }
    this.alpha *= 0.985;
  }
  sprite(col) {
    let s = this.sprites.get(col);
    if (!s) {
      s = document.createElement('canvas'); s.width = s.height = 64;
      const x = s.getContext('2d'), gr = x.createRadialGradient(32, 32, 0, 32, 32, 32);
      x.fillStyle = col; x.fillRect(0, 0, 64, 64);
      gr.addColorStop(0, 'rgba(0,0,0,.7)'); gr.addColorStop(.35, 'rgba(0,0,0,.28)'); gr.addColorStop(1, 'rgba(0,0,0,0)');
      x.globalCompositeOperation = 'destination-in'; x.fillStyle = gr; x.fillRect(0, 0, 64, 64);
      this.sprites.set(col, s);
    }
    return s;
  }
  sx(x) { return this.w / 2 + this.pan.x + x * this.zoom; }
  sy(y) { return this.h / 2 + this.pan.y + y * this.zoom; }
  draw() {
    const g = this.g, c = this.col, z = this.zoom;
    g.clearRect(0, 0, this.w, this.h);
    // graph paper that moves and scales with the picture
    let step = 40 * z; while (step < 22) step *= 2; while (step > 88) step /= 2;
    const ox = ((this.w / 2 + this.pan.x) % step + step) % step, oy = ((this.h / 2 + this.pan.y) % step + step) % step;
    g.lineWidth = 1; g.strokeStyle = c.grid; g.globalAlpha = 0.7; g.beginPath();
    for (let x = ox; x < this.w; x += step) { g.moveTo(Math.round(x) + .5, 0); g.lineTo(Math.round(x) + .5, this.h); }
    for (let y = oy; y < this.h; y += step) { g.moveTo(0, Math.round(y) + .5); g.lineTo(this.w, Math.round(y) + .5); }
    g.stroke(); g.globalAlpha = 1;

    // the node under the pointer and its neighbours stand out; a search does the same for its matches
    const f = this.hover, near = f ? (this.adj.get(f.id) || new Set()) : null;
    const on = n => f ? (n === f || near.has(n.id)) : this.match ? this.match.has(n.id) : true;
    const dim = !!(f || this.match);
    g.lineWidth = 1; g.strokeStyle = c.base; g.globalAlpha = dim ? 0.16 : 0.6; g.beginPath();
    const hot = [];
    for (const e of this.edges) {
      if (f && (e.src === f.id || e.dst === f.id)) { hot.push(e); continue; }
      const p = this.byId.get(e.src), q = this.byId.get(e.dst);
      g.moveTo(this.sx(p.x), this.sy(p.y)); g.lineTo(this.sx(q.x), this.sy(q.y));
    }
    g.stroke(); g.globalAlpha = 1;
    for (const e of hot) {            // connections of the node in focus: direction and name
      const p = this.byId.get(e.src), q = this.byId.get(e.dst);
      const x1 = this.sx(p.x), y1 = this.sy(p.y), x2 = this.sx(q.x), y2 = this.sy(q.y), a = Math.atan2(y2 - y1, x2 - x1);
      const tx = x2 - Math.cos(a) * (q.r * Math.max(z, .6) + 3), ty = y2 - Math.sin(a) * (q.r * Math.max(z, .6) + 3);
      g.strokeStyle = g.fillStyle = c.accent; g.lineWidth = 1.5;
      g.beginPath(); g.moveTo(x1, y1); g.lineTo(tx, ty); g.stroke();
      g.beginPath(); g.moveTo(tx, ty); g.lineTo(tx - Math.cos(a - .4) * 8, ty - Math.sin(a - .4) * 8); g.lineTo(tx - Math.cos(a + .4) * 8, ty - Math.sin(a + .4) * 8); g.fill();
    }
    const now = performance.now();
    for (const p of this.pulses) {
      const n = this.byId.get(p.id); if (!n) continue;
      const k = (now - p.t) / 1600;
      g.beginPath(); g.arc(this.sx(n.x), this.sy(n.y), (n.r + 4 + k * 26) * Math.max(z, .7), 0, 6.283);
      g.strokeStyle = p.who === 'lit' ? c.text : (c[p.who] || c.agent); g.globalAlpha = (1 - k) * 0.8; g.lineWidth = 2; g.stroke();
    }
    g.globalAlpha = 1;
    const glow = this.glow && this.nodes.length < 400;
    for (const n of this.nodes) {
      const x = this.sx(n.x), y = this.sy(n.y), r = n.r * Math.max(z, .6);
      if (x < -30 || y < -30 || x > this.w + 30 || y > this.h + 30) continue;
      const col = n.status === 'active' ? c[n.how] || c[n.created_by] || c.agent : '';
      g.globalAlpha = on(n) ? 1 : 0.2;
      if (col && glow) { const R = r * 2.6 + 6; g.drawImage(this.sprite(col), x - R, y - R, R * 2, R * 2); }
      g.beginPath(); g.arc(x, y, r + 2, 0, 6.283); g.fillStyle = c.surface; g.fill();     // 2px surface ring
      g.beginPath(); g.arc(x, y, r, 0, 6.283);
      if (!col) { g.strokeStyle = c.base; g.lineWidth = 1.5; g.stroke(); }
      else { g.fillStyle = col; g.fill(); }
      if (n.looked) { g.beginPath(); g.arc(x, y, r + 3, 0, 6.283); g.strokeStyle = c.found; g.lineWidth = 2; g.stroke(); }  // in the context, and looked up again
      if (this.lit.has(n.id)) { g.beginPath(); g.arc(x, y, r + 4, 0, 6.283); g.strokeStyle = c.text; g.lineWidth = 2; g.stroke(); }
      if (n === f || (this.match && this.match.has(n.id))) { g.beginPath(); g.arc(x, y, r + 5, 0, 6.283); g.strokeStyle = c.accent; g.lineWidth = 1.5; g.setLineDash([3, 3]); g.stroke(); g.setLineDash([]); }
    }
    g.globalAlpha = 1;
    g.font = (this.auto ? '12px' : '11px') + ' system-ui, "Segoe UI", sans-serif'; g.textAlign = 'center'; g.textBaseline = 'top';
    const few = this.nodes.length <= 40;
    for (const n of this.nodes) {
      const strong = this.lit.has(n.id) || (dim && on(n));
      const show = strong || (!dim && ((this.auto && this.nodes.length <= 14) || ((few || n.deg >= 3) && z > (this.auto ? 0.4 : 0.75)) || z > 1.7));
      if (!show) continue;
      const max = this.auto ? 30 : 26, t = n.title.length > max ? n.title.slice(0, max - 1) + '…' : n.title;
      g.fillStyle = strong ? c.text : c.text2;
      const half = g.measureText(t).width / 2 + 4;   // keep the whole label inside the picture
      g.fillText(t, Math.min(Math.max(this.sx(n.x), half), Math.max(this.w - half, half)), this.sy(n.y) + n.r * Math.max(z, .6) + 5);
    }
    g.font = '10px ' + (c.mono || 'monospace'); g.textBaseline = 'middle';
    for (const e of hot) {            // the name of each connection, on a small plate so it stays readable
      const p = this.byId.get(e.src), q = this.byId.get(e.dst), t = e.rel || '';
      if (!t) continue;
      const o = p === f ? q : p, x1 = this.sx(f.x), y1 = this.sy(f.y), x2 = this.sx(o.x), y2 = this.sy(o.y);
      if (Math.hypot(x2 - x1, y2 - y1) < 70) continue;            // too short to carry a name without covering the nodes
      const x = x1 + (x2 - x1) * .62, y = y1 + (y2 - y1) * .62, w = g.measureText(t).width + 8;
      g.fillStyle = c.surface; g.fillRect(x - w / 2, y - 8, w, 16);
      g.strokeStyle = c.accent; g.lineWidth = 1; g.strokeRect(Math.round(x - w / 2) + .5, Math.round(y - 8) + .5, Math.round(w), 16);
      g.fillStyle = c.accent; g.fillText(t, x, y + .5);
    }
    const hud = this.nodes.length ? 'n=' + this.nodes.length + '  e=' + this.edges.length + '  ×' + z.toFixed(2) +
      (f ? '  │  #' + f.id + '  ' + (f.deg || 0) + (f.deg === 1 ? ' link' : ' links') : this.match ? '  │  ' + this.match.size + ' found' : '') : '';
    if (hud !== this.hudText) { this.hudText = hud; this.hud.textContent = hud; this.hud.style.display = hud ? '' : 'none'; }
  }
  at(ev) {
    const r = this.c.getBoundingClientRect(), mx = ev.clientX - r.left, my = ev.clientY - r.top;
    let best = null, bd = 1e9;
    for (const n of this.nodes) {
      const dx = this.sx(n.x) - mx, dy = this.sy(n.y) - my, d = dx * dx + dy * dy;
      if (d < bd) { bd = d; best = n; }
    }
    return best && Math.sqrt(bd) <= Math.max(14, best.r * this.zoom + 8) ? best : null;   // generous hit target
  }
  bind() {
    const c = this.c;
    c.addEventListener('pointerdown', ev => {
      const n = this.at(ev) || this.hover;   // the node that was lit up under the pointer counts, even if it just slid a little
      this.drag = {node: n, x: ev.clientX, y: ev.clientY, moved: false};
      c.setPointerCapture(ev.pointerId); c.style.cursor = 'grabbing';
    });
    c.addEventListener('pointermove', ev => {
      if (this.drag) {
        const dx = ev.clientX - this.drag.x, dy = ev.clientY - this.drag.y;
        if (Math.abs(dx) + Math.abs(dy) > 3) this.drag.moved = true;
        this.drag.x = ev.clientX; this.drag.y = ev.clientY;
        if (this.drag.node) { this.drag.node.x += dx / this.zoom; this.drag.node.y += dy / this.zoom; this.kick(0.25); }
        else { this.pan.x += dx; this.pan.y += dy; this.free = true; this.kick(0.01); }
        this.tip.style.display = 'none';
        return;
      }
      this.pointer = {clientX: ev.clientX, clientY: ev.clientY};
      this.point(this.pointer);
    });
    c.addEventListener('pointerup', () => {
      const d = this.drag; this.drag = null; c.style.cursor = 'grab';
      if (d && !d.moved && d.node && this.onClick) this.onClick(d.node.id);
    });
    c.addEventListener('dblclick', ev => { if (!this.at(ev)) this.fit(); });
    c.addEventListener('pointerleave', () => { this.pointer = null; this.hover = null; this.tip.style.display = 'none'; this.kick(0.01); });
    c.addEventListener('wheel', ev => {
      ev.preventDefault();
      const r = c.getBoundingClientRect(), mx = ev.clientX - r.left - this.w / 2, my = ev.clientY - r.top - this.h / 2;
      const k = ev.deltaY < 0 ? 1.12 : 1 / 1.12, z = Math.min(4, Math.max(0.25, this.zoom * k));
      this.pan.x = mx - (mx - this.pan.x) * z / this.zoom; this.pan.y = my - (my - this.pan.y) * z / this.zoom;
      this.zoom = z; this.free = true; this.kick(0.01);
    }, {passive: false});
  }
  // point finds the node under the pointer, lights it and shows its card
  point(ev) {
    const n = this.at(ev), moved = n !== this.hover;
    if (moved) { this.hover = n; this.kick(0.01); }
    this.c.style.cursor = n ? 'pointer' : 'grab';
    if (!n) { this.tip.style.display = 'none'; return; }
    if (moved || this.tip.style.display === 'none') {
      this.tip.replaceChildren();
      const b = document.createElement('b'); b.textContent = n.title;
      const s = document.createElement('span');
      s.textContent = '#' + n.id + ' · ' + n.kind + ' · written by ' + (n.created_by === 'user' ? 'you' : n.created_by) + (n.status !== 'active' ? ' · superseded' : '') + (n.body ? ' — ' + n.body : '');
      this.tip.append(b, s);
      this.tip.style.display = 'block';
    }
    this.tip.style.left = Math.min(ev.clientX + 14, innerWidth - 310) + 'px'; this.tip.style.top = ev.clientY + 14 + 'px';
  }
  fit() { this.pan = {x: 0, y: 0}; this.zoom = 1; this.free = false; this.fitting = true; this.kick(0.3); }
  zoomBy(k) {
    const z = Math.min(4, Math.max(0.25, this.zoom * k));
    this.pan.x *= z / this.zoom; this.pan.y *= z / this.zoom; this.zoom = z; this.free = true; this.kick(0.01);
  }
  // find marks the memories whose title contains the text (or whose number is #n) and moves the view onto them.
  find(q) {
    q = (q || '').trim().toLowerCase();
    if (!q) { this.match = null; this.free = false; this.kick(0.05); return null; }
    const hits = this.nodes.filter(n => n.title.toLowerCase().includes(q) || '#' + n.id === q || String(n.id) === q);
    this.match = new Set(hits.map(n => n.id));
    if (hits.length) {
      let x0 = 1e9, x1 = -1e9, y0 = 1e9, y1 = -1e9;
      for (const n of hits) { x0 = Math.min(x0, n.x); x1 = Math.max(x1, n.x); y0 = Math.min(y0, n.y); y1 = Math.max(y1, n.y); }
      this.zoom = Math.min(1.8, (this.w - 200) / Math.max(x1 - x0, 1), (this.h - 140) / Math.max(y1 - y0, 1));
      this.pan = {x: -(x0 + x1) / 2 * this.zoom, y: -(y0 + y1) / 2 * this.zoom}; this.free = true;
    }
    this.kick(0.02);
    return hits.length;
  }
}
