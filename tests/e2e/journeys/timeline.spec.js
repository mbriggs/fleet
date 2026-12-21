import { test, expect, agentRow, openAgent } from '../support/fleet.js';

test('agent updates sit between quiet checks and after the last skipped run', async ({ page, fleet }) => {
  const at = time => `2026-12-20T${time}:00-05:00`;
  const sessions = ['18:32', '18:45', '19:00'].map((time, i) => ({
    session: { id: `run-${i}`, routine_id: 'review', trigger: 'schedule', status: 'skipped',
      created_at: at(time), started_at: at(time), finished_at: at(time), summary: 'No threads need review' },
    events: [{ kind: 'pre_check', created_at: at(time), text: 'No changes' }],
    questions: [], notifications: [],
  }));
  sessions[2].notifications = [
    { session_id: null, created_at: at('20:40'), body: 'Telegram update' },
    { session_id: null, created_at: at('18:39'), body: 'Earlier alert' },
  ];
  const detail = await fleet.api('/api/agents/ops');
  detail.sessions = sessions.map(s => s.session).reverse();
  await page.route('**/api/agents/ops', route => route.fulfill({ json: detail }));
  await page.route('**/api/agents/ops/conversation?*', route => route.fulfill({ json: sessions }));
  await openAgent(page, fleet, 'ops');
  await expect(page.locator('#convInner > .session')).toHaveCount(3);
  await expect(page.locator('#convInner > .session, #convInner > .msg')).toHaveText([
    /Skipped/, /Earlier alert/, /Skipped/, /Skipped/, /Telegram update/,
  ]);
  await expect(page.locator('.session .msg')).toHaveCount(0);
  await page.setViewportSize({ width: 390, height: 844 });
  await page.locator('.directory-toggle').click();
  await expect(page.locator('#directory')).toBeInViewport({ ratio: 1 });
  await page.keyboard.press('Escape');
  const last = page.locator('details.skip').last();
  await expect(last.locator('[data-open-raw]')).toBeHidden();
  await last.locator('summary').first().click();
  await expect(last.locator('[data-open-raw]')).toBeVisible();
});

test('deleting an idle agent requires its name and can be cancelled', async ({ page, fleet }) => {
  await page.setViewportSize({ width: 390, height: 844 });
  await openAgent(page, fleet, 'nightly', 'details');
  const button = page.locator('#btnDeleteAgent');
  await button.click();
  const dialog = page.locator('#deleteAgent');
  await dialog.getByText('Cancel').click();
  await expect(dialog).toBeHidden();
  await button.click();
  await dialog.getByRole('textbox').fill('night');
  const submit = dialog.getByRole('button', { name: 'Delete agent' });
  await expect(submit).toBeDisabled();
  await dialog.getByRole('textbox').fill('nightly');
  await submit.click();
  await expect(page.locator('#view-roster')).toBeVisible();
  await expect(agentRow(page, 'nightly')).toHaveCount(0);
  await expect(agentRow(page, 'ops')).toBeVisible();
  expect((await fleet.api('/api/agents')).map(a => a.name)).not.toContain('nightly');
});

test('a pending question blocks deletion', async ({ page, fleet }) => {
  await fleet.runToEnd('triage', ['parked']);
  await openAgent(page, fleet, 'triage', 'details');
  await page.locator('#btnDeleteAgent').click();
  const dialog = page.locator('#deleteAgent');
  await dialog.getByRole('textbox').fill('triage');
  await dialog.getByRole('button', { name: 'Delete agent' }).click();
  await expect(dialog.getByRole('alert')).toContainText('pending questions');
  await dialog.getByText('Cancel').click();
  await expect(page.locator('#agentName')).toHaveText('triage');
});
