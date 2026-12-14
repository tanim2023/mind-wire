// ---- tiny safe markdown: everything is HTML-escaped first, then a few patterns are turned into tags ----
function esc(s) { return s.replace(/&/g, '&amp;').replace(/</g, '&lt;').replace(/>/g, '&gt;').replace(/"/g, '&quot;'); }
function md(src) {
  if (!src) return '';
  const blocks = [];
  let s = esc(src).replace(/```[\w-]*\n?([\s\S]*?)(?:```|$)/g, (m, c) => { blocks.push('<pre><code>' + c.replace(/\n$/, '') + '</code></pre>'); return '\n\u0000' + (blocks.length - 1) + '\u0000\n'; });
  s = s.replace(/`([^`\n]+)`/g, '<code>$1</code>')
       .replace(/\*\*([^\n]+?)\*\*/g, '<b>$1</b>')
       .replace(/(^|[\s(])\*([^*\s][^*\n]*)\*(?=[\s).,!?:;]|$)/gm, '$1<i>$2</i>')
       .replace(/\[([^\]\n]+)\]\((https?:\/\/[^\s)]+)\)/g, '<a href="$2" target="_blank" rel="noopener noreferrer">$1</a>');
  const out = []; let para = [], list = null, table = null;
  const flush = () => {
    if (para.length) { out.push('<p>' + para.join('<br>') + '</p>'); para = []; }
    if (list) { out.push('<' + list.t + '>' + list.items.map(i => '<li>' + i + '</li>').join('') + '</' + list.t + '>'); list = null; }
    if (table) { out.push('<table>' + table.map((r, i) => '<tr>' + r.map(c => (i ? '<td>' : '<th>') + c + (i ? '</td>' : '</th>')).join('') + '</tr>').join('') + '</table>'); table = null; }
  };
  for (const line of s.split('\n')) {
    let m;
    if ((m = line.match(/^\u0000(\d+)\u0000$/))) { flush(); out.push(blocks[+m[1]]); }
    else if (/^\s*(-{3,}|\*{3,})\s*$/.test(line)) { flush(); out.push('<hr>'); }
    else if ((m = line.match(/^\s*#{1,6}\s+(.*)$/))) { flush(); out.push('<h3>' + m[1] + '</h3>'); }
    else if ((m = line.match(/^\s*[-*•]\s+(.*)$/))) { if (!list || list.t !== 'ul') { flush(); list = {t: 'ul', items: []}; } list.items.push(m[1]); }
    else if ((m = line.match(/^\s*\d+[.)]\s+(.*)$/))) { if (!list || list.t !== 'ol') { flush(); list = {t: 'ol', items: []}; } list.items.push(m[1]); }
    else if (/^\s*\|.*\|\s*$/.test(line)) {
      if (!table) { flush(); table = []; }
      if (!/^[\s|:-]+$/.test(line)) table.push(line.trim().replace(/^\||\|$/g, '').split('|').map(c => c.trim()));
    }
    else if (!line.trim()) flush();
    else { if (list || table) flush(); para.push(line); }
  }
  flush();
  return out.join('');
}

// JSON with colours. Every piece is HTML-escaped, so the result is safe to insert.
function hl(src) {
  return (src || '').replace(/("(?:\\.|[^"\\])*")(\s*:)?|\b(true|false|null)\b|-?\d+(?:\.\d+)?(?:[eE][+-]?\d+)?|[^"\dtfn-]+|[\s\S]/g, (m, str, colon, kw) =>
    str ? '<span class="' + (colon ? 'jk' : 'js') + '">' + esc(str) + '</span>' + (colon || '')
      : kw ? '<span class="jb">' + m + '</span>' : /^-?\d/.test(m) ? '<span class="jn">' + m + '</span>' : esc(m));
}

let G = null;            // the graphs live outside Alpine so they are not wrapped in a reactive proxy
let M = null;            // the small graph beside the chat: one answer's memories
let sideTimer = 0, rawTimer = 0;
let graphTimer = 0;
let palTimer = 0;
let W = null;            // the graph in the mind-wire window
let mwES = null, mwCloseTimer = 0, mwGraphTimer = 0, mwEnded = 0, mwQuiet = false, mwHow = new Map();

function app() {
  return {
    tab: 'Chat', memView: 'graph', actView: 'overview', health: null, chat: [], hist: {more: false, first: 0, busy: false}, draft: '', busy: 0, graphCount: 0, activity: [], mw: {active: false, text: ''},
    stats: null, period: 'today', runs: [], run: null, runFilter: '', mem: [], memQ: '', node: null,
    pending: [], uploading: false, recording: false, dragging: false,
    settings: null, saved: '', saving: false, setup: null, savedSetup: '', savedEmbed: '', schedules: [], sched: {title: '', prompt: '', run_at: '', repeat_minutes: 0, times: '', until: ''}, backups: null, backingUp: false,
    theme: localStorage.getItem('theme') || '',
    fresh: false, showSide: localStorage.getItem('side') !== '0' && innerWidth > 1100, side: {run: 0, nodes: [], edges: []},
    raw: null, rawId: 0, rawRuns: [], rawMode: 'text',
    mwv: {open: false, run: 0, live: false, title: '', nodes: [], chat: [], runs: [], items: [], graphN: 0, summary: '', stats: '', status: '', closing: false},
    mwAuto: localStorage.getItem('mwauto') !== '0',
    pal: {open: false, q: '', i: 0, mem: [], busy: false}, gq: '', gfound: null, tgTok: '', tgChat: '', tgBusy: false, tgMsg: '', prompts: null, promptsSaved: '',
    auth: {password_set: false, from_config: false}, pw: {current: '', next: '', again: '', msg: '', err: ''},
    get P() { return this.stats[this.period]; },
    get T() { return this.stats.today; },

    // ---------- helpers ----------
    async api(url, body) {
      const r = await fetch(url, body ? {method: 'POST', headers: {'Content-Type': 'application/json'}, body: JSON.stringify(body)} : undefined);
      if (r.status === 401) { location.href = '/login.html'; throw new Error('signed out'); }
      if (!r.ok) { const t = await r.text(); alert(t); throw new Error(t); }
      return r.json();
    },
    md,
    num(n) { return (n || 0).toLocaleString(); },
    dur(ms) { ms = ms || 0; return ms < 1000 ? ms + ' ms' : ms < 60000 ? (ms / 1000).toFixed(1) + ' s' : Math.floor(ms / 60000) + ' m ' + Math.round(ms % 60000 / 1000) + ' s'; },
    pct(a, b) { return b ? (100 * a / b).toFixed(1) + '%' : '–'; },
    when(t) { if (!t) return ''; const d = new Date(t); return isNaN(d) ? t : d.toLocaleString([], {dateStyle: 'medium', timeStyle: 'short'}); },
    clock(t) { const d = t ? new Date(t) : new Date(); return d.toLocaleTimeString([], {hour: '2-digit', minute: '2-digit'}); },
    size(b) { return b > 1e6 ? (b / 1e6).toFixed(1) + ' MB' : Math.ceil(b / 1e3) + ' KB'; },
    repeatText(m) { return !m ? 'once' : m % 10080 === 0 ? 'every ' + (m / 10080 === 1 ? 'week' : m / 10080 + ' weeks') : m % 1440 === 0 ? 'every ' + (m / 1440 === 1 ? 'day' : m / 1440 + ' days') : m % 60 === 0 ? 'every ' + (m / 60 === 1 ? 'hour' : m / 60 + ' hours') : 'every ' + m + ' min'; },
    limits(s) { return (s.max_runs ? ' · ' + s.fired + ' of ' + s.max_runs + ' done' : '') + (s.until ? ' · until ' + this.when(s.until) : ''); },
    statLine(d) { return this.dur(d.duration_ms) + ' · ' + this.num((d.prompt_tokens || 0) + (d.completion_tokens || 0)) + ' tokens' + (d.cost ? ' · ' + this.money(d.cost) : '') + ' · ' + (d.tool_calls || 0) + ' tool calls'; },
    money(c) { c = c || 0; return !c ? '–' : '$' + (c >= 100 ? c.toFixed(0) : c >= 1 ? c.toFixed(2) : c >= 0.01 ? c.toFixed(3) : c.toFixed(4)); },
    setTheme() {
      const dark = this.theme ? this.theme === 'dark' : matchMedia('(prefers-color-scheme: dark)').matches;
      this.theme = dark ? 'light' : 'dark';
      localStorage.setItem('theme', this.theme);
      document.documentElement.dataset.theme = this.theme;
      if (G) G.theme();
      if (M) M.theme();
      if (W) W.theme();
      if (this.tab === 'Activity' && this.actView === 'overview') this.drawCharts();
    },
    act(who, text) {
      this.activity.unshift({k: Date.now() + Math.random(), t: new Date().toLocaleTimeString([], {hour12: false}), who, text});
      if (this.activity.length > 120) this.activity.pop();
    },
    tidy(text, channel) { text = (text || '').replace(/\n*\[Attached files, saved in the workspace:[\s\S]*\]\s*$/, ''); return channel === 'schedule' ? text.replace(/^\[(?:Scheduled task|Reminder) #\d+ "(.*?)" is due now[^\]]*\]\n/, '⏰ $1\n') : text; },
    scroll() { this.$nextTick(() => { const f = this.$refs.feed; if (f) f.scrollTop = f.scrollHeight; }); },

    // ---------- start ----------
    async init() {
      if (this.theme) document.documentElement.dataset.theme = this.theme;
      G = new MindGraph(this.$refs.canvas, id => this.openNode(id), true);
      M = new MindGraph(this.$refs.mcanvas, id => this.openNode(id), true);
      W = new MindGraph(this.$refs.wcanvas, id => this.openNode(id), true);
      this.loadGraph();
      const hist = await this.api('/api/history'), h = hist.messages;
      this.fresh = hist.fresh;
      this.chat = this.histRows(hist);
      this.hist = {more: hist.more, first: h.length ? h[0].id : 0, busy: false};
      this.scroll(); setTimeout(() => this.scroll(), 80);
      this.listen();
      this.loadSetup();
      this.api('/api/auth').then(a => this.auth = a);
      const last = h.filter(m => m.role === 'assistant').pop();
      if (last) this.loadSide(last.run_id);
      this.api('/api/mindwire').then(d => { if (d.running && !this.mwv.run) { this.mw = {active: true, text: d.batch ? d.batch.title : ''}; this.mwStart(d.run, this.mw.text); } }).catch(() => {});
    },

    // ---------- history: the newest 10 messages are shown; 10 older ones load each time the top is reached ----------
    histRows(hist) {
      const filesOf = m => hist.files.filter(f => f.run_id === m.run_id && f.direction === (m.role === 'user' ? 'in' : 'out'));
      return hist.messages.map(m => ({files: filesOf(m), key: 'm' + m.id, role: m.role, content: m.role === 'user' ? this.tidy(m.content, m.channel) : m.content, channel: m.channel, run_id: m.run_id, at: m.created_at,
        pending: false, thinking: '', steps: [], ctx: [], stats: m.role === 'assistant' ? this.statLine(m) : ''}));
    },
    async loadOlder() {
      if (!this.hist.more || this.hist.busy || !this.hist.first) return;
      this.hist.busy = true;
      try {
        const hist = await this.api('/api/history?before=' + this.hist.first);
        const f = this.$refs.feed, was = f.scrollHeight, top = f.scrollTop;
        this.chat.unshift(...this.histRows(hist));
        this.hist.more = hist.more;
        if (hist.messages.length) this.hist.first = hist.messages[0].id;
        this.$nextTick(() => { f.scrollTop = top + f.scrollHeight - was; });   // keep the message the user was reading in place
      } finally { this.hist.busy = false; }
    },
    feedScroll(e) { if (e.target.scrollTop < 80) this.loadOlder(); },

    // ---------- conversation: clear the window, or start without the last exchange ----------
    async clearChat() { await this.api('/api/conversation', {action: 'clear'}); this.chat = []; this.hist = {more: false, first: 0, busy: false}; },
    async newChat() {
      await this.api('/api/conversation', {action: 'new'});
      this.chat = []; this.hist = {more: false, first: 0, busy: false}; this.fresh = true; this.side = {run: 0, nodes: [], edges: []}; M.setData([], []);
      this.$nextTick(() => this.$refs.draft.focus());
    },
    grow(t) { t.style.height = 'auto'; t.style.height = Math.min(t.scrollHeight, 200) + 'px'; },

    // ---------- the memories of one answer ----------
    howText(h) { return {recalled: 'in the starting context', skill: 'skill in the starting context', found: 'looked up', updated: 'updated', added: 'newly added'}[h] || h; },
    async loadSide(runId) {
      if (!runId) return;
      const d = await this.api('/api/run/' + runId + '/memory');
      d.nodes.forEach(n => { if (n.how === 'recalled' && n.kind === 'skill') n.how = 'skill'; });
      const known = new Set(this.side.run === runId ? this.side.nodes.map(n => n.id) : d.nodes.map(n => n.id));
      this.side = {run: runId, nodes: d.nodes, edges: d.edges};
      M.setData(d.nodes.map(n => ({...n})), d.edges);
      d.nodes.filter(n => !known.has(n.id)).forEach(n => M.pulse(n.id, n.how));
    },
    sideSoon(runId) { clearTimeout(sideTimer); sideTimer = setTimeout(() => this.loadSide(runId), 300); },
    toggleSide() { this.showSide = !this.showSide; localStorage.setItem('side', this.showSide ? '1' : '0'); if (this.showSide) this.$nextTick(() => { M.resize(); M.fit(); }); },
    showMemory(runId) { if (!this.showSide) this.toggleSide(); this.loadSide(runId); },

    // ---------- raw: the exact request and everything that came back ----------
    hl,
    async copy(text, btn) {
      try { await navigator.clipboard.writeText(text); } catch (e) { return alert('Copying is not allowed by the browser here.'); }
      if (btn) { btn.classList.add('copied'); setTimeout(() => btn.classList.remove('copied'), 1200); }
    },
    async openRaw(id, keepList) {
      this.tab = 'Raw';
      if (!keepList || !this.rawRuns.length) this.rawRuns = await this.api('/api/runs?channel=');
      if (!id && this.rawRuns.length) id = (this.rawRuns.find(r => r.channel !== 'mindwire') || this.rawRuns[0]).id;
      if (!id) return;
      this.rawId = id;
      this.raw = await this.api('/api/run/' + id + '/raw');
    },
    rawSoon(id) { clearTimeout(rawTimer); rawTimer = setTimeout(() => this.openRaw(id), 500); },
    rawHas(d) { const i = this.rawRuns.findIndex(r => r.id === this.rawId); return i >= 0 && !!this.rawRuns[i - d]; },
    rawStep(d) { const i = this.rawRuns.findIndex(r => r.id === this.rawId); if (this.rawRuns[i - d]) this.openRaw(this.rawRuns[i - d].id, true); },
    rawTools() { return (this.raw && this.raw.request && this.raw.request.tools) || []; },
    rawBlocks() {
      const out = [], r = this.raw;
      if (!r) return out;
      const size = s => this.num((s || '').length) + ' characters';
      const first = r.request ? r.request.messages : [{role: 'user', content: r.run.prompt}];
      first.forEach((m, i) => {
        const last = i === first.length - 1;
        out.push({key: 'q' + i, role: m.role, cls: m.role, obj: m, text: m.content, thinking: '', calls: [], open: m.role !== 'system' || first.length === 1,
          label: m.role === 'system' ? 'System message, built fresh for this prompt' : last ? 'The prompt' : 'From the last exchange', meta: size(m.content)});
      });
      for (const s of r.steps) {
        if (s.role === 'assistant') {
          let calls = [];
          try { calls = s.tool_calls ? JSON.parse(s.tool_calls) : []; } catch (e) {}
          const obj = {role: 'assistant', content: s.content};
          if (s.thinking) obj.reasoning = s.thinking;
          if (calls.length) obj.tool_calls = calls;
          out.push({key: 's' + s.id, role: 'assistant', cls: 'assistant', obj, text: s.content, thinking: s.thinking, open: true,
            calls: calls.map(c => { let a = c.function.arguments; try { a = JSON.stringify(JSON.parse(a), null, 2); } catch (e) {} return {name: c.function.name, id: c.id, args: a}; }),
            label: s.is_final ? 'Final answer' : 'Model turn' + (calls.length ? ' · calls ' + calls.map(c => c.function.name).join(', ') : ''),
            meta: this.num(s.prompt_tokens) + ' tokens in · ' + this.num(s.completion_tokens) + ' out · ' + this.dur(s.duration_ms)});
        } else if (s.role === 'tool') {
          out.push({key: 's' + s.id, role: 'tool', cls: 'tool' + (s.ok ? '' : ' fail'), obj: {role: 'tool', tool_call_id: s.tool_call_id, name: s.tool_name, content: s.content},
            text: s.content, thinking: '', calls: [], open: s.content.length < 3000,
            label: 'Result of ' + s.tool_name + (s.ok ? '' : ' · failed'), meta: size(s.content) + ' · ' + this.dur(s.duration_ms)});
        } else {
          out.push({key: 's' + s.id, role: 'user', cls: 'note', obj: {role: 'user', content: s.content}, text: s.content, thinking: '', calls: [], open: true,
            label: 'Added by the agent loop', meta: size(s.content)});
        }
      }
      return out;
    },
    rawAll() {
      const r = this.raw, blocks = this.rawBlocks().map(b => b.obj);
      return r && r.request ? {...r.request, messages: blocks} : {messages: blocks};
    },
    async loadGraph() {
      const g = await this.api('/api/graph');
      this.graphCount = g.nodes.length;
      G.setData(g.nodes, g.edges);
    },
    graphSoon(fn) {            // many memory events arrive together: reload the graph once, then run the pulses
      this._after = (this._after || []).concat(fn ? [fn] : []);
      clearTimeout(graphTimer);
      graphTimer = setTimeout(async () => { const fns = this._after; this._after = []; await this.loadGraph(); fns.forEach(f => f()); }, 250);
    },
    fit() { G.fit(); },

    // ---------- live feed of everything the agent and mind-wire do ----------
    listen() {
      const es = new EventSource('/api/events');
      es.onmessage = ev => {
        const e = JSON.parse(ev.data), mwr = e.channel === 'mindwire', who = mwr ? 'mindwire' : 'agent';
        switch (e.type) {
          case 'node':
            this.act(e.by, (e.by === 'user' ? 'you' : e.by) + ' ' + e.action + ' #' + e.id + ' ' + e.title);
            this.graphSoon(() => G.pulse(e.id, e.by));
            if (e.by === 'mindwire' && this.mwv.live) this.mwGraphSoon();
            if (this.tab === 'Memory') this.loadMem();
            break;
          case 'edge':
            this.act(e.by, (e.by === 'user' ? 'you' : e.by) + ' linked #' + e.src + ' → #' + e.dst + ' (' + e.rel + ')');
            this.graphSoon(() => { G.pulse(e.src, e.by); G.pulse(e.dst, e.by); });
            if (this.mwv.live) this.mwGraphSoon();
            break;
          case 'run_start':
            if (mwr) { this.mw = {active: true, text: e.prompt.split('\n')[0]}; this.act('mindwire', 'mind-wire woke up: ' + this.mw.text); this.mwStart(e.run, this.mw.text); }
            else if (e.channel !== 'web') {       // a prompt from Telegram, the API or a scheduled task: show it live
              this.chat.push({key: 'u' + e.run, role: 'user', content: this.tidy(e.prompt, e.channel), channel: e.channel, at: e.at, steps: [], ctx: [], files: e.files || []});
              this.follow(this.addPending(e.run, e.channel), e.run, this.chat[this.chat.length - 1]);
              this.scroll();
            }
            break;
          case 'context':
            if (!mwr) { G.light((e.nodes || []).map(n => n.id)); this.act('agent', 'recalled ' + (e.nodes || []).length + ' memories for the new prompt'); this.sideSoon(e.run); }
            if (this.tab === 'Raw' && !mwr) this.rawSoon(e.run);
            break;
          case 'tool_end':
            if (!mwr && e.run === this.side.run) this.sideSoon(e.run);
            if (this.tab === 'Raw' && e.run === this.rawId) this.rawSoon(e.run);
            this.act(who, (mwr ? 'mind-wire ' : '') + e.name + (e.ok ? ' ✓ ' : ' ✗ failed ') + this.dur(e.ms));
            break;
          case 'done':
            if (mwr) { this.mw = {active: false, text: ''}; this.act('mindwire', 'mind-wire: ' + (e.answer || '').slice(0, 220)); }
            else { this.act('agent', 'answered in ' + this.dur(e.duration_ms) + ' · ' + this.num(e.context_tokens) + ' context tokens'); if (e.run === this.side.run) this.sideSoon(e.run); }
            if (this.tab === 'Raw' && e.run === this.rawId) this.rawSoon(e.run);
            break;
          case 'reembed':
            if (this.setup) this.setup.reembed = {running: e.running, done: e.done, total: e.total, error: e.error};
            if (!e.running) this.act('agent', e.error ? 're-embedding stopped: ' + e.error : 're-embedded ' + e.total + ' memories and tools');
            break;
          case 'review':
            if (this.tab === 'Memory') this.loadMem();
            break;
          case 'schedule':
            if (this.tab === 'Tasks') this.loadSchedules();
            break;
        }
      };
    },

    // ---------- sign-in ----------
    async signOut() { await this.api('/api/logout', {}); location.href = '/login.html'; },
    async savePassword(remove) {
      if (remove && !confirm('Remove the password? Anyone who can reach this page will be able to use the agent.')) return;
      this.pw.msg = this.pw.err = '';
      const r = await fetch('/api/password', {method: 'POST', headers: {'Content-Type': 'application/json'}, body: JSON.stringify({current: this.pw.current, new: remove ? '' : this.pw.next})});
      if (!r.ok) { this.pw.err = (await r.text()).trim(); return; }
      this.pw = {current: '', next: '', again: '', msg: remove ? 'Password removed.' : 'Password saved.', err: ''};
      this.auth = await this.api('/api/auth');
      setTimeout(() => this.pw.msg = '', 3000);
    },

    // ---------- search and commands (Ctrl K) ----------
    onKey(e) {
      const typing = /^(INPUT|TEXTAREA|SELECT)$/.test((e.target.tagName || ''));
      if ((e.ctrlKey || e.metaKey) && e.key.toLowerCase() === 'k') { e.preventDefault(); this.pal.open ? this.pal.open = false : this.palOpen(); }
      else if (e.key === '/' && !typing && !this.pal.open) { e.preventDefault(); this.go('Chat'); this.$nextTick(() => this.$refs.draft.focus()); }
    },
    palOpen() { this.pal = {open: true, q: '', i: 0, mem: [], busy: false}; this.$nextTick(() => this.$refs.palq.focus()); },
    palItems() {
      const q = this.pal.q.trim().toLowerCase(), go = (t, fn) => () => { this.go(t); if (fn) fn(); };
      const acts = [
        ['Go to', 'Chat', go('Chat')], ['Go to', 'Tasks and reminders', go('Tasks')], ['Go to', 'Memory list', go('Memory', () => this.setMem('list'))],
        ['Go to', 'Memory graph', go('Memory', () => this.setMem('graph'))], ['Go to', 'Activity overview', go('Activity', () => this.setAct('overview'))],
        ['Go to', 'Runs', go('Activity', () => this.setAct('runs'))], ['Go to', 'Live activity', go('Activity', () => this.setAct('live'))],
        ['Go to', 'Raw request of the last run', go('Raw')], ['Go to', 'Settings, providers and models', go('Settings')],
        ['Action', 'New conversation', go('Chat', () => this.newChat())], ['Action', 'New memory', () => this.newNode()],
        ['Action', 'Watch mind-wire', () => this.mwShow()], ['Action', 'Show or hide the memory panel', go('Chat', () => this.toggleSide())],
        ['Action', 'Switch light / dark', () => this.setTheme()],
      ];
      if (this.auth.password_set) acts.push(['Action', 'Sign out', () => this.signOut()]);
      return acts.filter(a => !q || a[1].toLowerCase().includes(q)).map(a => ({k: a[1], kind: a[0], label: a[1], run: a[2]}))
        .concat(this.pal.mem.map(n => ({k: 'n' + n.id, kind: n.kind, label: '#' + n.id + '  ' + n.title, run: () => this.openNode(n.id)})));
    },
    palSearch() {
      this.pal.i = 0;
      clearTimeout(palTimer);
      const q = this.pal.q.trim();
      if (q.length < 2) { this.pal.mem = []; this.pal.busy = false; return; }
      this.pal.busy = true;
      palTimer = setTimeout(async () => {
        try { const r = await this.api('/api/memory?q=' + encodeURIComponent(q)); if (this.pal.q.trim() === q) this.pal.mem = r.slice(0, 8); } catch (e) {}
        if (this.pal.q.trim() === q) this.pal.busy = false;
      }, 220);
    },
    palMove(d) {
      const n = this.palItems().length;
      if (!n) return;
      this.pal.i = (this.pal.i + d + n) % n;
      this.$nextTick(() => { const el = this.$refs.pallist.querySelector('.it.on'); if (el) el.scrollIntoView({block: 'nearest'}); });
    },
    palRun(i) { const it = this.palItems()[i === undefined ? this.pal.i : i]; if (!it) return; this.pal.open = false; it.run(); },
    graphFind(q) { return G.find(q); },

    // ---------- mind-wire live window ----------
    // It opens by itself when mind-wire wakes up and closes a moment after it is done. Closing it never stops mind-wire.
    mwSaveAuto() { localStorage.setItem('mwauto', this.mwAuto ? '1' : '0'); },
    mwBlank(run, title, live) { return {open: this.mwv.open, run, live, title: title || '', nodes: [], chat: [], runs: [], items: [], graphN: 0, summary: '', stats: '', status: '', closing: false}; },
    mwFeedDown(force) {
      const f = this.$refs.mwfeed;
      if (f && (force || f.scrollHeight - f.scrollTop - f.clientHeight < 160)) this.$nextTick(() => f.scrollTop = f.scrollHeight);
    },
    mwStart(run, title) {
      if (this.mwv.run === run && this.mwv.live) return;
      clearTimeout(mwCloseTimer);
      if (mwES) mwES.close();
      const chained = Date.now() - mwEnded < 90000;          // the next batch of the same wake-up
      if (!chained) mwQuiet = false;                          // a window the user closed stays closed for the batches that follow
      this.mwv = this.mwBlank(run, title, true);
      if (this.mwAuto && !mwQuiet) this.mwv.open = true;
      mwHow = new Map(); W.setData([], []);
      const v = this.mwv, es = mwES = new EventSource('/api/run/' + run + '/events');
      let turn = null, k = 0;
      const piece = (field, text) => {
        if (!turn) { v.items.push({k: ++k, type: 'turn', thinking: '', text: ''}); turn = v.items[v.items.length - 1]; }
        turn[field] += text;
      };
      es.onmessage = ev => {
        const e = JSON.parse(ev.data);
        if (this.mwv.run !== run) return es.close();
        switch (e.type) {
          case 'batch': v.title = e.title; v.nodes = e.nodes; v.chat = e.chat; v.runs = e.runs; this.mwGraph(); break;
          case 'step': turn = null; break;
          case 'thinking': piece('thinking', e.text); break;
          case 'delta': piece('text', e.text); break;
          case 'tool_start': turn = null; v.items.push({k: ++k, type: 'tool', name: e.name, args: this.mwArgs(e.args), state: 'run', ms: 0, preview: ''}); break;
          case 'tool_end': { const s = v.items.findLast(i => i.type === 'tool' && i.state === 'run'); if (s) { s.name = e.name; s.state = e.ok ? 'ok' : 'bad'; s.ms = e.ms; s.preview = e.preview || ''; } this.mwGraphSoon(); break; }
          case 'done':
            es.close(); v.live = false; v.status = e.status || 'done'; v.stats = this.statLine(e) + (e.mem_writes ? ' · ' + e.mem_writes + ' memory writes' : '');
            if (e.answer) { v.summary = e.answer; const last = v.items[v.items.length - 1]; if (last && last.type === 'turn' && !last.thinking) v.items.pop(); else if (last && last.type === 'turn') last.text = ''; }
            mwEnded = Date.now(); this.mwGraph();
            if (v.open && this.mwAuto) { v.closing = true; mwCloseTimer = setTimeout(() => { if (this.mwv.run === run && this.mwv.closing) this.mwClose(); }, 7000); }
            break;
        }
        this.mwFeedDown();
      };
      es.onerror = () => { if (this.mwv.run === run && v.live) { es.close(); v.live = false; v.status = 'connection lost'; mwEnded = Date.now(); } };
    },
    mwArgs(a) { try { return JSON.stringify(JSON.parse(a), null, 1); } catch (e) { return a || ''; } },
    async mwGraph() {
      const run = this.mwv.run;
      if (!run) return;
      const d = await this.api('/api/run/' + run + '/memory');
      if (this.mwv.run !== run) return;
      this.mwv.graphN = d.nodes.length;
      W.setData(d.nodes.map(n => ({...n})), d.edges);
      for (const n of d.nodes) { if (mwHow.get(n.id) !== n.how) W.pulse(n.id, n.how === 'recalled' ? 'lit' : n.how); mwHow.set(n.id, n.how); }
    },
    mwGraphSoon() { clearTimeout(mwGraphTimer); mwGraphTimer = setTimeout(() => this.mwGraph(), 300); },
    mwKeep() { clearTimeout(mwCloseTimer); this.mwv.closing = false; },
    mwClose(byUser) { clearTimeout(mwCloseTimer); this.mwv.closing = false; this.mwv.open = false; if (byUser && this.mwv.live) mwQuiet = true; },
    async mwShow() {
      mwQuiet = false; this.mwKeep();
      this.mwv.open = true;
      this.$nextTick(() => { W.resize(); W.fit(); this.mwFeedDown(true); });
      if (this.mwv.run) return;
      const d = await this.api('/api/mindwire');        // nothing seen in this page yet: show the last wake-up
      if (!d.run || this.mwv.run) return;
      if (d.running) return this.mwStart(d.run, d.batch ? d.batch.title : '');
      const r = await this.api('/api/run/' + d.run + '/raw'), b = d.batch || {};
      if (this.mwv.run) return;
      const v = this.mwv = {...this.mwBlank(d.run, (r.run.prompt || '').split('\n')[0], false), open: true};
      v.nodes = b.nodes || []; v.chat = b.chat || []; v.runs = b.runs || [];
      v.status = r.run.status; v.summary = r.run.answer || r.run.error || ''; v.stats = this.statLine(r.run) + ' · ' + this.when(r.run.started_at);
      let k = 0;
      for (const s of r.steps) {
        if (s.role === 'assistant' && !s.is_final && (s.thinking || s.content)) v.items.push({k: ++k, type: 'turn', thinking: s.thinking || '', text: s.content || ''});
        else if (s.role === 'assistant' && s.is_final && s.thinking) v.items.push({k: ++k, type: 'turn', thinking: s.thinking, text: ''});
        else if (s.role === 'tool') v.items.push({k: ++k, type: 'tool', name: s.tool_name, args: this.mwArgs((s.tool_args || '').slice(0, 300)), state: s.ok ? 'ok' : 'bad', ms: s.duration_ms, preview: (s.content || '').slice(0, 200)});
      }
      mwHow = new Map(); this.mwGraph(); this.mwFeedDown(true);
    },

    // ---------- chat ----------
    addPending(runId, channel) {
      this.chat.push({key: 'a' + runId + '_' + Date.now(), role: 'assistant', content: '', channel, run_id: runId, pending: true, thinking: '', steps: [], ctx: [], stats: '', files: [], status: ''});
      return this.chat[this.chat.length - 1];
    },
    async send() {
      const text = this.draft.trim(), files = this.pending;
      if ((!text && !files.length) || this.busy || this.uploading) return;
      this.busy = -1; this.draft = ''; this.pending = []; this.fresh = false;
      this.$nextTick(() => this.grow(this.$refs.draft));
      this.chat.push({key: 'u' + Date.now(), role: 'user', content: text, channel: 'web', at: new Date().toISOString(), steps: [], ctx: [], files});
      const um = this.chat[this.chat.length - 1];
      this.scroll();
      try {
        const {run_id} = await this.api('/api/chat', {text, attachments: files.map(f => f.id)});
        this.busy = run_id;
        this.follow(this.addPending(run_id, 'web'), run_id, um);
      } catch (e) { this.busy = 0; }
      this.scroll();
    },
    isMedia(f) { return /^(image|audio|video)\//.test(f.mime) && f.mime !== 'image/svg+xml'; },
    async upload(list) {
      const files = [...(list || [])];
      if (!files.length) return;
      this.uploading = true;
      try {
        const fd = new FormData();
        files.forEach(f => fd.append('files', f, f.name || 'file'));
        const r = await fetch('/api/upload', {method: 'POST', body: fd});
        if (!r.ok) throw new Error(await r.text());
        this.pending.push(...await r.json());
      } catch (e) { alert(e.message || 'The upload failed.'); }
      this.uploading = false;
    },
    onPaste(ev) {
      const files = [...(ev.clipboardData ? ev.clipboardData.files : [])];
      if (files.length) { ev.preventDefault(); this.upload(files); }
    },
    async toggleRecord() {
      if (this.recording) { this._rec.stop(); return; }
      try {
        const stream = await navigator.mediaDevices.getUserMedia({audio: true});
        const rec = this._rec = new MediaRecorder(stream), chunks = [];
        rec.ondataavailable = e => chunks.push(e.data);
        rec.onstop = () => {
          stream.getTracks().forEach(t => t.stop());
          this.recording = false;
          const type = (rec.mimeType || 'audio/webm').split(';')[0], ext = type.includes('ogg') ? 'ogg' : type.includes('mp4') ? 'm4a' : 'webm';
          this.upload([new File(chunks, 'voice.' + ext, {type: type.replace('video/', 'audio/')})]);
        };
        rec.start(); this.recording = true;
      } catch (e) { alert('The microphone is not available: ' + e.message); }
    },
    stop() { if (this.busy > 0) this.api('/api/run/' + this.busy + '/stop', {}); },
    follow(m, runId, um) {
      const es = new EventSource('/api/run/' + runId + '/events');
      const end = () => { es.close(); m.pending = false; if (this.busy === runId) this.busy = 0; };
      es.onmessage = ev => {
        const e = JSON.parse(ev.data);
        const near = (() => { const f = this.$refs.feed; return f && f.scrollHeight - f.scrollTop - f.clientHeight < 140; })();
        switch (e.type) {
          case 'context': m.ctx = e.nodes || []; break;
          case 'status': m.status = e.text; break;
          case 'prompt': if (um) um.content = this.tidy(e.text, um.channel); break;   // e.g. a voice message now has its transcript
          case 'file': m.files.push(e.file); break;
          case 'step': if (e.n > 0) { m.content = ''; m.thinking = ''; } break;
          case 'thinking': m.thinking += e.text; break;
          case 'delta': m.content += e.text; break;
          case 'tool_start': m.steps.push({name: e.name, state: 'run', args: e.args}); break;
          case 'tool_end': { const s = m.steps.findLast(s => s.state === 'run'); if (s) { s.name = e.name; s.state = e.ok ? 'ok' : 'bad'; s.ms = e.ms; } break; }
          case 'done': m.content = e.answer || m.content; m.stats = this.statLine(e) + (e.mem_writes ? ' · ' + e.mem_writes + ' memory writes' : ''); end(); break;
        }
        if (near) this.scroll();
      };
      es.onerror = async () => {
        if (!m.pending) return;
        end();
        try { const d = await this.api('/api/run/' + runId); if (d.run.status !== 'running') { m.content = d.run.answer; m.stats = this.statLine(d.run); } } catch (e) {}
      };
    },

    // ---------- pages ----------
    go(t) {
      this.tab = t;
      if (t === 'Chat') { this.scroll(); this.$nextTick(() => M.resize()); }
      if (t === 'Raw') this.openRaw(this.rawId);
      if (t === 'Tasks') this.loadSchedules();
      if (t === 'Memory') { this.loadMem(); this.setMem(this.memView); }
      if (t === 'Activity') { this.run = null; this.setAct(this.actView); }
      if (t === 'Settings') { this.loadSettings(); this.loadHealth(); this.api('/api/backups').then(b => this.backups = b); }
    },
    setMem(v) { this.memView = v; if (v === 'graph') this.$nextTick(() => G.resize()); },
    setAct(v) {
      this.actView = v;
      if (v === 'overview') this.api('/api/stats').then(s => { this.stats = s; this.$nextTick(() => this.drawCharts()); });
      if (v === 'runs') this.loadRuns();
    },
    async loadHealth() { this.health = null; try { this.health = await this.api('/api/health'); } catch (e) { this.health = []; } },
    drawCharts() {
      if (!this.stats || !this.$refs.chTokens) return;
      const days = this.stats.daily.slice(0, 21).reverse();
      stackedColumns(this.$refs.chTokens, days.map(d => ({label: d.day.slice(5), tip: d.day, values: [d.agent_tokens || 0, d.mindwire_tokens || 0]})),
        [{name: 'Agent', color: 'var(--s1)'}, {name: 'Mind-wire', color: 'var(--s2)'}]);
      lineChart(this.$refs.chCtx, this.stats.context_series.map(r => ({label: '#' + r.id, v: r.context_tokens, tip: 'Prompt #' + r.id + ' · ' + this.when(r.started_at)})),
        'Starting context', 'var(--s1)', 'average');
    },
    async loadRuns() { this.runs = await this.api('/api/runs?channel=' + this.runFilter); },
    async openRun(id) { this.tab = 'Activity'; this.actView = 'runs'; this.run = await this.api('/api/run/' + id); window.scrollTo(0, 0); },
    async loadMem() { this.mem = await this.api('/api/memory?q=' + encodeURIComponent(this.memQ)); },
    async openNode(id) { this.node = await this.api('/api/node/' + id); if (G) G.pulse(id, 'lit'); },
    newNode() { this.node = {node: {id: 0, kind: 'fact', title: '', body: '', status: 'active'}, edges: [], history: [], source: []}; },
    async saveNode() {
      const n = this.node.node;
      if (n.id) await this.api('/api/node/' + n.id, {title: n.title, body: n.body, status: n.status});
      else n.id = (await this.api('/api/node', {kind: n.kind, title: n.title, body: n.body})).id;
      await this.openNode(n.id);
      if (this.tab === 'Memory') this.loadMem();
    },
    async loadSettings() {
      this.settings = await this.api('/api/settings');
      this.prompts = await this.api('/api/prompts');
      await this.loadSetup();
    },
    async savePrompts() {
      await this.api('/api/prompts', {agent: this.prompts.agent, mindwire: this.prompts.mindwire});
      this.prompts = await this.api('/api/prompts');
      this.promptsSaved = 'Saved'; setTimeout(() => this.promptsSaved = '', 2500);
    },
    async saveSettings() {
      await this.api('/api/settings', {extra_instructions: this.settings.extra_instructions, mindwire_enabled: this.settings.mindwire_enabled});
      this.saved = 'Saved'; setTimeout(() => this.saved = '', 2500);
    },

    // ---------- providers and models ----------
    async loadSetup() { this.setup = await this.api('/api/setup'); this.savedEmbed = this.setup.embedding; },
    modelsOf(type) {
      const out = [];
      for (const p of (this.setup ? this.setup.providers : [])) for (const m of p.models) if (m.type === type && m.id) out.push({ref: p.id + '/' + m.id, label: (this.setup.providers.length > 1 ? p.name + ' · ' : '') + m.id, m});
      return out;
    },
    effortsOf(ref) { const f = this.modelsOf('chat').find(m => m.ref === ref || (!ref && m.ref === this.setup.agent.model)); return f ? f.m.efforts : []; },
    fixEfforts() { for (const c of [this.setup.agent, this.setup.mindwire]) if (c.effort && !this.effortsOf(c.model).includes(c.effort)) c.effort = ''; },
    toggle(list, v) { const i = list.indexOf(v); if (i < 0) list.push(v); else list.splice(i, 1); },
    addProvider() { this.setup.providers.push({id: 'n' + Date.now(), name: '', base_url: '', api_key: '', key_set: false, api_key_clear: false, models: []}); },
    removeProvider(i) { if (confirm('Remove this provider and its models?')) this.setup.providers.splice(i, 1); },
    addModel(p, id) {
      const emb = /embed|bge|e5-|minilm/i.test(id), img = /image|dall|flux|diffusion|sdxl/i.test(id) && !emb;
      p.models.push({id, type: emb ? 'embedding' : img ? 'image' : 'chat', inputs: [], efforts: [], dims: 0, prefix: '', price_in: 0, price_out: 0, price_cache: 0});
    },
    async loadModels(p) {
      p.loading = true; p.msg = '';
      try {
        const r = await this.api('/api/models', {id: p.id, base_url: p.base_url, api_key: p.api_key, api_key_clear: p.api_key_clear});
        p.ok = !r.error;
        if (r.error) p.msg = 'Could not connect: ' + r.error;
        else { p.found = r.models; p.msg = 'Connected — ' + r.models.length + ' models offered.'; }
      } catch (e) { p.ok = false; p.msg = 'Could not connect.'; }
      p.loading = false;
    },
    async saveSetup() {
      this.saving = true;
      try {
        const s = this.setup;
        this.setup = await this.api('/api/setup', {providers: s.providers, agent: s.agent, mindwire: s.mindwire, embedding: s.embedding, image: s.image});
        this.savedEmbed = this.setup.embedding;
        this.savedSetup = 'Saved'; setTimeout(() => this.savedSetup = '', 2500);
      } finally { this.saving = false; }
    },
    async setRole() {
      this.fixEfforts();
      try { this.setup = await this.api('/api/role', {role: 'agent', model: this.setup.agent.model, effort: this.setup.agent.effort}); } catch (e) { this.loadSetup(); }
    },
    hint() {
      const reads = this.setup ? ['text'].concat(this.setup.agent_inputs.map(k => ({image: 'images', pdf: 'PDF'}[k] || k))) : [];
      return 'Enter to send · Shift+Enter for a new line' + (reads.length ? ' · this model reads ' + reads.join(', ') : '');
    },
    async tgAct(chat, action) { await this.api('/api/telegram', {chat, action}); await this.loadSettings(); },
    async tgSaveToken() {
      this.tgBusy = true; this.tgMsg = '';
      try {
        const r = await this.api('/api/telegram', {action: 'token', token: this.tgTok});
        this.tgTok = ''; this.tgMsg = 'Connected as ' + r.bot; setTimeout(() => this.tgMsg = '', 4000);
        await this.loadSettings(); setTimeout(() => this.loadSettings(), 2500);
      } catch (e) {} finally { this.tgBusy = false; }
    },
    async tgRemoveToken() {
      if (!confirm('Remove the bot token? The agent will stop answering on Telegram.')) return;
      await this.api('/api/telegram', {action: 'token_remove'}); await this.loadSettings();
    },
    async tgAddChat() { await this.api('/api/telegram', {chat: this.tgChat.trim(), action: 'add'}); this.tgChat = ''; await this.loadSettings(); },
    async loadSchedules() { this.schedules = await this.api('/api/schedules'); },
    async addSchedule() {
      await this.api('/api/schedule', {...this.sched, repeat_minutes: +this.sched.repeat_minutes, times: +this.sched.times || 0});
      this.sched = {title: '', prompt: '', run_at: '', repeat_minutes: 0, times: '', until: ''};
      this.loadSchedules();
    },
    async schedAct(id, action) {
      if (action === 'delete' && !confirm('Delete this scheduled task?')) return;
      await this.api('/api/schedule/' + id, {action});
      this.loadSchedules();
      if (action === 'run') this.go('Chat');
    },
    async backupNow() {
      this.backingUp = true;
      try { await this.api('/api/backup', {}); this.backups = await this.api('/api/backups'); } finally { this.backingUp = false; }
    },
  };
}
