import { api, postJson } from '../api.js';
import { $, enc, esc, fmtWhen, showToast, state } from '../state.js';
import { refreshActiveThread, refreshThreads } from './threads.js';
import { recommendsClosing } from './triage.js';

const labels = new Map([
  ['escalate', 'Escalated to you'], ['recommend-dismiss', 'Dismissal recommended'], ['recommend-verify', 'Verification recommended'],
  ['watching', 'Watching'], ['dispatch', 'Read-only follow-up'],
  ['dismiss', 'Dismissed by Ops'], ['correct', 'Correction'], ['accept', 'Recommendation accepted'],
  ['pause', 'Pause'], ['unpause', 'Resume'], ['run', 'Run'],
  ['report', 'Report'], ['notify', 'Notification'], ['ask', 'Question'],
  ['messages', 'Message'], ['threads', 'Start thread'], ['replies', 'Thread reply'],
  ['schedules', 'Schedule'], ['cancel-schedule', 'Cancel schedule'],
  ['routines', 'Create routine'], ['delete-routine', 'Delete routine'], ['source', 'Edit routine'],
  ['metrics', 'Measurement'], ['artifacts', 'Artifact'], ['append', 'Append memory'], ['file', 'Write memory'],
]);
const queues = new WeakMap();

function controls(a) {
  if (a.corrected) return '<span class="muted">Corrected</span>';
  if (a.parent) return '';
  return `<button type="button" class="btn btn-subtle" data-correct="${a.id}">Correct Ops</button>`;
}

export function reviewLine(t) {
  const a = t.review;
  if (!a) return '';
  const failed = a.result === 'unconfirmed' || a.result.startsWith('failed');
  return `<div class="ops-line"><div>
    <strong>${esc(failed ? a.result : labels.get(a.action))}</strong> · ${esc(a.reason)}
    ${a.evidence ? `<div class="muted">Evidence: ${esc(a.evidence)}</div>` : ''}
    ${a.held ? `<div class="muted">Left for you: ${esc(a.held)}</div>` : ''}
    ${a.revisit ? `<div class="muted">Revisit when ${esc(a.revisit)}</div>` : ''}
    </div><div class="ops-tools">
    ${!failed && recommendsClosing(a) && !t.working && !t.needs_you ? `<button type="button" class="btn btn-primary" data-accept="${a.id}">${a.action === 'recommend-verify' ? 'Accept as verified' : 'Accept dismissal'}</button>` : ''}
    ${a.action === 'escalate' ? `<a class="btn btn-primary" href="#/threads/${enc(t.id)}">Give direction</a>` : ''}
    ${controls(a)}</div></div>`;
}

function entry(a) {
  const link = a.thread ? `<a href="#/threads/${enc(a.thread)}">${esc(a.target)}</a>` : esc(a.target);
  const details = [['Evidence', a.evidence], ['Left for you', a.held], ['Expected', a.expected], ['Revisit', a.revisit],
    ['Question', a.question], ['Preference', a.preference && `${a.preference} (${a.scope})`],
    ['Session', a.session], ['Follow-up', a.follow_up && `${a.follow_up} · ${a.follow_up_status || 'unknown'}`]].filter(([, value]) => value);
  return `<article class="ops-entry">
    <div class="ops-meta">#${a.id}${a.parent ? ` · on #${a.parent}` : ''} · ${esc(fmtWhen(a.at))} · ${esc(a.actor)} → ${esc(a.agent)}
    ${a.revision ? ` · rev ${a.revision}` : ''}</div>
    <div><strong>${esc(labels.get(a.action) || a.action)}</strong> · ${link}</div>
    <p>${esc(a.reason)}</p>
    ${details.map(([name, value]) => `<div class="muted">${name} · ${esc(value)}</div>`).join('')}
    <div class="ops-tools"><span class="mono">${esc(a.result)}</span>${controls(a)}</div>
  </article>`;
}

async function refresh() {
  await refreshThreads();
  if (state.view === 'thread') await refreshActiveThread();
  if (state.view === 'ops') await loadOps();
}

function correct(a, revision) {
  const dialog = $('correctOps');
  const form = dialog.querySelector('form');
  const submit = form.querySelector('[type=submit]');
  const error = form.querySelector('[role=alert]');
  form.reset();
  error.textContent = '';
  $('originalReason').textContent = `#${a.id} · ${a.reason}`;
  $('redirectFields').hidden = !a.thread;
  form.querySelector('[type=button]').onclick = () => dialog.close();
  form.onsubmit = async (event) => {
    event.preventDefault();
    submit.disabled = true;
    try {
      await postJson(`/api/ops/${a.id}/correct`, {
        reason: $('correction').value.trim(), preference: $('preference').value.trim(),
        scope: $('preferenceScope').value, redirect: $('redirect').value.trim(), revision,
      });
      dialog.close();
      showToast('Correction recorded');
      await refresh();
    } catch (err) {
      error.textContent = err.message;
    } finally {
      submit.disabled = false;
    }
  };
  dialog.showModal();
}

export function wireOps(root, rows) {
  root.onclick = async (event) => {
    const btn = event.target.closest('[data-accept], [data-correct]');
    if (!btn) return;
    btn.disabled = true;
    try {
      if (btn.dataset.accept) {
        await postJson(`/api/ops/${btn.dataset.accept}/accept`);
        await refresh();
        return;
      }
      const a = rows.find((item) => item?.id === Number(btn.dataset.correct));
      const current = a.thread && await api(`/api/threads/${enc(a.thread)}`);
      correct(a, current?.thread.revision || 0);
    } catch (err) {
      showToast(err.message);
    } finally {
      btn.disabled = false;
    }
  };
}

async function loadHistory(root, params, thread, rows = []) {
  const token = Symbol();
  queues.set(root, token);
  params.set('limit', '50');
  if (rows.length) params.set('before', rows.at(-1).id);
  try {
    const page = await api(`/api/ops?${params}`);
    if (queues.get(root) !== token) return;
    const list = rows.concat(page);
    if (!thread) {
      const { agent, action } = $('opsFilters').elements;
      addFilterOptions(agent, page.map((a) => [a.agent, a.agent]));
      addFilterOptions(action, page.map((a) => [a.action, a.action]));
    }
    if (!list.length) {
      root.innerHTML = thread ? '' : '<div class="empty-box">No matching Ops decisions.</div>';
      return;
    }
    const html = list.map(entry).join('') + (page.length === 50 ? '<button class="btn btn-subtle" type="button" data-more>Older decisions</button>' : '');
    const open = root.querySelector('details')?.open;
    root.innerHTML = thread ? `<details ${open ? 'open' : ''}><summary>Ops activity · ${esc(labels.get(list[0].action) || list[0].action)}</summary>${html}</details>` : html;
    wireOps(root, list);
    root.querySelector('[data-more]')?.addEventListener('click', () => loadHistory(root, params, thread, list));
  } catch (err) {
    if (queues.get(root) === token) root.textContent = err.message;
  }
}

function addFilterOptions(select, choices) {
  const known = new Set([...select.options].map((option) => option.value));
  for (const [value, label] of choices) {
    if (!value || known.has(value)) continue;
    select.add(new Option(label, value));
    known.add(value);
  }
}

export function loadOps() {
  const { agent, action } = $('opsFilters').elements;
  addFilterOptions(agent, state.agents.map((a) => [a.name, a.name]));
  addFilterOptions(action, labels);
  return loadHistory($('opsLog'), new URLSearchParams(new FormData($('opsFilters'))), false);
}

export function threadHistory(id) {
  const root = $('threadOps');
  if (root.dataset.thread !== id) root.replaceChildren();
  root.dataset.thread = id;
  return loadHistory(root, new URLSearchParams({ thread: id }), true);
}

$('opsFilters').oninput = loadOps;
$('opsFilters').onreset = () => queueMicrotask(loadOps);
$('opsFilters').onsubmit = (event) => event.preventDefault();
$('reloadOps').onclick = loadOps;
