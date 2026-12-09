import { test, expect, openAgent, agentRow } from '../support/fleet.js';

// The assistant keeps one long conversation: follow-ups continue the same session, and a
// fresh session still starts with what memory holds.
test.describe('Assistant (concierge)', () => {
  test('a message gets a reply, and a follow-up continues the same session', async ({ page, fleet }) => {
    await openAgent(page, fleet, 'concierge');
    await expect(page.locator('#agentStatus')).toContainText('On call, here and on Telegram');

    await page.locator('#composerInput').fill('What is on today?');
    await page.keyboard.press('Enter');
    const first = page.locator('.session').first();
    await expect(first.locator('.msg.from-you .bubble')).toHaveText('What is on today?');
    await expect(first.locator('.msg.from-agent .bubble').last()).toContainText('heard: What is on today?');

    await page.locator('#composerInput').fill('And tomorrow?');
    await page.keyboard.press('Enter');
    await expect(first.locator('.msg.from-agent .bubble').last()).toContainText('still here: And tomorrow?');
    await expect(page.locator('.session')).toHaveCount(1);
    await expect(first.locator('.msg.from-you .bubble')).toHaveText(['What is on today?', 'And tomorrow?']);
  });

  test('a fresh session starts with what shared memory says about you', async ({ page, fleet }) => {
    await fleet.writeMemory('MEMORY.md', '# About you\n\n- MARKER-TEABREAK: prefers tea at four');
    await openAgent(page, fleet, 'concierge');
    await page.locator('#composerInput').fill('Remind me of anything?');
    await page.keyboard.press('Enter');
    const s = page.locator('.session').first();
    await expect(s.locator('.msg.from-agent .bubble').last()).toContainText('memory: MARKER-TEABREAK');
    await expect(s.locator('.session-start')).toContainText(/loaded memory/i);
  });

  test('the roster shows the latest exchange with the assistant', async ({ page, fleet }) => {
    await openAgent(page, fleet, 'concierge');
    await page.locator('#composerInput').fill('Ping');
    await page.keyboard.press('Enter');
    await expect(page.locator('.msg.from-agent .bubble').last()).toContainText('heard: Ping');
    await page.locator('#crumbAgents').click();
    await expect(agentRow(page, 'concierge').locator('.agent-latest')).toContainText('heard: Ping');
  });
});
