import { $, enc, esc, fmtClock, fmtWhen, fmtDur, plural, state } from '../state.js';
import { api } from '../api.js';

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
  if (state.view === 'roster') paintActivity();
}

const statusClasses = {
  completed: 'done', parked: 'waiting', failed: 'error', timed_out: 'error',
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

function status(s) {
  return s.status.replaceAll('_', ' ');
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
      return `<i data-session="${esc(s.id)}" class="activity-mark ${statusClasses[s.status] || 'active'}" style="top:calc(50% + ${offset}px);left:min(${left}%, 100% - 5px);width:max(5px, ${width}%)" title="${esc(describe(s))}"></i>`;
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
    `<a href="#/runs/${enc(s.id)}"><strong>${esc(describe(s))}</strong><span>${esc(s.summary || s.error || s.routine_id || s.trigger)}</span></a>`
  ).join('');
  $('activityDialog').showModal();
});
$('activityList').addEventListener('click', () => $('activityDialog').close());
