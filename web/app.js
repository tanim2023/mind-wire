// ---- tiny safe markdown: everything is HTML-escaped first, then a few patterns are turned into tags ----
function esc(s) { return s.replace(/&/g, '&amp;').replace(/</g, '&lt;').replace(/>/g, '&gt;').replace(/"/g, '&quot;'); }
function md(src) {
  if (!src) return '';
  const blocks = [], codes = [];
  const link = (url, text) => '<a href="' + url + '" target="_blank" rel="noopener noreferrer">' + text + '</a>';
  let s = esc(src).replace(/```([\w+#.-]*)\n?([\s\S]*?)(?:```|$)/g, (m, lang, c) => {
    blocks.push('<div class="code">' + (lang ? '<span class="lang">' + lang + '</span>' : '') + '<button class="ccopy" type="button" aria-label="Copy the code" data-tip="Copy the code"><svg viewBox="0 0 24 24"><rect x="8.5" y="8.5" width="11" height="11" rx="2.5"/><path d="M15.5 8.5V6.5a2 2 0 0 0-2-2h-7a2 2 0 0 0-2 2v7a2 2 0 0 0 2 2h2"/></svg><span>copy</span></button><pre><code>' + codeHl(unesc(c.replace(/\n$/, '')), lang) + '</code></pre></div>');
    return '\n\u0000' + (blocks.length - 1) + '\u0000\n';
  });
  // inline code is set aside, so nothing inside it turns into bold, italics or links
  s = s.replace(/`([^`\n]+)`/g, (m, c) => { codes.push('<code>' + c + '</code>'); return '\u0001' + (codes.length - 1) + '\u0001'; })
       .replace(/\*\*([^\n]+?)\*\*/g, '<b>$1</b>')
       .replace(/~~([^~\n]+)~~/g, '<del>$1</del>')
       .replace(/(^|[\s(])\*([^*\s][^*\n]*)\*(?=[\s).,!?:;]|$)/gm, '$1<i>$2</i>')
       .replace(/\[([^\]\n]+)\]\((https?:\/\/[^\s)]+)\)|(^|[\s(])(https?:\/\/[^\s<]*[^\s<).,!?;:])/gm, (m, text, url, pre, bare) => text ? link(url, text) : pre + link(bare, bare));
  const out = []; let para = [], list = null, table = null, quote = null;
  const flush = () => {
    if (para.length) { out.push('<p>' + para.join('<br>') + '</p>'); para = []; }
    if (quote) { out.push('<blockquote>' + quote.join('<br>') + '</blockquote>'); quote = null; }
    if (list) { out.push('<' + list.t + '>' + list.items.map(i => '<li>' + i + '</li>').join('') + '</' + list.t + '>'); list = null; }
    if (table) { out.push('<table>' + table.map((r, i) => '<tr>' + r.map(c => (i ? '<td>' : '<th>') + c + (i ? '</td>' : '</th>')).join('') + '</tr>').join('') + '</table>'); table = null; }
  };
  for (const line of s.split('\n')) {
    let m;
    if ((m = line.match(/^\u0000(\d+)\u0000$/))) { flush(); out.push(blocks[+m[1]]); }
    else if (/^\s*(-{3,}|\*{3,})\s*$/.test(line)) { flush(); out.push('<hr>'); }
    else if ((m = line.match(/^\s*(#{1,6})\s+(.*)$/))) { flush(); out.push(m[1].length < 3 ? '<h3>' + m[2] + '</h3>' : '<h4>' + m[2] + '</h4>'); }
    else if ((m = line.match(/^\s*&gt;\s?(.*)$/))) { if (!quote) { flush(); quote = []; } quote.push(m[1]); }
    else if ((m = line.match(/^\s*[-*•]\s+(.*)$/))) { if (!list || list.t !== 'ul') { flush(); list = {t: 'ul', items: []}; } list.items.push(m[1]); }
    else if ((m = line.match(/^\s*\d+[.)]\s+(.*)$/))) { if (!list || list.t !== 'ol') { flush(); list = {t: 'ol', items: []}; } list.items.push(m[1]); }
    else if (/^\s*\|.*\|\s*$/.test(line)) {
      if (!table) { flush(); table = []; }
      if (!/^[\s|:-]+$/.test(line)) table.push(line.trim().replace(/^\||\|$/g, '').split('|').map(c => c.trim()));
    }
    else if (!line.trim()) flush();
    else { if (list || table || quote) flush(); para.push(line); }
  }
  flush();
  return out.join('').replace(/\u0001(\d+)\u0001/g, (m, i) => codes[+i]);
}

function unesc(s) { return s.replace(/&quot;/g, '"').replace(/&lt;/g, '<').replace(/&gt;/g, '>').replace(/&amp;/g, '&'); }

// ---- code blocks with soft colours: one small tokenizer for all languages, not a grammar per language ----
// It knows comments, strings, numbers, keywords and function calls, which is most of what makes code readable.
// Every piece is HTML-escaped, so the result is safe to insert.
const HL_KW = new Set(`abstract and as assert async await break case catch chan class const continue def default defer del delete
  do done elif else elsif end enum esac except export extends false fi final finally fn for foreach from func function go goto if
  impl implements import in instanceof interface is lambda let local loop map match mod module mut namespace new nil none not null
  of or package pass private protected pub public raise range readonly return select self static struct super switch then this
  throw throws trait true try type typeof undefined unless until use using var void when where while with yield True False None
  echo export`.split(/\s+/));
const HL_SQL = new Set(`select from where and or not insert into values update set delete create table index view drop alter add
  join left right inner outer full on group by order having limit offset as distinct union all case when then else end is null
  like in exists between primary key foreign references default with returning count sum avg min max asc desc`.split(/\s+/));
const HL_HASH = /^(py|python|sh|bash|shell|zsh|console|yaml|yml|toml|rb|ruby|r|perl|pl|ps1|powershell|pwsh|make|makefile|dockerfile|conf|ini|nginx|elixir|ex|nim|coffee)$/;
const HL_PLAIN = /^(text|txt|plain|plaintext|log|output|out)$/;
function codeHl(src, lang) {
  lang = (lang || '').toLowerCase();
  if (HL_PLAIN.test(lang) || src.length > 60000) return esc(src);
  if (lang === 'diff' || lang === 'patch') {
    return src.split('\n').map(l => {
      const c = /^(\+\+\+|---)/.test(l) ? 't-c' : l[0] === '+' ? 't-add' : l[0] === '-' ? 't-del' : l.startsWith('@@') ? 't-k' : '';
      return c ? '<span class="' + c + '">' + esc(l) + '</span>' : esc(l);
    }).join('\n');
  }
  if (lang === 'json' || lang === 'jsonc') return hl(src);
  const hash = HL_HASH.test(lang), sql = /^(sql|sqlite|postgres|psql|mysql|plsql)$/.test(lang);
  const markup = /^(html|xml|svg|vue|svelte|xhtml)$/.test(lang), css = /^(css|scss|sass|less)$/.test(lang);
  const shell = /^(sh|bash|shell|zsh|console|ps1|powershell|pwsh)$/.test(lang);
  const parts = [
    String.raw`(?<c>` + [
      markup && String.raw`<!--[\s\S]*?(?:-->|$)`,
      !hash && String.raw`\/\*[\s\S]*?(?:\*\/|$)`,
      !hash && !css && !markup && String.raw`\/\/.*`,
      hash && String.raw`#.*`,
      !lang && String.raw`^[ \t]*#(?=[ \t!]|$).*`,           // unknown language: "# comment" at the start of a line
      (sql || /^(lua|haskell|hs|elm)$/.test(lang)) && String.raw`--.*`,
    ].filter(Boolean).join('|') + ')',
    String.raw`(?<s>"""[\s\S]*?(?:"""|$)|'''[\s\S]*?(?:'''|$)|"(?:\\.|[^"\\\n])*"|'(?:\\.|[^'\\\n])*'|\x60(?:\\.|[^\x60\\])*\x60)`,
    markup && String.raw`(?<tag><\/?[A-Za-z][\w:.-]*|\/?>)`,
    css && String.raw`(?<n2>#[\da-fA-F]{3,8}\b)`,
    shell && String.raw`(?<v>\$\{?[A-Za-z_]\w*\}?|\$\d)`,
    String.raw`(?<n>\b(?:0[xX][\da-fA-F_]+|\d[\d_]*(?:\.\d+)?(?:[eE][+-]?\d+)?)\b)`,
    String.raw`(?<id>[A-Za-z_$@][\w$]*)`,
  ].filter(Boolean);
  const re = new RegExp(parts.join('|'), 'gm');
  const span = (cls, t) => '<span class="' + cls + '">' + esc(t) + '</span>';
  let out = '', at = 0, m;
  while ((m = re.exec(src))) {
    if (!m[0]) { re.lastIndex++; continue; }
    out += esc(src.slice(at, m.index));
    at = m.index + m[0].length;
    const g = m.groups, t = m[0];
    if (g.c) out += span('t-c', t);
    else if (g.s) out += span('t-s', t);
    else if (g.tag) out += span('t-k', t);
    else if (g.n || g.n2) out += span('t-n', t);
    else if (g.v) out += span('t-v', t);
    else if (g.id) {
      const next = src.slice(at).match(/^\s*(.)/);
      if (sql ? HL_SQL.has(t.toLowerCase()) : HL_KW.has(t)) out += span('t-k', t);
      else if (t[0] === '@') out += span('t-v', t);                       // decorators and annotations
      else if (markup && next && next[1] === '=') out += span('t-a', t);   // attribute names
      else if (css && next && next[1] === ':' && !/^\s*:\s*:/.test(src.slice(at))) out += span('t-a', t); // property names
      else if (next && next[1] === '(') out += span('t-f', t);
      else if (/^[A-Z][a-z]\w*$/.test(t) && lang && !markup && !sql && !shell) out += span('t-t', t); // type and class names
      else out += esc(t);
    }
    else out += esc(t);
  }
  return out + esc(src.slice(at));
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
let graphTimer = 0, memTimer = 0;
let palTimer = 0;
let player = null;       // the answer being read aloud
let sayQueue = [], sayGen = 0; // what is waiting to be read, and a counter that a stop moves on
const spoken = new Map(); // audio already made in this page, by message
let W = null;            // the graph in the mind-wire window

// Tooltips: the name of an icon button, a line on what it does, and its shortcut. One element for the whole page,
// placed in fixed position so a bubble or a scrolling list cannot clip it. Written in plain DOM: it changes on every
// hover and has no business in Alpine's reactivity. Elements opt in with data-tip, data-tip-sub and data-kbd.
function tipInit() {
  const tip = document.createElement('div');
  tip.className = 'uitip'; tip.setAttribute('role', 'tooltip');
  document.body.appendChild(tip);
  let el = null, timer = 0, shownAt = 0;
  const hide = () => { clearTimeout(timer); timer = 0; el = null; if (tip.classList.contains('on')) shownAt = Date.now(); tip.classList.remove('on'); };
  const show = t => {
    const name = t.getAttribute('data-tip');
    if (!name || !t.isConnected || !t.offsetParent) return;
    const sub = t.getAttribute('data-tip-sub'), kbd = t.getAttribute('data-kbd');
    const b = document.createElement('b'); b.textContent = name;
    if (kbd) { const k = document.createElement('kbd'); k.textContent = kbd; b.append(k); }
    tip.replaceChildren(b);
    if (sub) { const s = document.createElement('span'); s.textContent = sub; tip.append(s); }
    const r = t.getBoundingClientRect(), w = tip.offsetWidth, h = tip.offsetHeight, gap = 8;
    let top = r.top - h - gap, below = false;
    if (top < 6) { top = r.bottom + gap; below = true; }
    const left = Math.min(Math.max(6, r.left + r.width / 2 - w / 2), innerWidth - w - 6);
    tip.style.transform = 'translate(' + Math.round(left) + 'px,' + Math.round(top) + 'px)';
    tip.classList.toggle('below', below);
    tip.classList.add('on');
  };
  // the first tooltip waits a moment; moving straight on to the next button shows its tooltip at once
  const soon = t => { el = t; timer = setTimeout(() => show(t), Date.now() - shownAt < 600 ? 0 : 420); };
  document.addEventListener('pointerover', e => {
    if (e.pointerType === 'touch') return;
    const t = e.target.closest && e.target.closest('[data-tip]');
    if (t === el) return;
    hide();
    if (t) soon(t);
  });
  document.addEventListener('pointerout', e => { if (!e.relatedTarget) hide(); });
  document.addEventListener('focusin', e => {
    const t = e.target.closest && e.target.closest('[data-tip]');
    hide();
    if (t && t.matches(':focus-visible')) { el = t; show(t); }
  });
  document.addEventListener('focusout', hide);
  for (const ev of ['pointerdown', 'keydown', 'wheel']) document.addEventListener(ev, hide, {passive: true});
  addEventListener('scroll', hide, {passive: true, capture: true});
  addEventListener('blur', hide);
}
let mwES = null, mwCloseTimer = 0, mwGraphTimer = 0, mwEnded = 0, mwQuiet = false, mwHow = new Map();

function app() {
  return {
    tab: 'Chat', memView: 'graph', actView: 'overview', health: null, chat: [], hist: {more: false, past: false, start: 0, first: 0, busy: false}, draft: '', coding: false, terms: [], clock: Date.now(), busy: 0, graphCount: 0, graphTotal: 0, graphLoaded: false, graphStale: true, activity: [], mw: {active: false, text: ''},
    stats: null, period: 'today', runs: [], run: null, runFilter: '', mem: [], memQ: '', node: null,
    memPg: {page: 1, size: 50, total: 0, more: false, busy: false, q: ''}, memKind: '', memKinds: [], unseen: false, sec: 's-health',
    tabs: [
      {t: 'Chat', i: '<path d="M4 5h16v11H9l-5 4z"/>'},
      {t: 'Tasks', i: '<circle cx="12" cy="12" r="8"/><path d="M12 8v4l3 2"/>'},
      {t: 'Memory', i: '<circle cx="6" cy="7" r="2.5"/><circle cx="18" cy="6" r="2.5"/><circle cx="12" cy="18" r="2.5"/><path d="M8.3 8.2l2.6 7.6M16.6 8.1l-3.4 7.7M8.5 6.8l7-.6"/>'},
      {t: 'Activity', i: '<path d="M3 12h4l3-7 4 14 3-7h4"/>'},
      {t: 'Raw', i: '<path d="M9 7l-5 5 5 5M15 7l5 5-5 5"/>'},
      {t: 'Settings', i: '<circle cx="12" cy="12" r="3"/><path d="M12 3v2.5M12 18.5V21M3 12h2.5M18.5 12H21M5.6 5.6l1.8 1.8M16.6 16.6l1.8 1.8M5.6 18.4l1.8-1.8M16.6 7.4l1.8-1.8"/>'},
    ],
    secs: [['s-health', 'Health', ''], ['s-apis', 'APIs', 'Models'], ['s-models', 'Models for each job', 'Models'], ['s-behaviour', 'Behaviour', 'Agent'], ['s-prompts', 'System prompts', 'Agent'], ['s-system', 'Limits and folders', 'Agent'], ['s-telegram', 'Telegram', 'Access'], ['s-signin', 'Sign-in', 'Access'], ['s-network', 'Network access', 'Access'], ['s-backups', 'Backups', 'Data']], conf: null, confEdit: {}, confMsg: '', net: {access: 'local', port: 8765}, netBusy: false, netMsg: '', runPg: {page: 1, size: 50, total: 0, more: false, busy: false},
    pending: [], uploading: false, recording: false, dragging: false,
    settings: null, saved: '', saving: false, setup: null, savedSetup: '', savedEmbed: '', schedules: [], sched: {title: '', prompt: '', run_at: '', repeat_minutes: 0, times: '', until: '', model: '', effort: ''}, backups: null, backingUp: false,
    theme: localStorage.getItem('theme') || '',
    fresh: false, showSide: localStorage.getItem('side') !== '0' && innerWidth > 1100, side: {run: 0, nodes: [], edges: []},
    raw: null, rawId: 0, rawRuns: [], rawMode: 'text',
    mwv: {open: false, run: 0, live: false, title: '', nodes: [], chat: [], runs: [], items: [], graphN: 0, summary: '', stats: '', status: '', closing: false},
    mwAuto: localStorage.getItem('mwauto') !== '0',
    autoRead: localStorage.getItem('autoread') === '1', say: {key: '', loading: false},
    pal: {open: false, q: '', i: 0, mem: [], busy: false}, gq: '', gfound: null, tgTok: '', tgChat: '', tgBusy: false, tgMsg: '', prompts: null, promptsSaved: '',
    auth: {password_set: false, from_config: false}, pw: {current: '', next: '', again: '', msg: '', err: ''},
    toasts: [], away: false, now: Date.now(), setupSnap: '', credits: {},
    kinds: {chat: 'Chat', embedding: 'Embeddings', image: 'Images', stt: 'Speech to text', tts: 'Text to speech'},
    kindList: [['chat', 'Chat'], ['embedding', 'Embeddings'], ['image', 'Images'], ['stt', 'Speech to text'], ['tts', 'Text to speech']],
    presets: [
      {name: 'Ollama', hint: 'Models on this computer', url: 'http://localhost:11434/v1'},
      {name: 'LM Studio', hint: 'Models on this computer', url: 'http://localhost:1234/v1'},
      {name: 'OpenAI', hint: 'Needs an API key', url: 'https://api.openai.com/v1', key: true},
      {name: 'Anthropic', hint: 'Claude. Needs an API key', url: 'https://api.anthropic.com/v1', key: true},
      {name: 'Google Gemini', hint: 'Needs an API key', url: 'https://generativelanguage.googleapis.com/v1beta/openai', key: true},
      {name: 'OpenRouter', hint: 'Many models, one key', url: 'https://openrouter.ai/api/v1', key: true},
      {name: 'DeepSeek', hint: 'Needs an API key', url: 'https://api.deepseek.com/v1', key: true},
      {name: 'Groq', hint: 'Needs an API key', url: 'https://api.groq.com/openai/v1', key: true},
      {name: 'Mistral', hint: 'Needs an API key', url: 'https://api.mistral.ai/v1', key: true},
      {name: 'xAI', hint: 'Grok. Needs an API key', url: 'https://api.x.ai/v1', key: true},
    ],
    ideas: [
      {t: 'What do you know about me?', d: 'See what is in memory', p: 'What do you know about me? Give me a short overview.',
        i: '<circle cx="12" cy="8" r="3.5"/><path d="M5 20a7 7 0 0 1 14 0"/>'},
      {t: 'Tidy your memory', d: 'Audit it and fix what is out of order', p: 'Check your memories with an audit and fix what is out of order.',
        i: '<path d="M12 3l1.8 5.2L19 10l-5.2 1.8L12 17l-1.8-5.2L5 10l5.2-1.8z"/><path d="M19 16l.7 1.8 1.8.7-1.8.7-.7 1.8-.7-1.8-1.8-.7 1.8-.7z"/>'},
      {t: 'Remind me…', d: 'Set a reminder in plain words', p: 'Remind me tomorrow at 9:00 to ', fill: true,
        i: '<path d="M6 9a6 6 0 0 1 12 0c0 6 2.5 7.5 2.5 7.5h-17S6 15 6 9z"/><path d="M10 20a2 2 0 0 0 4 0"/>'},
      {t: 'What have you learned?', d: 'The skills picked up so far', p: 'Which skills have you learned so far? List them briefly.',
        i: '<path d="M3 9l9-5 9 5-9 5z"/><path d="M7 11.2V16c0 1.4 2.2 3 5 3s5-1.6 5-3v-4.8M21 9v5"/>'},
    ],
    get P() { return this.stats[this.period]; },
    get T() { return this.stats.today; },

    // ---------- helpers ----------
    async api(url, body) {
      const r = await fetch(url, body ? {method: 'POST', headers: {'Content-Type': 'application/json'}, body: JSON.stringify(body)} : undefined);
      if (r.status === 401) { location.href = '/login.html'; throw new Error('signed out'); }
      if (!r.ok) { const t = await r.text(); this.toast(t, 'bad'); throw new Error(t); }
      return r.json();
    },
    md,
    toast(text, kind) {
      const k = Date.now() + Math.random();
      this.toasts.push({k, text: String(text).slice(0, 300), kind: kind || ''});
      setTimeout(() => { this.toasts = this.toasts.filter(t => t.k !== k); }, kind === 'bad' ? 7000 : 3200);
    },
    greeting() { const h = new Date().getHours(); return h < 5 ? 'Still up?' : h < 12 ? 'Good morning' : h < 18 ? 'Good afternoon' : 'Good evening'; },
    useIdea(s) { this.draft = s.p; if (s.fill) this.$nextTick(() => { const d = this.$refs.draft; d.focus(); d.setSelectionRange(d.value.length, d.value.length); }); else this.send(); },
    navMove() { this.$nextTick(() => { const n = this.$refs.nav, b = n && n.querySelector('button.on'), g = this.$refs.navglow; if (b && g) { g.style.left = b.offsetLeft + 'px'; g.style.width = b.offsetWidth + 'px'; } }); },
    num(n) { return (n || 0).toLocaleString(); },
    dur(ms) { ms = ms || 0; return ms < 1000 ? ms + ' ms' : ms < 60000 ? (ms / 1000).toFixed(1) + ' s' : Math.floor(ms / 60000) + ' m ' + Math.round(ms % 60000 / 1000) + ' s'; },
    pct(a, b) { return b ? (100 * a / b).toFixed(1) + '%' : '–'; },
    when(t) { if (!t) return ''; const d = new Date(t); return isNaN(d) ? t : d.toLocaleString([], {dateStyle: 'medium', timeStyle: 'short'}); },
    // "5 min ago", "in 3 h", or a date when it is further away
    ago(t) {
      if (!t) return '';
      const d = new Date(t); if (isNaN(d)) return t;
      const s = (Date.now() - d) / 1000, a = Math.abs(s);
      const v = a < 45 ? '' : a < 3600 ? Math.round(a / 60) + ' min' : a < 86400 ? Math.round(a / 3600) + ' h' : a < 6 * 86400 ? Math.round(a / 86400) + ' d' : null;
      if (v === null) return d.toLocaleDateString([], {day: 'numeric', month: 'short', year: d.getFullYear() === new Date().getFullYear() ? undefined : 'numeric'});
      return !v ? (s < 0 ? 'in a moment' : 'just now') : s < 0 ? 'in ' + v : v + ' ago';
    },
    // a day line above the first message of each day
    daySep(i) {
      const at = this.chat[i] && this.chat[i].at;
      if (!at) return '';
      let j = i - 1; while (j >= 0 && !this.chat[j].at) j--;
      const d = new Date(at), key = x => new Date(x).toDateString();
      if (isNaN(d) || (j >= 0 && key(this.chat[j].at) === d.toDateString())) return '';
      const now = new Date();
      if (d.toDateString() === now.toDateString()) return 'Today';
      if (d.toDateString() === new Date(now - 864e5).toDateString()) return 'Yesterday';
      return d.toLocaleDateString([], {weekday: 'long', day: 'numeric', month: 'long', year: d.getFullYear() === now.getFullYear() ? undefined : 'numeric'});
    },
    quickTime(k) {
      const d = new Date(), p = n => String(n).padStart(2, '0');
      if (k === 'hour') d.setHours(d.getHours() + 1);
      if (k === 'evening') { d.setHours(18, 0, 0, 0); if (d < new Date()) d.setDate(d.getDate() + 1); }
      if (k === 'tomorrow') { d.setDate(d.getDate() + 1); d.setHours(9, 0, 0, 0); }
      if (k === 'monday') { d.setDate(d.getDate() + ((8 - d.getDay()) % 7 || 7)); d.setHours(9, 0, 0, 0); }
      this.sched.run_at = d.getFullYear() + '-' + p(d.getMonth() + 1) + '-' + p(d.getDate()) + 'T' + p(d.getHours()) + ':' + p(d.getMinutes());
    },
    // Settings shows one section at a time; the menu beside it switches between them
    secGo(id) {
      if (!this.secs.some(x => x[0] === id)) return;
      this.sec = id;
      scrollTo({top: 0});
    },
    // on a phone the menu is one row that scrolls sideways: keep the section being shown in view
    secShow() {
      const nav = document.querySelector('.secnav'), on = nav && nav.querySelector('a.on');
      if (on && nav.scrollWidth > nav.clientWidth) nav.scrollTo({left: on.offsetLeft - (nav.clientWidth - on.offsetWidth) / 2, behavior: 'smooth'});
    },
    // what the menu shows beside a section's name: a dot for changes not saved yet, a number for chats waiting
    secMark(id) {
      if (id === 's-apis' || id === 's-models') return this.setupDirty() ? '•' : '';
      if (id === 's-system') return this.conf && this.confDirty() ? '•' : '';
      if (id === 's-network') return this.netDirty() ? '•' : '';
      if (id === 's-telegram') { const n = this.settings ? Object.keys(this.settings.tg_pending || {}).length : 0; return n ? String(n) : ''; }
      return '';
    },
    // ---------- addresses: each page and view has its own, so Back, Forward and reloading keep the place ----------
    hashNow() {
      const t = this.tab;
      if (t === 'Memory') return '#/memory/' + this.memView;
      if (t === 'Activity') return this.run ? '#/activity/run/' + this.run.run.id : '#/activity/' + this.actView;
      if (t === 'Raw') return '#/raw' + (this.rawId ? '/' + this.rawId : '');
      if (t === 'Settings') return '#/settings/' + this.sec.slice(2);
      return '#/' + t.toLowerCase();
    },
    applyRoute(h) {
      const [p, a, b] = (h || '').replace(/^#\/?/, '').split('/');
      const tab = {chat: 'Chat', tasks: 'Tasks', memory: 'Memory', activity: 'Activity', raw: 'Raw', settings: 'Settings'}[p] || 'Chat';
      if (tab === 'Activity' && a === 'run' && +b) return this.openRun(+b);
      if (tab === 'Raw') return this.openRaw(+a || 0);
      if (tab === 'Memory' && /^(graph|list)$/.test(a)) this.memView = a;
      if (tab === 'Activity' && /^(overview|runs|live)$/.test(a)) this.actView = a;
      if (tab === 'Settings' && this.secs.some(x => x[0] === 's-' + a)) this.sec = 's-' + a;
      if (tab !== this.tab || tab === 'Memory' || tab === 'Activity') this.go(tab);
    },
    clock(t) { const d = t ? new Date(t) : new Date(); return d.toLocaleTimeString([], {hour: '2-digit', minute: '2-digit'}); },
    // A long user message shows only its opening until it is expanded: the first 400 characters, at most 8 lines.
    // Returns null when the message is short enough to show whole.
    clip(text) {
      text = text || '';
      if (text.length <= 600 && text.split('\n').length <= 12) return null;
      let cut = text.slice(0, 400).split('\n').slice(0, 8).join('\n');
      const sp = cut.lastIndexOf(' ');
      if (sp > 300) cut = cut.slice(0, sp);
      return cut.trimEnd() + '…';
    },
    moreText(text) { const c = this.clip(text); return c ? 'Show more · ' + (text.length - c.length + 1).toLocaleString() + ' more characters' : ''; },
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
    // instant by default: streamed text calls this many times a second, and a smooth scroll restarted that often stutters
    scroll(smooth) { this.$nextTick(() => { const f = this.$refs.feed; if (f) f.scrollTo({top: f.scrollHeight, behavior: smooth ? 'smooth' : 'auto'}); }); },

    // ---------- start ----------
    async init() {
      if (this.theme) document.documentElement.dataset.theme = this.theme;
      this.$nextTick(() => {
        this.applyRoute(location.hash);
        let first = true, lastTab = this.tab;
        Alpine.effect(() => {
          const h = this.hashNow(), tab = this.tab;
          if (location.hash !== h) {
            if (first || (tab === lastTab && tab === 'Raw')) history.replaceState(null, '', h);   // stepping through runs does not fill the history
            else history.pushState(null, '', h);
          }
          first = false; lastTab = tab;
        });
      });
      addEventListener('hashchange', () => { if (location.hash !== this.hashNow()) this.applyRoute(location.hash); });
      Alpine.effect(() => { if (this.tab === 'Settings' && this.sec && this.settings) setTimeout(() => this.secShow(), 60); });
      Alpine.effect(() => {
        document.title = (this.busy > 0 ? '● Working · ' : this.unseen ? '✓ Answer ready · ' : this.mw.active ? '◌ Re-thinking · ' : '') + 'Mind-wire';
      });
      document.addEventListener('visibilitychange', () => { if (!document.hidden) this.unseen = false; });
      tipInit();
      document.addEventListener('click', e => {
        const b = e.target.closest && e.target.closest('.ccopy');
        if (b) { const c = b.parentElement.querySelector('code'); if (c) this.copy(c.textContent, b); }
      });
      G = new MindGraph(this.$refs.canvas, id => this.openNode(id), true);
      M = new MindGraph(this.$refs.mcanvas, id => this.openNode(id), true);
      W = new MindGraph(this.$refs.wcanvas, id => this.openNode(id), true);
      this.$watch('tab', () => this.navMove()); this.navMove(); setTimeout(() => this.navMove(), 400); addEventListener('resize', () => this.navMove());
      setInterval(() => { if (this.busy) this.now = Date.now(); }, 1000);
      const hist = await this.api('/api/history'), h = hist.messages;
      this.fresh = hist.fresh;
      this.chat = this.histRows(hist);
      this.hist = {more: hist.more, past: hist.earlier, start: hist.start, first: h.length ? h[0].id : 0, busy: false};
      if (hist.running) {     // the page was reloaded while the agent works: follow that task again, from its start
        this.busy = hist.running.run;
        this.follow(this.addPending(hist.running.run, hist.running.channel), hist.running.run, null);
      }
      this.scroll(); setTimeout(() => this.scroll(), 80);
      this.listen();
      this.loadSetup();
      this.loadCredits(); setInterval(() => this.loadCredits(), 300000);
      this.api('/api/auth').then(a => this.auth = a);
      const last = h.filter(m => m.role === 'assistant').pop();
      if (last) this.loadSide(last.run_id);
      this.api('/api/mindwire').then(d => { if (d.running && !this.mwv.run) { this.mw = {active: true, text: d.batch ? d.batch.title : ''}; this.mwStart(d.run, this.mw.text); } }).catch(() => {});
    },

    // ---------- history: the newest 10 messages are shown; 10 older ones load each time the top is reached ----------
    histRows(hist) {
      const filesOf = m => hist.files.filter(f => f.run_id === m.run_id && f.direction === (m.role === 'user' ? 'in' : 'out'));
      const starts = hist.starts || [], out = [];
      let s = 0;
      // a line where a conversation began; several starts with nothing between them are one line
      const mark = c => { if (out.length && out[out.length - 1].role === 'mark') out.pop(); out.push(this.markRow(c)); };
      for (const m of hist.messages) {
        while (s < starts.length && starts[s].after_msg < m.id) mark(starts[s++]);
        out.push({files: filesOf(m), key: 'm' + m.id, role: m.role, content: m.role === 'user' ? this.tidy(m.content, m.channel) : m.content, channel: m.channel, run_id: m.run_id, at: m.created_at,
          pending: false, thinking: '', steps: [], ctx: [], stats: m.role === 'assistant' ? this.statLine(m) : ''});
      }
      while (s < starts.length) mark(starts[s++]);
      return out;
    },
    markRow(c) { return {key: 'c' + c.id, role: 'mark', channel: c.channel, started: c.at, content: '', steps: [], ctx: [], files: []}; },
    markText(m) { return 'New conversation' + (m.channel === 'telegram' ? ' from Telegram' : '') + (m.started ? ' · ' + this.when(m.started) : ''); },
    // Scrolling up loads the rest of this conversation. What came before it is loaded only by the button (btn).
    async loadOlder(btn) {
      const cross = !this.hist.more;
      if (this.hist.busy || (cross && (!btn || !this.hist.past))) return;
      this.hist.busy = true;
      try {
        const hist = await this.api('/api/history?before=' + (this.hist.first || this.hist.start + 1) + (cross ? '&cross=1' : ''));
        const f = this.$refs.feed, was = f.scrollHeight, top = f.scrollTop;
        this.chat.unshift(...this.histRows(hist));
        if (cross) this.hist.past = hist.more; else this.hist.more = hist.more;
        if (hist.messages.length) this.hist.first = hist.messages[0].id;
        this.$nextTick(() => { f.scrollTop = top + f.scrollHeight - was; });   // keep the message the user was reading in place
      } finally { this.hist.busy = false; }
    },
    feedScroll(e) { const f = e.target; if (f.scrollTop < 80) this.loadOlder(); this.away = f.scrollHeight - f.scrollTop - f.clientHeight > 320; },

    // ---------- conversation: an empty window, and the next message starts without the last exchange ----------
    async newChat() {
      this.freshWindow((await this.api('/api/conversation', {})).start);
      this.$nextTick(() => this.$refs.draft.focus());
    },
    // the window of a conversation that has just begun, here or on Telegram: empty, with the earlier messages one button away
    freshWindow(start) {
      const had = this.chat.length > 0 || this.hist.more || this.hist.past;
      this.chat = []; this.hist = {more: false, past: had, start, first: 0, busy: false}; this.fresh = true; this.side = {run: 0, nodes: [], edges: []}; M.setData([], []);
    },
    grow(t) { if (!t || !t.offsetParent) return; t.style.height = 'auto';   /* a hidden box measures 0: it keeps its height */ t.style.height = Math.min(t.scrollHeight, 200) + 'px'; },

    // ---------- the memories of one answer ----------
    howText(h) { return {recalled: 'in the starting context', skill: 'skill in the starting context', found: 'looked up', updated: 'updated', added: 'newly added'}[h] || h; },
    async loadSide(runId) {
      if (!runId) return;
      const d = await this.api('/api/run/' + runId + '/memory');
      d.nodes.forEach(n => { if (n.how === 'recalled' && n.kind === 'skill') n.how = 'skill'; });
      // a pulse for every change while the run is followed: a memory newly reached, or one whose part in the run grew
      const state = n => n.how + (n.looked ? '+' : '');
      const before = this.side.run === runId ? new Map(this.side.nodes.map(n => [n.id, state(n)])) : null;
      this.side = {run: runId, nodes: d.nodes, edges: d.edges};
      M.setData(d.nodes.map(n => ({...n})), d.edges);
      if (before) d.nodes.filter(n => before.get(n.id) !== state(n)).forEach(n => M.pulse(n.id, n.looked && before.has(n.id) && before.get(n.id) === n.how ? 'found' : n.how));
    },
    sideSoon(runId) { clearTimeout(sideTimer); sideTimer = setTimeout(() => this.loadSide(runId), 300); },
    toggleSide() { this.showSide = !this.showSide; localStorage.setItem('side', this.showSide ? '1' : '0'); if (this.showSide) this.$nextTick(() => { M.resize(); M.fit(); }); },
    showMemory(runId) { if (!this.showSide) this.toggleSide(); this.loadSide(runId); },

    // ---------- raw: the exact request and everything that came back ----------
    hl,
    // ---------- listening: an answer read aloud by the text-to-speech model ----------
    canSpeak() { return !!(this.setup && this.setup.tts); },
    toggleAutoRead() {
      this.autoRead = !this.autoRead; localStorage.setItem('autoread', this.autoRead ? '1' : '0');
      if (!this.autoRead) this.hush();
      this.toast(this.autoRead ? 'New answers will be read aloud' : 'Reading aloud is off', 'ok');
    },
    hush() { sayGen++; sayQueue = []; if (player) { player.pause(); player = null; } this.say = {key: '', loading: false}; },
    // The link under an answer: read that answer now (or stop, when it is the one being read).
    readAloud(m) {
      if (this.say.key === m.key) return this.hush();
      this.hush();
      sayQueue.push({key: m.key, id: m.key, text: m.content});
      this.sayNext();
    },
    // Reading by itself: what the agent says goes in a line, so a note between two steps is not cut off by the next.
    saySoon(m, text, id) {
      if (!this.autoRead || !this.canSpeak() || m.channel !== 'web' || !(text || '').trim()) return;
      try { if (sessionStorage.getItem('said-' + id)) return; sessionStorage.setItem('said-' + id, '1'); } catch (e) {}   // not again after a reload
      sayQueue.push({key: m.key, id, text, auto: true});
      this.sayNext();
    },
    async sayNext() {
      if (this.say.key || !sayQueue.length) return;
      const it = sayQueue.shift(), gen = sayGen;
      const next = () => { if (gen !== sayGen) return; player = null; this.say = {key: '', loading: false}; this.sayNext(); };
      this.say = {key: it.key, loading: true};
      try {
        let src = spoken.get(it.id);
        if (!src) {
          const r = await fetch('/api/say', {method: 'POST', headers: {'Content-Type': 'application/json'}, body: JSON.stringify({text: it.text})});
          if (!r.ok) throw new Error((await r.json().catch(() => ({}))).error || 'http ' + r.status);
          src = URL.createObjectURL(await r.blob());
          spoken.set(it.id, src);
        }
        if (gen !== sayGen) return;                         // stopped while the audio was being made
        player = new Audio(src);
        player.onended = player.onerror = next;
        this.say.loading = false;
        await player.play();
      } catch (e) {
        if (gen !== sayGen) return;
        if (e && e.name === 'NotAllowedError') { this.hush(); return this.toast('The browser did not let the sound start by itself: press "listen" under the answer.', 'bad'); }
        if (!it.auto || !/nothing to read/.test(e.message || '')) this.toast('Could not read this aloud: ' + (e.message || e), 'bad');
        next();
      }
    },
    async copy(text, btn) {
      try { await navigator.clipboard.writeText(text); }
      catch (e) {   // a page opened over plain http from another computer has no clipboard API: copy through a hidden field
        const t = document.createElement('textarea'); t.value = text; t.style.cssText = 'position:fixed;opacity:0'; document.body.appendChild(t); t.select();
        let ok = false; try { ok = document.execCommand('copy'); } catch (e2) {} t.remove();
        if (!ok) return this.toast('Copying is not allowed by the browser here.', 'bad');
      }
      this.toast('Copied', 'ok');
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
          out.push({key: 's' + s.id, role: 'tool', cls: 'toolres' + (s.ok ? '' : ' fail'), obj: {role: 'tool', tool_call_id: s.tool_call_id, name: s.tool_name, content: s.content},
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
    // The graph is fetched only while it is on screen. Changes that arrive while it is hidden mark it out of date,
    // and it is fetched again when it is next opened.
    async loadGraph() {
      this.graphStale = false;
      const g = await this.api('/api/graph');
      this.graphCount = g.nodes.length; this.graphTotal = g.total ?? g.nodes.length; this.graphLoaded = true;
      G.setData(g.nodes, g.edges);
    },
    graphShown() { return this.tab === 'Memory' && this.memView === 'graph'; },
    graphSoon(fn) {            // many memory events arrive together: reload the graph once, then run the pulses
      if (!this.graphShown()) { this.graphStale = true; return; }   // nobody would see the pulses either
      this._after = (this._after || []).concat(fn ? [fn] : []);
      clearTimeout(graphTimer);
      graphTimer = setTimeout(async () => { const fns = this._after; this._after = []; await this.loadGraph(); fns.forEach(f => f()); }, 250);
    },
    fit() { G.fit(); },

    // ---------- live feed of everything the agent and mind-wire do ----------
    listen() {
      const es = new EventSource('/api/events');
      es.onopen = () => this.loadTerms();   // also after a reconnect, when events may have been missed
      setInterval(() => { if (this.terms.length) this.clock = Date.now(); }, 1000);
      es.onmessage = ev => {
        const e = JSON.parse(ev.data), mwr = e.channel === 'mindwire', who = mwr ? 'mindwire' : 'agent';
        switch (e.type) {
          case 'node':
            this.act(e.by, (e.by === 'user' ? 'you' : e.by) + ' ' + e.action + ' #' + e.id + ' ' + e.title);
            this.graphSoon(() => G.pulse(e.id, e.by));
            if (e.by === 'mindwire' && this.mwv.live) this.mwGraphSoon();
            if (this.tab === 'Memory') this.memSoon();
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
          case 'conversation':      // started on Telegram or in another tab: this window empties too, unless a task is being shown in it
            if (this.chat.some(c => c.pending)) { if (this.chat[this.chat.length - 1].role !== 'mark') this.chat.push(this.markRow(e)); }
            else if (e.after_msg !== this.hist.start) this.freshWindow(e.after_msg);
            break;
          case 'context':
            if (!mwr) { G.light((e.nodes || []).map(n => n.id)); this.act('agent', 'recalled ' + (e.nodes || []).length + ' memories for the new prompt'); this.sideSoon(e.run); }
            if (this.tab === 'Raw' && !mwr) this.rawSoon(e.run);
            break;
          case 'tool_end':
            if (!mwr && e.run === this.side.run) this.sideSoon(e.run);
            if (this.tab === 'Raw' && e.run === this.rawId) this.rawSoon(e.run);
            this.act(who, (mwr ? 'mind-wire ' : '') + (e.label ? e.label + ' (' + e.name + ')' : e.name) + (e.ok ? ' ✓ ' : ' ✗ failed ') + this.dur(e.ms));
            break;
          case 'usage': this.creditSoon(); break;       // the agent is working: keep what is spent or left current
          case 'done':
            this.loadCredits(true);
            if (mwr) { this.mw = {active: false, text: ''}; this.act('mindwire', 'mind-wire: ' + (e.answer || '').slice(0, 220)); }
            else { this.act('agent', 'answered in ' + this.dur(e.duration_ms) + ' · ' + this.num(e.context_tokens) + ' context tokens'); if (e.run === this.side.run) this.sideSoon(e.run); }
            if (this.tab === 'Raw' && e.run === this.rawId) this.rawSoon(e.run);
            break;
          case 'reembed':
            if (this.setup) this.setup.reembed = {running: e.running, done: e.done, total: e.total, error: e.error};
            if (!e.running) this.act('agent', e.error ? 're-embedding stopped: ' + e.error : 're-embedded ' + e.total + ' memories and tools');
            break;
          case 'review':
            if (this.tab === 'Memory') this.memSoon();
            break;
          case 'schedule':
            if (this.tab === 'Tasks') this.loadSchedules();
            break;
          case 'telegram':   // a chat asked to be let in, or was approved from Telegram
            if (this.settings) this.api('/api/settings').then(n => { this.settings.tg_pending = n.tg_pending; this.settings.tg_allowed = n.tg_allowed; });
            break;
          case 'terminals':
            this.loadTerms();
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
      else if (e.altKey && !e.ctrlKey && !e.metaKey && /^[1-6]$/.test(e.key)) { e.preventDefault(); this.pal.open = false; this.go(this.tabs[+e.key - 1].t); }
      else if (e.altKey && !e.ctrlKey && !e.metaKey && e.code === 'KeyN') { e.preventDefault(); this.go('Chat'); if (!this.busy) this.newChat(); }
      else if (e.altKey && !e.ctrlKey && !e.metaKey && e.code === 'KeyM') { e.preventDefault(); this.go('Chat'); this.toggleSide(); }
    },
    palOpen() { this.pal = {open: true, q: '', i: 0, mem: [], busy: false}; this.$nextTick(() => this.$refs.palq.focus()); },
    palItems() {
      const q = this.pal.q.trim().toLowerCase(), go = (t, fn) => () => { this.go(t); if (fn) fn(); };
      const acts = [
        ['Go to', 'Chat', go('Chat')], ['Go to', 'Tasks and reminders', go('Tasks')], ['Go to', 'Memory list', go('Memory', () => this.setMem('list'))],
        ['Go to', 'Memory graph', go('Memory', () => this.setMem('graph'))], ['Go to', 'Activity overview', go('Activity', () => this.setAct('overview'))],
        ['Go to', 'Runs', go('Activity', () => this.setAct('runs'))], ['Go to', 'Live activity', go('Activity', () => this.setAct('live'))],
        ['Go to', 'Raw request of the last run', go('Raw')], ...this.secs.map(x => ['Settings', x[1], go('Settings', () => this.secGo(x[0]))]),
        ['Action', 'New conversation', go('Chat', () => this.newChat())], ['Action', 'New memory', () => this.newNode()],
        ['Action', 'Watch mind-wire', () => this.mwShow()], ['Action', 'Show or hide the memory panel', go('Chat', () => this.toggleSide())],
        ['Action', 'Switch light / dark', () => this.setTheme()],
      ];
      if (this.auth.password_set) acts.push(['Action', 'Sign out', () => this.signOut()]);
      return acts.filter(a => !q || (a[0] + ' ' + a[1]).toLowerCase().includes(q)).map(a => ({k: a[1], kind: a[0], label: a[1], run: a[2]}))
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
      let turn = null, k = 0, buf = {thinking: '', text: ''}, raf = 0;
      // streamed text is gathered and put on the page at most once a frame, not once per token
      const flush = () => {
        if (raf) { cancelAnimationFrame(raf); raf = 0; }
        if (!buf.thinking && !buf.text) return;
        if (this.mwv.run === run) {
          if (!turn) { v.items.push({k: ++k, type: 'turn', thinking: '', text: ''}); turn = v.items[v.items.length - 1]; }
          turn.thinking += buf.thinking; turn.text += buf.text;
          this.mwFeedDown();
        }
        buf = {thinking: '', text: ''};
      };
      const piece = (field, text) => { buf[field] += text; if (!raf) raf = requestAnimationFrame(flush); };
      es.onmessage = ev => {
        const e = JSON.parse(ev.data);
        if (this.mwv.run !== run) return es.close();
        if (e.type === 'thinking' || e.type === 'delta') return piece(e.type === 'delta' ? 'text' : 'thinking', e.text);
        flush();
        switch (e.type) {
          case 'batch': v.title = e.title; v.nodes = e.nodes; v.chat = e.chat; v.runs = e.runs; this.mwGraph(); break;
          case 'step': turn = null; break;
          case 'usage': v.stats = this.statLine(e); break;
          case 'tool_start': turn = null; v.items.push({k: ++k, type: 'tool', name: e.label || e.name, args: this.mwArgs(e.args), state: 'run', ms: 0, preview: ''}); break;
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
      this.chat.push({key: 'a' + runId + '_' + Date.now(), role: 'assistant', content: '', channel, run_id: runId, pending: true, thinking: '', steps: [], ctx: [], stats: '', files: [], status: '', built: false, turn: 0, of: 0, t0: Date.now(), open: false});
      return this.chat[this.chat.length - 1];
    },
    // the shell commands the agent has running right now (in front and in the background)
    async loadTerms() { try { this.terms = await this.api('/api/terminals'); this.clock = Date.now(); } catch (e) {} },
    async stopTerm(t) { try { await this.api('/api/terminals/' + t.id + '/stop', {}); } catch (e) { this.loadTerms(); } },
    termFor(t) { const s = Math.max(0, Math.round((this.clock - new Date(t.started)) / 1000)); return s < 60 ? s + ' s' : s < 3600 ? Math.floor(s / 60) + ' m ' + (s % 60) + ' s' : Math.floor(s / 3600) + ' h ' + Math.floor(s % 3600 / 60) + ' m'; },
    async send() {
      const text = this.draft.trim(), files = this.pending;
      if ((!text && !files.length) || this.busy < 0 || this.uploading) return;
      const working = this.busy > 0;    // the agent is busy: the message is handed to the task in progress
      if (!working) this.busy = -1;
      this.draft = ''; this.pending = []; this.fresh = false;
      this.$nextTick(() => this.grow(this.$refs.draft));
      const bubble = () => { this.chat.push({key: 'u' + Date.now(), role: 'user', content: text, channel: 'web', at: new Date().toISOString(), steps: [], ctx: [], files}); return this.chat[this.chat.length - 1]; };
      let um = working ? null : bubble();
      this.scroll();
      try {
        const r = await this.api('/api/chat', {text, attachments: files.map(f => f.id), coding: this.coding, spoken: this.autoRead && this.canSpeak()});
        if (r.added) {
          // a task was running (perhaps one started from Telegram): it took the message, and its own event shows it
          if (um) this.chat = this.chat.filter(c => c.key !== um.key);
          this.busy = r.run_id;
          if (!this.chat.some(c => c.run_id === r.run_id && c.pending)) this.follow(this.addPending(r.run_id, 'web'), r.run_id, null);
        } else {
          um = um || bubble();
          this.coding = false;   // coding mode is for one task: the next prompt is a normal one again
          this.busy = r.run_id;
          this.follow(this.addPending(r.run_id, 'web'), r.run_id, um);
        }
      } catch (e) { if (!working) this.busy = 0; if (!this.draft) this.draft = text; }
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
      } catch (e) { this.toast(e.message || 'The upload failed.', 'bad'); }
      this.uploading = false;
    },
    onPaste(ev) {
      const files = [...(ev.clipboardData ? ev.clipboardData.files : [])];
      if (files.length) { ev.preventDefault(); this.upload(files); }
    },
    async toggleRecord() {
      if (this.recording) { this._rec.stop(); return; }
      try {
        // a browser gives the microphone only to a page it trusts: https, or http on this machine (localhost)
        if (!navigator.mediaDevices) return this.toast(isSecureContext ? 'This browser has no microphone support.' : 'The browser only allows the microphone on https or on localhost. Open the page as http://localhost:' + (location.port || 80) + ' on this machine, or put it behind https.', 'bad');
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
      } catch (e) { this.toast('The microphone is not available: ' + e.message, 'bad'); }
    },
    // what a running answer is doing right now, in a word or two
    stage(m) {
      if (m.status) return m.status;
      if (!m.built && !m.turn) return 'Reading memory';
      const s = m.steps[m.steps.length - 1];
      if (s && s.state === 'run') return s.label ? s.label : 'Running ' + s.name;
      return m.content ? 'Writing' : 'Thinking';
    },
    elapsed(m) { const s = Math.max(0, Math.round((this.now - (m.t0 || this.now)) / 1000)); return s < 60 ? s + 's' : Math.floor(s / 60) + 'm ' + (s % 60) + 's'; },
    // a long task does not fill the answer with chips: the newest few while it runs, one summary when it is done
    stepsShown(m) { return m.open ? m.steps : m.pending ? m.steps.slice(-5) : []; },
    stepsNote(m) {
      const n = m.steps.length, bad = m.steps.filter(s => s.state === 'bad').length;
      if (m.open) return 'hide steps';
      if (m.pending) return n > 5 ? '+' + (n - 5) + ' earlier' : '';
      return n ? n + (n === 1 ? ' step' : ' steps') + (bad ? ' · ' + bad + ' failed' : '') : '';
    },
    stop() { if (this.busy > 0) this.api('/api/run/' + this.busy + '/stop', {}); },
    // a message of yours back in the box, to change and send again
    editMsg(m) {
      this.draft = m.content; this.pending = [...(m.files || [])];
      this.$nextTick(() => { const d = this.$refs.draft; this.grow(d); d.focus(); d.setSelectionRange(d.value.length, d.value.length); });
    },
    // "ask again" sits under the newest answer, when the message it answered is in the window
    askedBy(i) { for (let j = i - 1; j >= 0; j--) { const c = this.chat[j]; if (c.role === 'assistant') return null; if (c.role === 'user' && c.channel === 'web') return c; } return null; },
    retryable(i) { const u = this.askedBy(i); return !!u && !this.chat.slice(i + 1).some(c => c.role === 'assistant') && !!(u.content || (u.files || []).length); },
    retry(i) { const u = this.askedBy(i); if (!u || this.busy) return; this.draft = u.content; this.pending = [...(u.files || [])]; this.send(); },
    follow(m, runId, um) {
      let es, tries = 0, buf = '', tbuf = '', raf = 0;
      const near = () => { const f = this.$refs.feed; return f && f.scrollHeight - f.scrollTop - f.clientHeight < 140; };
      // Tokens arrive far faster than the screen redraws: gather them and render the answer at most once a frame.
      // Every other event flushes first, so nothing is read or reset out of order.
      const flush = () => {
        if (raf) { cancelAnimationFrame(raf); raf = 0; }
        if (!buf && !tbuf) return;
        const down = near();
        if (tbuf) { m.thinking += tbuf; tbuf = ''; }
        if (buf) { m.content += buf; buf = ''; }
        if (down) this.scroll();
      };
      const drop = () => { if (raf) { cancelAnimationFrame(raf); raf = 0; } buf = ''; tbuf = ''; };
      const end = () => { flush(); if (es) es.close(); if (m.pending && document.hidden) this.unseen = true; m.pending = false; if (this.busy === runId) this.busy = 0; };
      const open = () => {
      es = new EventSource('/api/run/' + runId + '/events');
      es.onopen = () => { if ((m.status || '').startsWith('Connection lost')) m.status = ''; };
      es.onmessage = ev => {
        const e = JSON.parse(ev.data);
        tries = 0;
        if (e.type === 'ping') return;
        if (e.type === 'delta' || e.type === 'thinking') {
          if (e.type === 'delta') buf += e.text; else tbuf += e.text;
          if (!raf) raf = requestAnimationFrame(flush);
          return;
        }
        flush();
        const down = near();
        switch (e.type) {
          case 'context': m.ctx = e.nodes || []; m.built = true; m.status = ''; break;
          case 'status': m.status = e.text; break;
          case 'user_msg':      // said while the agent works, from here or from Telegram: shown above the answer in progress
            if (!this.chat.some(c => c.key === 'i' + e.id || c.key === 'm' + e.id)) {
              const i = this.chat.findIndex(c => c.key === m.key);
              this.chat.splice(i < 0 ? this.chat.length : i, 0, {key: 'i' + e.id, role: 'user', content: e.text, channel: e.channel, at: e.at, steps: [], ctx: [], files: e.files || [], mid: true});
            }
            break;
          case 'prompt': if (um) um.content = this.tidy(e.text, um.channel); break;   // e.g. a voice message now has its transcript
          case 'file': m.files.push(e.file); break;
          case 'step': m.turn = e.n + 1; m.of = e.of || 0; if (!e.retry) m.status = '';
            if (e.n > 0 && !e.retry) this.saySoon(m, m.content, 'r' + runId + '-' + e.n);   // what the agent said before going on with its tools
            if (e.n > 0 || e.retry) { m.content = ''; m.thinking = ''; } break;
          case 'tool_start': this.saySoon(m, m.content, 'r' + runId + '-' + (m.turn || 1)); m.steps.push({k: m.steps.length, name: e.name, label: e.label || '', state: 'run', args: e.args}); break;
          case 'tool_end': { const s = m.steps.findLast(s => s.state === 'run'); if (s) { s.name = e.name; s.label = e.label || s.label; s.state = e.ok ? 'ok' : 'bad'; s.ms = e.ms; } break; }
          case 'usage': m.stats = this.statLine(e); break;      // tokens and cost so far, after every turn
          case 'done': m.at = m.at || new Date().toISOString(); m.content = e.answer || m.content || (e.status && e.status !== 'done' ? 'This task did not finish' + (e.error ? ': ' + e.error : '') + '.' : ''); m.status = ''; m.stats = this.statLine(e) + (e.mem_writes ? ' · ' + e.mem_writes + ' memory writes' : ''); end();
            if (e.status === 'done' && e.answer) this.saySoon(m, e.answer, 'r' + runId + '-end');
            break;
        }
        if (down) this.scroll();
      };
      // The connection dropped. If the run is still going, connect again: the server replays it from the start.
      es.onerror = async () => {
        if (!m.pending) return;
        es.close(); flush();
        try {
          const d = await (await fetch('/api/run/' + runId)).json();
          if (d.run.status !== 'running') { m.status = ''; m.content = d.run.answer || m.content || 'This task did not finish' + (d.run.error ? ': ' + d.run.error : '') + '.'; m.stats = this.statLine(d.run); return end(); }
        } catch (e) {}
        if (++tries > 40) { m.status = ''; m.content = m.content || 'The connection to the agent was lost. Reload the page to see how the task ended.'; return end(); }
        m.status = 'Connection lost, reconnecting…';
        setTimeout(() => { if (!m.pending) return; drop(); m.steps = []; m.content = ''; m.thinking = ''; m.files = []; open(); }, Math.min(1000 * tries, 8000));
      };
      };
      open();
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
    setMem(v) {
      this.memView = v;
      if (v !== 'graph') return;
      this.$nextTick(() => G.resize());
      if (this.graphStale) this.loadGraph();
    },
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
    // ---------- lists in pages: the server counts the rows and sends one page at a time ----------
    // a reload without a page number stays on the page being read; a new search or filter starts again at page 1
    async loadRuns(page) {
      const pg = this.runPg, p = page || pg.page;
      pg.busy = true;
      try {
        const r = await this.api('/api/runs?channel=' + encodeURIComponent(this.runFilter) + '&page=' + p + '&size=' + pg.size);
        this.runs = r.rows; Object.assign(pg, {page: r.page, total: r.total, more: r.more, loaded: true});
      } finally { pg.busy = false; }
    },
    pageInfo(pg, n) {
      if (!n) return '';
      const from = (pg.page - 1) * pg.size + 1, to = from + n - 1;
      return pg.total >= 0 ? this.num(from) + '–' + this.num(to) + ' of ' + this.num(pg.total) : this.num(from) + '–' + this.num(to) + (pg.more ? ' · more below' : '');
    },
    pages(pg) { return pg.total >= 0 ? Math.max(1, Math.ceil(pg.total / pg.size)) : 0; },
    // turning a page from the buttons under a long list: show the new page from its top
    async turn(which, page, el) {
      await (which === 'mem' ? this.loadMem(page) : this.loadRuns(page));
      const card = el && el.closest('.card');
      if (card && card.getBoundingClientRect().top < 0) card.scrollIntoView({block: 'start'});
    },
    async openRun(id) { this.tab = 'Activity'; this.actView = 'runs'; this.run = await this.api('/api/run/' + id); window.scrollTo(0, 0); },
    async loadMem(page, same) {   // same: a reload in the background keeps the search that is on screen, not what is being typed
      const pg = this.memPg, p = page || pg.page, q = same ? pg.q : this.memQ.trim();
      pg.busy = true;
      try {
        const r = await this.api('/api/memory?q=' + encodeURIComponent(q) + '&kind=' + encodeURIComponent(this.memKind) + '&page=' + p + '&size=' + pg.size);
        this.mem = r.rows; this.memKinds = r.kinds || []; Object.assign(pg, {page: r.page, total: r.total, more: r.more, q, loaded: true});
      } finally { pg.busy = false; }
    },
    memFilter(k) { this.memKind = this.memKind === k ? '' : k; this.loadMem(1); },
    memAll() { return this.memKinds.reduce((a, k) => a + k.n, 0); },
    memSoon() { clearTimeout(memTimer); memTimer = setTimeout(() => this.loadMem(0, true), 400); },   // many memory events arrive together during a run
    async openNode(id) { this.node = await this.api('/api/node/' + id); if (G) G.pulse(id, 'lit'); },
    newNode() { this.node = {node: {id: 0, kind: 'fact', title: '', summary: '', body: '', status: 'active'}, edges: [], history: [], source: []}; },
    async saveNode() {
      const n = this.node.node;
      if (n.id) await this.api('/api/node/' + n.id, {title: n.title, summary: n.summary, body: n.body, status: n.status});
      else n.id = (await this.api('/api/node', {kind: n.kind, title: n.title, summary: n.summary, body: n.body})).id;
      await this.openNode(n.id);
      if (this.tab === 'Memory') this.loadMem();
    },
    async loadSettings() {
      this.settings = await this.api('/api/settings');
      this.prompts = await this.api('/api/prompts');
      await this.loadConf();
      await this.loadSetup();
    },
    // ---------- what config.json can set: network access, limits, recall, folders ----------
    confTake(c) {
      this.conf = c; this.net = {access: c.access, port: c.port};
      this.confEdit = Object.fromEntries(c.fields.map(f => [f.key, f.value === null || f.value === undefined ? '' : String(f.value)]));
    },
    async loadConf() { this.confTake(await this.api('/api/config')); },
    confGroups() {
      const out = [];
      for (const f of this.conf.fields) { let g = out.find(x => x.name === f.group); if (!g) out.push(g = {name: f.group, fields: []}); g.fields.push(f); }
      return out;
    },
    confChanged() { return this.conf.fields.filter(f => String(this.confEdit[f.key]).trim() !== String(f.value === null || f.value === undefined ? '' : f.value)); },
    confDirty() { return this.confChanged().length > 0; },
    async saveConf() {
      const values = {};
      for (const f of this.confChanged()) {
        const v = String(this.confEdit[f.key]).trim();
        if (f.type === 'text') { values[f.key] = v; continue; }
        if (v === '' || isNaN(Number(v))) { this.toast(f.label + ' (' + f.group + '): a number is needed', 'bad'); return; }
        values[f.key] = Number(v);
      }
      if (!Object.keys(values).length) return;
      this.confTake(await this.api('/api/config', {values}));
      this.confMsg = 'Saved, and in use'; setTimeout(() => this.confMsg = '', 2500);
      this.loadHealth();
    },
    async confReset(f) { this.confTake(await this.api('/api/config', {values: {[f.key]: null}})); },
    netDirty() { return this.conf && (this.net.access !== this.conf.access || Number(this.net.port) !== this.conf.port); },
    async saveNet() {
      const port = Number(this.net.port), moved = port !== this.conf.port;
      this.netBusy = true;
      try {
        this.confTake(await this.api('/api/config', {access: this.net.access, port}));
        if (moved) {   // the page itself is now at the new port: go there
          this.netMsg = 'Moving to port ' + port + '…';
          setTimeout(() => { location.port = String(port); }, 1200);
          return;
        }
        // on the same port the address is closed and opened again just after this answer: look once it is back
        this.netMsg = 'Applied';
        setTimeout(async () => { try { await this.loadConf(); } catch (e) {} this.netBusy = false; setTimeout(() => this.netMsg = '', 2500); }, 2000);
      } catch (e) { this.netBusy = false; }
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
    async loadSetup() { this.setup = await this.api('/api/setup'); this.savedEmbed = this.setup.embedding; this.setupSnap = this.setupCore(); },
    // what is saved of the set-up, without the fields that only the page uses (open panels, model lists, messages)
    setupCore() {
      const s = this.setup; if (!s) return '';
      const m = x => ({id: x.id, type: x.type, inputs: x.inputs, efforts: x.efforts, dims: x.dims || 0, prefix: x.prefix || '', voice: x.voice || '', voices: x.voices || [], price_in: x.price_in || 0, price_out: x.price_out || 0, price_cache: x.price_cache || 0});
      return JSON.stringify({providers: s.providers.map(p => ({id: p.id, name: p.name, base_url: p.base_url, api_key: p.api_key || '', api_key_clear: !!p.api_key_clear, models: p.models.map(m)})), agent: s.agent, mindwire: s.mindwire, embedding: s.embedding, image: s.image, stt: s.stt || '', tts: s.tts || ''});
    },
    setupDirty() { return this.tab === 'Settings' && !!this.setup && this.setupCore() !== this.setupSnap; },
    provLine(p) { let h = p.base_url; try { h = new URL(p.base_url).host; } catch (e) {} return (h ? h + ' · ' : '') + p.models.length + (p.models.length === 1 ? ' model' : ' models'); },
    modelUse(p, m) {
      const ref = p.id + '/' + m.id, s = this.setup, out = [];
      if (s.agent.model === ref) out.push('agent');
      if (s.mindwire.model === ref) out.push('mind-wire');
      if (s.embedding === ref) out.push('memory search');
      if (s.image === ref) out.push('images');
      if (s.stt === ref) out.push('speech to text');
      if (s.tts === ref) out.push('text to speech');
      return out;
    },
    provUse(p) { return [...new Set(p.models.flatMap(m => this.modelUse(p, m)))]; },
    // the models a provider offers that are not ticked yet, after the filter; at most 150 are drawn
    offeredAll(p) { const q = (p.q || '').toLowerCase(); return (p.found || []).filter(o => !p.models.some(m => m.id === o.id) && (!q || o.id.toLowerCase().includes(q))); },
    offered(p) { return this.offeredAll(p).slice(0, 150); },
    offeredMore(p) { return Math.max(0, this.offeredAll(p).length - 150); },
    // one line that says what a model can do and what it costs
    modelNote(m) {
      const price = v => '$' + (+v).toFixed(v < 1 ? 3 : 2).replace(/\.?0+$/, '');
      if (m.type === 'chat') {
        const reads = ['text'].concat((m.inputs || []).map(k => ({image: 'images', pdf: 'PDF'}[k] || k)));
        return 'reads ' + reads.join(', ') + ((m.efforts || []).length ? ' · thinking ' + m.efforts.join('/') : '') +
          ' · ' + (m.price_in || m.price_out ? price(m.price_in || 0) + ' in, ' + price(m.price_out || 0) + ' out per million' : 'no price set');
      }
      if (m.type === 'embedding') return m.dims ? m.dims + ' dimensions' : '';
      if (m.type === 'tts') return 'voice: ' + (m.voice || (m.voices && m.voices[0]) || 'the usual one');
      return '';
    },
    // ---------- credit ----------
    // while a run goes on its turns come seconds apart: ask the providers at most once in five seconds
    creditSoon() { if (!this.creditTimer) this.creditTimer = setTimeout(() => { this.creditTimer = 0; this.loadCredits(true); }, 5000); },
    async loadCredits(fresh) { try { this.credits = await (await fetch('/api/credits' + (fresh ? '?fresh=1' : ''))).json() || {}; } catch (e) {} },
    // the credit of the provider behind a model, when there is something worth showing
    credit(ref) { const c = this.credits[(ref || '').split('/')[0]]; return c && c.kind !== 'local' && !(c.kind === 'spent' && !c.amount) ? c : null; },
    creditClass(c) { return c.kind + (c.kind === 'balance' && c.amount < 1 ? ' low' : ''); },
    mwModel() { const f = this.modelsOf('chat').find(m => m.ref === (this.setup.mindwire.model || this.setup.agent.model)); return f ? f.label : ''; },
    removeModel(p, i) {
      const use = this.modelUse(p, p.models[i]);
      if (use.length) return this.toast('This model is in use for: ' + use.join(', ') + '. Give that job another model in step 2 first.', 'bad');
      p.models.splice(i, 1);
    },
    modelsOf(type) {
      const out = [];
      for (const p of (this.setup ? this.setup.providers : [])) for (const m of p.models) if (m.type === type && m.id) out.push({ref: p.id + '/' + m.id, label: (this.setup.providers.length > 1 ? p.name + ' · ' : '') + m.id, m});
      return out;
    },
    // the thinking levels that can be chosen for a model: the ones marked on it, or the usual ones when none is marked
    effortsOf(ref) { const f = this.modelsOf('chat').find(m => m.ref === ref || (!ref && m.ref === this.setup.agent.model)); return !f ? [] : (f.m.efforts || []).length ? f.m.efforts : (this.setup.default_efforts || ['low', 'medium', 'high']); },
    fixEfforts() { for (const c of [this.setup.agent, this.setup.mindwire]) if (c.effort && !this.effortsOf(c.model).includes(c.effort)) c.effort = ''; },
    toggle(list, v) { const i = list.indexOf(v); if (i < 0) list.push(v); else list.splice(i, 1); },
    addProvider() {
      this.setup.providers.push({id: 'n' + Date.now(), name: '', base_url: '', api_key: '', key_set: false, api_key_clear: false, models: [], open: true, needsKey: false, found: null, q: '', manual: '', msg: '', ok: null});
      this.$nextTick(() => { const all = document.querySelectorAll('.prov'); if (all.length) all[all.length - 1].scrollIntoView({behavior: 'smooth', block: 'center'}); });
    },
    // fills in the name and address of a known service
    quickFill(p, s) {
      p.name = s.name; p.base_url = s.url; p.needsKey = !!s.key; p.found = null; p.ok = null;
      p.msg = s.key ? 'Paste the API key, then press Connect.' : '';
      if (!s.key) this.loadModels(p);   // a local server needs no key: show its models right away
    },
    removeProvider(i) {
      const p = this.setup.providers[i], use = this.provUse(p);
      if (use.length) return this.toast('A model of this API is in use for: ' + use.join(', ') + '. Give that job another model in step 2 first.', 'bad');
      if (!p.models.length || confirm('Remove ' + (p.name || 'this API') + ' and its ' + p.models.length + ' models?')) this.setup.providers.splice(i, 1);
    },
    // ticks a model: o is what the provider said about it (kind, what it reads, prices), where it said anything
    addModel(p, o) {
      const id = o.id;
      if (!id || p.models.some(m => m.id === id)) return;
      p.models.push({id, type: o.type || 'chat', inputs: [...(o.inputs || [])], efforts: [...(o.efforts || [])], dims: 0, prefix: '', voice: '', voices: [...(o.voices || [])], price_in: o.price_in || 0, price_out: o.price_out || 0, price_cache: o.price_cache || 0, open: false});
      // the first model of a kind takes the job that nobody has yet
      const ref = p.id + '/' + id, st = this.setup, type = o.type || 'chat';
      if (type === 'chat' && !st.agent.model) st.agent.model = ref;
      if (type === 'embedding' && !st.embedding) st.embedding = ref;
      for (const k of ['image', 'stt', 'tts']) if (type === k && !st[k]) st[k] = ref;
    },
    addManual(p) {
      const id = (p.manual || '').trim(); if (!id) return;
      const emb = /embed|bge-|minilm/i.test(id), tts = /tts|speech|kokoro|chatterbox|orpheus/i.test(id), stt = !tts && /whisper|transcri|voxtral|chirp/i.test(id), img = /dall-e|gpt-image|flux|diffusion|sdxl|imagen/i.test(id);
      this.addModel(p, (p.found || []).find(o => o.id === id) || {id, type: emb ? 'embedding' : stt ? 'stt' : tts ? 'tts' : img ? 'image' : 'chat'});
      p.manual = '';
    },
    async loadModels(p) {
      p.loading = true; p.msg = '';
      try {
        const r = await this.api('/api/models', {id: p.id, base_url: p.base_url, api_key: p.api_key, api_key_clear: p.api_key_clear});
        p.ok = !r.error;
        if (r.error) p.msg = 'Could not connect: ' + r.error;
        else { p.found = r.models; p.msg = 'Connected · ' + r.models.length + ' models' + (r.models.some(o => o.known) ? ', with what they read and cost' : ''); }
      } catch (e) { p.ok = false; p.msg = 'Could not connect.'; }
      p.loading = false;
    },
    async saveSetup() {
      this.saving = true;
      try {
        const s = this.setup;
        this.setup = await this.api('/api/setup', {providers: s.providers, agent: s.agent, mindwire: s.mindwire, embedding: s.embedding, image: s.image, stt: s.stt || '', tts: s.tts || ''});
        this.savedEmbed = this.setup.embedding; this.setupSnap = this.setupCore();
        this.toast('Models saved', 'ok'); this.loadCredits(true);
      } finally { this.saving = false; }
    },
    async setRole() {
      this.fixEfforts();
      try { this.setup = await this.api('/api/role', {role: 'agent', model: this.setup.agent.model, effort: this.setup.agent.effort}); this.setupSnap = this.setupCore(); } catch (e) { this.loadSetup(); }
    },
    // what the attach button says on hover: what can be attached, and what the chosen model reads itself
    attachTip() {
      const reads = this.setup ? ['text'].concat(this.setup.agent_inputs.map(k => ({image: 'images', pdf: 'PDF'}[k] || k))) : [];
      return 'Images, audio, video or documents. You can also paste or drop them here.' + (reads.length ? ' This model reads ' + reads.join(', ') + '.' : '');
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
      this.sched = {title: '', prompt: '', run_at: '', repeat_minutes: 0, times: '', until: '', model: '', effort: ''};
      this.loadSchedules();
    },
    // the model a reminder runs on: '' is the agent's own, whichever that is when the reminder is due
    async schedModel(s, model, effort) {
      if (!model || !this.effortsOf(model).includes(effort)) effort = '';
      try { await this.api('/api/schedule/' + s.id, {action: 'model', model, effort}); } finally { this.loadSchedules(); }
    },
    schedModelGone(s) { return !!s.model && !!this.setup && !this.modelsOf('chat').some(m => m.ref === s.model); },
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
