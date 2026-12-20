import { api, postJson } from '../api.js';
import { scheduleRefresh } from '../app.js';
import { renderMarkdown, wireCopyAndCharts } from '../markdown.js';
import {
  $, enc, esc, fmtCost, fmtDur, fmtWhen, plural, preserveFocus, relTime,
  shortId, showToast, state,
} from '../state.js';
import { reviewLine, wireOps, threadHistory } from './ops.js';
import { resolveItem } from './activity.js';
import { openRawModal } from './panels.js';
import { agentGlyph, gateHtml, wireGates } from './roster.js';

const CLOSED = new Set(['verified', 'dismissed']);
const SLUG_RE = /^[a-z0-9]+(?:[-_][a-z0-9]+)+$/;
const CHEVRON_SVG = '<svg class="chevron-svg" width="14" height="14" viewBox="0 0 16 16" fill="none" stroke="currentColor" stroke-width="1.7" aria-hidden="true"><path d="M6 4l4 4-4 4"/></svg>';

let attentionOpen = false;

export function threadRefLabel(t) {
  return t.key ? `${t.agent_id}:${t.key}` : shortId(t.id);
}

export function displayThreadTitle(t) {
  const raw = (t?.title || '').trim();
  if (!raw) return threadRefLabel(t);
  const isSlug = (t.key && raw === t.key) || SLUG_RE.test(raw);
  if (!isSlug) return raw;
  const spaced = raw.replaceAll(/[-_]+/g, ' ').trim();
  return spaced.charAt(0).toUpperCase() + spaced.slice(1);
}

function previewText(raw) {
  if (!raw) return '';
  return raw
    .replaceAll(/\[([^\]]+)\]\([^)]+\)/g, '$1')
    .replaceAll(/`([^`]+)`/g, '$1')
    .replaceAll(/\*\*([^*]+)\*\*/g, '$1')
    .replaceAll(/__([^_]+)__/g, '$1')
    .replaceAll(/(^|\s)[#>-]+\s+/g, '$1')
    .replaceAll(/\s+/g, ' ')
    .trim()
    .slice(0, 360);
}

function needsOpsDecision(t) {
  const a = t.review;
  return a && (a.action === 'escalate' || a.action === 'recommend-dismiss' || a.result === 'unconfirmed' || a.result.startsWith('failed'));
}

function matchesThreadFilter(t, filter) {
  if (filter === 'all') return true;
  if (filter === 'open') return !CLOSED.has(t.disposition);
  if (filter === 'reviewed') return Boolean(t.review);
  if (filter === 'needs') return Boolean(t.needs_you || needsOpsDecision(t));
  if (filter === 'blocked') return t.disposition === 'blocked' || Boolean(t.last_failed);
  if (filter === 'delivered') return t.disposition === 'delivered';
  return true;
}

function threadSortRank(t) {
  if (t.needs_you || needsOpsDecision(t)) return 0;
  if (t.disposition === 'blocked' || t.last_failed) return 1;
  if (t.working) return 2;
  if (t.disposition === 'delivered') return 3;
  if (t.disposition === 'open') return 4;
  return 5;
}

function visibleThreads() {
  const q = state.threadQuery.trim().toLowerCase();
  const agent = state.threadAgent;
  return (state.threads || [])
    .slice()
    .sort((a, b) => {
      const d = threadSortRank(a) - threadSortRank(b);
      if (d) return d;
      return String(b.updated_at || '').localeCompare(String(a.updated_at || ''));
    })
    .filter((t) => {
      if (agent && t.agent_id !== agent) return false;
      if (!matchesThreadFilter(t, state.threadFilter)) return false;
      if (!q) return true;
      const hay = `${t.title} ${displayThreadTitle(t)} ${t.agent_id} ${t.key || ''} ${t.id} ${t.latest_post_body || ''}`.toLowerCase();
      return hay.includes(q);
    });
}

function threadsAnnouncement() {
  const pending = (state.pending || []).length + state.threads.filter(needsOpsDecision).length;
  const open = (state.threads || []).filter((t) => !CLOSED.has(t.disposition));
  const working = open.filter((t) => t.working).length;
  const blocked = open.filter((t) => t.disposition === 'blocked' || t.last_failed).length;
  const delivered = open.filter((t) => t.disposition === 'delivered').length;

  if (pending > 0) {
    return {
      tone: 'needs',
      text: `${pending} ${plural(pending, 'decision', 'decisions')} waiting`,
      detail: open.length ? `${open.length} open` : '',
    };
  }
  if (working > 0) {
    return {
      tone: 'working',
      text: `${working} ${plural(working, 'thread', 'threads')} running`,
      detail: `${open.length} open`,
    };
  }
  if (blocked > 0) {
    return {
      tone: 'failed',
      text: `${blocked} blocked`,
      detail: `${open.length} open`,
    };
  }
  if (delivered > 0) {
    return {
      tone: 'ok',
      text: `${delivered} ready to verify`,
      detail: `${open.length} open`,
    };
  }
  if (open.length > 0) {
    return {
      tone: 'ok',
      text: `${open.length} open ${plural(open.length, 'thread', 'threads')}`,
      detail: 'Nothing blocked',
    };
  }
  return { tone: 'ok', text: 'All clear. Nothing needs you.', detail: '' };
}

function renderThreadsAnnouncement() {
  const a = threadsAnnouncement();
  const sem = $('threadsAnnounceSem');
  if (sem?.parentElement) sem.parentElement.className = `board-announce st-${a.tone}`;
  const text = $('threadsAnnounceText');
  if (text) {
    text.textContent = a.text;
    text.classList.toggle('is-alert', a.tone === 'needs' || a.tone === 'failed');
  }
  const detail = $('threadsAnnounceDetail');
  if (detail) detail.textContent = a.detail;
}

function renderThreadsGates() {
  const stack = $('threadsGateStack');
  if (!stack) return;
  preserveFocus(() => {
    stack.innerHTML = state.pending.map((m) => gateHtml(m, { showAgent: true })).join('');
    wireGates(stack);
  });
}

function collectMonitorAlerts() {
  const alerts = [];
  const coveredAgents = new Set();
  const monitorItems = (state.work || []).filter(
    (w) => (w.kind === 'coverage' && w.state !== 'healthy') || w.kind === 'outcome',
  );
  for (const item of monitorItems) {
    coveredAgents.add(item.agent);
    alerts.push({
      kind: item.kind,
      label: item.kind === 'outcome' ? `${item.agent} run` : `${item.agent} · ${item.key}`,
      state: item.state.replaceAll('_', ' '),
      detail: item.detail,
      href: item.kind === 'outcome' ? `#/runs/${enc(item.session)}` : `#/agents/${enc(item.agent)}`,
      action: item.kind === 'coverage' ? 'Retire' : 'Acknowledge',
      item,
    });
  }
  for (const a of state.agents || []) {
    if (coveredAgents.has(a.name)) continue;
    const failed = a.last_session_status === 'failed' || a.last_session_status === 'timed_out' || a.circuit_open;
    if (failed) {
      alerts.push({
        kind: 'agent',
        label: a.name,
        state: a.circuit_open ? 'circuit open' : 'failed',
        detail: a.last_session_error || 'Last monitor run failed',
        href: `#/agents/${enc(a.name)}`,
      });
    }
  }
  return alerts;
}

function renderAttentionStrip() {
  const strip = $('attentionStrip');
  const alerts = collectMonitorAlerts();
  const dot = $('crumbMonitorAlert');
  if (dot) {
    dot.classList.toggle('hidden', alerts.length === 0);
    dot.setAttribute('title', `${alerts.length} monitor ${plural(alerts.length, 'alert', 'alerts')}`);
  }
  if (!strip) return;
  strip.classList.toggle('hidden', alerts.length === 0);
  if (!alerts.length) {
    strip.innerHTML = '';
    attentionOpen = false;
    return;
  }

  const lead = alerts.slice(0, 2).map((al) => al.label).join(', ');
  const rest = alerts.length > 2 ? ` +${alerts.length - 2} more` : '';
  const summaryMeta = `${lead}${rest}`;

  strip.innerHTML = `
    <details class="attention-bar"${attentionOpen ? ' open' : ''}>
      <summary class="attention-summary">
        <span class="attention-summary-left">
          <span class="status-cell st-failed"><span class="sem"></span>${alerts.length} monitor ${plural(alerts.length, 'alert', 'alerts')}</span>
          <span class="attention-summary-preview">${esc(summaryMeta)}</span>
        </span>
        <span class="attention-summary-right">
          <a class="attention-open-link" href="#/monitors">Monitors</a>
          ${CHEVRON_SVG}
        </span>
      </summary>
      <div class="attention-list">
        ${alerts.map((al, idx) => `
          <div class="attention-row">
            <span class="status-cell st-failed"><span class="sem"></span>${esc(al.state)}</span>
            <a class="attention-link" href="${al.href}"><strong>${esc(al.label)}</strong></a>
            <span class="attention-detail">${esc(al.detail)}</span>
            ${al.action ? `<button type="button" class="btn btn-subtle btn-sm" data-attn="${idx}">${esc(al.action)}</button>` : ''}
          </div>`).join('')}
      </div>
    </details>`;

  const det = strip.querySelector('details.attention-bar');
  det?.addEventListener('toggle', () => {
    attentionOpen = det.open;
  });
  strip.onclick = (event) => {
    if (event.target.closest('a.attention-open-link')) {
      event.stopPropagation();
      return;
    }
    const btn = event.target.closest('button[data-attn]');
    if (!btn) return;
    const entry = alerts[Number(btn.dataset.attn)];
    if (entry?.item) resolveItem(entry.item, entry.action);
  };
}

function threadRowStatus(t, { showOpen = false } = {}) {
  const badges = [];
  if (t.needs_you) {
    const label = t.pending_approvals > 0 ? 'Approval needed' : 'Needs you';
    badges.push(`<span class="status-cell st-needs"><span class="sem"></span>${label}</span>`);
  }
  if (t.working) {
    badges.push('<span class="status-cell st-working"><span class="sem"></span>Working</span>');
  }
  if (t.last_failed && !t.working && t.disposition !== 'blocked') {
    badges.push('<span class="status-cell st-failed"><span class="sem"></span>Failed</span>');
  }
  if (t.disposition === 'blocked') {
    badges.push('<span class="status-cell st-failed"><span class="sem"></span>Blocked</span>');
  } else if (t.disposition === 'delivered') {
    badges.push('<span class="status-cell st-ok"><span class="sem"></span>Delivered</span>');
  } else if (t.disposition === 'verified') {
    badges.push('<span class="status-cell st-ok"><span class="sem"></span>Verified</span>');
  } else if (t.disposition === 'dismissed') {
    badges.push('<span class="status-cell st-paused"><span class="sem"></span>Dismissed</span>');
  } else if (showOpen && !badges.length) {
    badges.push('<span class="status-cell st-new"><span class="sem"></span>Open</span>');
  }
  return badges.join('');
}

function syncAgentSelects() {
  const agents = [...(state.agents || [])].sort((a, b) => a.name.localeCompare(b.name));
  const filterSel = $('threadAgentFilter');
  if (filterSel) {
    const cur = state.threadAgent;
    filterSel.innerHTML = `<option value="">All agents</option>${agents.map((a) => `<option value="${esc(a.name)}">${esc(a.name)}</option>`).join('')}`;
    filterSel.value = cur;
  }
  const newSel = $('ntAgent');
  if (newSel) {
    const prev = newSel.value;
    newSel.innerHTML = agents.map((a) => `<option value="${esc(a.name)}">${esc(a.name)}</option>`).join('');
    if (prev && agents.some((a) => a.name === prev)) newSel.value = prev;
    syncNewThreadModeVisibility();
  }
}

function syncNewThreadModeVisibility() {
  const sel = $('ntAgent');
  const seg = $('ntMode');
  if (!sel || !seg) return;
  const agent = state.agents.find((a) => a.name === sel.value);
  seg.classList.toggle('hidden', !agent?.repo_path);
}

function renderThreadRow(t) {
  const plateClass = t.needs_you ? 'is-needs' : t.working ? 'is-working' : '';
  const ref = threadRefLabel(t);
  const title = displayThreadTitle(t);
  const cleanPreview = previewText(t.latest_post_body);
  const dupTitle = cleanPreview && cleanPreview.toLowerCase() === title.toLowerCase();
  const previewHtml = !cleanPreview
    ? '<span class="thread-preview muted">No posts yet</span>'
    : dupTitle
      ? ''
      : `<span class="thread-preview">${esc(cleanPreview)}</span>`;
  const statusHtml = threadRowStatus(t);
  const rowClass = `thread-row${t.needs_you ? ' is-needs' : ''}${CLOSED.has(t.disposition) ? ' is-closed' : ''}`;

  return `
    <a class="${rowClass}" href="#/threads/${enc(t.id)}" data-thread="${esc(t.id)}" data-ref="${esc(ref)}">
      <span class="plate ${plateClass}" aria-hidden="true">${agentGlyph(t.agent_id)}</span>
      <span class="thread-main">
        <span class="thread-title-line">
          <strong class="thread-title">${esc(title)}</strong>
          ${t.pr_url ? '<span class="thread-pr mono">PR</span>' : ''}
        </span>
        ${previewHtml}
      </span>
      <span class="thread-meta">
        ${statusHtml ? `<span class="thread-badges">${statusHtml}</span>` : ''}
        <span class="cell-sub">${esc(t.agent_id)} · ${t.post_count} ${plural(t.post_count, 'post', 'posts')} · ${esc(relTime(t.updated_at))}</span>
      </span>
    </a>${reviewLine(t)}`;
}

function groupThreads(list) {
  if (state.threadQuery.trim() || !['open', 'all'].includes(state.threadFilter)) {
    return [{ label: '', items: list }];
  }
  const attention = [];
  const conversations = [];
  const monitorFindings = [];
  const dismiss = [];
  const watching = [];
  const resolved = [];

  for (const t of list) {
    if (CLOSED.has(t.disposition)) {
      resolved.push(t);
    } else if (t.needs_you || t.last_failed || t.review?.action === 'escalate' || t.review?.result.startsWith('failed') || t.review?.result === 'unconfirmed') {
      attention.push(t);
    } else if (t.review?.action === 'recommend-dismiss') {
      dismiss.push(t);
    } else if (t.review) {
      watching.push(t);
    } else if (t.working || t.disposition === 'blocked') {
      attention.push(t);
    } else if (t.opened_by_kind === 'monitor') {
      monitorFindings.push(t);
    } else {
      conversations.push(t);
    }
  }

  const groups = [
    { label: 'Needs attention', items: attention },
    { label: 'Recommended dismissals', items: dismiss },
    { label: 'Conversations', items: conversations },
    { label: 'Monitor findings', items: monitorFindings },
    { label: 'Watching and delegated', items: watching, quiet: true },
    { label: 'Resolved', items: resolved },
  ].filter((g) => g.items.length > 0);

  if (groups.length <= 1 && !list.some((t) => t.review)) return [{ label: '', items: list }];
  return groups;
}

export function renderThreadsView() {
  syncAgentSelects();
  renderThreadsAnnouncement();
  renderThreadsGates();
  renderAttentionStrip();

  const filters = $('threadFilters');
  const all = state.threads || [];
  if (filters) {
    for (const btn of filters.children) {
      const f = btn.dataset.filter;
      btn.setAttribute('aria-pressed', String(state.threadFilter === f));
      const scoped = state.threadAgent ? all.filter((t) => t.agent_id === state.threadAgent) : all;
      btn.querySelector('span').textContent = String(scoped.filter((t) => matchesThreadFilter(t, f)).length);
    }
  }

  const wrap = $('threadsWrap');
  if (!wrap) return;
  const list = visibleThreads();
  if (!list.length) {
    const emptyMsg = all.length
      ? 'No threads match the current filter.'
      : 'No open threads yet. Start a thread here, message a workspace agent, or let a monitor report a finding.';
    wrap.innerHTML = `
      <div class="roster"><div class="empty-box">
        <h2>${all.length ? 'No matching threads' : 'Quiet board'}</h2>
        <p>${esc(emptyMsg)}</p>
        <span class="cmd-chip">fleet thread start my-app "Investigate failing check"</span>
      </div></div>`;
    return;
  }

  const groups = groupThreads(list);
  const groupsHtml = groups.map((g) => `
    <div class="thread-group">
      ${g.quiet ? `<details ${wrap.querySelector('details')?.open ? 'open' : ''}><summary>${g.label} · ${g.items.length}</summary>` : ''}
      ${g.label && !g.quiet ? `<div class="thread-group-head"><span>${esc(g.label)}</span><span class="thread-group-count">${g.items.length}</span></div>` : ''}
      <div class="threads-list" aria-label="${esc(g.label || 'Threads')}">
        ${g.items.map(renderThreadRow).join('')}
      </div>${g.quiet ? '</details>' : ''}
    </div>`).join('');

  wireOps(wrap, list.map((t) => t.review));
  wrap.innerHTML = `
    ${groupsHtml}
    <div class="board-end">
      <span class="board-end-left">${list.length} ${plural(list.length, 'thread', 'threads')}</span>
      <span><a href="#/monitors">Open Monitors</a></span>
    </div>`;
}

export async function refreshThreads() {
  const list = await api('/api/threads?all=true&limit=200').catch(() => null);
  if (list) state.threads = list;
  const openCount = (state.threads || []).filter((t) => !CLOSED.has(t.disposition)).length;
  const badge = $('crumbThreadCount');
  if (badge) {
    badge.textContent = String(openCount);
    badge.setAttribute('title', `${openCount} open ${plural(openCount, 'thread', 'threads')}`);
  }
  if (state.view === 'threads') renderThreadsView();
}

// ---------- Single Thread Detail ----------
export async function openThread(ref) {
  state.threadRef = ref;
  state.threadDetail = null;
  $('threadOps').replaceChildren();
  state.threadOpenTraces.clear();
  const crumb = $('crumbAgent');
  if (crumb) {
    crumb.textContent = shortId(ref);
    crumb.href = `#/threads/${enc(ref)}`;
  }
  await refreshActiveThread();
}

export async function refreshActiveThread() {
  if (!state.threadRef) return;
  const token = ++state.threadLoadToken;
  try {
    const detail = await api(`/api/threads/${enc(state.threadRef)}`);
    if (token !== state.threadLoadToken) return;
    state.threadDetail = detail;
    threadHistory(detail.thread.id);
    const crumb = $('crumbAgent');
    if (crumb) {
      crumb.textContent = displayThreadTitle(detail.thread);
      crumb.href = `#/threads/${enc(detail.thread.id)}`;
    }
    renderThreadDetail();
  } catch (err) {
    if (token !== state.threadLoadToken) return;
    $('threadHead').innerHTML = `<div class="error-box" role="alert"><strong>Could not load thread.</strong> <span class="muted">${esc(err.message)}</span></div>`;
    $('threadPosts').innerHTML = '';
  }
}

function renderTraceEvents(events) {
  if (!events) return '<p class="muted">Loading run trace…</p>';
  if (!events.length) return '<p class="muted">No trace events recorded.</p>';
  return events.map((ev) => {
    const label = esc(ev.kind.replaceAll('_', ' '));
    const text = esc((ev.text || '').slice(0, 400));
    return `<div class="trace-ev"><span class="trace-kind mono">${label}</span><span class="trace-text">${text}</span></div>`;
  }).join('');
}

function renderRunTrace(sess) {
  if (!sess) return '';
  const isOpen = state.threadOpenTraces.has(sess.id);
  const meta = [
    sess.handoff_mode ? `Handoff · ${sess.handoff_mode}` : sess.routine_id ? `Routine · ${sess.routine_id}` : sess.trigger,
    sess.status,
    sess.duration_ms != null ? fmtDur(sess.duration_ms) : '',
    sess.turns ? `${sess.turns} ${plural(sess.turns, 'turn', 'turns')}` : '',
    sess.cost_usd != null ? fmtCost(sess.cost_usd) : '',
  ].filter(Boolean).join(' · ');
  const loaded = state.threadSessionEvents.get(sess.id);
  return `
    <details class="run-trace" data-trace-session="${esc(sess.id)}" ${isOpen ? 'open' : ''}>
      <summary>
        ${CHEVRON_SVG}
        <span class="mono">Run ${esc(shortId(sess.id))}</span>
        <span class="muted">${esc(meta)}</span>
        <button type="button" class="btn btn-subtle btn-sm trace-raw-btn" data-raw-run="${esc(sess.id)}">Raw log</button>
      </summary>
      <div class="trace-body" data-trace-body="${esc(sess.id)}">${isOpen ? renderTraceEvents(loaded) : ''}</div>
    </details>`;
}

export function renderThreadDetail() {
  const detail = state.threadDetail;
  if (!detail) return;
  const t = detail.thread;
  const agent = state.agents.find((a) => a.name === t.agent_id);
  const closed = CLOSED.has(t.disposition);

  $('threadHead').innerHTML = `
    <div class="thread-head-top">
      <div class="thread-head-id">
        <span class="plate plate-lg ${t.needs_you ? 'is-needs' : t.working ? 'is-working' : ''}" aria-hidden="true">${agentGlyph(t.agent_id)}</span>
        <div style="min-width:0">
          <h1>${esc(displayThreadTitle(t))}</h1>
          <div class="thread-subline">
            <a class="thread-agent-link" href="#/agents/${enc(t.agent_id)}">${esc(t.agent_id)}</a>
            <span aria-hidden="true">·</span>
            <code class="thread-key-inline">${esc(threadRefLabel(t))}</code>
            <span aria-hidden="true">·</span>
            ${threadRowStatus(t, { showOpen: true })}
          </div>
        </div>
      </div>
      <div class="thread-head-actions">
        ${closed ? '' : `
          <button type="button" class="btn btn-subtle" id="btnVerifyThread">Verify</button>
          <button type="button" class="btn btn-subtle" id="btnDismissThread">Dismiss</button>
        `}
      </div>
    </div>`;

  $('btnVerifyThread')?.addEventListener('click', () => openResolveThreadDialog(t, 'verified', 'Verify'));
  $('btnDismissThread')?.addEventListener('click', () => openResolveThreadDialog(t, 'dismissed', 'Dismiss'));

  // Pending decisions / approvals always visible above posts and outside collapsed traces.
  const gatesEl = $('threadGates');
  preserveFocus(() => {
    gatesEl.innerHTML = (detail.pending_questions || []).map((q) => gateHtml(q, { showAgent: false })).join('');
    wireGates(gatesEl);
  });

  // Artifacts strip.
  const artsEl = $('threadArtifacts');
  const arts = detail.artifacts || [];
  artsEl.classList.toggle('hidden', !arts.length);
  artsEl.innerHTML = arts.map((a) => {
    const isHttp = /^https?:\/\//i.test(a.location);
    const label = `${esc(a.kind)}: ${esc(a.label)}`;
    return isHttp
      ? `<a class="artifact-chip" href="${esc(a.location)}" target="_blank" rel="noopener noreferrer">${label}</a>`
      : `<span class="artifact-chip mono">${label} · ${esc(a.location)}</span>`;
  }).join('');

  // Map sessions by id so we attach execution traces to their posts and show active runs.
  const sessionMap = new Map((detail.sessions || []).map((s) => [s.id, s]));
  const renderedSessionIds = new Set();

  let prevDisp = '';
  const postsHtml = (detail.posts || []).map((p) => {
    const authorLabel = p.author_kind === 'operator' ? 'You'
      : p.author_kind === 'monitor' ? `${p.author_id} (monitor)`
      : p.author_kind === 'system' ? 'System'
      : p.author_id;
    let traceHtml = '';
    if (p.session_id && !renderedSessionIds.has(p.session_id)) {
      renderedSessionIds.add(p.session_id);
      traceHtml = renderRunTrace(sessionMap.get(p.session_id));
    }
    const showKindTag = ['resolution', 'artifact', 'decision', 'system'].includes(p.kind);
    const dispChanged = Boolean(p.disposition && (p.disposition !== prevDisp || p.kind === 'resolution'));
    if (p.disposition) prevDisp = p.disposition;
    const dispTone = p.disposition === 'blocked' ? 'st-failed'
      : p.disposition === 'delivered' || p.disposition === 'verified' ? 'st-ok'
      : p.disposition === 'dismissed' ? 'st-paused' : 'st-new';
    return `
      <article class="thread-post author-${esc(p.author_kind)} kind-${esc(p.kind)}" data-post="${p.id}">
        <header class="thread-post-head">
          <strong>${esc(authorLabel)}</strong>
          ${showKindTag ? `<span class="post-kind-tag">${esc(p.kind)}</span>` : ''}
          ${dispChanged ? `<span class="post-disp-tag ${dispTone}">${esc(p.disposition)}</span>` : ''}
          <span class="cell-sub thread-post-time" title="${esc(p.created_at)}">${esc(fmtWhen(p.created_at))}</span>
        </header>
        <div class="thread-post-body">${renderMarkdown(p.body)}</div>
        ${traceHtml}
      </article>`;
  }).join('');

  // Show any live/executing or unattached sessions at the bottom.
  const orphanRuns = (detail.sessions || [])
    .filter((s) => !renderedSessionIds.has(s.id))
    .map((s) => {
      const active = ['queued', 'preparing', 'running', 'parking', 'finalizing'].includes(s.status);
      return `
        <div class="thread-live-run${active ? ' is-working' : ''}">
          ${active ? '<span class="status-cell st-working"><span class="sem"></span>Working</span>' : ''}
          ${renderRunTrace(s)}
        </div>`;
    }).join('');

  const postsEl = $('threadPosts');
  postsEl.innerHTML = (postsHtml || '<div class="empty-box"><p>No posts on this thread yet.</p></div>') + orphanRuns;
  wireCopyAndCharts(postsEl);
  wireThreadTraces(postsEl);

  // Composer mode, placeholder & approval gate guard.
  const hasApproval = t.pending_approvals > 0;
  $('threadApprovalWarn').classList.toggle('hidden', !hasApproval);
  $('threadReplyMode').classList.toggle('hidden', !agent?.repo_path);
  const replyInput = $('threadReplyInput');
  if (replyInput) replyInput.placeholder = `Reply to ${t.agent_id}…`;
}

function wireThreadTraces(root) {
  root.querySelectorAll('button[data-raw-run]').forEach((btn) => {
    btn.addEventListener('click', (e) => {
      e.preventDefault();
      e.stopPropagation();
      openRawModal(btn.dataset.rawRun, btn);
    });
  });
  root.querySelectorAll('details.run-trace').forEach((det) => {
    det.addEventListener('toggle', async () => {
      const sid = det.dataset.traceSession;
      if (det.open) {
        state.threadOpenTraces.add(sid);
        if (!state.threadSessionEvents.has(sid)) {
          const body = det.querySelector(`[data-trace-body="${CSS.escape(sid)}"]`);
          if (body) body.innerHTML = '<p class="muted">Loading run trace…</p>';
          try {
            const data = await api(`/api/sessions/${enc(sid)}`);
            state.threadSessionEvents.set(sid, data.events || []);
            if (body) body.innerHTML = renderTraceEvents(data.events || []);
          } catch (err) {
            if (body) body.innerHTML = `<p class="muted">${esc(err.message)}</p>`;
          }
        }
      } else {
        state.threadOpenTraces.delete(sid);
      }
    });
  });
}

function openResolveThreadDialog(thread, disposition, actionLabel) {
  const dialog = $('resolveDialog');
  const form = dialog.querySelector('form');
  const submit = form.querySelector('[type=submit]');
  const error = form.querySelector('[role=alert]');
  $('resolveTitle').textContent = `${actionLabel} ${displayThreadTitle(thread)}`;
  $('resolveEvidence').textContent = threadRefLabel(thread);
  error.textContent = '';
  submit.textContent = actionLabel;
  form.reset();
  form.querySelector('[type=button]').onclick = () => dialog.close();
  form.onsubmit = async (event) => {
    event.preventDefault();
    submit.disabled = true;
    try {
      await postJson(`/api/threads/${enc(thread.id)}/resolve`, {
        disposition,
        reason: $('resolveReason').value.trim(),
        revision: thread.revision,
      });
      dialog.close();
      showToast(`Thread marked ${disposition}`);
      await refreshThreads();
      await refreshActiveThread();
    } catch (err) {
      error.textContent = err.message;
    } finally {
      submit.disabled = false;
    }
  };
  dialog.showModal();
  $('resolveReason').focus();
}

// ---------- Event Listeners ----------
$('threadFilters')?.addEventListener('click', (e) => {
  const btn = e.target.closest('button[data-filter]');
  if (!btn) return;
  state.threadFilter = btn.dataset.filter;
  renderThreadsView();
});

$('threadAgentFilter')?.addEventListener('change', (e) => {
  state.threadAgent = e.target.value;
  renderThreadsView();
});

$('threadSearch')?.addEventListener('input', (e) => {
  state.threadQuery = e.target.value;
  renderThreadsView();
});

export function toggleNewThread(show) {
  const form = $('newThreadForm');
  const open = show ?? form.classList.contains('hidden');
  if (open && state.view !== 'threads') location.hash = '#/';
  form.classList.toggle('hidden', !open);
  if (open) {
    syncAgentSelects();
    $('ntBody').focus();
  }
}

$('btnNewThread')?.addEventListener('click', () => toggleNewThread());
$('btnCancelThread')?.addEventListener('click', () => toggleNewThread(false));
$('ntAgent')?.addEventListener('change', syncNewThreadModeVisibility);
$('ntMode')?.addEventListener('click', (e) => {
  const btn = e.target.closest('button[data-mode]');
  if (!btn) return;
  state.threadNewMode = btn.dataset.mode;
  for (const b of $('ntMode').querySelectorAll('button')) {
    b.setAttribute('aria-pressed', String(b === btn));
  }
});

$('newThreadForm')?.addEventListener('submit', async (e) => {
  e.preventDefault();
  const agentId = $('ntAgent').value;
  const body = $('ntBody').value.trim();
  const key = $('ntKey').value.trim();
  const title = $('ntTitle').value.trim();
  const errEl = $('ntErr');
  if (!agentId) { errEl.textContent = 'Select an agent.'; return; }
  if (!body) { errEl.textContent = 'Write a message to start the thread.'; return; }
  errEl.textContent = '';
  const btn = $('btnCreateThread');
  btn.disabled = true;
  try {
    const agent = state.agents.find((a) => a.name === agentId);
    const payload = {
      agent_id: agentId,
      body,
      ...(key ? { key } : {}),
      ...(title ? { title } : {}),
      ...(agent?.repo_path ? { mode: state.threadNewMode } : {}),
    };
    const resp = await postJson('/api/threads', payload);
    $('ntKey').value = '';
    $('ntTitle').value = '';
    $('ntBody').value = '';
    toggleNewThread(false);
    await refreshThreads();
    location.hash = `#/threads/${enc(resp.thread.id)}`;
  } catch (err) {
    errEl.textContent = err.message;
  } finally {
    btn.disabled = false;
  }
});

$('threadReplyMode')?.addEventListener('click', (e) => {
  const btn = e.target.closest('button[data-mode]');
  if (!btn) return;
  state.threadReplyMode = btn.dataset.mode;
  for (const b of $('threadReplyMode').querySelectorAll('button')) {
    b.setAttribute('aria-pressed', String(b === btn));
  }
});

async function submitThreadReply() {
  const detail = state.threadDetail;
  if (!detail) return;
  const inp = $('threadReplyInput');
  const body = inp.value.trim();
  if (!body) return;
  const btn = $('btnThreadReply');
  btn.disabled = true;
  try {
    const agent = state.agents.find((a) => a.name === detail.thread.agent_id);
    const payload = {
      body,
      ...(agent?.repo_path ? { mode: state.threadReplyMode } : {}),
    };
    await postJson(`/api/threads/${enc(detail.thread.id)}/replies`, payload);
    inp.value = '';
    scheduleRefresh(0);
    await refreshActiveThread();
  } catch (err) {
    showToast(err.message, true);
  } finally {
    btn.disabled = false;
  }
}

$('threadReplyForm')?.addEventListener('submit', (e) => {
  e.preventDefault();
  submitThreadReply();
});
$('threadReplyInput')?.addEventListener('keydown', (e) => {
  if (e.key === 'Enter' && !e.shiftKey) {
    e.preventDefault();
    submitThreadReply();
  }
});
