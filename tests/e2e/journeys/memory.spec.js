import { test, expect, openAgent } from '../support/fleet.js';

test.describe('Memory', () => {
  test("an agent's own notes and charts live in its memory panel", async ({ page, fleet }) => {
    await fleet.runToEnd('perf-check');
    await openAgent(page, fleet, 'perf-check');
    await page.locator('#btnMemory').click();

    const notes = page.locator('.mem-block[data-path="agents/perf-check.md"]');
    await expect(notes).toContainText('p95 baseline is 118ms');
    await expect(page.locator('#agentCharts .metric-panel')).toHaveCount(1);
    await expect(page.locator('#agentCharts')).toContainText('p95');

    // File-backed Markdown chart under metrics/<agent>-*.md is also discovered with target & note.
    await fleet.writeMemory(
      'metrics/perf-check-coldstart.md',
      '# Cold start\n\n```metric title="perf-check · coldstart" unit="ms" target=150\n2026-12-08, 120, warm cache\n```\n',
    );
    await expect(page.locator('#agentCharts .metric-panel')).toHaveCount(2);
    await expect(page.locator('#agentCharts')).toContainText('coldstart');
    await expect(page.locator('#agentCharts')).toContainText('150');
  });

  test("notes edited in an agent's memory panel reach its next session", async ({ page, fleet }) => {
    await openAgent(page, fleet, 'concierge', 'memory');
    const notes = page.locator('.mem-block[data-path="agents/concierge.md"]');
    await expect(notes).toContainText('No notes yet');
    await notes.getByRole('button', { name: 'Edit' }).click();
    await notes.locator('textarea').fill('- MARKER-NOTES: standup moved to 10:30');
    await notes.getByRole('button', { name: 'Save' }).click();
    await expect(notes).toContainText('standup moved to 10:30');

    await page.keyboard.press('Escape');
    await page.locator('#composerInput').fill('Anything I should know?');
    await page.keyboard.press('Enter');
    await expect(page.locator('.msg.from-agent .bubble').last()).toContainText('memory: MARKER-NOTES');
  });

  test('an agent without notes or charts says how it gets them', async ({ page, fleet }) => {
    await openAgent(page, fleet, 'triage', 'memory');
    await expect(page.locator('.mem-block[data-path="agents/triage.md"]')).toContainText('fleet memory append --agent');
    await expect(page.locator('#agentCharts')).toHaveCount(0);
  });

  test("the agent panel holds only that agent's memory and points to the shared page", async ({ page, fleet }) => {
    await openAgent(page, fleet, 'triage', 'memory');
    await expect(page.locator('#panelBody .mem-block')).toHaveCount(1);
    await expect(page.locator('.mem-block[data-path="MEMORY.md"]')).toHaveCount(0);
    await page.locator('.shared-link').click();
    await expect(page).toHaveURL(/#\/memory$/);
    await expect(page.locator('#navMemory')).toHaveClass(/current/);
  });
});

test.describe('Memory page', () => {
  const memoryPage = (page, fleet, file = '') => page.goto(`${fleet.baseURL}/#/memory${file ? `/${encodeURIComponent(file)}` : ''}`);

  test('opens from the top bar on what fleet knows about you, and edits save', async ({ page, fleet }) => {
    await page.locator('#navMemory').click();
    await expect(page).toHaveTitle('Memory · fleet');
    const doc = page.locator('#memDoc .mem-block[data-path="MEMORY.md"]');
    await expect(doc).toContainText('Nothing yet');
    await doc.getByRole('button', { name: 'Edit' }).click();
    await doc.locator('textarea').fill('# About you\n\n- Prefers small PRs');
    await doc.getByRole('button', { name: 'Save' }).click();
    await expect(doc).toContainText('Prefers small PRs');
    expect((await fleet.api('/api/memory/file?path=MEMORY.md')).content).toContain('Prefers small PRs');
    await page.reload();
    await expect(page.locator('#memDoc')).toContainText('Prefers small PRs');
  });

  test('cancelling an edit leaves the file as it was', async ({ page, fleet }) => {
    await fleet.writeMemory('MEMORY.md', '- Prefers small PRs');
    await memoryPage(page, fleet);
    const doc = page.locator('#memDoc .mem-block');
    await doc.getByRole('button', { name: 'Edit' }).click();
    await doc.locator('textarea').fill('scribbles');
    await doc.getByRole('button', { name: 'Cancel' }).click();
    await expect(doc).toContainText('Prefers small PRs');
    expect((await fleet.api('/api/memory/file?path=MEMORY.md')).content).toBe('- Prefers small PRs');
  });

  test('lists daily logs and every agent\'s notes, each one a click away', async ({ page, fleet }) => {
    await fleet.runToEnd('perf-check');
    await fleet.writeMemory('2026-01-02.md', '- shipped the new roster');
    await memoryPage(page, fleet);
    const index = page.locator('#memIndex');
    await expect(index).toContainText('Daily logs');
    await expect(index).toContainText('Today');
    await expect(index).toContainText('Agent notes');

    await index.locator('a[href="#/memory/agents%2Fperf-check.md"]').click();
    await expect(page.locator('#memDoc')).toContainText('p95 baseline is 118ms');
    await page.locator('#memDoc').getByRole('link', { name: 'Open perf-check' }).click();
    await expect(page.locator('#agentName')).toHaveText('perf-check');

    await memoryPage(page, fleet, '2026-01-02.md');
    await expect(page.locator('#memDoc')).toContainText('Daily log');
    await expect(page.locator('#memDoc')).toContainText('shipped the new roster');
  });

  test('search finds text across all memory', async ({ page, fleet }) => {
    await fleet.writeMemory('workspaces/web-app.md', '- the staging deploy needs VPN access');
    await memoryPage(page, fleet);
    await page.locator('#memSearch').fill('staging');
    const hit = page.locator('.mem-hit');
    await expect(hit).toHaveCount(1);
    await expect(hit).toContainText('workspaces/web-app.md');
    await hit.click();
    await expect(page.locator('#memDoc')).toContainText('VPN access');
    await page.locator('#memSearch').fill('nonexistentword');
    await expect(page.locator('#memIndex')).toContainText('Nothing in memory mentions');
  });

  test('an agent writing to memory updates an open Memory page', async ({ page, fleet }) => {
    await memoryPage(page, fleet);
    await expect(page.locator('#memDoc')).toContainText('Nothing yet');
    await fleet.writeMemory('MEMORY.md', '- Lives in Lisbon');
    await expect(page.locator('#memDoc')).toContainText('Lives in Lisbon');
  });
});

