import {
  state, reducedMotion, $, enc, esc, plural, isToday, fmtClock, fmtWhen, relTime,
  shortPath, rebuildPlateMap, plateCode, showToast, preserveFocus,
} from '../state.js';
import { api, postJson } from '../api.js';
import { lineSignalSvg, renderMarkdown, wireCopyAndCharts } from '../markdown.js';
import { renderConversation } from './conversation.js';
import { scheduleRefresh } from '../app.js';

// ---------- Station clock ----------
(function drawClockTicks() {
  let out = '';
  for (let i = 0; i < 60; i++) {
    const hour = i % 5 === 0;
    out += `<line x1="24" y1="2.6" x2="24" y2="${hour ? 7.8 : 4.4}" stroke-width="${hour ? 2.2 : 0.8}" transform="rotate(${i * 6} 24 24)" />`;
  }
  $('clockTicks').innerHTML = out;
})();
let clockRaf = null, clockTimer = null;
export function updateStationClock() {
  const now = new Date();
  const h = now.getHours() % 12, m = now.getMinutes();
  const raw = now.getSeconds() + now.getMilliseconds() / 1000;
  const sec = reducedMotion.matches ? now.getSeconds() : Math.min(60, (raw / 58.5) * 60);
  $('clockHour').setAttribute('transform', `rotate(${(h * 30 + m * 0.5).toFixed(1)} 24 24)`);
  $('clockMin').setAttribute('transform', `rotate(${(m * 6).toFixed(1)} 24 24)`);
  $('clockSec').setAttribute('transform', `rotate(${(sec * 6).toFixed(1)} 24 24)`);
}
export function stopStationClock() {
  if (clockRaf) { cancelAnimationFrame(clockRaf); clockRaf = null; }
  if (clockTimer) { clearInterval(clockTimer); clockTimer = null; }
}
export function startStationClock() {
  stopStationClock();
  updateStationClock();
  if (document.hidden || state.view !== 'roster') return;
  if (reducedMotion.matches) { clockTimer = setInterval(updateStationClock, 1000); return; }
  const tick = () => { updateStationClock(); clockRaf = requestAnimationFrame(tick); };
  clockRaf = requestAnimationFrame(tick);
}
document.addEventListener('visibilitychange', () => (document.hidden ? stopStationClock() : startStationClock()));
reducedMotion.addEventListener('change', startStationClock);

// ---------- Agent state ----------
export function agentState(a) {
  if (a.waiting > 0) return { key: 'needs', label: 'Needs you', plate: 'is-needs' };
  if (a.running > 0) return { key: 'working', label: a.running > 1 ? `Working ×${a.running}` : 'Working', plate: 'is-working' };
  if (a.circuit_tripped) return { key: 'failed', label: 'Tripped', plate: '' };
  if (a.paused) return { key: 'paused', label: 'Paused', plate: 'is-paused' };
  if (a.last_status === 'failed' || a.last_status === 'timed_out') return { key: 'failed', label: 'Failed', plate: '' };
  if (!a.last_status) return { key: 'new', label: 'New', plate: '' };
  return { key: 'ok', label: 'Idle', plate: '' };
}

export function stateCell(s, flipped) {
  return `<span class="status-cell st-${s.key}${flipped ? ' is-flipped' : ''}"><span class="sem"></span>${esc(s.label)}</span>`;
}

export function nextLine(a) {
  const routines = a.routines || [];
  if (a.kind === 'ops') {
    if (a.next_run_at) {
      const iso = a.next_run_at;
      return { main: isToday(iso) ? fmtClock(iso) : `${new Date(iso).toLocaleDateString([], { weekday: 'short' })} ${fmtClock(iso)}`, sub: 'ops · Telegram', quiet: false };
    }
    return { main: 'On call', sub: 'here and Telegram', quiet: true };
  }
  if (a.paused && routines.some((r) => r.schedule)) {
    return { main: 'Paused', sub: `${routines.length} ${plural(routines.length, 'routine', 'routines')}`, quiet: true, showSub: true };
  }
  if (a.next_run_at) {
    const iso = a.next_run_at;
    return {
      main: isToday(iso) ? fmtClock(iso) : `${new Date(iso).toLocaleDateString([], { weekday: 'short' })} ${fmtClock(iso)}`,
      sub: `${routines.length} ${plural(routines.length, 'routine', 'routines')}`,
      quiet: false,
    };
  }
  if (routines.length) {
    return { main: 'On request', sub: `${routines.length} ${plural(routines.length, 'routine', 'routines')}`, quiet: true, showSub: true };
  }
  return { main: 'On request', sub: a.repo_path ? 'dispatch' : 'no routines', quiet: true };
}

export function rosterOrder(a) {
  const s = agentState(a).key;
  return { needs: 0, working: 1, failed: 2, ok: 3, paused: 4, new: 5 }[s] ?? 6;
}

export function updateTopbarCounts() {
  const n = state.agents.length;
  const p = state.pending.length;
  $('crumbCount').textContent = String(n);
  $('crumbCount').setAttribute('title', `${n} ${plural(n, 'agent', 'agents')}`);
  const alertEl = $('crumbAlert');
  if (p > 0) {
    alertEl.textContent = `${p} ${plural(p, 'call', 'calls')}`;
    alertEl.setAttribute('aria-label', `${p} ${plural(p, 'decision', 'decisions')} waiting`);
    alertEl.classList.remove('hidden');
  } else {
    alertEl.classList.add('hidden');
  }
}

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
      if (!q) return true;
      const hay = `${a.name} ${a.description || ''} ${a.repo_path || ''} ${a.last_line?.text || ''}`.toLowerCase();
      return hay.includes(q);
    });
}

// ---------- Roster ----------
export function renderRoster() {
  const wrap = $('rosterWrap');
  rebuildPlateMap();
  updateTopbarCounts();
  $('rosterSearch').classList.toggle('hidden', state.agents.length < 3 && !state.rosterQuery);

  if (!state.agents.length) {
    wrap.innerHTML = `
      <div class="roster"><div class="empty-box">
        ${lineSignalSvg('dark')}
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
        <p>Nothing matched “${esc(state.rosterQuery)}”. Clear the filter to see all ${state.agents.length} agents.</p>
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
    const latest = ask
      ? `<span class="line"><strong>Waiting for your call above</strong></span><span class="cell-sub">asked ${esc(relTime(ask.created_at))}</span>`
      : a.last_line
        ? `<span class="line">${a.last_line.from === 'you' ? '<span class="from-you">You: </span>' : ''}${esc(a.last_line.text)}</span><span class="cell-sub">${esc(relTime(a.last_line.at))}</span>`
        : `<span class="line none">${hasRepo ? 'No handoffs yet' : 'Nothing said yet'}</span>`;
    const wsPath = shortPath(a.repo_path);
    const sub = hasRepo
      ? (routinesCount ? `${wsPath} · ${routinesCount} ${plural(routinesCount, 'routine', 'routines')}` : wsPath)
      : (a.description || (isOps ? 'Fleet operations coordinator' : 'Workspace agent'));
    const showSub = !next.quiet || next.showSub;
    return `
      <a class="agent-row${s.key === 'needs' ? ' is-needs' : ''}${arriving ? ' is-arriving' : ''}${idx === state.rosterIdx ? ' is-kbd' : ''}" href="#/agents/${enc(a.name)}" data-agent="${esc(a.name)}">
        <span class="plate ${s.plate}" aria-hidden="true">${esc(plateCode(a.name))}</span>
        <span class="agent-id"><strong>${esc(a.name)}</strong><span class="cell-sub" title="${esc(hasRepo ? a.repo_path : sub)}">${esc(sub)}</span></span>
        <span class="agent-latest">${latest}</span>
        <span class="agent-next${next.quiet ? ' is-quiet' : ''}">${esc(next.main)}${showSub ? `<span class="cell-sub">${esc(next.sub)}</span>` : ''}</span>
        <span class="agent-state">${stateCell(s, flipped)}</span>
      </a>`;
  }).join('');
  state.primed = true;

  wrap.innerHTML = `
    <div class="roster" aria-label="Agents">
      <div class="roster-head" aria-hidden="true"><span>Line</span><span>Agent</span><span>Latest</span><span>Next</span><span>State</span></div>
      ${rows}
    </div>
    <div class="board-end">
      <span class="board-end-left">End of board · ${agents.length} ${plural(agents.length, 'agent', 'agents')}</span>
      <span>J/K step · / filter · N new · ? keys</span>
    </div>`;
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
        ${showAgent ? `<span class="plate is-needs" aria-hidden="true">${esc(plateCode(agent))}</span><a href="#/agents/${enc(agent)}">${esc(agent)}</a>` : '<strong>Waiting for your call</strong>'}
        <span class="gate-when">asked ${esc(relTime(m.created_at))}</span>
      </div>
      <div class="gate-body">${renderMarkdown(m.body)}</div>
      <div class="gate-controls">
        ${(m.options || []).map((o, i) => `<button class="btn ${i === 0 ? 'btn-signal' : ''}" type="button" data-answer="${esc(m.id)}" data-value="${esc(o)}" ${busy ? 'disabled' : ''}>${busy ? 'Sending…' : esc(o)}</button>`).join('')}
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
    wireGates(stack);
  });
}

export async function answerQuestion(id, answer) {
  if (state.answeringGates.has(id)) return;
  state.answeringGates.add(id);
  if (state.view === 'roster') renderGates();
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
    if (state.view === 'agent') renderConversation();
  }
}

export function boardAnnouncement() {
  const p = state.pending.length;
  if (p) return { tone: 'needs', text: `${p} ${plural(p, 'agent is', 'agents are')} holding for your call`, detail: '' };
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
  const broken = state.agents.filter((a) => a.circuit_tripped || a.last_status === 'failed' || a.last_status === 'timed_out');
  if (broken.length) {
    const a = broken[0];
    return {
      tone: 'failed',
      text: broken.length === 1 ? `${a.name} failed its last session` : `${broken.length} agents failed their last session`,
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
  const p = state.pending.length;
  const working = state.agents.reduce((n, a) => n + (a.running || 0), 0);
  const where = state.view === 'agent' && state.agentName ? `${state.agentName} · ` : '';
  document.title = p ? `(${p}) Decision needed · fleet`
    : working ? `${where}${working} running · fleet`
    : state.view === 'agent' && state.agentName ? `${state.agentName} · fleet`
    : state.view === 'memory' ? 'Memory · fleet' : 'fleet — Agents';
  const key = p ? 'needs' : working ? 'working' : 'rest';
  if (key === state.faviconKey) return;
  state.faviconKey = key;
  const svg = key === 'needs'
    ? `<svg xmlns='http://www.w3.org/2000/svg' viewBox='0 0 32 32'><rect width='32' height='32' fill='#D62828'/><rect x='11' y='11' width='10' height='10' fill='#FFFFFF'/></svg>`
    : `<svg xmlns='http://www.w3.org/2000/svg' viewBox='0 0 32 32'><rect width='32' height='32' fill='#141517'/><rect x='7' y='7' width='9' height='9' fill='#D62828'/>${key === 'working' ? "<rect x='7' y='22' width='18' height='3' fill='#1D4ED8'/>" : ''}</svg>`;
  $('favicon').href = `data:image/svg+xml,${encodeURIComponent(svg)}`;
}

export async function refreshRoster() {
  const [agents, pending, health] = await Promise.all([
    api('/api/agents'),
    api('/api/questions?pending=true'),
    api('/api/health'),
  ]);
  state.agents = agents;
  state.pending = pending;
  state.health = health;
  $('versionLabel').textContent = `v${health.version}`;
  rebuildPlateMap();
  updateTopbarCounts();
  if (state.view === 'roster') {
    renderRoster();
    renderGates();
    renderAnnouncement();
  }
  updateTabSignals();
}


// ---------- New agent ----------
export function toggleNewAgent(show) {
  const form = $('newAgentForm');
  const open = show ?? form.classList.contains('hidden');
  if (open && state.view !== 'roster') location.hash = '#/';
  form.classList.toggle('hidden', !open);
  if (open) (state.newKind === 'workspace' ? $('nrName') : $('naName')).focus();
}
$('btnNewAgent').addEventListener('click', () => toggleNewAgent());
$('btnNewAgentTop').addEventListener('click', () => toggleNewAgent(true));
$('btnCancelAgent').addEventListener('click', () => toggleNewAgent(false));
for (const b of document.querySelectorAll('#newKind [data-new-kind]')) {
  b.addEventListener('click', () => {
    state.newKind = b.dataset.newKind;
    for (const x of document.querySelectorAll('#newKind [data-new-kind]')) {
      x.setAttribute('aria-pressed', String(x === b));
    }
    $('newRoutineFields').classList.toggle('hidden', state.newKind !== 'routine');
    $('newRepoFields').classList.toggle('hidden', state.newKind !== 'workspace');
    $('newKindHint').textContent = state.newKind === 'workspace'
      ? 'A workspace agent handles interactive dispatch (send/ask/design) and can run any number of scheduled routines sharing its memory.'
      : 'Add scheduled routines from Details; until then it works whenever you message it.';
    $('naErr').textContent = '';
  });
}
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
    let name;
    if (state.newKind === 'workspace') {
      name = $('nrName').value.trim();
      const repo = $('nrPath').value.trim();
      if (!name || !repo) { err.textContent = 'A workspace agent needs a name and a path.'; return; }
      await postJson('/api/agents', {
        name,
        template: 'workspace',
        harness: $('nrHarness').value || null,
        repo,
        workspace: 'auto',
        delivery: $('nrDelivery').value,
      });
    } else {
      name = $('naName').value.trim();
      if (!name) { err.textContent = 'Give the agent a name.'; return; }
      await postJson('/api/agents', { name, template: $('naTemplate').value, harness: $('naHarness').value, repo: $('naRepo').value.trim() || null });
    }
    ['naName', 'naRepo', 'nrName', 'nrPath'].forEach((id) => { $(id).value = ''; });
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
