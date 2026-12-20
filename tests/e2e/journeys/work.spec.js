import { test, expect, FLEET_BIN, openMonitors } from '../support/fleet.js';

test('a clean exit can leave an actionable coverage gap', async ({ page, fleet }) => {
  await openMonitors(page, fleet);
  const endpoint = '/api/agents/perf-check/source';
  const { content } = await fleet.api(endpoint);
  const reports = `"${FLEET_BIN}" report coverage web healthy "ready"
"${FLEET_BIN}" report coverage dashboards partial "dashboard inventory denied"
"${FLEET_BIN}" report outcome partial "Dashboard inventory still pending"
`;
  await fleet.api(endpoint, { method: 'PUT', body: { content: content + reports } });
  const session = await fleet.runToEnd('perf-check', ['completed']);
  expect(session.outcome).toBe('partial');
  expect(session.outcome_detail).toBe('Dashboard inventory still pending');
  expect((await fleet.api('/api/work')).map((w) => w.kind)).toEqual(['coverage', 'coverage']);

  const board = page.locator('#workBoard');
  await expect(page.locator('#workBoard + #statusFilters')).toBeVisible();
  await expect(board.locator('summary')).toHaveText('1 coverage gap');
  await expect(board).toContainText('dashboard inventory');
  await expect(board).toContainText('Last healthy');
  await board.locator('summary').click();
  await expect(page.locator('#announceText')).toContainText('Partial');
  await page.locator('#rosterSearch').fill('no_such_agent');
  await board.locator('.work-row').filter({ hasText: 'dashboards' }).getByRole('button', { name: 'Retire' }).click();
  const dialog = page.getByRole('dialog');
  await dialog.getByLabel('Reason for this decision').fill('Removed');
  await dialog.getByRole('button', { name: 'Retire' }).click();
  await expect(board).not.toContainText('dashboard inventory');
  await expect(board.locator('summary')).toHaveText('Run history and coverage');
  await expect(page.locator('#announceText')).not.toContainText('Partial');
  await page.setViewportSize({ width: 390, height: 844 });
  await expect(board).toBeInViewport();
  await board.getByRole('link', { name: 'perf-check' }).first().click();
  await expect(page.locator('#view-agent')).toContainText('partial');
});

test('a clean collector advances coverage without starting a harness', async ({ fleet, page }) => {
  const endpoint = '/api/agents/perf-check/source';
  const { content } = await fleet.api(endpoint);
  const collector = "echo warning >&2; echo 'FLEET_CHECK={\"state\":\"healthy\",\"coverage\":[\"db\",\"web\"],\"detail\":\"checks passed\"}'";
  await fleet.api(endpoint, { method: 'PUT', body: { content: content.replace('pre_check: null', `pre_check: ${JSON.stringify(collector)}`) } });
  const result = await fleet.runToEnd('perf-check');
  expect([result.status, result.outcome, result.summary]).toEqual(['skipped', 'healthy', 'checks passed']);
  const items = await fleet.api('/api/work');
  expect(items.map((w) => w.key)).toEqual(['db', 'web']);
  await page.goto(`${fleet.baseURL}/#/agents/perf-check`);
  await expect(page.locator('#view-agent')).toContainText('Outcome · healthy');
});

test('a work decision leaves a separate session block visible until acknowledged', async ({ page, fleet }) => {
  await openMonitors(page, fleet);
  const endpoint = '/api/agents/perf-check/source';
  const { content } = await fleet.api(endpoint);
  const reports = `"${FLEET_BIN}" report work issue-1 in_progress "Still investigating"
"${FLEET_BIN}" report outcome blocked "Billing quota exhausted"
`;
  await fleet.api(endpoint, { method: 'PUT', body: { content: content + reports } });
  const session = await fleet.runToEnd('perf-check', ['completed']);
  expect(session.outcome).toBe('blocked');
  await page.setViewportSize({ width: 390, height: 844 });
  const board = page.locator('#workBoard');
  await expect(board).toContainText('Billing quota exhausted');
  await board.locator('summary').click();
  const decide = async (action, reason) => {
    await board.getByRole('button', { name: action }).click();
    const dialog = page.getByRole('dialog');
    await dialog.getByLabel('Reason for this decision').fill(reason);
    await dialog.getByRole('button', { name: action }).click();
    await expect(dialog).toBeHidden();
  };
  await expect(board.getByRole('link', { name: /^Run / })).toHaveAttribute('href', `#/runs/${session.id}`);
  await decide('Dismiss', 'Duplicate');
  await expect(board).not.toContainText('Still investigating');
  await expect(page.locator('#announceText')).toContainText('Blocked');
  await decide('Acknowledge', 'Quota restored');
  await expect(board).not.toContainText('Billing quota exhausted');
  await expect(page.locator('#announceText')).not.toContainText('Blocked');
  expect((await fleet.api(`/api/sessions/${session.id}`)).session.outcome).toBe('blocked');
});

test('quiet scheduled runs stay below the roster with totals inside the disclosure', async ({ page, fleet }) => {
  await page.route('**/api/sessions?limit=*', (route) => route.fulfill({ json:
    Array.from({ length: 91 }, (_, id) => ({
      id, agent_id: 'ops', trigger: 'schedule', status: 'completed', outcome: 'healthy',
      created_at: '2026-01-01T00:00:00Z', finished_at: '2026-01-01T00:01:00Z',
    })),
  }));
  await openMonitors(page, fleet);
  const summary = page.locator('#rosterWrap + #workBoard summary');
  await expect(summary).toHaveText('Run history and coverage');
  await summary.click();
  await expect(page.locator('#workRows')).toHaveText('All 91 scheduled runs healthy');
});
