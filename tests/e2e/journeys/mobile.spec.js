import { test, expect, openAgent, openMonitors, agentRow } from '../support/fleet.js';

test.describe('On a phone', () => {
  test.use({ viewport: { width: 390, height: 844 } });

  const noSidewaysScroll = async (page) => {
    const overflow = await page.evaluate(() => document.documentElement.scrollWidth - window.innerWidth);
    expect(overflow).toBeLessThanOrEqual(0);
  };

  test('the roster reads as cards and fits the screen', async ({ page, fleet }) => {
    await openMonitors(page, fleet);
    await fleet.runToEnd('perf-check');
    await expect(agentRow(page, 'perf-check')).toContainText('p95 steady');
    await expect(page.locator('.roster-head')).toBeHidden();
    await expect(agentRow(page, 'perf-check').locator('.agent-next')).toBeHidden();
    await expect(agentRow(page, 'nightly').locator('.agent-next')).toBeVisible();
    await noSidewaysScroll(page);
  });

  test('an agent page fits, and Details opens as a full-height sheet', async ({ page, fleet }) => {
    await fleet.runToEnd('perf-check');
    await openAgent(page, fleet, 'perf-check');
    await expect(page.locator('.session')).toHaveCount(1);
    await noSidewaysScroll(page);
    await expect(page.getByRole('button', { name: 'Details' })).toBeVisible();

    await page.getByRole('button', { name: 'Details' }).click();
    const panel = page.locator('#sidePanel');
    await expect(panel).toBeVisible();
    const box = await panel.boundingBox();
    expect(box.width).toBeGreaterThanOrEqual(389);
    await page.getByRole('button', { name: 'Close panel' }).click();
    await expect(panel).toBeHidden();
  });

  test('jumping to a session from history closes the sheet so the session is visible', async ({ page, fleet }) => {
    const run = await fleet.runToEnd('perf-check');
    await fleet.runToEnd('perf-check');
    await openAgent(page, fleet, 'perf-check', 'details');
    await page.locator(`#sessionsList button.history-jump[data-session="${run.id}"]`).click();
    await expect(page.locator('#sidePanel')).toBeHidden();
    await expect(page.locator(`.session[data-run-id="${run.id}"]`)).toBeInViewport();
  });

  test('the message box is reachable and sends', async ({ page, fleet }) => {
    await openAgent(page, fleet, 'ops');
    await expect(page.locator('#composerInput')).toBeInViewport();
    await page.locator('#composerInput').fill('From my phone');
    await page.getByRole('button', { name: 'Send' }).click();
    await expect(page.locator('.msg.from-agent .bubble').last()).toContainText('heard: From my phone');
  });
});
