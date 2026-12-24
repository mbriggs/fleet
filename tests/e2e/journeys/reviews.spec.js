import { test, expect, FLEET_BIN } from '../support/fleet.js';

test('Ops reviews stay quiet, preserve corrections and require an operator to dismiss', async ({ page, fleet }) => {
  const post = (url, body) => fleet.api(url, { method: 'POST', body });
  const { thread, session } = await post('/api/threads', { agent_id: 'perf-check', body: 'Check latency' });
  await fleet.waitForRun(session.id);
  const url = `/api/threads/${thread.id}`;
  const current = await fleet.api(url);
  const review = { revision: current.thread.revision, action: 'recommend-dismiss', reason: 'No measured regression.' };
  const decision = await post(`${url}/review`, review);
  expect((await fleet.api(url)).posts).toEqual(current.posts);
  expect((await fleet.api('/api/threads?needs_review=true')) || []).toEqual([]);
  await expect(page.locator('.ops-line')).toContainText(review.reason);
  await page.locator('.ops-line').getByText('Correct Ops').click();
  await page.locator('#correction').fill('Measure this independently.');
  await page.locator('#preference').fill('Prioritize p95 latency.');
  await page.getByRole('button', { name: 'Save correction' }).click();
  await expect(page.locator('.ops-line')).toHaveCount(0);
  await page.locator('#navOps').click();
  await expect(page.locator('#opsLog')).toContainText('Prioritize p95 latency.');
  const filters = page.locator('#opsFilters');
  await filters.getByLabel('Workspace').selectOption('perf-check');
  await filters.getByLabel('Action').selectOption({ label: 'Dismissal recommended' });
  await page.getByLabel('Corrected only').check();
  await expect(page.locator('#opsLog article')).toHaveCount(1);
  await expect(page.locator('#opsLog')).toContainText(review.reason);
  await expect(post(`/api/ops/${decision.id}/accept`, {})).rejects.toThrow('409');
  await page.locator('#opsLog article a').click();
  await page.locator('#threadOps summary').click();
  await expect(page.locator('#threadOps')).toContainText('Measure this independently.');
  const reply = await post(`${url}/replies`, { body: 'Recheck latency', mode: 'ask' });
  await fleet.waitForRun(reply.session.id);
  const latest = await fleet.api(url);
  await post(`${url}/review`, { ...review, revision: latest.thread.revision });
  await page.locator('#crumbThreads').click();
  await page.getByRole('button', { name: 'Accept dismissal' }).click();
  await expect(page.locator('.thread-row')).toHaveCount(0);
  expect((await fleet.api(url)).thread.disposition).toBe('dismissed');
});

test('accepting a verify recommendation closes the thread as verified', async ({ page, fleet }) => {
  const post = (url, body) => fleet.api(url, { method: 'POST', body });
  const { thread, session } = await post('/api/threads', { agent_id: 'perf-check', body: 'Check latency' });
  await fleet.waitForRun(session.id);
  const url = `/api/threads/${thread.id}`;
  const { revision } = (await fleet.api(url)).thread;
  await post(`${url}/review`, { revision, action: 'recommend-verify', reason: 'Latency is back to normal.', evidence: 'p95 at 80 ms' });
  await expect(page.locator('.ops-line')).toContainText('Verification recommended');
  await expect(page.locator('.ops-line')).toContainText('p95 at 80 ms');
  await page.getByRole('button', { name: 'Accept as verified' }).click();
  await expect(page.locator('.thread-row')).toHaveCount(0);
  expect((await fleet.api(url)).thread.disposition).toBe('verified');
});

test('review routine uses the agent socket and skips unchanged work', async ({ fleet }) => {
  const post = (url, body) => fleet.api(url, { method: 'POST', body });
  const { thread, session } = await post('/api/threads', { agent_id: 'nightly', body: 'Check dependencies' });
  await fleet.waitForRun(session.id);
  const { revision } = (await fleet.api(`/api/threads/${thread.id}`)).thread;
  const routine = '/api/agents/ops/routines';
  const instructions = `set -e
"${FLEET_BIN}" thread list --needs-review --json
"${FLEET_BIN}" thread review ${thread.id} --revision ${revision} --verdict escalate "Choose a release window"
"${FLEET_BIN}" report outcome healthy "One escalation"`;
  await post(routine, { name: 'review', template: 'thread-review', instructions });
  const run = () => post(`${routine}/review/run`, { wait: true });
  const first = await run();
  expect(first.status).toBe('completed');
  const log = await fleet.api('/api/ops');
  expect(log.map((a) => a.action)).toEqual(['report', 'escalate']);
  expect(log[1].session).toBe(first.id);
  expect(log[1].actor).toBe('ops');
  expect((await run()).status).toBe('skipped');
});

test('Ops closes a thread only once you allow it, and undoing that stops it', async ({ page, fleet }) => {
  const post = (url, body) => fleet.api(url, { method: 'POST', body });
  const { thread, session } = await post('/api/threads', { agent_id: 'nightly', body: 'Is the audit done?' });
  await fleet.waitForRun(session.id);
  const url = `/api/threads/${thread.id}`;
  const review = async (name, extra = '') => {
    const { revision } = (await fleet.api(url)).thread;
    const instructions = `${extra}
"${FLEET_BIN}" thread review ${thread.id} --revision ${revision} --verdict dismiss --ground answered --evidence "The run says audited" --rules-out deletion,access,customer,choice,check,event "Answered, nothing left"
"${FLEET_BIN}" report outcome healthy "One review"`;
    await post('/api/agents/ops/routines', { name, template: 'thread-review', instructions });
    return post(`/api/agents/ops/routines/${name}/run`, { wait: true });
  };

  // An agent can't let itself close threads, whichever way it asks.
  const run = await review('first', `
"${FLEET_BIN}" ops allow dismiss && exit 3
curl -s --unix-socket "$FLEET_SOCKET" -H "Authorization: Bearer $FLEET_RUN_TOKEN" -X PUT -d '{"level":"dismiss","revision":1}' http://fleet/api/ops/policy`);
  expect(run.status).toBe('completed');
  let policy = await fleet.api('/api/ops/policy');
  expect(policy.level).toBe('off');
  expect((await fleet.api(url)).thread.disposition).toBe('open');
  await expect(page.locator('.ops-line')).toContainText("Left for you: you haven't let Ops close threads");

  await fleet.api('/api/ops/policy', { method: 'PUT', body: { level: 'dismiss', revision: policy.revision } });
  const reply = await post(`${url}/replies`, { body: 'And the lockfile?', mode: 'ask' });
  await fleet.waitForRun(reply.session.id);
  await review('second');
  expect((await fleet.api(url)).thread.disposition).toBe('dismissed');
  const [closure] = await fleet.api('/api/ops?action=dismiss');
  expect(closure.actor).toBe('ops');

  await post(`/api/ops/${closure.id}/correct`, { reason: 'The lockfile is stale' });
  expect((await fleet.api(url)).thread.disposition).toBe('open');
  policy = await fleet.api('/api/ops/policy');
  expect([policy.level, policy.stopped_by]).toEqual(['off', closure.id]);
});
