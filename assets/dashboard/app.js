import { loadOps } from './views/ops.js';
import { refreshActivity } from './views/activity.js';
import {
  state, memState, reducedMotion, $, enc, esc, shortId, fmtSecs,
  hasAnyUnsavedEdits, clearAllDirtyEdits, showToast,
} from './state.js';
import { api } from './api.js';
import {
  updateIndex, visibleRosterAgents, renderRoster, renderGates,
  renderAnnouncement, updateTabSignals, refreshRoster, toggleNewAgent,
} from './views/roster.js';
import { openAgent, refreshAgent } from './views/conversation.js';
import {
  openThread, refreshActiveThread, renderThreadsView, toggleNewThread,
} from './views/threads.js';
import {
  setPanel, saveDefinitionEditor, saveRoutineEditor, closeRawModal, openKbdModal, closeKbdModal,
  loadMemoryPanel, saveMemoryPath, loadMemoryPage,
} from './views/panels.js';

// Let a quick pass over an icon finish its return, even after the pointer leaves.
async function greet(icon) {
  if (reducedMotion.matches || icon.classList.contains('is-greeting')) return;
  icon.classList.add('is-greeting');
  const animations = icon.getAnimations({ subtree: true });
  await Promise.allSettled(animations.map((animation) => animation.finished));
  icon.classList.remove('is-greeting');
}

const brand = document.querySelector('.brand');
brand.addEventListener('focus', () => {
  if (brand.matches(':focus-visible')) greet(brand);
});
document.addEventListener('pointerenter', (event) => {
  if (event.pointerType === 'touch') return;
  const icon = event.target;
  if (icon instanceof Element && icon.matches('.brand, .agent-row .plate')) greet(icon);
}, true);

// ---------- Routing ----------
export function showView(view) {
  $('view-ops').classList.toggle('active', view === 'ops');
  $('navOps').classList.toggle('current', view === 'ops');
  $('directory').hidePopover();
  $('activityDialog').close();
  state.view = view;
  $('view-threads').classList.toggle('active', view === 'threads');
  $('view-thread').classList.toggle('active', view === 'thread');
  $('view-roster').classList.toggle('active', view === 'roster');
  $('view-agent').classList.toggle('active', view === 'agent');
  $('view-memory').classList.toggle('active', view === 'memory');
  $('crumbThreads').classList.toggle('current', view === 'threads');
  $('crumbAgents').classList.toggle('current', view === 'roster');
  $('navMemory').classList.toggle('current', view === 'memory');
  $('btnNewAgentTop').classList.toggle('hidden', view === 'roster' || view === 'threads' || view === 'thread' || view === 'ops');
  const showDetailCrumb = view === 'agent' || view === 'thread';
  $('crumbSep').classList.toggle('hidden', !showDetailCrumb);
  $('crumbAgent').classList.toggle('hidden', !showDetailCrumb);
  updateIndex();
}

export function parseHash() {
  const safeDecode = (seg) => {
    try {
      return decodeURIComponent(seg);
    } catch {
      return seg;
    }
  };
  const parts = location.hash.replace(/^#\/?/, '').split('/').filter(Boolean).map(safeDecode);
  if (parts[0] === 'threads' && parts[1]) return { view: 'thread', ref: parts[1] };
  if (parts[0] === 'threads') return { view: 'threads' };
  if (parts[0] === 'ops') return { view: 'ops' };
  if (parts[0] === 'monitors') return { view: 'roster' };
  if (parts[0] === 'agents' && parts[1] && parts[2] === 'routines') {
    return { view: 'agent', name: parts[1], panel: 'details', routine: parts[3] || '' };
  }
  if (parts[0] === 'agents' && parts[1]) return { view: 'agent', name: parts[1], panel: ['details', 'memory'].includes(parts[2]) ? parts[2] : null };
  if (parts[0] === 'agents') return { view: 'roster' };
  if (parts[0] === 'runs' && parts[1]) return { view: 'run', id: parts[1] };
  if (parts[0] === 'jobs' && parts[1]) return { view: 'legacy-job', name: parts[1] };
  if (parts[0] === 'memory') return { view: 'memory', path: parts.slice(1).join('/') || null };
  return { view: 'threads' };
}

let lastAppliedHash = location.hash;
export async function applyRoute() {
  if (location.hash !== lastAppliedHash && hasAnyUnsavedEdits()) {
    const leave = window.confirm('You have unsaved edits. Leave and discard them?');
    if (!leave) {
      history.replaceState(null, '', lastAppliedHash || '#/');
      return;
    }
    clearAllDirtyEdits();
  }
  lastAppliedHash = location.hash;
  $('deleteAgent').close();
  $('avatarDialog').close();
  const r = parseHash();
  if (r.view === 'ops') {
    state.agentName = null;
    state.threadRef = null;
    showView('ops');
    updateTabSignals();
    await loadOps();
    return;
  }
  if (r.view === 'thread') {
    state.agentName = null;
    showView('thread');
    await openThread(r.ref);
    updateTabSignals();
    return;
  }
  if (r.view === 'threads') {
    state.agentName = null;
    state.threadRef = null;
    showView('threads');
    renderThreadsView();
    updateTabSignals();
    return;
  }
  if (r.view === 'agent') {
    state.threadRef = null;
    await openAgent(r.name, r.panel);
    if (r.routine !== undefined && location.hash === lastAppliedHash && state.agentName === r.name && state.panel === 'details') {
      const item = r.routine
        ? $('panelBody').querySelector(`.routine-item[data-routine="${CSS.escape(r.routine)}"]`)
        : $('btnAddRoutine');
      if (!r.routine && item && !state.detail?.agent.routines?.length && !state.routineAdding) {
        item.click();
        return;
      }
      item?.scrollIntoView({ block: 'nearest' });
      item?.focus({ preventScroll: true });
    }
    return;
  }
  if (r.view === 'legacy-job') { location.replace(`#/agents/${enc(r.name)}/details`); return; }
  if (r.view === 'memory') {
    state.agentName = null;
    state.threadRef = null;
    showView('memory');
    if (r.path) memState.selected = r.path;
    updateTabSignals();
    return loadMemoryPage();
  }
  if (r.view === 'run') {
    try {
      const detail = await api(`/api/sessions/${enc(r.id)}`);
      state.focusRun = detail.session.id;
      if (detail.session.thread_id) {
        location.replace(`#/threads/${enc(detail.session.thread_id)}`);
      } else {
        location.replace(`#/agents/${enc(detail.session.agent_id)}`);
      }
    } catch (err) {
      showToast(`Could not find session ${shortId(r.id)}: ${err.message}`, true);
      location.replace('#/');
    }
    return;
  }
  state.agentName = null;
  state.threadRef = null;
  showView('roster');
  refreshActivity();
  renderRoster();
  renderGates();
  renderAnnouncement();
  updateTabSignals();
}
window.addEventListener('hashchange', applyRoute);

// ---------- Keyboard ----------
const isTyping = (el) => el && (el.tagName === 'INPUT' || el.tagName === 'TEXTAREA' || el.tagName === 'SELECT' || el.isContentEditable);

export function trapModalTab(container, e) {
  if (e.key !== 'Tab') return;
  const focusable = [...container.querySelectorAll('a[href], button:not([disabled]), input:not([disabled]), textarea:not([disabled]), select:not([disabled]), [tabindex]:not([tabindex="-1"])')].filter((el) => el.offsetParent !== null);
  if (!focusable.length) return;
  const first = focusable[0], last = focusable[focusable.length - 1];
  if (e.shiftKey && document.activeElement === first) { e.preventDefault(); last.focus(); }
  else if (!e.shiftKey && document.activeElement === last) { e.preventDefault(); first.focus(); }
}

document.addEventListener('keydown', (e) => {
  if (document.querySelector('dialog[open]') || $('directory').matches(':popover-open')) return;
  // Cmd/Ctrl+S saves active Definition, Routine, or Memory editor
  if ((e.metaKey || e.ctrlKey) && e.key.toLowerCase() === 's') {
    if ($('routineEditor')) { e.preventDefault(); saveRoutineEditor(); return; }
    if ($('defEditor')) { e.preventDefault(); saveDefinitionEditor(); return; }
    const activeMem = document.activeElement?.dataset?.memText || [...state.memEditing][0];
    if (activeMem) {
      e.preventDefault();
      const reload = state.view === 'memory' ? () => loadMemoryPage() : loadMemoryPanel;
      saveMemoryPath(activeMem, reload);
      return;
    }
  }

  if (state.rawModal.open) {
    if (e.key === 'Escape') { e.preventDefault(); closeRawModal(); return; }
    trapModalTab($('rawModalSheet'), e);
    return;
  }
  if (!$('kbdModalScrim').classList.contains('hidden')) {
    if (e.key === 'Escape') { e.preventDefault(); closeKbdModal(); return; }
    trapModalTab($('kbdModalScrim'), e);
    return;
  }
  if (state.view === 'agent' && state.panel && window.matchMedia('(max-width: 1100px)').matches) {
    trapModalTab($('sidePanel'), e);
  }

  if (e.metaKey || e.ctrlKey || e.altKey) return;
  if (e.key === 'Escape') {
    if (isTyping(document.activeElement)) { document.activeElement.blur(); return; }
    if (state.view === 'agent' && state.panel) { setPanel(null); e.preventDefault(); return; }
    if (!$('newAgentForm').classList.contains('hidden')) { toggleNewAgent(false); return; }
    if (!$('newThreadForm').classList.contains('hidden')) { toggleNewThread(false); return; }
    return;
  }
  if (isTyping(document.activeElement)) return;

  if (e.key === '?') { e.preventDefault(); openKbdModal(document.activeElement); return; }
  if (e.key === 'n') {
    e.preventDefault();
    if (state.view === 'threads') toggleNewThread(true);
    else toggleNewAgent(true);
    return;
  }

  if (state.view === 'threads') {
    if (e.key === '/') {
      e.preventDefault();
      $('threadSearch').focus();
    }
  } else if (state.view === 'thread') {
    if (e.key === '/') {
      e.preventDefault();
      $('threadReplyInput').focus();
    }
  } else if (state.view === 'roster') {
    const list = visibleRosterAgents();
    if (e.key === '/') {
      e.preventDefault();
      $('rosterSearch').classList.remove('hidden');
      $('rosterSearch').focus();
    } else if ((e.key === 'j' || e.key === 'ArrowDown') && list.length) {
      e.preventDefault();
      state.rosterIdx = Math.min(list.length - 1, state.rosterIdx + 1);
      renderRoster();
      $('rosterWrap').querySelector('.agent-row.is-kbd')?.scrollIntoView({ block: 'nearest' });
    } else if ((e.key === 'k' || e.key === 'ArrowUp') && list.length) {
      e.preventDefault();
      state.rosterIdx = Math.max(0, state.rosterIdx - 1);
      renderRoster();
      $('rosterWrap').querySelector('.agent-row.is-kbd')?.scrollIntoView({ block: 'nearest' });
    } else if (e.key === 'Enter' && !e.target.closest('a,button') && state.rosterIdx >= 0 && list[state.rosterIdx]) {
      e.preventDefault();
      location.hash = `#/agents/${enc(list[state.rosterIdx].name)}`;
    }
  } else if (state.view === 'agent') {
    if (e.key === '/') { e.preventDefault(); $('composerInput').focus(); }
    else if (e.key === 't') { $('toggleTools').click(); }
    else if (e.key === 'd') { setPanel(state.panel === 'details' ? null : 'details'); }
    else if (e.key === 'm') { setPanel(state.panel === 'memory' ? null : 'memory'); }
  }
});


// ---------- Live updates ----------
function pulseLiveDot() {
  const dot = $('liveDot');
  if (dot.classList.contains('offline') || reducedMotion.matches) return;
  dot.classList.remove('pulse');
  void dot.offsetWidth;
  dot.classList.add('pulse');
}

let pendingRefresh = { roster: false, agent: false, thread: false };
let refreshDue = Infinity;
let refreshing = false;

// Steady events must not postpone a refresh or overlap one in flight. Either would
// leave the page stale for as long as an agent keeps talking.
export function scheduleRefresh(delay = 180, { roster = true, agent = true, thread = true } = {}) {
  pendingRefresh.roster = pendingRefresh.roster || roster;
  pendingRefresh.agent = pendingRefresh.agent || agent;
  pendingRefresh.thread = pendingRefresh.thread || thread;
  const due = Date.now() + delay;
  if (due >= refreshDue) return;
  refreshDue = due;
  if (!refreshing) armRefresh();
}

function armRefresh() {
  clearTimeout(state.refreshTimer);
  state.refreshTimer = setTimeout(runRefresh, Math.max(0, refreshDue - Date.now()));
}

async function runRefresh() {
  const need = { ...pendingRefresh };
  pendingRefresh = { roster: false, agent: false, thread: false };
  refreshDue = Infinity;
  refreshing = true;
  try {
    if (need.roster) await refreshRoster();
    if (need.agent && state.view === 'agent') await refreshAgent();
    if (need.thread && state.view === 'thread') await refreshActiveThread();
  } catch (err) {
    console.warn('refresh failed', err);
  } finally {
    refreshing = false;
    if (refreshDue !== Infinity) armRefresh();
  }
}

function setLiveStatus(online) {
  $('liveDot').classList.toggle('offline', !online);
  $('liveText').textContent = online ? 'LIVE' : 'RECONNECTING';
}

// Includes every kind that can become an agent's latest line (LastLineOf in internal/fleet).
const ROSTER_VISIBLE_KINDS = new Set([
  'assistant', 'result', 'tool', 'user', 'answer', 'resume', 'error', 'warning', 'stdout', 'stderr',
]);

function handleLiveEvent(data) {
  pulseLiveDot();
  let ev = null;
  try { ev = JSON.parse(data); } catch (_) {}
  if (!ev) {
    scheduleRefresh(180, { roster: true, agent: true });
    return;
  }
  if (ev.type === 'changed' && ev.scope === 'memory') {
    if (state.view === 'memory') loadMemoryPage();
    if (state.view === 'agent' && state.panel === 'memory') loadMemoryPanel();
    return;
  }
  if (ev.type === 'changed' && ev.scope === 'threads') {
    scheduleRefresh(120, { roster: true, agent: false, thread: state.view === 'thread' });
    return;
  }
  if (ev.type === 'changed' && ev.scope === 'health') {
    scheduleRefresh(180, { roster: true, agent: false, thread: false });
    return;
  }
  if (ev.type === 'session_output') {
    const kind = ev.event?.kind;
    if (kind === 'assistant_delta') return;
    if (state.view === 'agent') {
      if (ev.agent_id === state.agentName) {
        scheduleRefresh(180, { roster: false, agent: true });
      }
      return;
    }
    if (state.view === 'roster' && ROSTER_VISIBLE_KINDS.has(kind)) {
      scheduleRefresh(300, { roster: true, agent: false });
    }
    return;
  }
  if (
    ev.type === 'session_updated' ||
    ev.type === 'question_created' ||
    ev.type === 'question_answered' ||
    ev.type === 'notification_created'
  ) {
    if (ev.type === 'session_updated') refreshActivity();
    const evAgent = ev.agent_id || ev.question?.agent_id || ev.notification?.agent_id || null;
    const refreshAgentToo = state.view === 'agent' && (!evAgent || evAgent === state.agentName);
    scheduleRefresh(120, { roster: true, agent: refreshAgentToo });
    return;
  }
  scheduleRefresh(180, { roster: true, agent: state.view === 'agent' });
}

let liveSocket = null, liveRetry = 0, liveTimer = null;
function connectLiveEvents() {
  clearTimeout(liveTimer);
  const ws = new WebSocket(`${location.protocol === 'https:' ? 'wss' : 'ws'}://${location.host}/api/live`);
  liveSocket = ws;
  ws.onopen = () => {
    liveRetry = 0;
    setLiveStatus(true);
    if (state.health) refreshActivity();
    scheduleRefresh(0, { roster: true, agent: true });
  };
  ws.onmessage = (msg) => handleLiveEvent(msg.data);
  ws.onclose = () => {
    if (liveSocket !== ws) return;
    setLiveStatus(false);
    const delay = Math.min(10000, 300 * 2 ** liveRetry++);
    liveTimer = setTimeout(connectLiveEvents, delay);
  };
  ws.onerror = () => ws.close();
}
document.addEventListener('visibilitychange', () => {
  if (!document.hidden && liveSocket && liveSocket.readyState > 1) { liveRetry = 0; connectLiveEvents(); }
});

// Live 1s elapsed timer on active sessions + 60s relative time refresh on roster
setInterval(() => {
  if (document.hidden || state.view !== 'agent') return;
  document.querySelectorAll('[data-elapsed-since]').forEach((el) => {
    const ms = Number(el.dataset.elapsedSince);
    if (ms > 0) el.textContent = fmtSecs(Math.max(0, Math.round((Date.now() - ms) / 1000)));
  });
}, 1000);

setInterval(() => {
  if (document.hidden) return;
  if (state.view === 'roster' || state.view === 'threads') scheduleRefresh(0, { roster: true, agent: false, thread: false });
}, 60000);

function bootstrap() {
  refreshRoster().then(applyRoute).catch((err) => {
    $('rosterWrap').innerHTML = `<div class="error-box" role="alert"><strong>The daemon did not answer.</strong> <span class="muted">${esc(err.message)}</span> <button class="btn btn-subtle btn-sm" type="button" id="btnRetryRoster">Try again</button></div>`;
    $('btnRetryRoster')?.addEventListener('click', bootstrap);
  });
}

bootstrap();
connectLiveEvents();
