import {
  state, reducedMotion, $, enc, esc, shortId, plural, fmtClock, fmtDay, isToday, fmtSecs,
  fmtTokens, shortPath, copyText, clearAllDirtyEdits,
  showToast, preserveFocus, wireTwoStep,
} from '../state.js';
import { api, postJson } from '../api.js';
import { renderMarkdown, wireCopyAndCharts, highlightJson } from '../markdown.js';
import { agentGlyph, agentState, agentStatus, nextLine, gateHtml, wireGates, updateTabSignals } from './roster.js';
import { setPanel, renderDetailsPanel, loadMemoryPanel, openRawModal } from './panels.js';
import { showView, scheduleRefresh } from '../app.js';

export function updateComposerHint() {
  const a = state.detail?.agent;
  const hint = $('composerHint');
  if (!a || !hint) return;
  const modeDesc = {
    send: 'Send: do the work & report back',
    ask: 'Ask: read-only Q&A, no edits',
    design: 'Design: align on a plan first, then build',
  }[state.composerMode] || '';
  const isLiveStatus = (st) => ['running', 'queued', 'preparing', 'parking', 'finalizing'].includes(st);
  const liveCount = (state.sessions || []).filter((s) => isLiveStatus(s.session.status)).length;
  const hasRepo = Boolean(a.repo_path);
  const routing = liveCount > 0
    ? `Doesn’t interrupt the current work (${liveCount} active)`
    : (hasRepo ? modeDesc : 'Enter to send · Shift+Enter for new line');
  hint.textContent = hasRepo && liveCount > 0
    ? `${modeDesc} · starts a new handoff`
    : routing;
}

$('directory').addEventListener('beforetoggle', (event) => {
  if (event.newState !== 'open') return;
  const { left, bottom } = $('agentName').getBoundingClientRect();
  const menu = $('directory');
  menu.style.left = `${Math.min(left, innerWidth - Math.min(320, innerWidth * .9) - 8)}px`;
  menu.style.top = `${bottom + 6}px`;
  menu.style.maxHeight = `calc(100dvh - ${bottom + 16}px)`;
});

export function renderAgentHead() {
  const a = state.detail?.agent;
  if (!a) return;
  const s = agentState(a);
  const isOps = a.kind === 'ops';
  const hasRepo = Boolean(a.repo_path);
  const routines = a.routines || [];
  $('agentPlate').innerHTML = agentGlyph(a.name, a.avatar_version ?? null);
  $('agentPlate').className = `plate plate-lg ${s.plate}`;
  $('agentName').textContent = a.name;
  const next = nextLine(a);
  const parts = [agentStatus(a)];
  if (isOps) parts.push('<span>Fleet coordinator</span>');
  if (hasRepo) parts.push(`<span class="mono" title="${esc(a.repo_path)}">${esc(shortPath(a.repo_path))}</span>`);
  if (!hasRepo && !isOps) parts.push('<span>Workspace</span>');
  if (routines.length) {
    parts.push(`<a href="#/agents/${enc(a.name)}/routines">${routines.length} ${plural(routines.length, 'routine', 'routines')}</a>`);
    if (a.next_run_at) parts.push(`<span>Next: ${esc(next.sub)} <strong class="mono">${esc(next.main)}</strong></span>`);
  } else {
    parts.push(`<a href="#/agents/${enc(a.name)}/routines">Add routine</a>`);
  }
  if (state.composerMode === null) setComposerMode(drafts.get(a.name)?.mode || a.handoff_default || 'send');
  $('agentStatus').innerHTML = parts.join('');
  $('composerMode').classList.toggle('hidden', !hasRepo);
  $('composerInput').placeholder = isOps ? 'Ask about the fleet or delegate work…'
    : hasRepo ? `Hand ${a.name} some work…` : `Message ${a.name}…`;
  updateComposerHint();
  const sessions = state.detail.sessions || [];
  const first = sessions[sessions.length - 1];
  $('convMeta').textContent = sessions.length
    ? `${sessions.length} ${plural(sessions.length, 'session', 'sessions')} ${isToday(first.created_at) ? 'today' : `since ${fmtDay(first.created_at)}`}`
    : 'No sessions yet';
}

export function toolPrimaryArg(input) {
  if (!input || typeof input !== 'object') return '';
  for (const k of ['command', 'file_path', 'path', 'pattern', 'url', 'query', 'description', 'prompt', 'skill']) {
    if (typeof input[k] === 'string' && input[k]) return input[k];
  }
  const first = Object.values(input).find((v) => typeof v === 'string');
  return first || '';
}

const parsePayload = (e) => {
  if (!e.payload_json) return null;
  try { return JSON.parse(e.payload_json); } catch (_) { return null; }
};

export function sessionReason(run, briefing, isFirst) {
  const why = briefing?.reset_reason;
  const mode = run.handoff_mode || null;
  const alongside = (briefing?.running || []).length > 0;
  const first = isFirst ? 'first session' : '';
  if (run.routine_id) {
    const label = `Routine · ${run.routine_id}`;
    switch (run.trigger) {
      case 'schedule': return { title: label, why: 'on schedule' };
      case 'manual': return { title: label, why: 'started manually' };
      case 'one_shot': return { title: label, why: 'scheduled once' };
      case 'calibration': return { title: label, why: 'calibration' };
      case 'telegram': return { title: label, why: 'from Telegram' };
      default: return { title: label, why: run.trigger };
    }
  }
  if (why) return { title: 'New session', why };
  switch (run.trigger) {
    case 'schedule': return { title: 'Scheduled session', why: first };
    case 'manual': return { title: 'Session started', why: first };
    case 'one_shot': return { title: 'One-off session', why: 'scheduled once' };
    case 'calibration': return { title: 'Calibration session', why: 'measuring a baseline' };
    case 'retro': return { title: 'Retro', why: first };
    case 'handoff': return { title: `Handoff · ${mode || 'send'}`, why: alongside ? 'alongside work already running' : first };
    case 'message': return { title: 'New session', why: alongside ? 'you wrote while another session was working' : (first || 'new thread') };
    case 'telegram': return { title: 'New session', why: 'from Telegram' };
    default: return { title: 'New session', why: run.trigger };
  }
}

export function rowHtml(cls, time, node, body, attrs = '') {
  return `<div class="${cls}"${attrs}><div class="t">${esc(time)}</div><div class="track"><span class="node ${node}"></span></div>${body}</div>`;
}

export function toolInnerHtml(e, p, result) {
  const key = String(e.id);
  const open = state.allToolsExpanded || state.openTools.has(key);
  const arg = toolPrimaryArg(p.input);
  const flag = result?.isErr ? '<span class="tool-flag is-err">ERROR</span>' : '';
  const inputJson = p.input ? JSON.stringify(p.input, null, 2) : '';
  const detail = `
    <div class="tool-detail">
      ${p.input
        ? `<div class="tool-label-row"><span class="tool-label">Parameters</span><button class="btn btn-subtle btn-sm" type="button" data-copy-code="${esc(inputJson)}">Copy JSON</button></div><pre class="tool-pre">${highlightJson(p.input)}</pre>`
        : '<div class="tool-label">No parameters were recorded for this call</div>'}
      ${result
        ? `<div class="tool-label-row"><span class="tool-label">Result${result.chars > (result.text || '').length ? ` · first ${(result.text || '').length} of ${result.chars} chars` : ''}</span><button class="btn btn-subtle btn-sm" type="button" data-copy-code="${esc(result.text || '')}">Copy</button></div><pre class="tool-pre${result.isErr ? ' is-err' : ''}">${esc(result.text || '(empty)')}</pre>`
        : ''}
    </div>`;
  return `<details class="tool" data-tool="${esc(key)}"${open ? ' open' : ''}>
    <summary><svg class="chev" width="10" height="10" viewBox="0 0 16 16" fill="none" stroke="currentColor" stroke-width="1.8" aria-hidden="true"><path d="M6 4l4 4-4 4"/></svg><span class="tool-name">${esc(p.name || 'tool')}</span><span class="tool-arg">${esc(arg)}</span>${flag}</summary>
    ${detail}
  </details>`;
}

function updateRow(n, standalone = false) {
  const day = standalone && !isToday(n.created_at) ? ` · ${esc(fmtDay(n.created_at))}` : '';
  return rowHtml('row msg from-agent', fmtClock(n.created_at), 'node-agent', `
    <div class="msg-body"><div class="speaker">Update${day}</div><div class="bubble">${renderMarkdown(n.body)}</div></div>`);
}

// The API transports agent-wide updates on the newest session, even across days.
function timeline(sessions, liveMeta) {
  const updates = sessions.flatMap(s => s.notifications || []).filter(n => !n.session_id)
    .sort((a, b) => Date.parse(a.created_at) - Date.parse(b.created_at));
  const rows = [];
  let next = 0;
  for (const [i, s] of sessions.entries()) {
    const run = s.session;
    const start = Date.parse(run.started_at || run.created_at);
    while (next < updates.length && Date.parse(updates[next].created_at) < start) {
      rows.push(updateRow(updates[next++], true));
    }
    const notifications = (s.notifications || []).filter(n => n.session_id);
    const following = sessions[i + 1]?.session;
    const end = run.finished_at ? Date.parse(run.finished_at) : Infinity;
    const until = following ? Math.min(end, Date.parse(following.started_at || following.created_at)) : end;
    while (next < updates.length && Date.parse(updates[next].created_at) < until) {
      notifications.push(updates[next++]);
    }
    rows.push(renderSession({ ...s, notifications }, i, sessions, liveMeta));
  }
  for (; next < updates.length; next++) rows.push(updateRow(updates[next], true));
  return rows.join('');
}

function renderSession(s, idx, sessions, liveMeta) {
  const agentName = state.detail?.agent?.name || 'Agent';
  const run = s.session;
  const live = ['running', 'queued', 'preparing', 'parking', 'finalizing'].includes(run.status);
  const parallelIdx = live && liveMeta.total > 1 ? liveMeta.order.indexOf(run.id) + 1 : 0;
  const events = s.events.slice();
  const briefingEv = events.find((e) => e.kind === 'briefing');
  const briefing = briefingEv ? parsePayload(briefingEv) : null;
  const results = new Map();
  for (const e of events) {
    if (e.kind === 'tool_result') {
      const p = parsePayload(e);
      if (p?.tool_use_id) results.set(p.tool_use_id, { text: e.text || '', isErr: Boolean(p.is_error), chars: p.chars });
    }
  }

  const items = [];
  for (const e of events) items.push({ at: e.created_at, seq: e.seq, ev: e });
  for (const m of (s.questions || [])) items.push({ at: m.created_at, seq: 1e9, msg: m });
  for (const n of (s.notifications || [])) items.push({ at: n.created_at, seq: 1e9 + 1, msg: { ...n, kind: 'notify' } });
  items.sort((x, y) => Date.parse(x.at) - Date.parse(y.at) || x.seq - y.seq);

  const out = [];
  const reason = sessionReason(run, briefing, idx === 0 && (state.detail?.sessions?.length || sessions.length) === 1);
  const started = run.started_at || run.created_at;
  const attachCmd = `fleet attach ${shortId(run.id)}`;
  out.push(rowHtml('stop session-start', fmtClock(started), 'node-station', `
    <div class="stop-body">
      <div class="stop-title-row">
        <div class="stop-title">
          ${esc(reason.title)}
          ${reason.why ? `<span class="muted" style="font-weight:500">· ${esc(reason.why)}</span>` : ''}
          ${parallelIdx ? `<span class="parallel-tag">Parallel track ${parallelIdx}/${liveMeta.total}</span>` : ''}
        </div>
        <div class="stop-actions">
          <button class="btn btn-subtle btn-sm" type="button" data-copy-attach="${esc(attachCmd)}" title="Copy command to attach in rex / terminal">Attach</button>
          <button class="btn btn-subtle btn-sm" type="button" data-open-raw="${esc(run.id)}">Log</button>
        </div>
      </div>
      <div class="stop-detail">${esc(fmtDay(started))}${briefingEv ? ` · ${esc(briefingEv.text)}` : ''}</div>
    </div>`));

  let lastAgentText = null;
  let pendingOutput = null;
  let pendingTools = []; // group consecutive tool calls cleanly

  const flushOutput = () => {
    if (!pendingOutput) return;
    const cls = pendingOutput.kind === 'stderr' ? 'is-stderr' : '';
    out.push(rowHtml('row msg from-agent', fmtClock(pendingOutput.at), 'node-agent', `
      <div class="msg-body"><div class="speaker">${pendingOutput.kind === 'stderr' ? 'Error output' : 'Output'}</div><div class="output-block ${cls}">${esc(pendingOutput.lines.join('\n'))}</div></div>`));
    pendingOutput = null;
  };

  const flushTools = () => {
    if (!pendingTools.length) return;
    if (pendingTools.length === 1) {
      const item = pendingTools[0];
      out.push(rowHtml(`row tool-row${item.noise ? ' noise-row' : ''}`, fmtClock(item.ev.created_at), 'node-tool',
        `<div class="tool-body-wrap">${item.html}</div>`));
    } else {
      const first = pendingTools[0];
      const clusterKey = `${run.id}:${first.ev.id}`;
      const hasErr = pendingTools.some((t) => t.isErr);
      const names = [...new Set(pendingTools.map((t) => t.name))];
      const nameSummary = names.slice(0, 4).join(', ') + (names.length > 4 ? ` +${names.length - 4}` : '');
      const open = state.allToolsExpanded || state.openClusters.has(clusterKey);
      out.push(rowHtml('row tool-row', fmtClock(first.ev.created_at), 'node-tool', `
        <div class="tool-body-wrap">
          <details class="tool-cluster" data-cluster="${esc(clusterKey)}"${open ? ' open' : ''}>
            <summary>
              <svg class="chev" width="10" height="10" viewBox="0 0 16 16" fill="none" stroke="currentColor" stroke-width="1.8" aria-hidden="true"><path d="M6 4l4 4-4 4"/></svg>
              <span class="tool-name">${pendingTools.length} tool steps</span>
              <span class="tool-arg">${esc(nameSummary)}</span>
              ${hasErr ? '<span class="tool-flag is-err">ERROR</span>' : ''}
            </summary>
            <div class="tool-cluster-list">${pendingTools.map((t) => t.html).join('')}</div>
          </details>
        </div>`));
    }
    pendingTools = [];
  };

  for (const it of items) {
    if (it.msg) {
      flushOutput(); flushTools();
      const m = it.msg;
      if (m.status === 'pending') {
        out.push(rowHtml('row gate-row', fmtClock(m.created_at), 'node-ask', `<div class="msg-body">${gateHtml(m, { showAgent: false })}</div>`));
      } else if (m.kind !== 'notify' && m.kind !== 'notification') {
        out.push(rowHtml('row msg from-agent', fmtClock(m.created_at), 'node-agent', `
          <div class="msg-body"><div class="speaker">Asked you</div><div class="bubble">${renderMarkdown(m.body)}</div>
          ${(m.options || []).length ? `<div class="ask-options">${m.options.map((o) => `<span class="ask-chip${o === m.answer ? ' is-picked' : ''}">${esc(o)}</span>`).join('')}</div>` : ''}</div>`));
      } else {
        out.push(updateRow(m));
      }
      continue;
    }
    const e = it.ev;
    const text = e.text || '';
    const time = fmtClock(e.created_at);
    if (e.kind === 'tool_result' || e.kind === 'briefing') continue;
    if (e.kind === 'stdout' && /^PARKED [0-9a-f-]+:/.test(text)) continue;
    if ((e.kind === 'stdout' || e.kind === 'stderr') && text.trim()) {
      flushTools();
      if (pendingOutput && pendingOutput.kind === e.kind) { pendingOutput.lines.push(text); continue; }
      flushOutput();
      pendingOutput = { kind: e.kind, at: e.created_at, lines: [text] };
      continue;
    }
    flushOutput();
    if (e.kind === 'tool') {
      const p = parsePayload(e) || { name: text };
      const res = p.id ? results.get(p.id) : null;
      pendingTools.push({ ev: e, name: p.name || 'tool', isErr: Boolean(res?.isErr), noise: false, html: toolInnerHtml(e, p, res) });
      continue;
    }
    if (e.kind === 'assistant') {
      const tool = text.match(/^\[tool:\s*([^\]]+)\]$/);
      if (tool) {
        pendingTools.push({ ev: e, name: tool[1], isErr: false, noise: false, html: toolInnerHtml(e, { name: tool[1], input: null }, null) });
        continue;
      }
    }
    if (e.kind === 'pre_check' || e.kind === 'post_check' || e.kind === 'workspace') {
      const name = e.kind.replace('_', '-');
      const html = `<details class="tool" data-tool="${esc(String(e.id))}"><summary><svg class="chev" width="10" height="10" viewBox="0 0 16 16" fill="none" stroke="currentColor" stroke-width="1.8" aria-hidden="true"><path d="M6 4l4 4-4 4"/></svg><span class="tool-name">${esc(name)}</span><span class="tool-arg">${esc(text.split('\n')[0])}</span></summary><div class="tool-detail"><pre class="tool-pre">${esc(text)}</pre></div></details>`;
      pendingTools.push({ ev: e, name, isErr: false, noise: true, html });
      continue;
    }
    flushTools();
    switch (e.kind) {
      case 'user':
      case 'resume':
        out.push(rowHtml('row msg from-you', time, 'node-you', `<div class="msg-body"><div class="speaker">You</div><div class="bubble">${esc(text)}</div></div>`));
        break;
      case 'answer': {
        const p = parsePayload(e) || {};
        out.push(rowHtml('row msg from-you is-answer', time, 'node-you', `<div class="msg-body"><div class="speaker">You answered</div>${p.question ? `<div class="quote">${esc(p.question)}</div>` : ''}<div class="bubble">${esc(text)}</div></div>`));
        break;
      }
      case 'trigger': {
        const label = run.routine_id ? `Instructions for ${run.routine_id}` : { schedule: 'Running its standing instructions on schedule', manual: 'Running its standing instructions', one_shot: 'Running a one-off schedule', calibration: 'Calibration run of its standing instructions', retro: 'Running the retro' }[parsePayload(e)?.trigger] || 'Running its standing instructions';
        out.push(rowHtml('row msg trigger-row', time, 'node-tool', `
          <div class="msg-body"><details class="prompt-peek"><summary><svg class="chev" width="10" height="10" viewBox="0 0 16 16" fill="none" stroke="currentColor" stroke-width="1.8" aria-hidden="true"><path d="M6 4l4 4-4 4"/></svg>${esc(label)}</summary><pre>${esc(text)}</pre></details></div>`));
        break;
      }
      case 'assistant': {
        lastAgentText = text.trim();
        out.push(rowHtml('row msg from-agent', time, 'node-agent', `<div class="msg-body"><div class="speaker">${esc(agentName)}</div><div class="bubble">${renderMarkdown(text)}</div></div>`));
        break;
      }
      case 'result':
        if (!text.trim() || text.trim() === lastAgentText) break;
        lastAgentText = text.trim();
        out.push(rowHtml('row msg from-agent', time, 'node-agent', `<div class="msg-body"><div class="speaker">${esc(agentName)}</div><div class="bubble">${renderMarkdown(text)}</div></div>`));
        break;
      case 'memory': {
        const p = parsePayload(e) || {};
        out.push(rowHtml('stop marker-memory', time, 'node-memory', `
          <div class="stop-body"><div class="stop-title">Saved to memory<span class="mem-path">${esc(p.path || '')}</span></div><div class="note">${esc(text)}</div></div>`));
        break;
      }
      case 'compaction': {
        const p = parsePayload(e) || {};
        const detail = p.pre_tokens ? `About ${fmtTokens(p.pre_tokens)} tokens of earlier turns were summarized; the session keeps going.` : 'Earlier turns were summarized; the session keeps going.';
        out.push(rowHtml('stop marker-compact', time, 'node-compact', `<div class="stop-body"><div class="stop-title">Context compacted</div><div class="stop-detail">${esc(detail)}</div></div>`));
        break;
      }
      case 'flush':
        out.push(rowHtml('stop marker-memory', time, 'node-memory', `<div class="stop-body"><div class="stop-title">Wrapping up the thread</div><div class="stop-detail">${esc(text)}</div></div>`));
        break;
      case 'warning':
        out.push(rowHtml('stop marker-compact', time, 'node-compact', `<div class="stop-body"><div class="stop-title">Warning</div><div class="stop-detail">${esc(text)}</div></div>`));
        break;
      case 'error':
        out.push(rowHtml('stop marker-error', time, 'node-error', `<div class="stop-body"><div class="stop-title">Error</div><div class="stop-detail">${esc(text)}</div></div>`));
        break;
      default:
        break;
    }
  }
  flushOutput();
  flushTools();

  const finished = run.finished_at || run.created_at;
  if (live) {
    const startMs = run.started_at ? new Date(run.started_at).getTime() : Date.now();
    const since = Math.max(0, Math.round((Date.now() - startMs) / 1000));
    out.push(rowHtml('stop marker-live', '', 'node-live', `
      <div class="stop-body"><div class="stop-title">${run.status === 'queued' ? 'Queued' : 'Working'}<span class="muted mono" style="font-weight:400" data-elapsed-since="${run.status === 'running' ? startMs : ''}">${run.status === 'running' ? esc(fmtSecs(since)) : ''}</span>
      <span class="stop-actions"><button class="btn btn-danger btn-sm btn-stop" type="button" data-stop="${esc(run.id)}">Stop</button></span></div></div>`));
  } else if (run.status === 'failed' || run.status === 'timed_out') {
    out.push(rowHtml('stop marker-error', fmtClock(finished), 'node-error', `
      <div class="stop-body">
        <div class="stop-title-row">
          <div class="stop-title">${run.status === 'timed_out' ? 'Timed out' : 'Session failed'}</div>
          <div class="stop-actions">
            <button class="btn btn-subtle btn-sm" type="button" data-open-raw="${esc(run.id)}">Inspect log</button>
            <button class="btn btn-primary btn-sm" type="button" data-retry-run="${esc(run.id)}">Retry</button>
          </div>
        </div>
        <div class="stop-detail">${esc(run.error || run.summary || '')}</div>
      </div>`));
  } else if (run.status === 'cancelled' || run.status === 'interrupted') {
    out.push(rowHtml('stop', fmtClock(finished), 'node-end', `<div class="stop-body"><div class="stop-title muted">${run.status === 'cancelled' ? 'Stopped' : 'Interrupted'}</div><div class="stop-detail">${esc(run.error || '')}</div></div>`));
  } else if (['completed', 'skipped'].includes(run.status) && run.outcome) {
    out.push(rowHtml('stop', fmtClock(finished), 'node-end', `<div class="stop-body"><div class="stop-title">Outcome · ${esc(run.outcome.replaceAll('_', ' '))}</div><div class="stop-detail">${esc(run.outcome_detail)}</div></div>`));
  } else if (run.status === 'skipped') {
    out.push(rowHtml('stop', fmtClock(finished), 'node-end', `<div class="stop-body"><div class="stop-title muted">Skipped</div><div class="stop-detail">${esc(run.summary || '')}</div></div>`));
  }

  const quiet = run.status === 'skipped' && !run.outcome && !s.questions?.length && !s.notifications.length
    && events.every(e => ['briefing', 'workspace', 'pre_check', 'post_check'].includes(e.kind));
  if (quiet) {
    const open = $(`session-${run.id}`)?.querySelector('details.skip')?.open;
    const label = run.routine_id || reason.title;
    return `<section class="session" data-run-id="${esc(run.id)}" id="session-${esc(run.id)}">
      <details class="skip"${open ? ' open' : ''}>
        <summary><span class="t">${esc(fmtClock(started))}</span><span class="track"><span class="node node-tool"></span></span>
          <span class="skip-text"><strong>${esc(label)}</strong> · Skipped${run.summary ? ` · ${esc(run.summary)}` : ''}${isToday(started) ? '' : ` · ${esc(fmtDay(started))}`}</span>
        </summary>
        ${out.join('')}
      </details>
    </section>`;
  }
  return `<section class="session${live ? ' is-live' : ''}${parallelIdx ? ' is-parallel' : ''}" data-run-id="${esc(run.id)}" id="session-${esc(run.id)}">${out.join('')}</section>`;
}

export function hasActiveSelectionInside(el) {
  const sel = window.getSelection();
  if (!sel || sel.isCollapsed || !sel.rangeCount) return false;
  return el.contains(sel.anchorNode) || el.contains(sel.focusNode);
}

export function renderConversation({ stickToBottom } = {}) {
  const scroller = $('conversation');
  const inner = $('convInner');
  // Don't destroy an active text selection inside the conversation during live WS updates
  if (!stickToBottom && hasActiveSelectionInside(inner)) return;

  const atBottom = scroller.scrollHeight - scroller.scrollTop - scroller.clientHeight < 80;
  const prevTop = scroller.scrollTop;
  const a = state.detail?.agent;
  const sessions = state.sessions;

  const said = new Set(sessions.flatMap((s) => s.events.filter((e) => e.kind === 'user' || e.kind === 'resume').map((e) => e.text)));
  state.sending = state.sending.filter((m) => !said.has(m.text) && Date.now() - m.at < 120000);

  const liveIds = sessions.filter((s) => ['running', 'queued', 'preparing', 'parking', 'finalizing'].includes(s.session.status)).map((s) => s.session.id);
  const liveMeta = { total: liveIds.length, order: liveIds };

  let html = '';
  if (!sessions.length && !state.sending.length) {
    html = `<div class="conv-empty"><h2>No conversation yet</h2><p>${a?.repo_path
      ? `Hand ${esc(a.name)} some work below. Each handoff starts a session. Handoffs and routines share this conversation and memory.`
      : `Send ${esc(a?.name || 'this agent')} a message below${a?.kind !== 'ops' ? ', or run its standing instructions from Details' : ''}. Everything it says and does shows up here as one conversation.`}</p></div>`;
  } else {
    const total = state.detail?.sessions?.length || sessions.length;
    if (total > sessions.length) {
      html += `<div class="conv-earlier"><button class="btn btn-subtle btn-sm" type="button" id="btnEarlier">Show ${Math.min(30, total - sessions.length)} earlier ${plural(total - sessions.length, 'session', 'sessions')}</button></div>`;
    }
    html += timeline(sessions, liveMeta);
    html += state.sending.map((m) => rowHtml('row msg from-you is-sending', fmtClock(new Date(m.at).toISOString()), 'node-you',
      `<div class="msg-body"><div class="speaker">You · sending</div><div class="bubble">${esc(m.text)}</div></div>`)).join('');
  }

  preserveFocus(() => {
    inner.innerHTML = html;
    wireConversation(inner);
  });
  scroller.classList.toggle('hide-tools', !state.showTools);
  const hasTools = Boolean(inner.querySelector('.tool-row'));
  $('btnToggleAllTools').classList.toggle('hidden', !hasTools || !state.showTools);
  $('btnToggleAllTools').textContent = state.allToolsExpanded ? 'Collapse tools' : 'Expand tools';
  updateComposerHint();

  if (state.focusRun && $(`session-${state.focusRun}`)) {
    const el = $(`session-${state.focusRun}`);
    el.scrollIntoView({ block: 'start' });
    if (!reducedMotion.matches) el.classList.add('flash-session');
    state.focusRun = null;
  } else if (stickToBottom || atBottom) {
    scroller.scrollTop = scroller.scrollHeight;
  } else {
    scroller.scrollTop = prevTop;
  }
}

export function wireConversation(root) {
  wireGates(root);
  wireCopyAndCharts(root);
  root.querySelectorAll('details.tool').forEach((d) => {
    d.addEventListener('toggle', () => {
      if (d.open) state.openTools.add(d.dataset.tool); else state.openTools.delete(d.dataset.tool);
    });
  });
  root.querySelectorAll('details.tool-cluster').forEach((d) => {
    d.addEventListener('toggle', () => {
      if (d.open) state.openClusters.add(d.dataset.cluster); else state.openClusters.delete(d.dataset.cluster);
    });
  });
  root.querySelectorAll('[data-copy-attach]').forEach((b) => {
    b.addEventListener('click', () => copyText(b.dataset.copyAttach, `Copied: ${b.dataset.copyAttach}`));
  });
  root.querySelectorAll('[data-open-raw]').forEach((b) => {
    b.addEventListener('click', () => openRawModal(b.dataset.openRaw, b));
  });
  root.querySelectorAll('[data-stop]').forEach((b) => {
    wireTwoStep(b, {
      key: `stop:${b.dataset.stop}`,
      armLabel: 'Confirm stop?',
      onConfirm: async () => {
        await postJson(`/api/sessions/${enc(b.dataset.stop)}/cancel`, {});
        showToast('Stopping that session');
        scheduleRefresh(0);
      },
    });
  });
  root.querySelectorAll('[data-retry-run]').forEach((b) => {
    b.addEventListener('click', async () => {
      b.disabled = true;
      try {
        await postJson(`/api/sessions/${enc(b.dataset.retryRun)}/resume`, { prompt: 'Please retry and recover from the previous error.' });
        showToast(`Retrying session ${shortId(b.dataset.retryRun)}`);
        scheduleRefresh(0);
      } catch (err) {
        b.disabled = false;
        showToast(err.message, true);
      }
    });
  });
  const earlier = $('btnEarlier');
  if (earlier) earlier.addEventListener('click', () => { state.sessionLimit += 30; refreshAgent(); });
}

export async function refreshAgent({ stickToBottom = false } = {}) {
  const name = state.agentName;
  if (!name) return;
  const token = ++state.agentLoadToken;
  try {
    const [detail, sessions] = await Promise.all([
      api(`/api/agents/${enc(name)}`),
      api(`/api/agents/${enc(name)}/conversation?sessions=${state.sessionLimit}`),
    ]);
    if (token !== state.agentLoadToken || name !== state.agentName) return;
    state.detail = detail;
    state.sessions = sessions;
    renderAgentHead();
    renderConversation({ stickToBottom });
    if (state.panel === 'details' && !state.defEditing && !state.routineEditing && !state.routineAdding) renderDetailsPanel();
    // A direct link can open Memory before the agent is known, which leaves it on "Loading…".
    if (state.panel === 'memory' && !$('panelBody').querySelector('.mem-block')) loadMemoryPanel();
    updateTabSignals();
  } catch (err) {
    if (token !== state.agentLoadToken) return;
    $('convInner').innerHTML = `<div class="error-box" role="alert"><strong>Could not load ${esc(name)}.</strong> <span class="muted">${esc(err.message)}</span> <button class="btn btn-subtle btn-sm" type="button" id="btnRetryAgent">Try again</button></div>`;
    $('btnRetryAgent').addEventListener('click', () => refreshAgent({ stickToBottom: true }));
  }
}

export async function openAgent(name, panel) {
  const changed = state.agentName !== name;
  state.agentName = name;
  showView('agent');
  $('crumbAgent').textContent = name;
  $('crumbAgent').href = `#/agents/${enc(name)}`;
  if (changed) {
    state.detail = null;
    state.composerMode = null;
    $('composerMode').classList.add('hidden');
    state.sessions = [];
    state.sessionLimit = state.focusRun ? 100 : 30;
    state.sending = [];
    state.openTools.clear();
    state.openClusters.clear();
    state.allToolsExpanded = false;
    clearAllDirtyEdits();
    state.panelWide = false;
    $('agentName').textContent = name;
    $('agentPlate').innerHTML = agentGlyph(name);
    $('agentStatus').innerHTML = '';
    $('convMeta').textContent = '';
    $('convInner').innerHTML = `<div class="loading-line" role="status"><span class="sem"></span>Loading ${esc(name)}…</div>`;
    $('composerInput').value = drafts.get(name)?.text || '';
    syncComposerAvailability();
    autosizeComposer();
  }
  setPanel(panel, { fromRoute: true });
  await refreshAgent({ stickToBottom: changed });
  if (changed && !state.panel) $('composerInput').focus({ preventScroll: true });
}

// Keep unfinished handoffs local to this tab and their intended workspace.
const drafts = new Map();
const submitting = new Set();
function syncComposerAvailability() {
  const busy = submitting.has(state.agentName);
  $('composerInput').readOnly = busy;
  $('btnSend').disabled = busy;
}
function rememberDraft() {
  const text = $('composerInput').value;
  if (text) drafts.set(state.agentName, { text, mode: state.composerMode });
  else drafts.delete(state.agentName);
}
$('composerInput').addEventListener('input', rememberDraft);
export function autosizeComposer() {
  const t = $('composerInput');
  t.style.height = 'auto';
  t.style.height = `${Math.min(220, t.scrollHeight)}px`;
}
$('composerInput').addEventListener('input', autosizeComposer);
$('composerInput').addEventListener('keydown', (e) => {
  if (e.key === 'Enter' && !e.shiftKey && !e.isComposing) {
    e.preventDefault();
    $('composer').requestSubmit();
  }
});
function setComposerMode(mode) {
  state.composerMode = mode;
  for (const button of $('composerMode').querySelectorAll('[data-mode]')) {
    button.setAttribute('aria-pressed', String(button.dataset.mode === mode));
  }
}
$('composerMode').addEventListener('click', (event) => {
  if (!event.target.dataset.mode) return;
  setComposerMode(event.target.dataset.mode);
  rememberDraft();
  updateComposerHint();
});
$('composer').addEventListener('submit', async (e) => {
  e.preventDefault();
  const input = $('composerInput');
  const text = input.value.trim();
  const name = state.agentName;
  if (!text || !name || !state.detail || submitting.has(name)) return;
  const a = state.detail.agent;
  const mode = state.composerMode;
  drafts.delete(name);
  state.sending.push({ text, at: Date.now() });
  input.value = '';
  autosizeComposer();
  renderConversation({ stickToBottom: true });
  submitting.add(name);
  syncComposerAvailability();
  try {
    const body = { text };
    if (a?.repo_path) body.mode = state.composerMode;
    await postJson(`/api/agents/${enc(name)}/messages`, body);
    scheduleRefresh(0);
  } catch (err) {
    drafts.set(name, { text, mode });
    if (state.agentName !== name) {
      showToast(`Message to ${name} failed. Draft saved in this tab.`, true);
      return;
    }
    state.sending = state.sending.filter((m) => m.text !== text);
    input.value = text;
    setComposerMode(mode);
    updateComposerHint();
    autosizeComposer();
    renderConversation({ stickToBottom: true });
    showToast(err.message, true);
  } finally {
    submitting.delete(name);
    syncComposerAvailability();
  }
});

$('toggleTools').checked = state.showTools;
$('toggleTools').addEventListener('change', () => {
  state.showTools = $('toggleTools').checked;
  localStorage.setItem('fleet.showTools', state.showTools ? '1' : '0');
  $('conversation').classList.toggle('hide-tools', !state.showTools);
  $('btnToggleAllTools').classList.toggle('hidden', !state.showTools || !$('convInner').querySelector('.tool-row'));
});
$('btnToggleAllTools').addEventListener('click', () => {
  state.allToolsExpanded = !state.allToolsExpanded;
  if (!state.allToolsExpanded) { state.openTools.clear(); state.openClusters.clear(); }
  renderConversation();
});
