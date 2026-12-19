import { test, expect, openAgent, session } from '../support/fleet.js';

test.describe('Agent conversation', () => {
  test('a session reads as one conversation: tool calls with parameters, memory writes, compaction', async ({ page, fleet }) => {
    const run = await fleet.runToEnd('perf-check');
    await openAgent(page, fleet, 'perf-check');
    const s = session(page, run.id);

    await expect(s.locator('.session-start')).toContainText('Session started');
    await expect(s.locator('.trigger-row')).toContainText('Running its standing instructions');

    const tool = s.locator('details.tool').first();
    await expect(tool.locator('.tool-name')).toHaveText('Bash');
    await expect(tool.locator('.tool-arg')).toHaveText('curl -s localhost:8080/metrics | grep p95');
    await tool.locator('summary').click();
    await expect(tool.locator('.tool-pre').first()).toContainText('"description": "Read p95"');

    await expect(s.locator('.marker-memory')).toContainText('Saved to memory');
    await expect(s.locator('.marker-memory')).toContainText('p95 baseline is 118ms');
    await expect(s.locator('.marker-compact')).toContainText('Context compacted');
    await expect(s.locator('.msg.from-agent .bubble').last()).toContainText('p95 steady at 118ms, within baseline');
  });

  test('tool calls can be hidden, and the choice sticks', async ({ page, fleet }) => {
    const run = await fleet.runToEnd('perf-check');
    await openAgent(page, fleet, 'perf-check');
    const tools = session(page, run.id).locator('.tool-row');
    await expect(tools.first()).toBeVisible();

    await page.locator('#toggleTools').uncheck();
    await expect(tools.first()).toBeHidden();
    await expect(session(page, run.id).locator('.marker-memory')).toBeVisible();

    await page.reload();
    await expect(page.locator('#toggleTools')).not.toBeChecked();
    await expect(session(page, run.id).locator('.tool-row').first()).toBeHidden();
    await page.keyboard.press('Escape'); // leave the composer so the shortcut applies
    await page.keyboard.press('t');
    await expect(session(page, run.id).locator('.tool-row').first()).toBeVisible();
  });

  test('a message continues the latest session and the reply lands in the same thread', async ({ page, fleet }) => {
    const first = await fleet.message('perf-check', 'Warm up baseline');
    await fleet.waitForRun(first.run_id);
    await openAgent(page, fleet, 'perf-check');

    await page.locator('#composerInput').fill('Re-check after the cache warmed up');
    await page.keyboard.press('Enter');

    const s = session(page, first.run_id);
    await expect(s.locator('.msg.from-you .bubble').last()).toHaveText('Re-check after the cache warmed up');
    await expect(s.locator('.msg.from-agent .bubble').last()).toContainText('Follow-up done on sess-perf');
    await expect(page.locator('#composerInput')).toHaveValue('');
    await expect(page.locator('.session')).toHaveCount(1);
  });

  test('a live session can be stopped from the conversation', async ({ page, fleet }) => {
    const run = await fleet.trigger('long-haul');
    await fleet.waitForRun(run.id, ['running']);
    await openAgent(page, fleet, 'long-haul');
    const s = session(page, run.id);
    await expect(s.locator('.marker-live')).toContainText('Working');
    await expect(s.locator('.output-block')).toContainText('warming up');

    await s.getByRole('button', { name: 'Stop' }).click();
    await s.getByRole('button', { name: 'Confirm stop?' }).click();
    await expect(s.locator('.marker-live')).toHaveCount(0);
    await expect(s).toContainText('Stopped');
  });

  test('an old run link opens the agent that owns it, at that session', async ({ page, fleet }) => {
    const run = await fleet.runToEnd('perf-check');
    await page.goto(`${fleet.baseURL}/#/runs/${run.id}`);
    await expect(page).toHaveURL(/#\/agents\/perf-check$/);
    await expect(session(page, run.id)).toBeVisible();
  });

  test('an agent that does not exist says so instead of a blank page', async ({ page, fleet }) => {
    await page.goto(`${fleet.baseURL}/#/agents/no-such-agent`);
    await expect(page.locator('#convInner [role="alert"]')).toContainText('Could not load no-such-agent');
  });

  test('a failed session ends in a clear failure marker with the error output', async ({ page, fleet }) => {
    const run = await fleet.runToEnd('infra-check');
    await openAgent(page, fleet, 'infra-check');
    const s = session(page, run.id);
    await expect(s.locator('.output-block.is-stderr')).toContainText('disk usage on build volume at 93%');
    await expect(s.locator('.marker-error')).toContainText('Session failed');
  });

  test('Shift+Enter adds a line; Enter sends the whole message', async ({ page, fleet }) => {
    await fleet.runToEnd('perf-check');
    await openAgent(page, fleet, 'perf-check');
    const input = page.locator('#composerInput');
    await input.click();
    await page.keyboard.type('First line');
    await page.keyboard.press('Shift+Enter');
    await page.keyboard.type('Second line');
    await expect(input).toHaveValue('First line\nSecond line');
    await page.keyboard.press('Enter');
    await expect(page.locator('.msg.from-you .bubble').last()).toHaveText('First line\nSecond line');
  });

  test('a message that fails to send is put back in the box with the reason', async ({ page, fleet }) => {
    await openAgent(page, fleet, 'perf-check');
    await page.route('**/api/agents/perf-check/messages', (route) => route.fulfill({ status: 500, contentType: 'application/json', body: '{"error":"disk full"}' }));
    await page.locator('#composerInput').fill('Will this arrive?');
    await page.keyboard.press('Enter');
    await expect(page.locator('#toast')).toHaveText('disk full');
    await expect(page.locator('#composerInput')).toHaveValue('Will this arrive?');
    await expect(page.locator('.msg.is-sending')).toHaveCount(0);
  });

  test('an expanded tool call stays open while live updates arrive', async ({ page, fleet }) => {
    const run = await fleet.runToEnd('perf-check');
    await openAgent(page, fleet, 'perf-check');
    const tool = session(page, run.id).locator('details.tool').first();
    await tool.locator('summary').click();
    await expect(tool).toHaveAttribute('open', '');
    await fleet.runToEnd('perf-check');
    await expect(page.locator('.session')).toHaveCount(2);
    await expect(session(page, run.id).locator('details.tool').first()).toHaveAttribute('open', '');
  });

  test('reading earlier in the conversation is not interrupted by new activity', async ({ page, fleet }) => {
    for (let i = 0; i < 4; i++) await fleet.runToEnd('perf-check');
    await page.setViewportSize({ width: 1440, height: 600 });
    await openAgent(page, fleet, 'perf-check');
    const scroller = page.locator('#conversation');
    await expect(page.locator('.session')).toHaveCount(4);
    await scroller.evaluate((el) => { el.scrollTop = 0; });
    await fleet.runToEnd('perf-check');
    await expect(page.locator('.session')).toHaveCount(5);
    expect(await scroller.evaluate((el) => el.scrollTop)).toBe(0);
  });

  test('a new reply scrolls into view when you are already at the bottom', async ({ page, fleet }) => {
    for (let i = 0; i < 4; i++) await fleet.runToEnd('perf-check');
    await page.setViewportSize({ width: 1440, height: 600 });
    await openAgent(page, fleet, 'perf-check');
    await expect(page.locator('.session')).toHaveCount(4);
    const run = await fleet.runToEnd('perf-check');
    await expect(session(page, run.id).locator('.msg.from-agent').last()).toBeInViewport();
  });

  test('long histories load the latest 30 sessions, with earlier ones on request', async ({ page, fleet }) => {
    test.setTimeout(60_000);
    const first = await fleet.runToEnd('infra-check');
    for (let i = 0; i < 30; i++) await fleet.runToEnd('infra-check');
    await openAgent(page, fleet, 'infra-check');
    await expect(page.locator('.session')).toHaveCount(30);
    await expect(session(page, first.id)).toHaveCount(0);
    await page.getByRole('button', { name: /Show 1 earlier session/ }).click();
    await expect(page.locator('.session')).toHaveCount(31);
    await expect(session(page, first.id)).toHaveCount(1);
  });

  test('d and m open the side panel, Esc closes it, and the URL follows', async ({ page, fleet }) => {
    await openAgent(page, fleet, 'perf-check');
    await page.locator('#conversation').click();
    await page.keyboard.press('d');
    await expect(page.locator('#sidePanel')).toBeVisible();
    await expect(page).toHaveURL(/\/details$/);
    await expect(page.locator('#btnDetails')).toHaveAttribute('aria-pressed', 'true');
    await page.keyboard.press('m');
    await expect(page.locator('.mem-block[data-path="agents/perf-check.md"]')).toBeVisible();
    await expect(page.locator('#btnMemory')).toHaveAttribute('aria-pressed', 'true');
    await expect(page.locator('#btnDetails')).toHaveAttribute('aria-pressed', 'false');
    await expect(page).toHaveURL(/\/memory$/);
    await page.keyboard.press('Escape');
    await expect(page.locator('#sidePanel')).toBeHidden();
    await page.keyboard.press('/');
    await expect(page.locator('#composerInput')).toBeFocused();
  });

  test('a link to an agent panel opens it directly', async ({ page, fleet }) => {
    await page.goto(`${fleet.baseURL}/#/agents/perf-check/memory`);
    await expect(page.locator('.mem-block[data-path="agents/perf-check.md"]')).toBeVisible();
    await page.goto(`${fleet.baseURL}/#/jobs/perf-check`);
    await expect(page).toHaveURL(/#\/agents\/perf-check(\/details)?$/);
    await expect(page.locator('#sidePanel')).toContainText('About perf-check');
  });

  test('switching agents clears the previous conversation and draft state', async ({ page, fleet }) => {
    await fleet.runToEnd('perf-check');
    await openAgent(page, fleet, 'perf-check');
    await expect(page.locator('.session')).toHaveCount(1);
    await page.locator('#composerInput').fill('half-written');
    await openAgent(page, fleet, 'triage');
    await expect(page.locator('.conv-empty')).toBeVisible();
    await expect(page.locator('#composerInput')).toHaveValue('');
    await expect(page.locator('#composerInput')).toHaveAttribute('placeholder', 'Message triage…');
  });

  test('a long conversation scrolls inside its pane; the header and message box stay put', async ({ page, fleet }) => {
    for (let i = 0; i < 6; i++) await fleet.runToEnd('perf-check');
    await page.setViewportSize({ width: 1440, height: 600 });
    await openAgent(page, fleet, 'perf-check');
    await expect(page.locator('.session')).toHaveCount(6);
    const pane = await page.locator('#conversation').evaluate((el) => ({ scroll: el.scrollHeight, client: el.clientHeight }));
    expect(pane.scroll).toBeGreaterThan(pane.client);
    expect(await page.evaluate(() => document.documentElement.scrollHeight - window.innerHeight)).toBeLessThanOrEqual(0);
    await expect(page.locator('#composerInput')).toBeInViewport();
    await expect(page.locator('#agentName')).toBeInViewport();
  });
});

