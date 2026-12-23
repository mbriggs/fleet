import {
  state, memState, reducedMotion, $, enc, esc, shortId, plural, fmtClockSec, fmtWhen, fmtDur,
  fmtTokens, fmtCost, guardrailText, copyText, hasDirtyDef, hasDirtyRoutine,
  hasAnyUnsavedEdits, clearAllDirtyEdits, showToast, preserveFocus, wireTwoStep,
  currentAgent, todayLogPath, memFileLabel,
} from '../state.js';
import { api, postJson } from '../api.js';
import {
  harnessLogoSvg, renderMarkdown, renderMetricCardHtml, wireCopyAndCharts, highlightJson,
} from '../markdown.js';
import { openAvatarEditor } from './avatar.js';
import { agentStatus, routineState, stateCell, refreshRoster } from './roster.js';
import { toolPrimaryArg, refreshAgent, renderConversation } from './conversation.js';
import { scheduleRefresh } from '../app.js';

// ---------- Side panel ----------
export function syncSidePanelModalAttrs() {
  const sp = $('sidePanel');
  const open = Boolean(state.panel);
  const isOverlay = open && window.matchMedia('(max-width: 1100px)').matches;
  const title = state.panel === 'memory' ? 'Memory' : 'Details';
  $('sidePanelTitle').textContent = isOverlay ? `${state.agentName} · ${title}` : title;
  $('panelBackdrop').classList.toggle('hidden', !isOverlay);
  if (isOverlay) {
    sp.setAttribute('role', 'dialog');
    sp.setAttribute('aria-modal', 'true');
  } else {
    sp.removeAttribute('role');
    sp.removeAttribute('aria-modal');
  }
}
window.addEventListener('resize', syncSidePanelModalAttrs);

export function showPanelDirtyGuard(onDiscard) {
  const body = $('panelBody');
  body.querySelector('.dirty-banner')?.remove();
  const banner = document.createElement('div');
  banner.className = 'dirty-banner';
  banner.setAttribute('role', 'alert');
  banner.innerHTML = `<span>You have unsaved edits.</span><span class="action-row"><button class="btn btn-subtle btn-sm" type="button" data-keep>Keep editing</button><button class="btn btn-danger btn-sm" type="button" data-discard>Discard</button></span>`;
  banner.querySelector('[data-keep]').addEventListener('click', () => { banner.remove(); ($('defEditor') || body.querySelector('[data-mem-text]'))?.focus(); });
  banner.querySelector('[data-discard]').addEventListener('click', () => { banner.remove(); clearAllDirtyEdits(); onDiscard(); });
  body.prepend(banner);
}

// Only follow the bottom during a resize if the reader was already there.
function layoutPanel() {
  const layout = $('agentLayout');
  const chat = $('conversation');
  const open = Boolean(state.panel);
  const follow = chat.scrollHeight - chat.scrollTop - chat.clientHeight <= 2;
  layout.classList.toggle('has-panel', open);
  layout.classList.toggle('has-wide-panel', open && state.panelWide);
  $('btnWidenPanel').textContent = state.panelWide ? 'Standard' : 'Wider';
  if (!follow || state.focusRun) return;
  const pin = () => { chat.scrollTop = chat.scrollHeight; };
  pin();
  const resize = layout.getAnimations().find((a) => a.transitionProperty === 'grid-template-columns');
  if (!resize) return;
  const observer = new ResizeObserver(pin);
  observer.observe(chat);
  const stop = () => observer.disconnect();
  resize.finished.then(() => { stop(); pin(); }, stop);
}

export function setPanel(panel, { fromRoute = false, force = false, opener = null } = {}) {
  const next = panel || null;
  if (!force && next !== state.panel && hasAnyUnsavedEdits()) {
    showPanelDirtyGuard(() => setPanel(next, { fromRoute, force: true }));
    return;
  }
  if (opener) state.panelOpener = opener;
  const previous = state.panel;
  const wasOpen = Boolean(previous);
  const side = $('sidePanel');
  if (wasOpen && !next && !reducedMotion.matches) {
    side.style.setProperty('--closing-width', `${side.offsetWidth}px`);
  }
  state.panel = next;
  if (!next) state.panelWide = false;
  const open = Boolean(state.panel);
  side.inert = !open;
  side.classList.toggle('hidden', !open);
  layoutPanel();
  $('btnDetails').setAttribute('aria-pressed', String(state.panel === 'details'));
  $('btnMemory').setAttribute('aria-pressed', String(state.panel === 'memory'));
  syncSidePanelModalAttrs();
  if (!fromRoute && state.agentName) {
    const target = `#/agents/${enc(state.agentName)}${state.panel ? `/${state.panel}` : ''}`;
    if (location.hash !== target) history.replaceState(null, '', target);
  }
  if (state.panel === 'details') renderDetailsPanel();
  if (state.panel === 'memory') loadMemoryPanel();
  if (open && wasOpen && next !== previous && !reducedMotion.matches) {
    $('panelBody').animate([{ opacity: 0.45 }, { opacity: 1 }], { duration: 104, easing: 'ease-in-out' });
  }
  if (open && window.matchMedia('(max-width: 1100px)').matches) $('btnClosePanel').focus();
  if (!open && wasOpen && state.panelOpener) { state.panelOpener.focus(); state.panelOpener = null; }
}
$('btnDetails').addEventListener('click', (e) => setPanel(state.panel === 'details' ? null : 'details', { opener: e.currentTarget }));
$('btnMemory').addEventListener('click', (e) => setPanel(state.panel === 'memory' ? null : 'memory', { opener: e.currentTarget }));
$('btnClosePanel').addEventListener('click', () => setPanel(null));
$('panelBackdrop').addEventListener('click', () => setPanel(null));
$('btnWidenPanel').addEventListener('click', () => {
  state.panelWide = !state.panelWide;
  layoutPanel();
});

function confirmAgentDeletion(name) {
  if (hasAnyUnsavedEdits()) {
    showToast('Save or discard your edits before deleting this agent.', true);
    return;
  }
  const dialog = $('deleteAgent');
  const form = dialog.querySelector('form');
  const input = form.elements.confirmation;
  const submit = form.querySelector('[type=submit]');
  const cancel = form.querySelector('[type=button]');
  const error = form.querySelector('[role=alert]');
  $('deleteAgentTitle').textContent = `Delete ${name}?`;
  $('deleteAgentName').textContent = name;
  input.value = '';
  error.textContent = '';
  submit.disabled = true;
  input.oninput = () => { submit.disabled = input.value !== name; };
  cancel.onclick = () => dialog.close();
  dialog.oncancel = (event) => { if (input.disabled) event.preventDefault(); };
  form.onsubmit = async (event) => {
    event.preventDefault();
    if (submit.disabled || input.value !== name || state.agentName !== name) return;
    input.disabled = cancel.disabled = submit.disabled = true;
    const path = `/api/agents/${enc(name)}`;
    try {
      const { agent } = await api(path);
      if (agent.running || agent.waiting) throw new Error('Finish active sessions and answer pending questions before deleting this agent.');
      if (!dialog.open || state.agentName !== name) return;
      await api(path, { method: 'DELETE' });
      dialog.close();
      if (state.agentName === name) location.replace('#/monitors');
      showToast(`Deleted ${name}`);
      await refreshRoster();
    } catch (err) {
      error.textContent = err.message;
    } finally {
      input.disabled = cancel.disabled = submit.disabled = false;
    }
  };
  dialog.showModal();
}

export function renderDetailsPanel() {
  const body = $('panelBody');
  const d = state.detail;
  if (!d) { body.innerHTML = '<div class="loading-line"><span class="sem"></span>Loading…</div>'; return; }
  const a = d.agent;
  const isOps = a.kind === 'ops';
  const hasRepo = Boolean(a.repo_path);
  const sessions = d.sessions || [];
  const routines = a.routines || [];
  const spend = sessions.reduce((n, r) => n + (r.cost_usd || 0), 0);
  const tokens = sessions.reduce((n, r) => n + (r.input_tokens || 0) + (r.output_tokens || 0), 0);

  const kindLabel = isOps
    ? 'Ops coordinator, dashboard & Telegram'
    : 'Workspace, dispatch & routines';

  const kv = [];
  kv.push(['State', agentStatus(a)]);
  kv.push(['Kind', esc(kindLabel)]);
  if (a.harness) kv.push(['Harness', `<span class="harness-logo">${harnessLogoSvg(a.harness)}</span> ${esc(a.harness)}${a.model ? ` <span class="mono muted">${esc(a.model)}</span>` : ''}`]);
  if (a.repo_path) kv.push(['Path', `<span class="mono">${esc(a.repo_path)}</span>`]);
  if (hasRepo) kv.push(['Delivers by', esc({ pr: 'Pull request', main: 'Push to main', report: 'Report only' }[a.delivery] || a.delivery)]);
  if (d.guardrails) kv.push(['Guardrails', `<span class="mono">${esc(guardrailText(d.guardrails) || 'none')}</span>${d.calibration ? `<br><span class="muted">calibrated (peak + headroom across ${d.calibration.sample_sessions} ${plural(d.calibration.sample_sessions, 'session', 'sessions')}): ${esc(guardrailText(d.calibration.suggested))}</span>` : ''}`]);
  kv.push(['Usage', `<span class="mono">${esc(fmtCost(spend))} · ${esc(fmtTokens(tokens))} tokens</span><br><span class="muted">across ${sessions.length} ${plural(sessions.length, 'session', 'sessions')}</span>`]);
  kv.push(['Notes', `<span class="mono">${esc(a.notes_path)}</span>`]);

  const actions = [];
  if (!isOps && !hasRepo) actions.push(`<button class="btn btn-primary btn-sm" type="button" id="btnRunNow">Start a session now</button>`);
  actions.push(`<button class="btn btn-subtle btn-sm" type="button" id="btnPause">${a.paused || a.circuit_tripped ? 'Resume schedules' : 'Pause schedules'}</button>`);
  if (d.calibration) actions.push(`<button class="btn btn-subtle btn-sm" type="button" id="btnCalibrate">Apply calibrated guardrails</button>`);
  actions.push(`<button class="btn btn-subtle btn-sm" type="button" id="btnEditDefinition">Edit definition</button>`);
  if (!isOps) actions.push(`<button class="btn btn-subtle btn-sm is-destructive" type="button" id="btnDeleteAgent" aria-haspopup="dialog">Delete agent</button>`);

  const routineRows = routines.map((r) => {
    const rState = routineState(a, r);
    const sched = r.schedule
      ? `<span class="mono">${esc(r.schedule)}</span>${r.next_run_at ? ` · next <span class="mono">${esc(fmtWhen(r.next_run_at))}</span>` : ''}`
      : '<span class="muted">manual</span>';
    return `
      <div class="routine-item" tabindex="-1" data-routine="${esc(r.name)}">
        <div class="routine-head">
          <div class="routine-id">
            <strong>${esc(r.name)}</strong>
            ${stateCell(rState, false)}
          </div>
          <div class="routine-meta">${sched}</div>
        </div>
        ${r.description ? `<div class="routine-desc">${esc(r.description)}</div>` : ''}
        <div class="action-row routine-actions">
          <button class="btn btn-subtle btn-sm" type="button" data-routine-run="${esc(r.name)}">Run</button>
          <button class="btn btn-subtle btn-sm" type="button" data-routine-pause="${esc(r.name)}" data-routine-resume="${r.paused || r.circuit_tripped ? '1' : '0'}">${r.paused || r.circuit_tripped ? 'Resume' : 'Pause'}</button>
          <button class="btn btn-subtle btn-sm" type="button" data-routine-edit="${esc(r.name)}">Edit</button>
          <button class="btn btn-subtle btn-sm is-destructive" type="button" data-routine-delete="${esc(r.name)}">Delete</button>
        </div>
      </div>`;
  }).join('');

  const addRoutineForm = state.routineAdding ? `
    <form id="newRoutineForm" class="routine-form" novalidate>
      <div class="field"><label for="rtName">Name</label><input id="rtName" class="input" type="text" placeholder="perf-monitor" autocomplete="off" /></div>
      <div class="field"><label for="rtTemplate">Template</label>
        <select id="rtTemplate" class="select">
          <option value="default">Blank routine</option>
          <option value="issue-triage">Issue triage</option>
          <option value="perf-monitor">Performance watch</option>
          <option value="infra-monitor">Infrastructure watch</option>
          <option value="retro">Weekly retro</option>
          <option value="patrol">Fleet patrol (ops)</option>
          <option value="daily-summary">Daily summary (ops)</option>
        </select>
      </div>
      <div class="field"><label for="rtSchedule">Schedule (optional cron)</label><input id="rtSchedule" class="input mono" type="text" placeholder="0 7 * * *" autocomplete="off" /></div>
      <div class="field"><label for="rtDescription">Description (optional)</label><input id="rtDescription" class="input" type="text" placeholder="Daily benchmark check" autocomplete="off" /></div>
      <div class="action-row">
        <button class="btn btn-primary btn-sm" type="submit" id="btnCreateRoutine">Create routine</button>
        <button class="btn btn-subtle btn-sm" type="button" id="btnCancelRoutine">Cancel</button>
        <span class="form-err" id="rtErr" role="alert"></span>
      </div>
    </form>` : '';

  const historyRows = sessions.slice(0, 40).map((r) => {
    const rs = { completed: { key: 'ok', label: 'OK' }, running: { key: 'working', label: 'Running' }, queued: { key: 'working', label: 'Queued' }, preparing: { key: 'working', label: 'Preparing' }, parking: { key: 'needs', label: 'Parking' }, parked: { key: 'needs', label: 'Parked' }, finalizing: { key: 'working', label: 'Finalizing' }, failed: { key: 'failed', label: 'Failed' }, timed_out: { key: 'failed', label: 'Timeout' }, cancelled: { key: 'new', label: 'Stopped' }, interrupted: { key: 'new', label: 'Interrupted' }, skipped: { key: 'new', label: 'Skipped' } }[r.status] || { key: 'new', label: r.status };
    if (r.outcome && ['completed', 'skipped'].includes(r.status)) {
      rs.label = r.outcome.replaceAll('_', ' ');
      rs.key = ['partial', 'blocked', 'failed'].includes(r.outcome) ? 'failed' : r.outcome === 'unreported' ? 'new' : 'ok';
    }
    const how = r.routine_id ? `routine · ${r.routine_id}` : (r.handoff_mode || r.trigger);
    return `
      <tr>
        <td>
          <button class="history-jump" type="button" data-session="${esc(r.id)}" title="Jump to this session">
            ${esc(fmtWhen(r.created_at))}
            <span class="cell-sub">${esc(how)}</span>
          </button>
        </td>
        <td>${stateCell(rs, false)}</td>
        <td class="num">${esc(fmtDur(r.duration_ms))}</td>
        <td class="num">${esc(fmtCost(r.cost_usd))}</td>
        <td class="num"><button class="btn btn-subtle btn-sm" type="button" data-raw="${esc(r.id)}">Log</button></td>
      </tr>`;
  }).join('');

  const oneShots = (d.one_shots || []).map((o) => `<li class="mono">${esc(fmtWhen(o.run_at))}${o.routine_id ? ` · ${esc(o.routine_id)}` : ''}${o.prompt_override ? ` · ${esc(o.prompt_override.slice(0, 60))}` : ''}</li>`).join('');

  body.innerHTML = `
    <section class="panel">
      <div class="panel-head"><h2>About ${esc(a.name)}</h2><button class="btn btn-subtle btn-sm" type="button" id="btnAvatar" aria-haspopup="dialog">Edit image</button></div>
      <div class="panel-body">
        ${a.description ? `<p style="margin:0 0 10px;font-size:13px">${esc(a.description)}</p>` : ''}
        <dl class="kv">${kv.map(([k, v]) => `<dt>${esc(k)}</dt><dd>${v}</dd>`).join('')}</dl>
        ${actions.length ? `<div class="action-row" style="margin-top:12px">${actions.join('')}</div>` : ''}
        <div id="defEditorWrap"></div>
      </div>
    </section>
    <section class="panel" id="routinesPanel">
      <div class="panel-head">
        <h2>Routines <span class="mono muted">${routines.length}</span></h2>
        <button class="btn btn-subtle btn-sm" type="button" id="btnAddRoutine">${state.routineAdding ? 'Close' : '+ Add routine'}</button>
      </div>
      <div class="panel-body">
        <p class="routine-context">Routines share ${esc(a.name)}’s memory and conversation. Each has its own instructions.</p>
        ${addRoutineForm}
        ${routines.length ? `<div class="routine-list">${routineRows}</div>` : (!state.routineAdding ? '<div class="mem-empty">No routines yet. Add a task to run manually or on a schedule.</div>' : '')}
        <div id="routineEditorWrap"></div>
      </div>
    </section>
    ${oneShots ? `<section class="panel"><div class="panel-head"><h2>Scheduled once</h2></div><div class="panel-body"><ul style="margin:0;padding-left:18px">${oneShots}</ul></div></section>` : ''}
    <section class="panel">
      <div class="panel-head"><h2>Sessions</h2><span class="mono muted">${sessions.length}</span></div>
      <div class="panel-body" style="padding-top:8px">
        ${sessions.length ? `<div class="history-wrap"><table class="history" id="sessionsList"><thead><tr><th>Session</th><th>Status</th><th class="num">Time</th><th class="num">Cost</th><th class="num"><span class="sr-only">Log</span></th></tr></thead><tbody>${historyRows}</tbody></table></div>` : '<div class="mem-empty">No sessions yet.</div>'}
      </div>
    </section>`;
  $('btnDeleteAgent')?.addEventListener('click', () => confirmAgentDeletion(a.name));
  $('btnAvatar').addEventListener('click', openAvatarEditor);

  $('btnRunNow')?.addEventListener('click', async () => {
    try {
      await postJson(`/api/agents/${enc(a.name)}/run`, {});
      showToast(`${a.name} is running its instructions`);
      scheduleRefresh(0);
    } catch (err) { showToast(err.message, true); }
  });
  $('btnPause')?.addEventListener('click', async () => {
    const resume = a.paused || a.circuit_tripped;
    try {
      await postJson(`/api/agents/${enc(a.name)}/${resume ? 'unpause' : 'pause'}`, {});
      showToast(`${a.name} schedules ${resume ? 'resumed' : 'paused'}`);
      scheduleRefresh(0);
    } catch (err) { showToast(err.message, true); }
  });
  $('btnCalibrate')?.addEventListener('click', async () => {
    try {
      await postJson(`/api/agents/${enc(a.name)}/calibrate/apply`, {});
      showToast('Calibrated guardrails saved');
      scheduleRefresh(0);
    } catch (err) { showToast(err.message, true); }
  });
  $('btnEditDefinition')?.addEventListener('click', openDefinitionEditor);
  // Routine controls
  $('btnAddRoutine')?.addEventListener('click', () => {
    state.routineAdding = !state.routineAdding;
    renderDetailsPanel();
    if (state.routineAdding) $('rtName')?.focus();
  });
  $('btnCancelRoutine')?.addEventListener('click', () => {
    state.routineAdding = false;
    renderDetailsPanel();
  });
  $('newRoutineForm')?.addEventListener('submit', async (e) => {
    e.preventDefault();
    const err = $('rtErr');
    err.textContent = '';
    const rName = $('rtName').value.trim();
    if (!rName) { err.textContent = 'Give the routine a name.'; return; }
    const btn = $('btnCreateRoutine');
    btn.disabled = true;
    try {
      await postJson(`/api/agents/${enc(a.name)}/routines`, {
        name: rName,
        template: $('rtTemplate').value,
        schedule: $('rtSchedule').value.trim() || null,
        description: $('rtDescription').value.trim() || null,
      });
      state.routineAdding = false;
      showToast(`Created routine ${a.name}:${rName}`);
      scheduleRefresh(0);
    } catch (ex) {
      err.textContent = ex.message;
      btn.disabled = false;
    }
  });
  body.querySelectorAll('[data-routine-run]').forEach((b) => {
    b.addEventListener('click', async () => {
      const rName = b.dataset.routineRun;
      try {
        await postJson(`/api/agents/${enc(a.name)}/routines/${enc(rName)}/run`, {});
        showToast(`Started routine ${a.name}:${rName}`);
        scheduleRefresh(0);
      } catch (err) { showToast(err.message, true); }
    });
  });
  body.querySelectorAll('[data-routine-pause]').forEach((b) => {
    b.addEventListener('click', async () => {
      const rName = b.dataset.routinePause;
      const resume = b.dataset.routineResume === '1';
      try {
        await postJson(`/api/agents/${enc(a.name)}/routines/${enc(rName)}/${resume ? 'unpause' : 'pause'}`, {});
        showToast(resume ? `Resumed ${a.name}:${rName}` : `Paused ${a.name}:${rName}`);
        scheduleRefresh(0);
      } catch (err) { showToast(err.message, true); }
    });
  });
  body.querySelectorAll('[data-routine-edit]').forEach((b) => {
    b.addEventListener('click', () => openRoutineEditor(b.dataset.routineEdit));
  });
  body.querySelectorAll('[data-routine-delete]').forEach((b) => {
    const rName = b.dataset.routineDelete;
    wireTwoStep(b, {
      key: `rm-routine:${a.name}:${rName}`,
      armLabel: 'Confirm delete?',
      onConfirm: async () => {
        await api(`/api/agents/${enc(a.name)}/routines/${enc(rName)}`, { method: 'DELETE' });
        if (state.routineEditing === rName) state.routineEditing = null;
        showToast(`Deleted routine ${a.name}:${rName}`);
        scheduleRefresh(0);
      },
    });
  });

  body.querySelectorAll('[data-session]').forEach((b) => {
    b.addEventListener('click', () => jumpToSession(b.dataset.session));
  });
  body.querySelectorAll('[data-raw]').forEach((b) => {
    b.addEventListener('click', () => openRawModal(b.dataset.raw, b));
  });
}

export function jumpToSession(id) {
  if (!state.sessions.some((s) => s.session.id === id)) {
    state.sessionLimit = Math.max(state.sessionLimit, (state.detail?.sessions || []).findIndex((r) => r.id === id) + 1);
    state.focusRun = id;
    refreshAgent();
  } else {
    state.focusRun = id;
    renderConversation();
  }
  if (window.matchMedia('(max-width: 1100px)').matches) setPanel(null);
}

export async function saveDefinitionEditor() {
  const ed = $('defEditor');
  if (!ed) return;
  const btn = $('btnSaveDefinition');
  if (btn) btn.disabled = true;
  $('defErr').textContent = '';
  try {
    await postJson(`/api/agents/${enc(state.agentName)}/source`, { content: ed.value, expected_revision: state.defRevision }, 'PUT');
    state.defSaved = ed.value;
    state.defCurrent = ed.value;
    state.defEditing = false;
    showToast('Definition saved');
    scheduleRefresh(0);
  } catch (err) {
    $('defErr').textContent = err.message;
    if (btn) btn.disabled = false;
  }
}

export async function openDefinitionEditor() {
  const wrap = $('defEditorWrap');
  try {
    const src = await api(`/api/agents/${enc(state.agentName)}/source`);
    state.defEditing = true;
    state.defSaved = src.content;
    state.defRevision = src.revision;
    state.defCurrent = src.content;
    state.defPath = src.path;
    if (!window.matchMedia('(max-width: 1100px)').matches) {
      state.panelWide = true;
      layoutPanel();
    }
    wrap.innerHTML = `
      <div class="field" style="margin-top:12px">
        <label for="defEditor">${esc(src.path)}</label>
        <span class="field-hint">YAML frontmatter (<code>name</code>, <code>harness</code>, <code>repo</code>, <code>guardrails</code>) followed by Markdown instructions. Cmd/Ctrl+S to save.</span>
        <textarea class="textarea def-editor" id="defEditor" spellcheck="false">${esc(src.content)}</textarea>
      </div>
      <div class="mem-edit-actions">
        <button class="btn btn-primary btn-sm" type="button" id="btnSaveDefinition">Save definition</button>
        <button class="btn btn-subtle btn-sm" type="button" id="btnCancelDefinition">Cancel</button>
        <span class="mono muted" id="defDirtyLabel"></span>
        <span class="form-err" id="defErr" role="alert"></span>
      </div>`;
    const ed = $('defEditor');
    ed.addEventListener('input', () => {
      state.defCurrent = ed.value;
      $('defDirtyLabel').textContent = hasDirtyDef() ? 'unsaved' : '';
    });
    $('btnCancelDefinition').addEventListener('click', () => {
      if (hasDirtyDef()) {
        showPanelDirtyGuard(() => renderDetailsPanel());
        return;
      }
      state.defEditing = false;
      renderDetailsPanel();
    });
    $('btnSaveDefinition').addEventListener('click', saveDefinitionEditor);
    ed.focus();
  } catch (err) { showToast(err.message, true); }
}

export async function saveRoutineEditor() {
  const ed = $('routineEditor');
  const rName = state.routineEditing;
  if (!ed || !rName) return;
  const btn = $('btnSaveRoutine');
  if (btn) btn.disabled = true;
  $('routineErr').textContent = '';
  try {
    await postJson(`/api/agents/${enc(state.agentName)}/routines/${enc(rName)}/source`, { content: ed.value, expected_revision: state.routineRevision }, 'PUT');
    state.routineSaved = ed.value;
    state.routineCurrent = ed.value;
    state.routineEditing = null;
    showToast(`Saved routine ${rName}`);
    scheduleRefresh(0);
  } catch (err) {
    $('routineErr').textContent = err.message;
    if (btn) btn.disabled = false;
  }
}

export async function openRoutineEditor(rName) {
  const wrap = $('routineEditorWrap');
  if (!wrap) return;
  try {
    const src = await api(`/api/agents/${enc(state.agentName)}/routines/${enc(rName)}/source`);
    state.routineEditing = rName;
    state.routineSaved = src.content;
    state.routineRevision = src.revision;
    state.routineCurrent = src.content;
    state.routinePath = src.path;
    if (!window.matchMedia('(max-width: 1100px)').matches) {
      state.panelWide = true;
      layoutPanel();
    }
    wrap.innerHTML = `
      <div class="field" style="margin-top:12px">
        <label for="routineEditor">${esc(src.path)}</label>
        <span class="field-hint">YAML frontmatter (<code>name</code>, <code>schedule</code>, <code>pre_check</code>, optional overrides) followed by Markdown instructions. Cmd/Ctrl+S to save.</span>
        <textarea class="textarea def-editor" id="routineEditor" spellcheck="false">${esc(src.content)}</textarea>
      </div>
      <div class="mem-edit-actions">
        <button class="btn btn-primary btn-sm" type="button" id="btnSaveRoutine">Save routine</button>
        <button class="btn btn-subtle btn-sm" type="button" id="btnCancelRoutineEdit">Cancel</button>
        <span class="mono muted" id="routineDirtyLabel"></span>
        <span class="form-err" id="routineErr" role="alert"></span>
      </div>`;
    const ed = $('routineEditor');
    ed.addEventListener('input', () => {
      state.routineCurrent = ed.value;
      $('routineDirtyLabel').textContent = hasDirtyRoutine() ? 'unsaved' : '';
    });
    $('btnCancelRoutineEdit').addEventListener('click', () => {
      if (hasDirtyRoutine()) {
        showPanelDirtyGuard(() => renderDetailsPanel());
        return;
      }
      state.routineEditing = null;
      renderDetailsPanel();
    });
    $('btnSaveRoutine').addEventListener('click', saveRoutineEditor);
    ed.focus();
  } catch (err) { showToast(err.message, true); }
}

// ---------- Formatted Raw Log Sheet ----------
export function summarizeToolInput(name, input) {
  if (!input || typeof input !== 'object') return name || 'tool';
  const primary = toolPrimaryArg(input);
  if (primary) {
    const clean = String(primary).replace(/\s+/g, ' ').trim();
    return `${name}: ${clean.slice(0, 120)}${clean.length > 120 ? '…' : ''}`;
  }
  const keys = Object.keys(input).slice(0, 3).join(', ');
  return keys ? `${name} (${keys})` : (name || 'tool');
}

export function parseRawLogLine(rawLine, idx) {
  const trimmed = rawLine.trim();
  if (!trimmed) return null;
  if (/^---.*---$/.test(trimmed)) {
    return { idx, kind: 'divider', tag: 'SESSION', tagCls: 't-noise', ts: '', summary: trimmed.replace(/^-+|-+$/g, '').trim(), meta: '', noise: false, obj: null, raw: rawLine };
  }
  if (!trimmed.startsWith('{') && !trimmed.startsWith('[')) {
    const isErr = /error|failed|panic|stderr/i.test(trimmed);
    return { idx, kind: 'plain', tag: isErr ? 'STDERR' : 'TEXT', tagCls: isErr ? 't-error' : '', ts: '', summary: trimmed, meta: '', noise: false, obj: null, raw: rawLine };
  }
  let obj;
  try { obj = JSON.parse(trimmed); } catch (_) {
    return { idx, kind: 'plain', tag: 'TEXT', tagCls: '', ts: '', summary: trimmed, meta: '', noise: false, obj: null, raw: rawLine };
  }
  const rawTs = obj.timestamp || obj.written_at || obj.created_at || '';
  const ts = rawTs ? fmtClockSec(rawTs) : '';
  const t = String(obj.type || obj.event || 'json');
  const sizeStr = trimmed.length >= 1024 ? `${(trimmed.length / 1024).toFixed(1)} KB` : `${trimmed.length} B`;

  if (t === 'system') {
    return { idx, kind: 'json', tag: 'SYSTEM', tagCls: 't-noise', ts, summary: [obj.subtype || 'init', obj.model || '', obj.cwd ? `cwd ${obj.cwd}` : ''].filter(Boolean).join(' · '), meta: sizeStr, noise: true, obj, raw: rawLine };
  }
  if (t === 'rate_limit_event') {
    const info = obj.rate_limit_info || {};
    const pct = info.unifiedWindows?.seven_day?.utilization;
    return { idx, kind: 'json', tag: 'RATE LIMIT', tagCls: 't-noise', ts, summary: [info.status || 'event', info.rateLimitType || '', pct != null ? `${Math.round(pct * 100)}% 7d` : ''].filter(Boolean).join(' · '), meta: sizeStr, noise: true, obj, raw: rawLine };
  }
  if (t === 'assistant' && obj.message) {
    const blocks = Array.isArray(obj.message.content) ? obj.message.content : [];
    const toolBlock = blocks.find((b) => b.type === 'tool_use');
    const textBlock = blocks.find((b) => b.type === 'text' && b.text);
    const u = obj.message.usage;
    const tok = u ? ((u.input_tokens || 0) + (u.cache_creation_input_tokens || 0) + (u.cache_read_input_tokens || 0) + (u.output_tokens || 0)) : 0;
    const tokStr = tok > 0 ? `${tok.toLocaleString()} tok` : sizeStr;
    if (toolBlock) return { idx, kind: 'json', tag: 'TOOL USE', tagCls: 't-tool-use', ts, summary: summarizeToolInput(toolBlock.name, toolBlock.input), meta: tokStr, noise: false, obj, raw: rawLine };
    if (textBlock) {
      const line1 = String(textBlock.text).replace(/\s+/g, ' ').trim();
      return { idx, kind: 'json', tag: 'ASSISTANT', tagCls: 't-assistant', ts, summary: line1.slice(0, 140) + (line1.length > 140 ? '…' : ''), meta: tokStr, noise: false, obj, raw: rawLine };
    }
  }
  if (t === 'user' && obj.message) {
    const blocks = Array.isArray(obj.message.content) ? obj.message.content : [];
    const tr = blocks.find((b) => b.type === 'tool_result');
    if (tr) {
      const isErr = Boolean(tr.is_error);
      const outText = typeof tr.content === 'string' ? tr.content : (obj.tool_use_result?.stdout || obj.tool_use_result?.stderr || JSON.stringify(tr.content || ''));
      const clean = String(outText || '(empty output)').replace(/\s+/g, ' ').trim();
      return { idx, kind: 'json', tag: isErr ? 'TOOL ERR' : 'TOOL RES', tagCls: isErr ? 't-error' : 't-tool-res', ts, summary: clean.slice(0, 140) + (clean.length > 140 ? '…' : ''), meta: sizeStr, noise: false, isError: isErr, obj, raw: rawLine };
    }
  }
  if (t === 'result') {
    const isErr = Boolean(obj.is_error);
    const parts = [obj.subtype || (isErr ? 'error' : 'success'), obj.num_turns != null ? `${obj.num_turns}t` : '', obj.duration_ms != null ? fmtDur(obj.duration_ms) : '', obj.total_cost_usd != null ? fmtCost(obj.total_cost_usd) : ''].filter(Boolean);
    const resTxt = String(obj.result || obj.response || '').replace(/\s+/g, ' ').trim();
    return { idx, kind: 'json', tag: isErr ? 'ERROR' : 'RESULT', tagCls: isErr ? 't-error' : 't-result', ts, summary: `${parts.join(' · ')}${resTxt ? ` — ${resTxt.slice(0, 100)}` : ''}`, meta: obj.total_cost_usd != null ? fmtCost(obj.total_cost_usd) : sizeStr, noise: false, isError: isErr, isResult: !isErr, obj, raw: rawLine };
  }
  if (t === 'tool_use') return { idx, kind: 'json', tag: 'TOOL USE', tagCls: 't-tool-use', ts, summary: summarizeToolInput(obj.tool_name || obj.name, obj.parameters || obj.input), meta: sizeStr, noise: false, obj, raw: rawLine };
  if (t === 'tool_result') {
    const isErr = obj.status === 'error' || Boolean(obj.is_error);
    const clean = String(obj.output || obj.content || '').replace(/\s+/g, ' ').trim();
    return { idx, kind: 'json', tag: isErr ? 'TOOL ERR' : 'TOOL RES', tagCls: isErr ? 't-error' : 't-tool-res', ts, summary: clean.slice(0, 140) || obj.status || 'tool result', meta: sizeStr, noise: false, isError: isErr, obj, raw: rawLine };
  }
  if (t === 'init' || t === 'thread.started' || t === 'turn.started') {
    return { idx, kind: 'json', tag: 'SYSTEM', tagCls: 't-noise', ts, summary: [t, obj.model || '', obj.session_id || obj.thread_id || ''].filter(Boolean).join(' · '), meta: sizeStr, noise: true, obj, raw: rawLine };
  }
  const fb = obj.error || obj.message || obj.content || obj.status || Object.keys(obj).slice(0, 4).join(', ');
  return { idx, kind: 'json', tag: t.toUpperCase().slice(0, 10), tagCls: t === 'error' ? 't-error' : '', ts, summary: String(typeof fb === 'string' ? fb : JSON.stringify(fb)).slice(0, 140), meta: sizeStr, noise: false, isError: t === 'error', obj, raw: rawLine };
}

export async function openRawModal(runId, opener) {
  state.rawModal = { open: true, runId, data: null, mode: 'formatted', hideNoise: true, expanded: false, query: '', opener: opener || null };
  $('rawModalTitle').textContent = `Session log · ${shortId(runId)}`;
  $('rawModalScrim').classList.remove('hidden');
  $('rawModalBody').innerHTML = '<div class="loading-line"><span class="sem"></span>Loading raw log…</div>';
  $('btnRawClose').focus();
  try {
    const data = await api(`/api/sessions/${enc(runId)}/raw`);
    if (!state.rawModal.open || state.rawModal.runId !== runId) return;
    state.rawModal.data = data;
    renderRawModalBody();
  } catch (err) {
    $('rawModalBody').innerHTML = `<div class="error-box" role="alert"><strong>Could not load log.</strong> <span class="muted">${esc(err.message)}</span></div>`;
  }
}

export function closeRawModal() {
  if (!state.rawModal.open) return;
  const opener = state.rawModal.opener;
  state.rawModal.open = false;
  $('rawModalScrim').classList.add('hidden');
  if (opener?.focus) opener.focus();
}

export function renderRawModalBody() {
  const m = state.rawModal;
  const body = $('rawModalBody');
  const rawText = m.data?.raw || '';
  const rawLines = rawText ? rawText.split('\n') : [];
  const entries = rawLines.map((l, i) => parseRawLogLine(l, i + 1)).filter(Boolean);
  const noiseCount = entries.filter((e) => e.noise).length;
  const q = (m.query || '').trim().toLowerCase();
  const visible = entries.filter((e) => {
    if (m.mode === 'formatted' && m.hideNoise && e.noise && !q) return false;
    if (q && !`${e.tag} ${e.summary} ${e.raw}`.toLowerCase().includes(q)) return false;
    return true;
  });

  const toolbar = `
    <div class="raw-toolbar">
      <div class="raw-toolbar-left">
        <div class="seg" role="group" aria-label="Log view mode">
          <button type="button" data-rmode="formatted" aria-pressed="${m.mode === 'formatted'}">Formatted</button>
          <button type="button" data-rmode="plain" aria-pressed="${m.mode === 'plain'}">Plain</button>
        </div>
        ${m.mode === 'formatted' && noiseCount > 0 ? `<button type="button" class="btn btn-subtle btn-sm" id="btnRawNoise">${m.hideNoise ? `Show system / limits (${noiseCount})` : 'Hide system / limits'}</button>` : ''}
        ${m.mode === 'formatted' && visible.some((e) => e.kind === 'json') ? `<button type="button" class="btn btn-subtle btn-sm" id="btnRawExpand">${m.expanded ? 'Collapse JSON' : 'Expand all JSON'}</button>` : ''}
        <button type="button" class="btn btn-subtle btn-sm" id="btnRawCopyAll">Copy raw</button>
      </div>
      <label class="sr-only" for="rawSearchInput">Filter log</label>
      <input id="rawSearchInput" class="input" style="width:200px;height:28px;" type="search" placeholder="Filter log…" value="${esc(m.query)}" />
    </div>
    <div class="raw-meta">
      <span>${esc(m.data?.log_path || '')}</span>
      <span>${entries.length} ${plural(entries.length, 'line', 'lines')}${m.hideNoise && noiseCount > 0 && !q ? ` · ${noiseCount} system/limit hidden` : ''} · ${m.data?.truncated ? 'Last 256 KB' : 'Full log'}</span>
    </div>`;

  let content = '';
  if (!entries.length) {
    content = '<div class="panel"><div class="empty-box"><h2>No log output recorded</h2><p>Output will appear here once the session writes to stdout or stderr.</p></div></div>';
  } else if (m.mode === 'plain') {
    const plain = q ? rawLines.filter((l) => l.toLowerCase().includes(q)).join('\n') : rawText;
    content = `<pre class="raw-well">${esc(plain || '(No matching lines)')}</pre>`;
  } else if (!visible.length) {
    content = `<div class="panel"><div class="empty-box"><h2>No matching lines</h2><p>Clear the filter or click Show system / limits to view all ${entries.length} lines.</p></div></div>`;
  } else {
    content = `<div class="raw-list">${visible.map((e, vi) => {
      if (e.kind === 'divider') return `<div class="raw-entry"><div class="raw-divider-row">${esc(e.summary)}</div></div>`;
      if (e.kind === 'plain') return `<div class="raw-entry${e.tagCls === 't-error' ? ' is-error' : ''}"><div class="raw-plain-row"><span class="raw-ln">${String(e.idx).padStart(2, '0')}</span><span>${esc(e.summary)}</span></div></div>`;
      const rowCls = e.isError ? ' is-error' : (e.isResult ? ' is-result' : (e.noise ? ' is-noise' : ''));
      return `
        <div class="raw-entry${rowCls}">
          <details${m.expanded ? ' open' : ''}>
            <summary>
              <span class="raw-ln">${String(e.idx).padStart(2, '0')}</span>
              <span class="raw-ts">${esc(e.ts || '—')}</span>
              <span class="raw-tag ${esc(e.tagCls)}">${esc(e.tag)}</span>
              <span class="raw-sum" title="${esc(e.summary)}">${esc(e.summary)}</span>
              <span class="raw-pill">${esc(e.meta)}</span>
            </summary>
            <div class="raw-detail">
              <div class="raw-detail-head">
                <span>Line ${e.idx} · ${esc(e.obj?.type || 'json')}${e.obj?.subtype ? ` / ${esc(e.obj.subtype)}` : ''}</span>
                <button type="button" class="btn-dark" data-copy-rjson="${vi}">Copy JSON</button>
              </div>
              <pre class="raw-json-pre tool-pre">${highlightJson(e.obj)}</pre>
            </div>
          </details>
        </div>`;
    }).join('')}</div>`;
  }

  const focused = document.activeElement?.id === 'rawSearchInput';
  const pos = focused ? document.activeElement.selectionStart : null;
  body.innerHTML = toolbar + content;

  for (const b of body.querySelectorAll('[data-rmode]')) {
    b.addEventListener('click', () => { m.mode = b.dataset.rmode; renderRawModalBody(); });
  }
  $('btnRawNoise')?.addEventListener('click', () => { m.hideNoise = !m.hideNoise; renderRawModalBody(); });
  $('btnRawExpand')?.addEventListener('click', () => { m.expanded = !m.expanded; renderRawModalBody(); });
  $('btnRawCopyAll')?.addEventListener('click', () => copyText(rawText, 'Copied raw log'));
  body.querySelectorAll('[data-copy-rjson]').forEach((b) => {
    b.addEventListener('click', () => {
      const item = visible[Number(b.dataset.copyRjson)];
      if (item?.obj) copyText(JSON.stringify(item.obj, null, 2), `Copied line ${item.idx} JSON`);
    });
  });
  const inp = $('rawSearchInput');
  if (inp) {
    inp.addEventListener('input', (e) => { m.query = e.target.value; renderRawModalBody(); });
    if (focused) { inp.focus(); if (pos != null) inp.setSelectionRange(pos, pos); }
  }
}

$('btnRawClose').addEventListener('click', closeRawModal);
$('btnRawAttach').addEventListener('click', () => {
  if (state.rawModal.runId) copyText(`fleet attach ${shortId(state.rawModal.runId)}`, `Copied: fleet attach ${shortId(state.rawModal.runId)}`);
});
$('rawModalScrim').addEventListener('click', (e) => { if (e.target === $('rawModalScrim')) closeRawModal(); });

export function openKbdModal(opener) {
  state.kbdOpener = opener || null;
  $('kbdModalScrim').classList.remove('hidden');
  $('btnKbdClose').focus();
}
export function closeKbdModal() {
  if ($('kbdModalScrim').classList.contains('hidden')) return;
  $('kbdModalScrim').classList.add('hidden');
  state.kbdOpener?.focus();
  state.kbdOpener = null;
}
$('btnShortcuts').addEventListener('click', (e) => openKbdModal(e.currentTarget));
$('btnKbdClose').addEventListener('click', closeKbdModal);
$('kbdModalScrim').addEventListener('click', (e) => { if (e.target === $('kbdModalScrim')) closeKbdModal(); });


// Keeps the revision that an open editor started from.
async function readMemory(path) {
  const { content, revision } = await api(`/api/memory/file?path=${enc(path)}`).catch((err) => {
    if (err.status === 404) return { content: '', revision: '' };
    throw err;
  });
  if (!state.memEditing.has(path)) state.memRevision[path] = revision;
  return content;
}

export async function loadMemoryPanel() {
  const a = currentAgent();
  const body = $('panelBody');
  if (!a) { body.innerHTML = '<div class="loading-line"><span class="sem"></span>Loading…</div>'; return; }
  if (!body.querySelector('.mem-block')) body.innerHTML = '<div class="loading-line"><span class="sem"></span>Loading memory…</div>';
  try {
    const [content, charts, metrics] = await Promise.all([
      readMemory(a.notes_path),
      api('/api/memory/charts').catch(() => []),
      api(`/api/metrics?agent=${enc(a.name)}&limit=200`).catch(() => []),
    ]);
    state.memSaved[a.notes_path] = content;
    if (!state.memEditing.has(a.notes_path)) state.memFiles[a.notes_path] = content;
    if (state.panel !== 'memory' || currentAgent()?.name !== a.name) return;
    renderMemoryPanel(a, chartsFor(a, charts, metrics));
  } catch (err) {
    body.innerHTML = `<div class="error-box" role="alert"><strong>Could not load memory.</strong> <span class="muted">${esc(err.message)}</span></div>`;
  }
}

export function chartsFor(a, charts, metrics) {
  const prefix = `${a.name} · `.toLowerCase();
  const mine = charts.filter((c) => String(c.title).toLowerCase().startsWith(prefix) || c.path === a.notes_path || String(c.path).startsWith(`metrics/${a.name}-`));
  const seen = new Set(mine.map((c) => String(c.title).toLowerCase()));
  const grouped = {};
  for (const pt of metrics) {
    const key = `${pt.agent_id} · ${pt.name}`;
    grouped[key] ??= [];
    grouped[key].push(pt);
  }
  for (const [title, pts] of Object.entries(grouped)) {
    if (seen.has(title.toLowerCase())) continue;
    const ordered = pts.slice().reverse();
    mine.push({ title, unit: ordered[ordered.length - 1]?.unit || '', target: null, path: null, points: ordered.map((p) => ({ label: fmtWhen(p.recorded_at), value: p.value, note: null })) });
  }
  return mine;
}

export function memBlockHtml(path, title, emptyText, { link } = {}) {
  const editing = state.memEditing.has(path);
  const content = state.memFiles[path] || '';
  const dirty = editing && content !== (state.memSaved[path] || '');
  return `
    <section class="panel mem-block" data-path="${esc(path)}">
      <div class="panel-head"><h2>${esc(title)} <span class="mem-path">${esc(path)}</span></h2>
        <span class="action-row">${link || ''}${editing ? '' : `<button class="btn btn-subtle btn-sm" type="button" data-mem-edit="${esc(path)}">Edit</button>`}</span></div>
      <div class="panel-body">
        ${editing
          ? `<textarea class="textarea mem-editor" data-mem-text="${esc(path)}" aria-label="Edit ${esc(path)}" spellcheck="false">${esc(content)}</textarea>
             <div class="mem-edit-actions"><button class="btn btn-primary btn-sm mem-save" type="button" data-mem-save="${esc(path)}">Save</button><button class="btn btn-subtle btn-sm" type="button" data-mem-cancel="${esc(path)}">Cancel</button><span class="mono muted" data-mem-dirty="${esc(path)}">${dirty ? 'unsaved · Cmd/Ctrl+S' : 'Cmd/Ctrl+S to save'}</span></div>`
          : content.trim() ? renderMarkdown(content, { embedCharts: true, sourcePath: path }) : `<div class="mem-empty">${emptyText}</div>`}
      </div>
    </section>`;
}

export async function saveMemoryPath(path, reload) {
  try {
    const content = state.memFiles[path] || '';
    const saved = await postJson('/api/memory/file', { path, content, expected_revision: state.memRevision[path] }, 'PUT');
    state.memRevision[path] = saved.revision;
    state.memSaved[path] = content;
    state.memEditing.delete(path);
    showToast(`Saved ${path}`);
    reload();
  } catch (err) { showToast(err.message, true); }
}

export function wireMemBlocks(root, rerender, reload) {
  wireCopyAndCharts(root);
  for (const b of root.querySelectorAll('[data-mem-edit]')) {
    b.addEventListener('click', () => {
      const path = b.dataset.memEdit;
      state.memSaved[path] = state.memFiles[path] ?? state.memSaved[path] ?? '';
      state.memEditing.add(path);
      rerender();
      root.querySelector(`[data-mem-text="${CSS.escape(path)}"]`)?.focus();
    });
  }
  for (const t of root.querySelectorAll('[data-mem-text]')) {
    t.addEventListener('input', () => {
      const path = t.dataset.memText;
      state.memFiles[path] = t.value;
      const hint = root.querySelector(`[data-mem-dirty="${CSS.escape(path)}"]`);
      if (hint) hint.textContent = t.value !== (state.memSaved[path] || '') ? 'unsaved · Cmd/Ctrl+S' : 'Cmd/Ctrl+S to save';
    });
  }
  for (const b of root.querySelectorAll('[data-mem-cancel]')) {
    b.addEventListener('click', () => {
      const path = b.dataset.memCancel;
      const isDirty = (state.memFiles[path] || '') !== (state.memSaved[path] || '');
      if (isDirty) {
        const block = b.closest('.mem-block');
        block?.querySelector('.dirty-banner')?.remove();
        const banner = document.createElement('div');
        banner.className = 'dirty-banner';
        banner.style.marginBottom = '10px';
        banner.innerHTML = `<span>Discard unsaved changes to ${esc(path)}?</span><span class="action-row"><button class="btn btn-subtle btn-sm" type="button" data-keep>Keep editing</button><button class="btn btn-danger btn-sm" type="button" data-discard>Discard</button></span>`;
        banner.querySelector('[data-keep]').addEventListener('click', () => { banner.remove(); block.querySelector('[data-mem-text]')?.focus(); });
        banner.querySelector('[data-discard]').addEventListener('click', () => {
          state.memFiles[path] = state.memSaved[path] || '';
          state.memEditing.delete(path);
          reload();
        });
        block?.querySelector('.panel-body')?.prepend(banner);
        return;
      }
      state.memEditing.delete(path);
      reload();
    });
  }
  for (const b of root.querySelectorAll('[data-mem-save]')) {
    b.addEventListener('click', () => saveMemoryPath(b.dataset.memSave, reload));
  }
}

export function renderMemoryPanel(a, charts) {
  const body = $('panelBody');
  body.innerHTML = `
    ${memBlockHtml(a.notes_path, 'Notes', `No notes yet. ${esc(a.name)} writes here with <code class="cmd-chip" style="padding:1px 5px">fleet memory append --agent</code>, and every new session reads them.`)}
    ${charts.length ? `<div class="charts-stack" id="agentCharts">${charts.map(renderMetricCardHtml).join('')}</div>` : ''}
    <a class="shared-link" href="#/memory">Every session also reads shared memory: what fleet knows about you and the daily logs.<span aria-hidden="true">Open Memory</span></a>`;
  wireMemBlocks(body, () => renderMemoryPanel(a, charts), loadMemoryPanel);
}


export async function loadMemoryPage() {
  try {
    const files = await api('/api/memory');
    const paths = new Set(files.map((f) => f.path));
    for (const p of ['MEMORY.md', todayLogPath()]) if (!paths.has(p)) files.push({ path: p, bytes: 0, updated_at: null });
    memState.files = files;
    renderMemoryIndex();
    await loadMemoryDoc();
  } catch (err) {
    $('memDoc').innerHTML = `<div class="error-box" role="alert"><strong>Could not load memory.</strong> <span class="muted">${esc(err.message)}</span></div>`;
  }
}

export function renderMemoryIndex() {
  const idx = $('memIndex');
  if (memState.hits) {
    idx.innerHTML = memState.hits.length
      ? `<div><div class="mem-group-title">${memState.hits.length} ${plural(memState.hits.length, 'match', 'matches')}</div>${memState.hits.map((h) => `<a class="mem-hit" href="#/memory/${enc(h.path)}"><span class="mem-path">${esc(h.path)}</span><span class="mem-hit-snippet">${esc(String(h.snippet).replace(/<\/?(b|mark)>/g, ''))}</span></a>`).join('')}</div>`
      : `<div class="mem-empty">Nothing in memory mentions “${esc(memState.query)}”.</div>`;
    return;
  }
  const groups = new Map();
  for (const f of memState.files) {
    const meta = memFileLabel(f.path);
    if (!groups.has(meta.group)) groups.set(meta.group, { order: meta.order, items: [] });
    groups.get(meta.group).items.push({ ...f, ...meta });
  }
  idx.innerHTML = [...groups.entries()].sort((a, b) => a[1].order - b[1].order).map(([name, g]) => {
    const items = g.items.sort((a, b) => (name === 'Daily logs' ? b.path.localeCompare(a.path) : a.label.localeCompare(b.label)));
    return `<div><div class="mem-group-title">${esc(name)}</div><ul class="mem-list">${items.map((f) => `
      <li><a class="mem-item" href="#/memory/${enc(f.path)}" aria-current="${f.path === memState.selected}">
        <span>${esc(f.label)}</span><span class="mem-item-meta">${f.bytes ? esc(f.bytes >= 1024 ? `${Math.round(f.bytes / 1024)}k` : `${f.bytes}b`) : 'empty'}</span></a></li>`).join('')}</ul></div>`;
  }).join('');
}

export async function loadMemoryDoc() {
  const path = memState.selected;
  if (!state.memEditing.has(path)) {
    const content = await readMemory(path);
    state.memSaved[path] = content;
    state.memFiles[path] = content;
  }
  if (state.view !== 'memory' || memState.selected !== path) return;
  renderMemoryDoc();
}

export function renderMemoryDoc() {
  const path = memState.selected;
  const meta = memFileLabel(path);
  const empty = {
    'About you': 'Nothing yet. Standing facts and preferences about you land here, and every session reads them.',
    'Daily logs': 'Nothing logged on this day.',
    'Agent notes': 'No notes yet.',
    'Charts': 'No metric points recorded yet.',
  }[meta.group] || 'Empty.';
  const link = meta.agent ? `<a class="btn btn-subtle btn-sm" href="#/agents/${enc(meta.agent)}">Open ${esc(meta.agent)}</a>` : '';
  const title = meta.group === 'Daily logs' ? `Daily log · ${meta.label}` : meta.group === 'Agent notes' ? `${meta.label} notes` : meta.label;
  const doc = $('memDoc');
  preserveFocus(() => {
    doc.innerHTML = memBlockHtml(path, title, empty, { link });
    wireMemBlocks(doc, renderMemoryDoc, () => { loadMemoryPage(); });
  });
}

$('memSearch').addEventListener('input', () => {
  clearTimeout(memState.searchTimer);
  memState.searchTimer = setTimeout(async () => {
    const q = $('memSearch').value.trim();
    memState.query = q;
    memState.hits = q ? await api(`/api/memory/search?q=${enc(q)}&limit=30`).catch(() => []) : null;
    if (memState.query === q) renderMemoryIndex();
  }, 180);
});
