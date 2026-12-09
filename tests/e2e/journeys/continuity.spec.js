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

    await fleet.api(`/api/runs/${routine.id}/cancel`, { method: 'POST', body: {} });
  });

  test('a message to a repo agent becomes a handoff session in its conversation', async ({ page, fleet }) => {
    await fleet.api('/api/workspaces', {
      method: 'POST',
      body: { name: 'scratch', path: fleet.daemon.home, description: '', default_harness: 'script', default_workspace_mode: 'auto', default_delivery: 'report' },
    });
    await openAgent(page, fleet, 'scratch');
    await page.locator('#composerMode').getByRole('button', { name: 'Ask' }).click();
    await page.locator('#composerInput').fill('echo FLEET_SUMMARY=looked around');
    await page.keyboard.press('Enter');

    const s = page.locator('.session').last();
    await expect(s.locator('.session-start')).toContainText('Handoff · ask');
    await expect(s.locator('.msg.from-you .bubble')).toHaveText('echo FLEET_SUMMARY=looked around');
  });
});
