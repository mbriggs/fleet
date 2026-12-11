import { test, expect, openAgent, session } from '../support/fleet.js';

// A new session starts with a briefing: earlier messages carried over, plus the sessions of the
// same agent running right now. A message never interrupts a session that is already working.
test.describe('Conversation continuity', () => {
  test('a question sent mid-run starts a parallel session that knows the run and the earlier thread', async ({ page, fleet }) => {
    // An earlier, finished exchange.
    const first = await fleet.message('long-haul', 'Remember the deploy window is Friday');
    await fleet.waitForRun(first.run_id);

    // The agent's own two-minute routine starts and keeps running.
    const routine = await fleet.trigger('long-haul');
    await fleet.waitForRun(routine.id, ['running']);

    await openAgent(page, fleet, 'long-haul');
    await page.locator('#composerInput').fill('When is the deploy window?');
    await page.locator('#btnSend').click();

    // The routine is untouched, and a new session answers alongside it.
    await expect(page.locator('.session')).toHaveCount(3);
    const answer = page.locator('.session').last();
    await expect(answer.locator('.session-start')).toContainText('you wrote while another session was working');
    await expect(answer.locator('.session-start')).toContainText('Carried over the last 2 messages');
    await expect(answer.locator('.session-start')).toContainText('knows about 1 session running alongside');
    await expect(answer.locator('.msg.from-agent .bubble')).toContainText('carried 1, running 1, recall: Remember the deploy window is Friday');
    await expect(session(page, routine.id).locator('.marker-live')).toContainText('Working');

    await fleet.api(`/api/sessions/${routine.id}/cancel`, { method: 'POST', body: {} });
  });

  test('a message to a workspace agent becomes a handoff session in its conversation', async ({ page, fleet }) => {
    await fleet.api('/api/agents', {
      method: 'POST',
      body: { name: 'scratch', template: 'workspace', repo: fleet.daemon.home, description: '', harness: 'script', workspace: 'auto', delivery: 'report' },
    });
    // The script harness executes the agent definition as shell code.
    const { content } = await fleet.api('/api/agents/scratch/source');
    await fleet.api('/api/agents/scratch/source', {
      method: 'PUT',
      body: { content: `${content.split('\n---\n')[0]}\n---\necho "FLEET_SUMMARY=Workspace checked"\nexit 0\n` },
    });
    await openAgent(page, fleet, 'scratch');
    await page.locator('#composerMode').getByRole('button', { name: 'Ask' }).click();
    await page.locator('#composerInput').fill('Check the workspace');
    await page.keyboard.press('Enter');

    const s = page.locator('.session').last();
    await expect(s.locator('.session-start')).toContainText('Handoff · ask');
    await expect(s.locator('.msg.from-you .bubble')).toHaveText('Check the workspace');
    await expect(s.locator('.msg.from-agent .bubble').first()).toContainText('Workspace checked');
  });
});

test('unfinished handoffs and their modes stay with the workspace', async ({ page, fleet }) => {
  for (const name of ['alpha', 'beta']) {
    await fleet.api('/api/agents', {
      method: 'POST',
      body: { name, template: 'workspace', repo: fleet.daemon.home, harness: 'script', delivery: 'report' },
    });
  }
  await page.route('**/api/agents/beta', async (route) => {
    const data = await (await route.fetch()).json();
    data.agent.handoff_default = 'design';
    await route.fulfill({ json: data });
  });
  await openAgent(page, fleet, 'alpha');
  const input = page.locator('#composerInput');
  const selected = page.locator('#composerMode [aria-pressed=true]');
  await page.locator('#composerMode [data-mode=ask]').click();
  await input.fill('What changed in alpha?');
  await page.locator('#crumbAgents').click();
  await page.locator('[data-agent=beta]').click();
  await expect(selected).toHaveText('Design');
  await expect(input).toHaveValue('');
  await input.fill('Plan the beta release');
  await page.locator('#crumbAgents').click();
  await page.locator('[data-agent=alpha]').click();
  await expect(selected).toHaveText('Ask');
  await expect(input).toHaveValue('What changed in alpha?');
  await page.locator('#agentStatus').getByText('Add routine').click();
  await expect(page.locator('#rtName')).toBeFocused();
});
