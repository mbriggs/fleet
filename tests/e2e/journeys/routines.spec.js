import { test, expect, openAgent, agentRow } from '../support/fleet.js';

test.describe('Workspace routines', () => {
  test('a workspace agent hosts multiple routines managed in Details and rendered in its unified conversation', async ({ page, fleet }) => {
    await fleet.api('/api/agents', {
      method: 'POST',
      body: {
        name: 'gs',
        template: 'workspace',
        harness: 'script',
        repo: fleet.daemon.home,
        description: 'Workspace dispatch agent',
        workspace: 'readonly',
        delivery: 'report',
      },
    });

    await openAgent(page, fleet, 'gs', 'details');
    await expect(page.locator('#sidePanel')).toContainText('Workspace, dispatch & routines');
    await expect(page.locator('#routinesPanel')).toContainText('No routines yet.');

    // Create a routine via the Details UI form.
    await page.locator('#btnAddRoutine').click();
    await page.locator('#rtName').fill('morning-check');
    await page.locator('#rtSchedule').fill('0 7 * * *');
    await page.locator('#rtDescription').fill('Daily health check');
    await page.locator('#btnCreateRoutine').click();

    const row = page.locator('.routine-item[data-routine="morning-check"]');
    await expect(row).toBeVisible();
    await expect(row).toContainText('0 7 * * *');
    await expect(row).toContainText('Scheduled');

    // Edit the routine Markdown in place to run a quick script summary.
    await row.getByRole('button', { name: 'Edit' }).click();
    const ed = page.locator('#routineEditor');
    await expect(ed).toHaveValue(/name: morning-check/);
    const updated = `---\nname: morning-check\ndescription: Daily health check\nschedule: "0 7 * * *"\n---\necho "FLEET_SUMMARY=morning check green"\n`;
    await ed.fill(updated);
    await page.locator('#btnSaveRoutine').click();
    await expect(ed).toBeHidden(); // the save has finished

    // Run the routine from Details and verify it lands in the workspace conversation tagged with its routine name.
    await row.getByRole('button', { name: 'Run' }).click();
    const sess = page.locator('.session').first();
    await expect(sess.locator('.session-start')).toContainText('Routine · morning-check');
    await expect(sess.locator('.msg.from-agent .bubble').last()).toContainText('morning check green');

    // Pause and resume the routine independently.
    await row.getByRole('button', { name: 'Pause' }).click();
    await expect(row.locator('.status-cell')).toHaveText('Paused');
    await row.getByRole('button', { name: 'Resume' }).click();
    await expect(row.locator('.status-cell')).toHaveText('Scheduled');

    // Roster shows the workspace with its routine count and next scheduled run.
    await page.locator('#crumbAgents').click();
    const rosterRow = agentRow(page, 'gs');
    await expect(rosterRow).toContainText('1 routine');
    await expect(rosterRow.locator('.agent-next')).toContainText(/^(\w{3} )?07:00/);

    const parent = page.locator('[data-lane="gs"]:not([data-routine]) .activity-mark');
    const child = page.locator('[data-lane="gs"][data-routine="morning-check"] .activity-mark');
    await expect(child).toHaveCount(1);
    await expect(parent).toHaveCount(0);
    await page.locator('#showRoutines').uncheck();
    await expect(child).toHaveCount(0);
    await expect(parent).toHaveCount(1);
    await page.locator('#showRoutines').check();
    await page.locator('#rosterSearch').fill('morning-check');
    await expect(page.locator('.agent-row')).toHaveCount(1);
    await page.getByRole('link', { name: 'gs routine morning-check' }).click();
    await expect(row).toBeFocused();

    // Delete the routine with two-step confirmation.
    const delRow = page.locator('.routine-item[data-routine="morning-check"]');
    await delRow.getByRole('button', { name: 'Delete' }).click();
    await delRow.getByRole('button', { name: 'Confirm delete?' }).click();
    await expect(page.locator('.routine-item[data-routine="morning-check"]')).toHaveCount(0);
  });
});
