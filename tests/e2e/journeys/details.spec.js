import { test, expect, openAgent, session, agentRow } from '../support/fleet.js';

test.describe('Agent details', () => {
  test('details open on demand and close with Esc', async ({ page, fleet }) => {
    await fleet.runToEnd('perf-check');
    await openAgent(page, fleet, 'perf-check');
    await expect(page.locator('#sidePanel')).toBeHidden();

    await page.locator('#btnDetails').click();
    const panel = page.locator('#sidePanel');
    await expect(panel).toBeVisible();
    await expect(page).toHaveURL(/#\/agents\/perf-check\/details$/);
    await expect(panel).toContainText('Workspace, dispatch & routines');
    await expect(panel).toContainText('30m timeout');
    await expect(panel.locator('#sessionsList tbody tr')).toHaveCount(1);

    await page.keyboard.press('Escape');
    await expect(panel).toBeHidden();
    await expect(page).toHaveURL(/#\/agents\/perf-check$/);
  });

  test('Start a session now starts a session in the conversation', async ({ page, fleet }) => {
    await openAgent(page, fleet, 'perf-check', 'details');
    await page.getByRole('button', { name: 'Start a session now' }).click();
    await expect(page.locator('.session')).toHaveCount(1);
    await expect(page.locator('.session .msg.from-agent .bubble').last()).toContainText('p95 steady at 118ms');
  });

  test('pause and resume flip the agent state', async ({ page, fleet }) => {
    await openAgent(page, fleet, 'perf-check', 'details');
    await page.getByRole('button', { name: 'Pause' }).click();
    await expect(page.locator('#agentStatus .status-cell')).toHaveText('Schedules paused');
    await page.getByRole('button', { name: 'Resume' }).click();
    await expect(page.locator('#agentStatus .status-cell')).toHaveText('New');
  });

  test('the definition can be edited in place', async ({ page, fleet }) => {
    await openAgent(page, fleet, 'perf-check', 'details');
    await page.getByRole('button', { name: 'Edit definition' }).click();
    const editor = page.locator('#defEditor');
    await expect(editor).toHaveValue(/name: perf-check/);
    const next = (await editor.inputValue()).replace('Checks p95 latency against baseline', 'Watches p95 latency every morning');
    await editor.fill(next);
    await page.getByRole('button', { name: 'Save definition' }).click();
    await expect(page.locator('#sidePanel')).toContainText('Watches p95 latency every morning');
    await page.locator('#crumbAgents').click();
    await expect(agentRow(page, 'perf-check')).toContainText('Watches p95 latency every morning');
  });

  test('session history jumps to a session and shows its raw log', async ({ page, fleet }) => {
    const older = await fleet.runToEnd('perf-check');
    await fleet.runToEnd('perf-check');
    await openAgent(page, fleet, 'perf-check', 'details');
    const jump = page.locator(`#sessionsList button.history-jump[data-session="${older.id}"]`);
    const row = jump.locator('xpath=ancestor::tr');
    await row.getByRole('button', { name: 'Log' }).click();
    await expect(page.locator('#rawModalBody')).toContainText('FLEET_SUMMARY=p95 steady');
    await page.locator('#btnRawClose').click();
    await jump.click();
    await expect(session(page, older.id)).toBeInViewport();
  });

  test('a workspace agent can be removed', async ({ page, fleet }) => {
    await fleet.api('/api/agents', {
      method: 'POST',
      body: { name: 'scratch', template: 'workspace', repo: fleet.daemon.home, description: '', workspace: 'auto', delivery: 'pr' },
    });
    await openAgent(page, fleet, 'scratch', 'details');
    await expect(page.locator('#sidePanel')).toContainText('Pull request');
    await page.getByRole('button', { name: 'Delete agent' }).click();
    const dialog = page.locator('#deleteAgent');
    await dialog.getByRole('textbox').fill('scratch');
    await dialog.getByRole('button', { name: 'Delete agent' }).click();
    await expect(page.locator('#view-roster')).toHaveClass(/active/);
    await expect(agentRow(page, 'scratch')).toHaveCount(0);
  });

  test('the header buttons are the panel tabs; there is no second set in the panel', async ({ page, fleet }) => {
    await openAgent(page, fleet, 'perf-check');
    await page.locator('#btnDetails').click();
    await expect(page.locator('#sidePanelTitle')).toHaveText('Details');
    await expect(page.locator('#sidePanel').getByRole('button', { name: 'Memory' })).toHaveCount(0);
    await page.locator('#btnMemory').click();
    await expect(page.locator('.mem-block[data-path="agents/perf-check.md"]')).toBeVisible();
    await page.locator('#btnMemory').click();
    await expect(page.locator('#sidePanel')).toBeHidden();
  });

  test('pausing from Details updates the roster in another tab', async ({ page, context, fleet }) => {
    const other = await context.newPage();
    await other.goto(`${fleet.baseURL}/#/monitors`);
    await openAgent(page, fleet, 'nightly', 'details');
    await page.locator('#btnPause').click();
    await expect(other.locator('.agent-row[data-agent="nightly"] .status-cell')).toHaveText('Schedules paused');
  });
});


test('resizing an open panel keeps the agent visible and hides desktop width controls', async ({ page, fleet }) => {
  await openAgent(page, fleet, 'perf-check', 'details');
  await expect(page.locator('#btnWidenPanel')).toBeVisible();
  await page.setViewportSize({ width: 390, height: 844 });
  await expect(page.locator('#sidePanelTitle')).toHaveText('perf-check · Details');
  await expect(page.locator('#btnWidenPanel')).toBeHidden();
  await page.setViewportSize({ width: 1440, height: 900 });
  await expect(page.locator('#sidePanelTitle')).toHaveText('Details');
  await expect(page.locator('#btnWidenPanel')).toBeVisible();
});

test('reduced motion keeps panel and menu changes immediate', async ({ page, fleet }) => {
  await page.emulateMedia({ reducedMotion: 'reduce' });
  await openAgent(page, fleet, 'ops');
  const changes = await page.evaluate(() => {
    const panel = document.getElementById('sidePanel');
    const menu = document.getElementById('directory');
    const body = document.getElementById('panelBody');
    const counts = [];
    for (const selector of ['#btnDetails', '#btnMemory', '#btnClosePanel', '.directory-toggle']) {
      document.querySelector(selector).click();
      counts.push(document.getElementById('agentLayout').getAnimations().length + panel.getAnimations().length + body.getAnimations().length + menu.getAnimations().length);
    }
    return counts;
  });
  expect(changes).toEqual([0, 0, 0, 0]);
  await expect(page.locator('#sidePanel')).toBeHidden();
  await expect(page.locator('#directory')).toBeVisible();
});

test('panel width eases without losing the end of a long conversation', async ({ page, fleet }) => {
  await page.emulateMedia({ reducedMotion: 'no-preference' });
  await fleet.runToEnd('perf-check');
  await openAgent(page, fleet, 'perf-check');
  await page.locator('.bubble').first().evaluate((bubble) => {
    bubble.textContent = 'A long response that wraps when the conversation narrows. '.repeat(200);
    const chat = document.getElementById('conversation');
    chat.scrollTop = chat.scrollHeight;
  });
  for (const [button, width] of [['btnDetails', 460], ['btnWidenPanel', 680], ['btnWidenPanel', 460], ['btnClosePanel', 0]]) {
    const result = await page.evaluate(async (id) => {
      const layout = document.getElementById('agentLayout');
      const chat = document.getElementById('conversation');
      const before = chat.clientWidth;
      document.getElementById(id).click();
      const resize = layout.getAnimations().find((a) => a.transitionProperty === 'grid-template-columns');
      resize.pause();
      resize.currentTime = resize.effect.getTiming().duration / 2;
      const middle = chat.clientWidth;
      const sheet = document.getElementById('sidePanel').offsetWidth;
      resize.finish();
      await resize.finished;
      return { before, middle, sheet, after: chat.clientWidth,
        gap: chat.scrollHeight - chat.clientHeight - chat.scrollTop };
    }, button);
    expect(result.middle).toBeGreaterThan(Math.min(result.before, result.after));
    expect(result.middle).toBeLessThan(Math.max(result.before, result.after));
    expect(result.sheet).toBeGreaterThanOrEqual(460);
    expect(result.after).toBe(1440 - width);
    expect(result.gap).toBeLessThanOrEqual(2);
  }
});
