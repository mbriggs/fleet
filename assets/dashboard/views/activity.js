import { $, enc, esc, fmtClock, fmtWhen, fmtDur, plural, state } from '../state.js';
import { api, postJson } from '../api.js';

const limit = 100;
let history;
let hours = 24;
let request = 0;
let tracks = new Map();
let axisEnd;
let cursor = -1;

// Session output can arrive many times per second. Fetch history only on
// lifecycle changes, reconnection, or returning to the roster.
export async function refreshActivity() {
  if (state.view !== 'roster') return;
  const token = ++request;
  const sessions = await api(`/api/sessions?limit=${limit}`).catch(() => null);
  if (token !== request) return;
  history = sessions;
  if (state.view === 'roster') {
    renderWork();
    paintActivity();
  }
}

const statusClasses = {
  healthy: 'done', no_work: 'done', delivered: 'done', unreported: 'stopped', partial: 'waiting', blocked: 'error', completed: 'done', parked: 'waiting', failed: 'error', timed_out: 'error',
  cancelled: 'stopped', interrupted: 'stopped', skipped: 'stopped',
};

function source(s) {
  if (s.routine_id) return `Routine · ${s.routine_id}`;
  if (s.handoff_mode) return `Handoff · ${s.handoff_mode}`;
  return s.trigger?.replaceAll('_', ' ') || 'Session';
}

function trackName(lane) {
  return lane.dataset.routine ? `${lane.dataset.lane}:${lane.dataset.routine}` : lane.dataset.lane;
}

export function labelQuestions() {
  for (const el of document.querySelectorAll('[data-question-session]')) {
    const session = history?.find((s) => s.id === el.dataset.questionSession);
    el.textContent = session?.routine_id || session?.handoff_mode ? source(session) : '';
  }
}

function result(s) {
  return ['completed', 'skipped'].includes(s.status) && s.outcome ? s.outcome : s.status;
}

function status(s) {
  return result(s).replaceAll('_', ' ');
}

function describe(s) {
  return `${source(s)} · ${fmtWhen(s.created_at)} · ${status(s)}${s.duration_ms == null ? '' : ` · ${fmtDur(s.duration_ms)}`}`;
}

export function paintActivity() {
  labelQuestions();
  const axis = $('timeAxis');
  if (!axis) return;
  const now = Date.now();
  axisEnd = now;
  const span = hours * 3600000;
  const start = now - span;
  const pos = (time) => Math.max(0, Math.min(100, (time - start) * 100 / span));
  const note = $('activityNote');
  const limited = history?.length === limit;
  note.textContent = history == null ? (history === null ? 'History unavailable' : 'Loading history…')
    : limited ? `Latest ${limit} sessions across Fleet` : 'Session activity';
  axis.innerHTML = Array.from({ length: 5 }, (_, i) =>
    `<span>${i === 4 ? 'Now' : fmtClock(start + span * i / 4)}</span>`).join('');

  // Each clip belongs to exactly one track. Keep history for deleted routines
  // on the agent track, just as it remains in the agent's conversation.
  const lanes = document.querySelectorAll('[data-lane]');
  tracks = new Map(Array.from(lanes, (lane) => [trackName(lane), []]));
  for (const s of history || []) {
    const from = Date.parse(s.created_at);
    const until = s.finished_at ? Date.parse(s.finished_at) : statusClasses[s.status] ? from : now;
    if (until < start || from > now) continue;
    const routine = s.routine_id && `${s.agent_id}:${s.routine_id}`;
    const track = tracks.get(routine) ?? tracks.get(s.agent_id);
    track?.push({ s, left: pos(from), right: pos(until) });
  }

  // The rendered marks have a 5px minimum. Use their painted bounds for
  // collision detection, including the right edge where short runs shift left.
  const width = axis.getBoundingClientRect().width;
  const minWidth = 500 / width;
  for (const lane of lanes) {
    const name = trackName(lane);
    const entries = tracks.get(name) || [];
    const count = `${entries.length} ${plural(entries.length, 'session', 'sessions')}`;
    lane.disabled = !entries.length;
    lane.setAttribute('aria-label', `${name}, ${history ? count : note.textContent}, last ${hours} ${plural(hours, 'hour', 'hours')}`);
    // Place overlapping sessions on separate lines, oldest first.
    const ends = [];
    const runs = [...entries].reverse().map((entry) => {
      const left = Math.min(entry.left, 100 - minWidth);
      let row = ends.findIndex((end) => end + 100 / width <= left);
      if (row === -1) row = ends.length;
      ends[row] = Math.max(left + minWidth, entry.right);
      return { ...entry, row };
    });
    const marks = runs.map(({ s, left, right, row }) => {
      const offset = (row - (ends.length - 1) / 2) * 10;
      const width = Math.max(0, right - left);
      return `<i data-session="${esc(s.id)}" class="activity-mark ${statusClasses[result(s)] || 'active'}" style="top:calc(50% + ${offset}px);left:min(${left}%, 100% - 5px);width:max(5px, ${width}%)" title="${esc(describe(s))}"></i>`;
    }).join('');
    lane.style.setProperty('--tracks', ends.length);
    lane.classList.toggle('overlapping', ends.length > 1);
    lane.innerHTML = `<span class="activity-track">${marks}</span><span class="activity-count">${history ? entries.length : '–'}</span>`;
  }
  if (cursor >= 0) scrub(cursor);
}

$('activityRange').addEventListener('change', (event) => {
  hours = Number(event.target.value);
  paintActivity();
});

const wrap = $('rosterWrap');
let lastWidth;
new ResizeObserver(([entry]) => {
  if (entry.contentRect.width === lastWidth) return;
  lastWidth = entry.contentRect.width;
  if (lastWidth) paintActivity();
}).observe(wrap);
wrap.addEventListener('pointermove', (event) => {
  const axis = $('timeAxis');
  if (!axis || event.pointerType === 'touch') return;
  const rect = axis.getBoundingClientRect();
  const x = (event.clientX - rect.left) / rect.width;
  scrub(x);
});

function scrub(x) {
  const visible = x >= 0 && x <= 1;
  if (!visible && cursor < 0) return;
  cursor = visible ? x : -1;
  wrap.classList.toggle('scrubbing', visible);
  const agents = new Set();
  for (const lane of wrap.querySelectorAll('[data-lane]')) {
    const entries = tracks.get(trackName(lane));
    const matches = visible && entries?.some(({ left, right }) => left <= x * 100 && right >= x * 100);
    if (matches) agents.add(lane.dataset.lane);
    if (lane.dataset.routine) lane.parentElement.classList.toggle('routine-at-cursor', Boolean(matches));
  }
  for (const row of wrap.querySelectorAll('.agent-row')) {
    row.parentElement.classList.toggle('at-cursor', agents.has(row.dataset.agent));
  }
  if (visible) {
    wrap.style.setProperty('--fraction', x);
    $('cursorTime').textContent = fmtClock(axisEnd - hours * 3600000 * (1 - x));
  }
}
wrap.addEventListener('pointerleave', () => scrub(-1));

wrap.addEventListener('click', (event) => {
  const lane = event.target.closest('[data-lane]');
  if (!lane) return;
  const mark = event.target.closest('[data-session]');
  if (mark) {
    location.hash = `#/runs/${enc(mark.dataset.session)}`;
    return;
  }
  const name = trackName(lane);
  const entries = tracks.get(name) || [];
  $('activityTitle').textContent = `${name} · Last ${hours}h`;
  $('activityList').innerHTML = entries.map(({ s }) =>
    `<a href="#/runs/${enc(s.id)}"><strong>${esc(describe(s))}</strong><span>${esc(s.outcome_detail || s.error || s.summary || s.routine_id || s.trigger)}</span></a>`
  ).join('');
  $('activityDialog').showModal();
});
$('activityList').addEventListener('click', () => $('activityDialog').close());

$('workBoard').addEventListener('toggle', (event) => {
  if (!event.target.open) renderWork();
});

export function renderWork() {
  const items = state.work;
  const sessions = history || [];
  const board = $('workBoard');
  const runs = sessions.filter((s) => s.trigger === 'schedule' && (['completed', 'failed', 'timed_out', 'interrupted'].includes(s.status) || (s.status === 'skipped' && s.outcome)));
  const active = items?.filter((w) => w.kind !== 'coverage').length;
  const gaps = items?.filter((w) => w.kind === 'coverage' && w.state !== 'healthy').length;
  board.hidden = Boolean(items && !items.length && !runs.length);
  const counts = new Map();
  for (const s of runs) {
    const name = ['completed', 'skipped'].includes(s.status) ? s.outcome || 'unreported' : s.status === 'interrupted' ? 'interrupted' : 'failed';
    counts.set(name, (counts.get(name) || 0) + 1);
  }
  const stats = [...counts].map(([key, count]) => `${count} ${key.replaceAll('_', ' ')}`).join(' · ');
  const attention = [
    active && `${active} open ${plural(active, 'item', 'items')}`,
    gaps && `${gaps} coverage ${plural(gaps, 'gap', 'gaps')}`,
  ].filter(Boolean).join(' · ');
  board.querySelector('summary').textContent = items
    ? attention || 'Run history and coverage'
    : 'Work and coverage unavailable';
  // Keep the controls in place while someone is reviewing the last item.
  if (board.hidden) board.open = false;
  if (!board.open) {
    if (items && !attention) {
      if (board.previousElementSibling !== $('rosterWrap')) $('rosterWrap').after(board);
    } else if (board.nextElementSibling !== $('statusFilters')) {
      $('statusFilters').before(board);
    }
  }
  const rows = (items || []).map((w, index) => {
    const actions = w.kind === 'coverage' ? ['Retire'] : w.kind === 'outcome' ? ['Acknowledge'] : ['Verify', 'Dismiss'];
    const buttons = actions.map((action) => `<button type="button" class="btn btn-subtle" data-item="${index}">${action}</button>`).join(' ');
    const checkpoint = w.kind === 'coverage'
      ? `Last healthy ${w.last_healthy ? fmtWhen(w.last_healthy) : 'never'}`
      : `Updated ${fmtWhen(w.updated)}`;
    return `<div class="work-row" data-state="${esc(w.state)}">
      ${state.agents.some((a) => a.name === w.agent) ? `<a href="#/agents/${enc(w.agent)}">${esc(w.agent)}</a>` : `<div>${esc(w.agent)} (removed)</div>`}
      <strong title="${esc(w.key)}">${w.kind === 'outcome'
        ? `<a href="#/runs/${enc(w.session)}">Run ${esc(w.session.slice(0, 8))}</a>`
        : esc(w.key)}</strong>
      <span>${esc(w.state.replaceAll('_', ' '))}</span>
      <div>${esc(w.detail)}</div>
      <div><small title="${esc(w.updated)}">${esc(checkpoint)}</small><div class="work-actions">${buttons}</div></div>
    </div>`;
  }).join('');
  const allHealthy = counts.get('healthy') === sessions.length && sessions.length < limit;
  const summary = allHealthy
    ? runs.length === 1 ? '1 healthy scheduled run' : `All ${runs.length} scheduled runs healthy`
    : `${runs.length} scheduled ${plural(runs.length, 'run', 'runs')} in the latest ${sessions.length} ${plural(sessions.length, 'session', 'sessions')} · ${stats}`;
  const markup = (stats ? `<p>${esc(summary)}</p>` : '') + rows;
  const body = $('workRows');
  if (body.innerHTML !== markup) body.innerHTML = markup;
  body.onclick = (event) => {
    const button = event.target.closest('button[data-item]');
    if (button) resolveItem(items[Number(button.dataset.item)], button.textContent);
  };
}

export function resolveItem(item, action) {
  const dialog = $('resolveDialog');
  const form = dialog.querySelector('form');
  const submit = form.querySelector('[type=submit]');
  const error = form.querySelector('[role=alert]');
  const decisions = { Verify: 'verified', Dismiss: 'dismissed', Retire: 'retired', Acknowledge: 'acknowledged' };
  const { agent, kind, key, revision } = item;
  $('resolveTitle').textContent = `${action} ${agent} / ${key}`;
  $('resolveEvidence').textContent = item.detail;
  error.textContent = '';
  submit.textContent = action;
  form.reset();
  form.querySelector('[type=button]').onclick = () => dialog.close();
  form.onsubmit = async (event) => {
    event.preventDefault();
    submit.disabled = true;
    try {
      await postJson('/api/work/resolve', { agent, kind, key, revision, state: decisions[action], detail: $('resolveReason').value.trim() });
      dialog.close();
      $('workBoard').querySelector('summary').focus();
    } catch (err) {
      error.textContent = err.message;
    } finally {
      submit.disabled = false;
    }
  };
  dialog.showModal();
  $('resolveReason').focus();
}
