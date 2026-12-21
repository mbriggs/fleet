import { test, expect, FLEET_BIN } from '../support/fleet.js';

test.describe('Threads and Triage landing view', () => {
  test('landing opens Threads, starts a thread, replies, expands run trace, and verifies with CAS', async ({ page }) => {
    await expect(page.locator('#view-threads')).toHaveClass(/active/);
    await expect(page.locator('#threadsAnnounceText')).toHaveText('All clear. Nothing needs you.');

    // Start a keyed thread from the UI form.
    await page.locator('#btnNewThread').click();
    await page.locator('#ntAgent').selectOption('ops');
    await page.locator('#ntKey').fill('deploy-plan');
    await page.locator('#ntTitle').fill('Coordinate Friday deploy');
    await page.locator('#ntBody').fill('Check release readiness');
    await page.locator('#btnCreateThread').click();

    await expect(page).toHaveURL(/#\/threads\/thr_/);
    await expect(page.locator('#view-thread')).toHaveClass(/active/);
    await expect(page.locator('#threadHead')).toContainText('Coordinate Friday deploy');
    await expect(page.locator('#threadHead')).toContainText('ops:deploy-plan');
    await expect(page.locator('#threadPosts')).toContainText('Check release readiness');
    await expect(page.locator('#threadPosts')).toContainText('heard: Check release readiness');

    // Expand collapsed execution trace under the reply post.
    const trace = page.locator('#threadPosts details.run-trace').first();
    await trace.locator('summary').click();
    await expect(trace).toHaveAttribute('open', '');
    await expect(trace.locator('.trace-body')).toContainText('result');

    // Reply inside the thread and observe follow-up response.
    await page.locator('#threadReplyInput').fill('Also check rollback steps');
    await page.locator('#btnThreadReply').click();
    await expect(page.locator('#threadPosts')).toContainText('Also check rollback steps');
    await expect(page.locator('#threadPosts')).toContainText('still here: Also check rollback steps');

    // Verify the thread via CAS dialog.
    await page.locator('#btnVerifyThread').click();
    const dialog = page.getByRole('dialog');
    await dialog.getByLabel('Reason for this decision').fill('Release checklist verified');
    await dialog.getByRole('button', { name: 'Verify' }).click();
    await expect(dialog).toBeHidden();
    await expect(page.locator('#threadHead')).toContainText('Verified');

    // Back to Threads landing: verified thread hidden from Open filter, visible under All.
    await page.locator('#crumbThreads').click();
    await expect(page.locator('#threadsWrap')).toContainText('No matching threads');
    await page.locator('#threadFilters [data-filter="all"]').click();
    await expect(page.locator('.thread-row')).toContainText('Coordinate Friday deploy');
  });

  test('parked decisions and monitor coverage gaps surface on Threads without noisy healthy runs', async ({ page, fleet }) => {
    const endpoint = '/api/agents/perf-check/source';
    const { content } = await fleet.api(endpoint);
    const reports = `"${FLEET_BIN}" report work issue-565 blocked "Landing check blocked" --title "Fix artwork upload (#565)"
"${FLEET_BIN}" report coverage dashboards partial "Dashboard inventory denied"
`;
    await fleet.api(endpoint, { method: 'PUT', body: { content: content + reports } });
    await fleet.runToEnd('perf-check', ['completed']);

    await expect(page.locator('.thread-row')).toContainText('Fix artwork upload (#565)');
    await expect(page.locator('.thread-row')).toContainText('Landing check blocked');
    await expect(page.locator('.thread-row')).toHaveAttribute('data-ref', 'perf-check:issue-565');
    await expect(page.locator('.thread-row')).toContainText('Blocked');
    await expect(page.locator('#attentionStrip')).toBeVisible();
    await expect(page.locator('#attentionStrip summary')).toContainText('1 monitor alert');
    await page.locator('#attentionStrip summary').click();
    await expect(page.locator('#attentionStrip')).toContainText('Dashboard inventory denied');

    // Parked fleet ask surfaces right at the top of Threads in the yellow decision gate.
    await fleet.runToEnd('triage', ['parked']);
    const gate = page.locator('#threadsGateStack .gate-item');
    await expect(gate).toHaveCount(1);
    await expect(gate).toContainText('Include the migration in PR 419');
    await gate.getByRole('button', { name: 'Split follow-up' }).click();
    await expect(gate).toHaveCount(0);

    // Fits a mobile screen with zero horizontal overflow.
    await page.setViewportSize({ width: 390, height: 844 });
    const overflow = await page.evaluate(() => document.documentElement.scrollWidth - window.innerWidth);
    expect(overflow).toBeLessThanOrEqual(0);
    await page.locator('#crumbAgents').click();
    const issue = page.locator('[data-agent="perf-check"] .issue-link');
    await expect(issue).toContainText('Landing check blocked');
    await issue.click();
    await expect(page.locator('#view-thread')).toBeVisible();
  });
});
