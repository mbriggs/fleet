import { activeIssue, agentFailures, collectMonitorAlerts, decisionCounts } from './triage.js';
import { labelQuestions, paintActivity, renderWork } from './activity.js';
import {
  state, reducedMotion, $, enc, esc, plural, isToday, fmtClock, fmtWhen, relTime,
  shortPath, rebuildPlateMap, plateCode, showToast, preserveFocus,
} from '../state.js';
import { api, postJson } from '../api.js';
import { renderMarkdown, wireCopyAndCharts } from '../markdown.js';
import { renderConversation } from './conversation.js';
import { renderThreadDetail, renderThreadsView } from './threads.js';
import { scheduleRefresh } from '../app.js';

let lastIndexMarkup = '';
export function updateIndex() {
  const index = $('agentIndex');
  const agents = [...state.agents].sort((a, b) => a.name.localeCompare(b.name));
  const links = agents.map((a) => {
    const current = state.view === 'agent' && a.name === state.agentName;
    const status = agentState(a);
    return `<a href="#/agents/${enc(a.name)}" data-state="${status.key}" ${current ? 'aria-current="page"' : ''}
      title="${esc(a.name)} · ${esc(status.label)}">${avatarImage(a.name, a.avatar_version)}<span>${esc(a.name)}</span><span class="sr-only">${esc(status.label)}</span></a>`;
  }).join('');
  document.querySelector('.directory-toggle').disabled = agents.length < 2;
  if (lastIndexMarkup === links) return;
  const focused = index.contains(document.activeElement) ? document.activeElement.href : null;
  index.innerHTML = links;
  lastIndexMarkup = links;
  if (focused) Array.from(index.children).find((a) => a.href === focused)?.focus({ preventScroll: true });
}

function avatarImage(name, version) {
  return version ? `<img class="agent-image" alt="" src="/api/agents/${enc(name)}/avatar?v=${enc(version)}">` : '';
}

// A missing or damaged image should never hide the agent's original symbol.
document.addEventListener('error', (event) => {
  if (event.target instanceof HTMLImageElement && event.target.classList.contains('agent-image')) event.target.remove();
}, true);

// Mirror a hash of the name so the same agent always has the same glyph,
// even as agents join, leave or reorder in the roster.
export function agentGlyph(name, version = state.agents.find((a) => a.name === name)?.avatar_version) {
  let hash = 2166136261;
  for (const c of name) hash = Math.imul(hash ^ c.codePointAt(0), 16777619);
  let pixels = '';
  for (let y = 0; y < 7; y++) {
    for (let x = 0; x < 7; x++) {
      const bit = y * 4 + Math.min(x, 6 - x);
      if ((hash >>> bit) & 1) pixels += `M${x} ${y}h1v1h-1z`;
    }
  }
  return `${avatarImage(name, version)}<svg viewBox="0 0 7 7" fill="currentColor" shape-rendering="crispEdges" aria-hidden="true"><path d="${pixels}"/></svg><span class="sr-only">${esc(plateCode(name))}</span>`;
}

// ---------- Agent state ----------
export function agentState(a) {
  if (a.waiting > 0) return { key: 'needs', label: 'Needs you', plate: 'is-needs' };
  return operationalState(a);
}

function operationalState(a) {
  const [failure] = agentFailures(a);
  if (failure) return { key: 'failed', label: failure.state, plate: '' };
  const gap = activeIssue(a);
  if (gap) {
    const label = ['review', 'in_progress'].includes(gap.state) ? 'partial' : gap.state;
    return { key: 'failed', label: label[0].toUpperCase() + label.slice(1), plate: '' };
  }
  if (a.running > 0) return { key: 'working', label: a.running > 1 ? `Working ×${a.running}` : 'Working', plate: 'is-working' };
  if (a.paused) return { key: 'paused', label: 'Schedules paused', plate: 'is-paused' };
  if (!a.last_status) return { key: 'new', label: 'New', plate: '' };
  return { key: 'ok', label: 'Idle', plate: '' };
}

export function stateCell(s, flipped) {
  return `<span class="status-cell st-${s.key}${flipped ? ' is-flipped' : ''}"><span class="sem"></span>${esc(s.label)}</span>`;
}

export function agentStatus(a, flipped = false) {
  const primary = agentState(a);
  const states = [stateCell(primary, flipped)];
  if (primary.key === 'needs') {
    const other = operationalState(a);
    if (other.key === 'failed') states.push(stateCell(other));
  }
  if (a.running && primary.key !== 'working') {
    states.push(stateCell({ key: 'working', label: `${a.running} working` }));
  }
  return states.join('');
}

export function routineState(a, r) {
  if (r.circuit_tripped) return { key: 'failed', label: 'Tripped' };
  if (a.circuit_tripped) return { key: 'failed', label: 'Agent tripped' };
  if (r.paused) return { key: 'paused', label: 'Paused' };
  if (a.paused) return { key: 'paused', label: 'Schedules paused' };
  return r.schedule ? { key: 'ok', label: 'Scheduled' } : { key: 'new', label: 'Manual' };
}

function nextTime(iso) {
  return isToday(iso) ? fmtClock(iso) : `${new Date(iso).toLocaleDateString([], { weekday: 'short' })} ${fmtClock(iso)}`;
}

export function nextLine(a) {
  const routines = a.routines || [];
  if (a.next_run_at) {
    const names = routines.filter((r) => r.next_run_at === a.next_run_at).map((r) => r.name);
    return { main: nextTime(a.next_run_at), sub: names.join(', ') };
  }
  if (a.paused || a.circuit_tripped) return { main: 'Paused' };
  if (routines.some((r) => r.schedule)) return { main: 'No active schedule' };
  return { main: a.kind === 'ops' ? 'On call' : 'On request', quiet: true };
}

export function rosterOrder(a) {
  const s = agentState(a).key;
  return { needs: 0, working: 2, failed: 1, ok: 3, paused: 4, new: 5 }[s] ?? 6;
}

export function updateTopbarCounts() {
  const n = state.agents.length;
  const p = state.pending.length;
  const openThreads = (state.threads || []).filter((t) => !['verified', 'dismissed'].includes(t.disposition)).length;
  const threadBadge = $('crumbThreadCount');
  if (threadBadge) {
    threadBadge.textContent = String(openThreads);
    threadBadge.setAttribute('title', `${openThreads} open ${plural(openThreads, 'thread', 'threads')}`);
  }
  $('crumbCount').textContent = String(n);
  $('crumbCount').setAttribute('title', `${n} ${plural(n, 'agent', 'agents')}`);
  const { reviews } = decisionCounts();
  for (const [id, count, name] of [['crumbAlert', p, 'question'], ['reviewAlert', reviews, 'Ops review']]) {
    const link = $(id);
    link.classList.toggle('hidden', !count);
    link.textContent = `${count} ${plural(count, name, `${name}s`)}`;
  }
  const alerts = collectMonitorAlerts().length;
  $('crumbMonitorAlert').classList.toggle('hidden', !alerts);
  const alertText = alerts ? `, ${alerts} monitor ${plural(alerts, 'alert', 'alerts')}` : '';
  $('crumbAgents').setAttribute('aria-label', `Monitors, ${n} ${plural(n, 'agent', 'agents')}${alertText}`);
  $('crumbMonitorAlert').title = alertText.slice(2);

}

function matchesStatus(agent, status) {
  if (status === 'all') return true;
  if (status === 'working') return agent.running > 0;
  const { key } = agentState(agent);
  return key === 'needs' || key === 'failed';
}

$('statusFilters').addEventListener('click', (event) => {
  const button = event.target.closest('button');
  if (!button) return;
  state.rosterStatus = button.dataset.status;
  state.rosterIdx = -1;
  renderRoster();
});

export function visibleRosterAgents() {
  const q = state.rosterQuery.trim().toLowerCase();
  return state.agents
    .slice()
    .sort((x, y) => {
      const d = rosterOrder(x) - rosterOrder(y);
      if (d) return d;
      return String(y.last_activity_at || '').localeCompare(String(x.last_activity_at || ''));
    })
    .filter((a) => {
      if (!matchesStatus(a, state.rosterStatus)) return false;
      if (!q) return true;
      const hay = `${a.name} ${a.description || ''} ${a.repo_path || ''} ${a.last_line?.text || ''}`.toLowerCase();
      return hay.includes(q) || a.routines?.some((r) => `${r.name} ${r.description || ''}`.toLowerCase().includes(q));
    });
}

function routineRow(a, r) {
  const status = routineState(a, r);
  return `<div class="activity-row routine-row">
    <a class="routine-link" href="#/agents/${enc(a.name)}/routines/${enc(r.name)}" aria-label="${esc(a.name)} routine ${esc(r.name)}">
      <span class="routine-name">${esc(r.name)}</span>
      ${stateCell(status)}
      <span class="routine-purpose" title="${esc(r.description)}">${esc(r.description)}</span>
      <span class="routine-time">${r.next_run_at ? esc(nextTime(r.next_run_at)) : ''}</span>
    </a>
    <button type="button" class="activity-lane" data-lane="${esc(a.name)}" data-routine="${esc(r.name)}" aria-haspopup="dialog"></button>
  </div>`;
}

$('showRoutines').checked = localStorage.getItem('fleet.showRoutines') !== '0';
$('showRoutines').addEventListener('change', () => {
  localStorage.setItem('fleet.showRoutines', $('showRoutines').checked ? '1' : '0');
  renderRoster();
});

// ---------- Roster ----------
export function renderRoster() {
  renderWork();
  const wrap = $('rosterWrap');
  rebuildPlateMap();
  updateTopbarCounts();
  const hasRoutines = state.agents.some((a) => a.routines?.length);
  $('routineToggle').classList.toggle('hidden', !hasRoutines);
  $('rosterSearch').classList.toggle('hidden', !hasRoutines && state.agents.length < 3 && !state.rosterQuery);

  $('statusFilters').hidden = !state.agents.length;
  for (const button of $('statusFilters').children) {
    const status = button.dataset.status;
    button.setAttribute('aria-pressed', String(state.rosterStatus === status));
    button.querySelector('span').textContent = status === 'all' ? state.agents.length
      : state.agents.filter((a) => matchesStatus(a, status)).length;
  }

  if (!state.agents.length) {
    wrap.innerHTML = `
      <div class="roster"><div class="empty-box">
        <h2>No agents yet</h2>
        <p>Create a workspace agent for a repository, a catch-all home workspace, or ops for Telegram. Create one here, or from the terminal:</p>
        <span class="cmd-chip">fleet agent init my-app --repo ~/src/my-app</span>
      </div></div>`;
    return;
  }

  const agents = visibleRosterAgents();
  if (!agents.length) {
    wrap.innerHTML = `
      <div class="roster"><div class="empty-box">
        <h2>No matching agents</h2>
        <p>No agents match these filters. Select All and clear the search to see every agent.</p>
      </div></div>`;
    return;
  }

  if (state.rosterIdx >= agents.length) state.rosterIdx = agents.length - 1;
  const seen = state.seenAgentState;
  const rows = agents.map((a, idx) => {
    const s = agentState(a);
    const prev = seen.get(a.name);
    const arriving = state.primed && prev === undefined;
    const flipped = state.primed && prev !== undefined && prev !== s.key;
    seen.set(a.name, s.key);
    const next = nextLine(a);
    const ask = s.key === 'needs' ? state.pending.find((m) => (m.agent_id || '') === a.name) : null;
    // Avoid repeating the verbatim question already shown in the Decision Gate above
    const isOps = a.kind === 'ops';
    const hasRepo = Boolean(a.repo_path);
    const routinesCount = (a.routines || []).length;
    const issue = !ask && activeIssue(a);
    const issueHref = issue && (issue.kind === 'work'
      ? `#/threads/${enc(`${a.name}:${issue.key}`)}` : `#/runs/${enc(issue.session)}`);
    const latest = issue
      ? `<a class="line issue-link" href="${issueHref}">${esc(issue.detail || issue.key)}</a><span class="cell-sub">${esc(relTime(issue.updated))}</span>`
      : ask
      ? `<span class="line"><strong>Awaiting your answer</strong></span><span class="cell-sub">asked ${esc(relTime(ask.created_at))}</span>`
      : a.last_line
        ? `<span class="line">${a.last_line.from === 'you' ? '<span class="from-you">You: </span>' : ''}${esc(a.last_line.text)}</span><span class="cell-sub">${esc(relTime(a.last_line.at))}</span>`
        : `<span class="line none">${hasRepo ? 'No handoffs yet' : 'Nothing said yet'}</span>`;
    const sub = isOps ? 'Fleet coordinator' : hasRepo ? shortPath(a.repo_path) : (a.description || 'Workspace');
    const split = routinesCount && $('showRoutines').checked;
    const count = routinesCount ? `${routinesCount} ${plural(routinesCount, 'routine', 'routines')}` : '';
    return `
      <div class="activity-row">
      <div class="agent-row${s.key === 'needs' ? ' is-needs' : ''}${arriving ? ' is-arriving' : ''}${idx === state.rosterIdx ? ' is-kbd' : ''}" data-agent="${esc(a.name)}">
        <span class="plate ${s.plate}" aria-hidden="true">${agentGlyph(a.name, a.avatar_version)}</span>
        <span class="agent-id"><a class="agent-open" href="#/agents/${enc(a.name)}"><strong>${esc(a.name)}</strong></a>${count ? `<span class="routine-count">${count}</span>` : ''}<span class="cell-sub" title="${esc(hasRepo ? a.repo_path : sub)}">${esc(sub)}</span></span>
        <span class="agent-latest">${latest}</span>
        <span class="agent-next${next.quiet ? ' is-quiet' : ''}">${esc(next.main)}${next.sub ? `<span class="cell-sub" title="${esc(next.sub)}">${esc(next.sub)}</span>` : ''}</span>
        <span class="agent-state">${agentStatus(a, flipped)}</span>
      </div>
      <button type="button" class="activity-lane" data-lane="${esc(a.name)}" aria-haspopup="dialog"></button>
      </div>
      ${split ? a.routines.map((r) => routineRow(a, r)).join('') : ''}`;
  }).join('');
  state.primed = true;

  wrap.innerHTML = `
    <div class="roster" aria-label="Agents">
      <div class="activity-row" aria-hidden="true">
        <div class="roster-head"><span>Agent</span><span>Status</span><span>Latest activity</span><span>Next routine</span></div>
        <div class="axis"><div id="timeAxis"></div><span id="cursorTime"></span></div>
      </div>
      ${rows}
    </div>
    <div class="board-end">
      <span class="board-end-left">${agents.length} ${plural(agents.length, 'agent', 'agents')}</span>
      <span>J/K navigate · / search · N new agent</span>
    </div>`;
  paintActivity();
}

$('rosterSearch').addEventListener('input', (e) => {
  state.rosterQuery = e.target.value;
  state.rosterIdx = -1;
  renderRoster();
});

export function gateHtml(m, { showAgent }) {
  const agent = m.agent_id || '';
  const draft = state.gateDrafts[m.id] || '';
  const busy = state.answeringGates.has(m.id);
  return `
    <div class="gate-item" data-gate="${esc(m.id)}">
      <div class="gate-head">
        ${showAgent ? `<span class="plate is-needs" aria-hidden="true">${agentGlyph(agent)}</span><a href="#/agents/${enc(agent)}">${esc(agent)}</a>` : '<strong>Decision needed</strong>'}
        ${showAgent && m.session_id ? `<span class="question-source" data-question-session="${esc(m.session_id)}"></span>` : ''}
        <span class="gate-when">asked ${esc(relTime(m.created_at))}</span>
      </div>
      <div class="gate-body">${renderMarkdown(m.body)}</div>
      <div class="gate-controls">
        ${(m.options || []).length ? `<div class="gate-options">${m.options.map((o, i) => `<button class="btn ${i === 0 ? 'btn-signal' : ''}" type="button" data-answer="${esc(m.id)}" data-value="${esc(o)}" ${busy ? 'disabled' : ''}>${busy ? 'Sending…' : esc(o)}</button>`).join('')}</div>` : ''}
        <div class="gate-reply-wrap">
          <input class="input gate-reply-input" type="text" data-reply="${esc(m.id)}" id="reply-${esc(m.id)}" value="${esc(draft)}" placeholder="Or reply in your own words…" aria-label="Custom reply" ${busy ? 'disabled' : ''} />
          <button class="btn btn-primary" type="button" data-reply-send="${esc(m.id)}" ${(busy || !draft.trim()) ? 'disabled' : ''}>${busy ? 'Sending…' : 'Send'}</button>
        </div>
      </div>
    </div>`;
}

export function wireGates(root) {
  wireCopyAndCharts(root);
  root.querySelectorAll('[data-answer]').forEach((b) => {
    b.addEventListener('click', () => answerQuestion(b.dataset.answer, b.dataset.value));
  });
  root.querySelectorAll('[data-reply]').forEach((inp) => {
    const sendBtn = root.querySelector(`[data-reply-send="${CSS.escape(inp.dataset.reply)}"]`);
    const submit = () => {
      const val = inp.value.trim();
      if (val) answerQuestion(inp.dataset.reply, val);
    };
    inp.addEventListener('input', () => {
      state.gateDrafts[inp.dataset.reply] = inp.value;
      if (sendBtn) sendBtn.disabled = !inp.value.trim() || state.answeringGates.has(inp.dataset.reply);
    });
    inp.addEventListener('keydown', (e) => {
      if (e.key === 'Enter' && inp.value.trim()) { e.preventDefault(); submit(); }
    });
    sendBtn?.addEventListener('click', submit);
  });
}


export function renderGates() {
  const stack = $('gateStack');
  preserveFocus(() => {
    stack.innerHTML = state.pending.map((m) => gateHtml(m, { showAgent: true })).join('');
    labelQuestions();
    wireGates(stack);
  });
}

export async function answerQuestion(id, answer) {
  if (state.answeringGates.has(id)) return;
  state.answeringGates.add(id);
  if (state.view === 'roster') renderGates();
  if (state.view === 'threads') renderThreadsView();
  if (state.view === 'thread') renderThreadDetail();
  if (state.view === 'agent') renderConversation();
  try {
    await postJson(`/api/questions/${enc(id)}/answer`, { answer });
    delete state.gateDrafts[id];
    showToast(`Answered: ${answer}`);
    scheduleRefresh(0);
  } catch (err) {
    showToast(err.message, true);
  } finally {
    state.answeringGates.delete(id);
    if (state.view === 'roster') renderGates();
    if (state.view === 'threads') renderThreadsView();
    if (state.view === 'thread') renderThreadDetail();
    if (state.view === 'agent') renderConversation();
  }
}

export function boardAnnouncement() {
  if (state.unavailable.length) return { tone: 'failed', text: 'Status incomplete', detail: '' };
  const { text } = decisionCounts();
  if (text) return { tone: 'needs', text, detail: 'Waiting for you' };
  const h = state.health;
  if (h?.ops_watchdog?.consecutive_alerts > 0) {
    return {
      tone: 'failed',
      text: `Ops watchdog alert #${h.ops_watchdog.consecutive_alerts}`,
      detail: h.ops_watchdog.last_reason || 'ops check-in overdue',
    };
  }
  if (h?.telegram?.state === 'degraded') {
    return {
      tone: 'failed',
      text: 'Telegram bridge degraded',
      detail: h.telegram.last_error || '',
    };
  }
  const broken = state.agents.filter((a) => agentState(a).key === 'failed');
  if (broken.length) {
    const a = broken[0];
    const tripped = a.routines?.find((r) => r.circuit_tripped);
    const issue = a.circuit_tripped ? `${a.name} schedules tripped`
      : tripped ? `${a.name} · ${tripped.name} tripped`
      : agentState(a).label === 'Failed' ? `${a.name} failed its last session` : `${a.name} · ${agentState(a).label}`;
    return {
      tone: 'failed',
      text: broken.length === 1 ? issue : `${broken.length} agents need attention`,
      detail: a.last_activity_at ? fmtWhen(a.last_activity_at) : '',
    };
  }
  if (h?.failed_notifications > 0) {
    return {
      tone: 'failed',
      text: `${h.failed_notifications} outbound ${plural(h.failed_notifications, 'notification', 'notifications')} failed to deliver`,
      detail: '',
    };
  }
  const working = state.agents.filter((a) => a.running > 0).length;
  if (working) return { tone: 'working', text: `${working} ${plural(working, 'agent', 'agents')} at work`, detail: '' };
  if (!state.agents.length) return { tone: 'new', text: 'No agents yet', detail: '' };
  const latest = state.agents.filter((a) => a.last_activity_at).sort((x, y) => y.last_activity_at.localeCompare(x.last_activity_at))[0];
  if (!state.work) return { tone: 'failed', text: 'Work and coverage unavailable', detail: '' };
  return { tone: 'ok', text: 'All clear. Nothing needs you.', detail: latest ? `last word from ${latest.name} · ${relTime(latest.last_activity_at)}` : '' };
}

export function renderAnnouncement() {
  const a = boardAnnouncement();
  const key = `${a.tone}|${a.text}`;
  const root = $('boardAnnounce');
  $('announceSem').parentElement.className = `board-announce st-${a.tone}`;
  $('announceText').textContent = a.text;
  $('announceText').classList.toggle('is-alert', a.tone === 'needs' || a.tone === 'failed');
  $('announceDetail').textContent = a.detail;
  if (state.lastAnnounce && state.lastAnnounce !== key && !reducedMotion.matches) {
    root.classList.remove('is-changed');
    void root.offsetWidth;
    root.classList.add('is-changed');
  }
  state.lastAnnounce = key;
}

export function updateTabSignals() {
  const { text } = decisionCounts();
  const working = state.agents.reduce((n, a) => n + (a.running || 0), 0);
  const where = state.view === 'agent' && state.agentName ? `${state.agentName} · ` : '';
  document.title = text ? `${text} · fleet`
    : working ? `${where}${working} running · fleet`
    : state.view === 'agent' && state.agentName ? `${state.agentName} · fleet`
    : state.view === 'thread' && state.threadDetail?.thread?.title ? `${state.threadDetail.thread.title} · fleet`
    : state.view === 'threads' ? 'fleet — Threads'
    : state.view === 'memory' ? 'Memory · fleet' : state.view === 'ops' ? 'Ops activity · fleet' : 'fleet — Monitors';
  const key = text ? 'needs' : working ? 'working' : 'rest';
  if (key === state.faviconKey) return;
  state.faviconKey = key;
  const fill = { needs: '#FFD52A', working: '#154DDA', rest: '#181915' }[key];
  const svg = `<svg xmlns="http://www.w3.org/2000/svg" viewBox="0 0 32 32">
    <rect width="32" height="32" rx="6" fill="${fill}"/>
    <path transform="translate(2 2)" fill="${key === 'needs' ? '#181915' : '#FFFFFF'}" d="${Array.from(document.querySelectorAll('.brand-mark path'), (path) => path.getAttribute('d')).join(' ')}"/>
  </svg>`;
  $('favicon').href = `data:image/svg+xml,${encodeURIComponent(svg)}`;
}

const sources = [
  ['agents', '/api/agents', 'agents'],
  ['pending', '/api/questions?pending=true', 'questions'],
  ['health', '/api/health', 'daemon health'],
  ['work', '/api/work', 'work and coverage'],
  ['threads', '/api/threads?all=true&limit=200', 'threads'],
];
let request = 0;

export async function refreshRoster() {
  const token = ++request;
  const results = await Promise.allSettled(sources.map(([, path]) => api(path)));
  if (token !== request) return;
  state.unavailable = [];
  results.forEach((result, i) => {
    const [key, , label] = sources[i];
    if (result.status === 'fulfilled' && result.value != null) state[key] = result.value;
    else state.unavailable.push(label);
  });
  if (!state.unavailable.length) state.lastRefresh = new Date().toISOString();
  for (const notice of document.querySelectorAll('.refresh-warning')) {
    notice.hidden = !state.unavailable.length;
    const since = state.lastRefresh ? ` Last complete update ${fmtWhen(state.lastRefresh)}.` : '';
    notice.querySelector('span').textContent = `Could not refresh ${state.unavailable.join(', ')}.${since}`;
    notice.querySelector('button').onclick = () => refreshRoster();
  }
  if (state.health) $('versionLabel').textContent = `v${state.health.version}`;
  rebuildPlateMap();
  updateTopbarCounts();
  updateIndex();
  if (state.view === 'roster') {
    renderRoster();
    renderGates();
    renderAnnouncement();
  } else if (state.view === 'threads') {
    renderThreadsView();
  }
  updateTabSignals();
}


// ---------- New agent ----------
export function toggleNewAgent(show) {
  const form = $('newAgentForm');
  const open = show ?? form.classList.contains('hidden');
  if (open && state.view !== 'roster') location.hash = '#/monitors';
  form.classList.toggle('hidden', !open);
  if (open) $('naName').focus();
}
$('btnNewAgent').addEventListener('click', () => toggleNewAgent());
$('btnNewAgentTop').addEventListener('click', () => toggleNewAgent(true));
$('btnCancelAgent').addEventListener('click', () => toggleNewAgent(false));
const templateHints = {
  workspace: 'Give a project its own agent. Set a repository path for Send, Ask and Design handoffs.',
  home: 'A personal workspace for notes, research and tasks across projects.',
  ops: 'Coordinate the whole fleet from the dashboard and Telegram. Ops can dispatch work and manage other agents’ routines.',
};
function selectTemplate(template) {
  state.agentTemplate = template;
  for (const button of $('newKind').querySelectorAll('[data-template]')) {
    button.setAttribute('aria-pressed', String(button.dataset.template === template));
  }
  $('naName').placeholder = template === 'workspace' ? 'my-app' : template;
  $('naPathField').classList.toggle('hidden', template === 'ops');
  $('naDeliveryField').classList.toggle('hidden', template !== 'workspace');
  $('newKindHint').textContent = templateHints[template];
  $('naErr').textContent = '';
}
$('newKind').addEventListener('click', (event) => {
  if (event.target.dataset.template) selectTemplate(event.target.dataset.template);
});
selectTemplate(state.agentTemplate);

$('newAgentForm').addEventListener('submit', async (e) => {
  e.preventDefault();
  const err = $('naErr');
  err.textContent = '';
  const btn = $('btnCreateAgent');
  if (btn.disabled) return;
  btn.disabled = true;
  const orig = btn.textContent;
  btn.textContent = 'Creating…';
  try {
    const name = $('naName').value.trim();
    if (!name) { err.textContent = 'Give the agent a name.'; return; }
    const template = state.agentTemplate;
    const repo = template === 'ops' ? null : $('naRepo').value.trim() || null;
    await postJson('/api/agents', {
      name, template, repo, harness: $('naHarness').value || null,
      delivery: template === 'workspace' ? $('naDelivery').value : undefined,
    });
    $('newAgentForm').reset();
    selectTemplate('workspace');
    toggleNewAgent(false);
    await refreshRoster();
    showToast(`Created ${name}`);
    location.hash = `#/agents/${enc(name)}`;
  } catch (ex) {
    err.textContent = ex.message;
  } finally {
    btn.disabled = false;
    btn.textContent = orig;
  }
});
