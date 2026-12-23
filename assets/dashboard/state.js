export const state = {
  view: 'threads',
  agentName: null,
  agents: [],
  threads: [],
  threadFilter: 'open',
  threadAgent: '',
  threadQuery: '',
  threadRef: null,
  threadDetail: null,
  threadReplyMode: 'send',
  threadNewMode: 'send',
  threadLoadToken: 0,
  threadSessionEvents: new Map(),
  threadOpenTraces: new Set(),
  work: [],
  unavailable: [],
  lastRefresh: null,
  pending: [],
  health: null,
  detail: null,
  sessions: [],
  sessionLimit: 30,
  panel: null,
  panelWide: false,
  panelOpener: null,
  showTools: localStorage.getItem('fleet.showTools') !== '0',
  allToolsExpanded: false,
  composerMode: 'send',
  agentTemplate: 'workspace',
  rosterQuery: '',
  rosterStatus: 'all',
  rosterIdx: -1,
  sending: [],
  openTools: new Set(),
  openClusters: new Set(),
  gateDrafts: {},
  answeringGates: new Set(),
  armedConfirm: new Map(), // key -> timeout id
  memFiles: {},
  memSaved: {},
  // What each file held when editing began, so a save can't overwrite someone else's.
  memRevision: {},
  memEditing: new Set(),
  defEditing: false,
  defSaved: '',
  defRevision: undefined,
  defCurrent: '',
  defPath: '',
  routineAdding: false,
  routineEditing: null, // routine name being edited inline
  routineSaved: '',
  routineRevision: undefined,
  routineCurrent: '',
  routinePath: '',
  pendingDiscard: null, // { message, onDiscard }
  rawModal: { open: false, runId: null, data: null, mode: 'formatted', hideNoise: true, expanded: false, query: '', opener: null },
  kbdOpener: null,
  focusRun: null,
  seenAgentState: new Map(),
  primed: false,
  lastAnnounce: '',
  faviconKey: '',
  refreshTimer: null,
  toastTimer: null,
  agentLoadToken: 0,
  plateMap: new Map(),
};

export const reducedMotion = window.matchMedia('(prefers-reduced-motion: reduce)');
export const $ = (id) => document.getElementById(id);
export const enc = encodeURIComponent;
export const esc = (s) => String(s ?? '').replace(/[&<>"']/g, (c) => ({ '&': '&amp;', '<': '&lt;', '>': '&gt;', '"': '&quot;', "'": '&#39;' }[c]));
export const shortId = (id) => (id || '').slice(0, 8);
export const plural = (n, one, many) => (n === 1 ? one : many);
export const isToday = (iso) => {
  if (!iso) return false;
  const d = new Date(iso), n = new Date();
  return d.getFullYear() === n.getFullYear() && d.getMonth() === n.getMonth() && d.getDate() === n.getDate();
};
export const fmtClock = (iso) => (iso ? new Date(iso).toLocaleTimeString([], { hour: '2-digit', minute: '2-digit', hour12: false }) : '');
export const fmtClockSec = (iso) => (iso ? new Date(iso).toLocaleTimeString([], { hour: '2-digit', minute: '2-digit', second: '2-digit', hour12: false }) : '');
export const fmtDay = (iso) => {
  if (!iso) return '';
  const d = new Date(iso);
  const y = new Date(); y.setDate(y.getDate() - 1);
  if (isToday(iso)) return 'Today';
  if (d.toDateString() === y.toDateString()) return 'Yesterday';
  return d.toLocaleDateString([], { weekday: 'short', month: 'short', day: 'numeric' });
};
export const fmtWhen = (iso) => (iso ? (isToday(iso) ? fmtClock(iso) : `${fmtDay(iso)} ${fmtClock(iso)}`) : '');
export const fmtDur = (ms) => {
  if (ms == null) return '—';
  if (ms < 1000) return `${ms}ms`;
  if (ms < 60000) return `${(ms / 1000).toFixed(1)}s`;
  return `${Math.floor(ms / 60000)}m ${Math.round((ms % 60000) / 1000)}s`;
};
export const fmtSecs = (secs) => {
  if (secs == null) return '—';
  if (secs < 60) return `${secs}s`;
  if (secs < 3600) return secs % 60 ? `${Math.floor(secs / 60)}m ${secs % 60}s` : `${secs / 60}m`;
  const h = Math.floor(secs / 3600), m = Math.round((secs % 3600) / 60);
  return m ? `${h}h ${m}m` : `${h}h`;
};
export const fmtTokens = (n) => (n >= 1000000 ? `${(n / 1000000).toFixed(1)}M` : n >= 1000 ? `${Math.round(n / 1000)}k` : String(n || 0));
export const fmtCost = (c) => (c == null ? '—' : `$${Number(c).toFixed(2)}`);
export const relTime = (iso) => {
  if (!iso) return '';
  const s = Math.max(0, (Date.now() - new Date(iso).getTime()) / 1000);
  if (s < 45) return 'just now';
  if (s < 3600) return `${Math.round(s / 60)} min ago`;
  if (s < 86400) return `${Math.round(s / 3600)}h ago`;
  return fmtDay(iso);
};
export function shortPath(p) {
  if (!p) return '';
  const home = p.match(/^\/(?:Users|home)\/[^/]+/);
  const t = home ? `~${p.slice(home[0].length)}` : p;
  const parts = t.split('/').filter(Boolean);
  return parts.length > 3 ? `…/${parts.slice(-2).join('/')}` : t;
}
export const guardrailText = (g) => [
  g.timeout_secs ? `${fmtSecs(g.timeout_secs)} timeout` : '',
  g.max_turns ? `${g.max_turns} turns` : '',
  g.max_budget_usd ? `$${g.max_budget_usd} cap` : '',
].filter(Boolean).join(' · ');
export const agentForJob = (job) => (job?.startsWith('handoff:') ? (job.split(':')[1] || job) : job);

// Disambiguated train-line codes across all known agents
export function rebuildPlateMap() {
  const used = new Set();
  const map = new Map();
  const names = state.agents.map((a) => a.name).slice().sort();
  for (const name of names) {
    const words = String(name || '?').split(/[-_\s.:]+/).filter(Boolean);
    let code = words.length > 1
      ? words.slice(0, 3).map((w) => w[0]).join('').toUpperCase()
      : words[0].slice(0, 3).toUpperCase();
    if (used.has(code)) {
      const alt = (words[0].slice(0, 2) + (words[1]?.[0] || words[0][2] || '')).toUpperCase();
      if (alt && !used.has(alt)) {
        code = alt;
      } else {
        let n = 2;
        while (used.has(`${code.slice(0, 2)}${n}`)) n++;
        code = `${code.slice(0, 2)}${n}`;
      }
    }
    used.add(code);
    map.set(name, code);
  }
  state.plateMap = map;
}
export function plateCode(name) {
  if (state.plateMap.has(name)) return state.plateMap.get(name);
  const words = String(name || '?').split(/[-_\s.:]+/).filter(Boolean);
  return (words.length > 1 ? words.slice(0, 3).map((w) => w[0]).join('') : words[0].slice(0, 3)).toUpperCase();
}

export async function copyText(text, label = 'Copied') {
  try {
    await navigator.clipboard.writeText(text);
    showToast(label);
  } catch (_) {
    showToast('Copy failed — select manually', true);
  }
}

// Dirty-state tracking across Definition, Routine, and Memory editors
export function hasDirtyDef() {
  return state.defEditing && state.defCurrent !== state.defSaved;
}
export function hasDirtyRoutine() {
  return Boolean(state.routineEditing) && state.routineCurrent !== state.routineSaved;
}
export function dirtyMemoryPaths() {
  const dirty = [];
  for (const path of state.memEditing) {
    if ((state.memFiles[path] ?? '') !== (state.memSaved[path] ?? '')) dirty.push(path);
  }
  return dirty;
}
export function hasAnyUnsavedEdits() {
  return hasDirtyDef() || hasDirtyRoutine() || dirtyMemoryPaths().length > 0;
}
export function clearAllDirtyEdits() {
  state.defEditing = false;
  state.defCurrent = state.defSaved;
  state.routineAdding = false;
  state.routineEditing = null;
  state.routineCurrent = state.routineSaved;
  for (const path of state.memEditing) state.memFiles[path] = state.memSaved[path] ?? '';
  state.memEditing.clear();
  state.pendingDiscard = null;
}
window.addEventListener('beforeunload', (e) => {
  if (hasAnyUnsavedEdits()) { e.preventDefault(); e.returnValue = ''; }
});

export function showToast(msg, isErr) {
  const el = $('toast');
  el.textContent = msg;
  el.classList.toggle('err', Boolean(isErr));
  el.classList.add('show');
  clearTimeout(state.toastTimer);
  state.toastTimer = setTimeout(() => el.classList.remove('show'), isErr ? 5000 : 3200);
}

// Two-step destructive confirmation helper (auto-disarms after 5s)
export function wireTwoStep(btn, { key, armLabel, onConfirm }) {
  if (!btn) return;
  const origText = btn.textContent;
  let cancelBtn = null;
  const disarm = () => {
    clearTimeout(state.armedConfirm.get(key));
    state.armedConfirm.delete(key);
    btn.dataset.armed = '';
    btn.textContent = origText;
    btn.classList.remove('btn-signal');
    if (cancelBtn?.parentNode) cancelBtn.remove();
    cancelBtn = null;
  };
  btn.addEventListener('click', async () => {
    if (btn.dataset.armed !== '1') {
      btn.dataset.armed = '1';
      btn.textContent = armLabel;
      btn.classList.add('btn-signal');
      cancelBtn = document.createElement('button');
      cancelBtn.type = 'button';
      cancelBtn.className = 'btn btn-subtle btn-sm';
      cancelBtn.textContent = 'Cancel';
      cancelBtn.addEventListener('click', (e) => { e.stopPropagation(); disarm(); btn.focus(); });
      btn.insertAdjacentElement('afterend', cancelBtn);
      clearTimeout(state.armedConfirm.get(key));
      state.armedConfirm.set(key, setTimeout(disarm, 5000));
      return;
    }
    disarm();
    btn.disabled = true;
    try {
      await onConfirm();
    } catch (err) {
      btn.disabled = false;
      showToast(err.message, true);
    }
  });
}

export function preserveFocus(fn) {
  const active = document.activeElement;
  const id = active?.id;
  let selector = null;
  if (!id && active && active !== document.body) {
    const toolDet = active.closest('details.tool[data-tool]');
    const clustDet = active.closest('details.tool-cluster[data-cluster]');
    if (active.matches('summary') && toolDet) selector = `details.tool[data-tool="${CSS.escape(toolDet.dataset.tool)}"] > summary`;
    else if (active.matches('summary') && clustDet) selector = `details.tool-cluster[data-cluster="${CSS.escape(clustDet.dataset.cluster)}"] > summary`;
    else if (active.dataset?.stop) selector = `[data-stop="${CSS.escape(active.dataset.stop)}"]`;
    else if (active.dataset?.agent) selector = `[data-agent="${CSS.escape(active.dataset.agent)}"]`;
    else if (active.dataset?.answer) selector = `[data-answer="${CSS.escape(active.dataset.answer)}"][data-value="${CSS.escape(active.dataset.value || '')}"]`;
  }
  const sel = active && typeof active.selectionStart === 'number' ? [active.selectionStart, active.selectionEnd] : null;
  fn();
  if (document.activeElement !== active) {
    const el = id ? $(id) : (selector ? document.querySelector(selector) : null);
    if (el) {
      el.focus({ preventScroll: true });
      if (sel && el.setSelectionRange) el.setSelectionRange(sel[0], sel[1]);
    }
  }
}


export function currentAgent() {
  return state.agents.find((a) => a.name === state.agentName) || state.detail?.agent || null;
}


export function todayLogPath() {
  const d = new Date();
  const p = (n) => String(n).padStart(2, '0');
  return `${d.getFullYear()}-${p(d.getMonth() + 1)}-${p(d.getDate())}.md`;
}

export const memState = { files: [], selected: 'MEMORY.md', query: '', hits: null, searchTimer: null };

export function memFileLabel(path) {
  if (path === 'MEMORY.md') return { group: 'About you', label: 'About you', order: 0 };
  const day = path.match(/^(\d{4})-(\d\d)-(\d\d)\.md$/);
  if (day) {
    const d = new Date(+day[1], +day[2] - 1, +day[3]);
    const today = todayLogPath() === path;
    return { group: 'Daily logs', label: today ? 'Today' : d.toLocaleDateString([], { weekday: 'short', month: 'short', day: 'numeric' }), order: 1 };
  }
  const notes = path.match(/^agents\/(.+)\.md$/);
  if (notes) return { group: 'Agent notes', label: notes[1], agent: notes[1], order: 2 };
  if (path.startsWith('metrics/')) return { group: 'Charts', label: path.slice(8).replace(/\.md$/, ''), order: 3 };
  return { group: 'Other', label: path, order: 4 };
}
