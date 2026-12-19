import { test, expect, agentRow, openAgent, openMonitors, session } from '../support/fleet.js';

test.describe('Human decisions', () => {
  test('a parked question takes over the roster, and one click resumes the agent', async ({ page, fleet }) => {
    await openMonitors(page, fleet);
    const run = await fleet.runToEnd('triage', ['parked']);
    const gate = page.locator('#gateStack .gate-item');

    await expect(gate).toHaveCount(1);
    await expect(gate).toContainText('triage');
    await expect(gate).toContainText('Include the migration in PR 419');
    await expect(page.locator('#announceText')).toHaveText('1 decision waiting for you');
    await expect(page).toHaveTitle('(1) Decision needed · fleet');
    await expect(page.locator('#crumbAlert')).toBeVisible();
    await expect(agentRow(page, 'triage').locator('.status-cell')).toHaveText('Needs you');

    await gate.getByRole('button', { name: 'Split follow-up' }).click();

    await expect(gate).toHaveCount(0);
    await expect(agentRow(page, 'triage')).toContainText('Resumed after decision and opened the PR');
    await expect(page.locator('#announceText')).toHaveText('All clear. Nothing needs you.');
    await expect(page).toHaveTitle('fleet — Agents');
    expect((await fleet.pendingMessages()).length).toBe(0);

    await agentRow(page, 'triage').click();
    const s = session(page, run.id);
    await expect(s.locator('.ask-chip.is-picked')).toHaveText('Split follow-up');
    await expect(s.locator('.msg.is-answer .bubble')).toHaveText('Split follow-up');
  });

  test('the question also waits inside the conversation, and a typed reply answers it', async ({ page, fleet }) => {
    const run = await fleet.runToEnd('triage', ['parked']);
    await openAgent(page, fleet, 'triage');
    const s = session(page, run.id);
    const reply = s.locator('input.gate-reply-input');
    await reply.fill('Split it, and link the follow-up');

    // Something else lands while the reply is being typed; the draft must survive the refresh.
    await fleet.runToEnd('perf-check');
    await expect(reply).toHaveValue('Split it, and link the follow-up');

    await reply.press('Enter');
    await expect(s.locator('.gate-item')).toHaveCount(0);
    await expect(s.locator('.msg.is-answer .bubble')).toHaveText('Split it, and link the follow-up');
    await expect(s.locator('.msg.from-agent .bubble').last()).toContainText('Resumed after decision');
  });
});
