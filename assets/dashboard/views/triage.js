import { enc, plural, state } from '../state.js';

export function recommendsClosing(a) {
  return a?.action === 'recommend-dismiss' || a?.action === 'recommend-verify';
}

export function needsOpsDecision(t) {
  const a = t.review;
  return a && (a.action === 'escalate' || recommendsClosing(a) || a.result === 'unconfirmed' || a.result.startsWith('failed'));
}

export function decisionCounts() {
  const questions = state.pending.length;
  const reviews = state.threads.filter(needsOpsDecision).length;
  const text = [
    questions && `${questions} ${plural(questions, 'question', 'questions')}`,
    reviews && `${reviews} Ops ${plural(reviews, 'review', 'reviews')}`,
  ].filter(Boolean).join(' · ');
  return { questions, reviews, text };
}

export function agentFailures(a) {
  const failures = [];
  if (a.circuit_tripped) {
    failures.push({ label: a.name, state: 'Tripped', detail: 'Agent schedules stopped after repeated failures.' });
  }
  for (const r of a.routines || []) {
    if (r.circuit_tripped) {
      failures.push({ label: `${a.name} · ${r.name}`, state: 'Routine tripped', detail: 'Schedule stopped after repeated failures.' });
    }
  }
  if (!failures.length && ['failed', 'timed_out'].includes(a.last_status)) {
    failures.push({ label: a.name, state: 'Failed', session: true,
      detail: a.last_status === 'timed_out' ? 'Last session timed out.' : 'Last session failed.' });
  }
  return failures;
}

export function activeIssue(a) {
  const items = state.work?.filter((w) => w.agent === a.name && w.attention) || [];
  return items.find((w) => w.state === 'blocked') || items[0];
}

export function collectMonitorAlerts() {
  const alerts = [];
  const coveredAgents = new Set();
  const monitorItems = (state.work || []).filter(
    (w) => (w.kind === 'coverage' && w.state !== 'healthy') || w.kind === 'outcome',
  );
  for (const item of monitorItems) {
    if (item.kind === 'outcome' && item.state === 'failed') coveredAgents.add(item.agent);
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
    for (const failure of agentFailures(a)) {
      if (failure.session && coveredAgents.has(a.name)) continue;
      alerts.push({
        kind: 'agent', label: failure.label, state: failure.state,
        detail: failure.detail, href: `#/agents/${enc(a.name)}/details`,
      });
    }
  }
  return alerts;
}
