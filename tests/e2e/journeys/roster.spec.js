import { test, expect, agentRow, openMonitors } from '../support/fleet.js';

test.beforeEach(async ({ page, fleet }) => {
  await openMonitors(page, fleet);
});

test.describe('Agent roster', () => {
  test('every agent gets one row, with how it is reached and where it stands', async ({ page }) => {
    await expect(page.locator('.agent-row')).toHaveCount(6);
    const perf = agentRow(page, 'perf-check');
    await expect(perf).toContainText('Checks p95 latency against baseline');
    await expect(perf).toContainText('On request');
    await expect(perf).toContainText('Nothing said yet');
    await expect(perf.locator('.status-cell')).toHaveText('New');
    await expect(perf.locator('.plate')).toHaveText('PC');
    await expect(page.locator('#announceText')).toHaveText('All clear. Nothing needs you.');
    await expect(page.locator('.board-end-left')).toHaveText('6 agents');
  });

  test('a session that finishes while you watch updates its row without a reload', async ({ page, fleet }) => {
    await fleet.runToEnd('perf-check');
    const perf = agentRow(page, 'perf-check');
    await expect(perf).toContainText('p95 steady at 118ms, within baseline');
    await expect(perf.locator('.status-cell')).toHaveText('Idle');
  });

  test('a failed agent is announced and its row says so', async ({ page, fleet }) => {
    await fleet.runToEnd('infra-check');
    await expect(page.locator('#announceText')).toHaveText('infra-check failed its last session');
    await expect(page.locator('#announceText')).toHaveClass(/is-alert/);
    await expect(agentRow(page, 'infra-check').locator('.status-cell')).toHaveText('Failed');
  });

  test('a working agent shows on its plate, its row, and the tab title', async ({ page, fleet }) => {
    const run = await fleet.trigger('long-haul');
    await fleet.waitForRun(run.id, ['running']);
    const row = agentRow(page, 'long-haul');
    await expect(row.locator('.status-cell')).toHaveText('Working');
    await expect(row.locator('.plate')).toHaveClass(/is-working/);
    await expect(page.locator('#announceText')).toHaveText('1 agent at work');
    await expect(page).toHaveTitle('1 running · fleet');
    await fleet.api(`/api/sessions/${run.id}/cancel`, { method: 'POST', body: {} });
  });

  test('clicking a row opens that agent', async ({ page }) => {
    await agentRow(page, 'triage').click();
    await expect(page).toHaveURL(/#\/agents\/triage$/);
    await expect(page.locator('#agentName')).toHaveText('triage');
    await expect(page.locator('#crumbAgent')).toHaveText('triage');
    await page.locator('#crumbAgents').click();
    await expect(page.locator('#view-roster')).toHaveClass(/active/);
  });

  test('a new agent with instructions is created and opened', async ({ page }) => {
    await page.locator('#btnNewAgent').click();
    await page.locator('[data-template=home]').click();
    await page.locator('#naName').fill('notebook');
    await page.locator('#naHarness').selectOption('script');
    await page.getByRole('button', { name: 'Create agent' }).click();

    await expect(page).toHaveURL(/#\/agents\/notebook$/);
    await expect(page.locator('#agentName')).toHaveText('notebook');
    await expect(page.locator('.conv-empty')).toContainText('No conversation yet');
  });

  test('a new agent needs a name', async ({ page }) => {
    await page.locator('#btnNewAgent').click();
    await page.getByRole('button', { name: 'Create agent' }).click();
    await expect(page.locator('#naErr')).toHaveText('Give the agent a name.');
  });

  test('a workspace becomes an agent that works through handoffs and routines', async ({ page, fleet }) => {
    await page.locator('#btnNewAgent').click();
    await page.getByRole('button', { name: 'Workspace' }).click();
    await page.locator('#naName').fill('scratch');
    await page.locator('#naRepo').fill(fleet.daemon.home);
    await page.getByRole('button', { name: 'Create agent' }).click();

    await expect(page.locator('#agentName')).toHaveText('scratch');
    await expect(page.locator('#agentStatus [title]')).toHaveAttribute('title', new RegExp(`${fleet.daemon.home.split('/').pop()}$`));
    await expect(page.locator('#composerMode')).toBeVisible();
    await page.locator('#crumbAgents').click();
    await expect(agentRow(page, 'scratch')).toContainText('No handoffs yet');
  });

  test('the roster stays usable on a phone-sized screen', async ({ page, fleet }) => {
    await fleet.runToEnd('perf-check');
    await page.setViewportSize({ width: 390, height: 844 });
    await expect(agentRow(page, 'perf-check')).toContainText('p95 steady');
    const overflow = await page.evaluate(() => document.documentElement.scrollWidth - window.innerWidth);
    expect(overflow).toBeLessThanOrEqual(0);
  });

  test('a scheduled workspace shows its next routine; ops is on call', async ({ page }) => {
    const nightly = agentRow(page, 'nightly');
    await expect(nightly.locator('.agent-next')).toContainText(/^(\w{3} )?03:00/);
    await expect(nightly.locator('.agent-next')).toContainText('audit');
    await expect(agentRow(page, 'ops').locator('.agent-next')).toHaveText('On call');
    await expect(agentRow(page, 'perf-check').locator('.agent-next')).toHaveText('On request');
  });

  test('rows sort by urgency: needs you, then failed, then working, then the rest', async ({ page, fleet }) => {
    await fleet.runToEnd('infra-check');
    const lh = await fleet.trigger('long-haul');
    await fleet.waitForRun(lh.id, ['running']);
    await fleet.runToEnd('triage', ['parked']);
    const order = page.locator('.agent-row');
    await expect(order.nth(0)).toHaveAttribute('data-agent', 'triage');
    await expect(order.nth(1)).toHaveAttribute('data-agent', 'infra-check');
    await expect(order.nth(2)).toHaveAttribute('data-agent', 'long-haul');
    await expect(order.nth(0).locator('.agent-latest')).toContainText('Awaiting your answer');
    await fleet.api(`/api/sessions/${lh.id}/cancel`, { method: 'POST', body: {} });
  });

  test('a working agent shows what it is doing even before it says anything', async ({ page, fleet }) => {
    const lh = await fleet.trigger('long-haul');
    await fleet.waitForRun(lh.id, ['running']);
    await expect(agentRow(page, 'long-haul').locator('.agent-latest')).toContainText('warming up');
    await fleet.api(`/api/sessions/${lh.id}/cancel`, { method: 'POST', body: {} });
  });

  for (const [when, script] of [
    ['arrives after the row last refreshed', 'sleep 1; echo "warming up"; sleep 120'],
    ['never pauses', 'sleep 1; while :; do echo "warming up"; sleep 0.05; done'],
  ]) {
    test(`plain output reaches the row when it ${when}`, async ({ page, fleet }) => {
      const { content } = await fleet.api('/api/agents/long-haul/source');
      await fleet.api('/api/agents/long-haul/source', {
        method: 'PUT', body: { content: content.replace('echo "warming up"; sleep 120', script) },
      });
      const lh = await fleet.trigger('long-haul');
      const row = agentRow(page, 'long-haul');
      await expect(row.locator('.status-cell')).toHaveText('Working');
      await expect(row.locator('.agent-latest')).toContainText('warming up');
      await fleet.api(`/api/sessions/${lh.id}/cancel`, { method: 'POST', body: {} });
    });
  }

  test('a paused agent says so on the roster', async ({ page, fleet }) => {
    await fleet.api('/api/agents/nightly/pause', { method: 'POST', body: {} });
    await expect(agentRow(page, 'nightly').locator('.status-cell')).toHaveText('Schedules paused');
    await expect(agentRow(page, 'nightly').locator('.plate')).toHaveClass(/is-paused/);
  });

  test('creating an agent whose name is taken explains the problem and keeps the form', async ({ page }) => {
    await page.locator('#btnNewAgent').click();
    await page.locator('#naName').fill('perf-check');
    await page.getByRole('button', { name: 'Create agent' }).click();
    await expect(page.locator('#naErr')).not.toBeEmpty();
    await expect(page.locator('#naName')).toHaveValue('perf-check');
    await expect(page.locator('#view-roster')).toHaveClass(/active/);
  });

  test('the new-agent form closes with Cancel and with Esc', async ({ page }) => {
    await page.locator('#btnNewAgent').click();
    await expect(page.locator('#newAgentForm')).toBeVisible();
    await page.getByRole('button', { name: 'Cancel' }).click();
    await expect(page.locator('#newAgentForm')).toBeHidden();
    await expect(page.locator('#btnNewAgentTop')).toBeHidden(); // no duplicate on the roster
    await page.locator('#btnNewAgent').click();
    await expect(page.locator('#naName')).toBeFocused();
    await page.keyboard.press('Escape');
    await page.keyboard.press('Escape');
    await expect(page.locator('#newAgentForm')).toBeHidden();
  });
});

test('status filters keep pending decisions visible', async ({ page, fleet }) => {
  await fleet.runToEnd('infra-check');
  await fleet.runToEnd('triage', ['parked']);
  const filters = page.getByRole('group', { name: 'Filter by status' });
  await filters.getByRole('button', { name: 'Needs attention 2' }).click();
  await expect(page.locator('.agent-row')).toHaveCount(2);
  await page.locator('#rosterSearch').fill('infra');
  await expect(page.locator('.agent-row')).toHaveCount(1);
  await filters.getByRole('button', { name: 'Working' }).click();
  await expect(page.getByText('No matching agents')).toBeVisible();
  await expect(page.locator('#gateStack .gate-item')).toBeVisible();
  await expect(page.locator('.directory-toggle')).toBeHidden();
});

test('a session on the shared time axis opens its conversation at the right run', async ({ page, fleet }) => {
  const run = await fleet.runToEnd('infra-check');
  const lane = page.locator('[data-lane="infra-check"]');
  await expect(lane.locator('.error')).toHaveCount(1);
  await page.getByLabel('Activity range').selectOption('1');
  await lane.click();
  const dialog = page.getByRole('dialog');
  await expect(dialog).toContainText('infra-check · Last 1h');
  await expect(dialog.getByRole('link', { name: /failed/ })).toHaveAttribute('href', `#/runs/${run.id}`);
  await page.keyboard.press('Escape');
  await lane.locator('.error').click();
  await expect(page.locator(`.session[data-run-id="${run.id}"]`)).toBeInViewport();
});

test('the roster remains usable when session history fails', async ({ page }) => {
  await page.route('**/api/sessions?limit=*', (route) => route.abort());
  await page.reload();
  await expect(page.locator('#activityNote')).toHaveText('History unavailable');
  await agentRow(page, 'triage').click();
  await expect(page.locator('#agentName')).toHaveText('triage');
});

test('the time window clips old sessions and keeps overlapping work visible', async ({ page }) => {
  const now = Date.now();
  const ago = (hours) => new Date(now - hours * 3600000).toISOString();
  await page.route('**/api/sessions?limit=*', (route) => route.fulfill({ json:
    [[0.6, 0.3], [0.7, 0.2], [0.8, 0.2], [1.5, 0.4], [8, 7]].map(([start, end], id) => ({
      id, agent_id: 'ops', status: 'completed', created_at: ago(start), finished_at: ago(end),
    })),
  }));
  await page.reload();
  const marks = page.locator('[data-lane="ops"] .activity-mark');
  await expect(marks).toHaveCount(5);
  await page.getByLabel('Activity range').selectOption('1');
  await expect(marks).toHaveCount(4);
  for (const width of [1440, 390]) {
    await page.setViewportSize({ width, height: 900 });
    // Resizing repaints the marks, so measure the live ones in one step until they settle.
    await expect.poll(() => page.evaluate(() => {
      const bounds = [...document.querySelectorAll('[data-lane="ops"] .activity-mark')].map((el) => el.getBoundingClientRect());
      return bounds.length === 4 && bounds.every((b, i) => b.height > 0 && (i === 0 || b.top > bounds[i - 1].bottom));
    }), `overlapping sessions stay on separate lines at ${width}px`).toBe(true);
  }
  await agentRow(page, 'nightly').click();
  await page.getByRole('button', { name: /switch agent/i }).click();
  const index = page.getByRole('navigation', { name: 'Switch agent' });
  await expect(index.locator('[aria-current]')).toContainText('nightly');
  await expect(index).toBeInViewport({ ratio: 1 });
  await index.getByRole('link', { name: /ops/ }).click();
  await expect(page.locator('#agentName')).toHaveText('ops');
});

test('the playhead identifies concurrent agents and clears on exit', async ({ page }) => {
  const ago = (hours) => new Date(Date.now() - hours * 3600000).toISOString();
  await page.route('**/api/sessions?limit=*', (route) => route.fulfill({ json:
    ['ops', 'triage', 'nightly'].map((agent_id, id) => ({
      id, agent_id, status: 'completed', created_at: ago(14), finished_at: ago(id === 2 ? 13 : 10),
    })),
  }));
  await page.reload();
  await expect(page.locator('.activity-mark')).toHaveCount(3);
  await page.locator('#timeAxis').hover();
  const highlighted = page.locator('.at-cursor .agent-row');
  await expect(highlighted).toHaveCount(2);
  await expect(highlighted.nth(0)).toHaveAttribute('data-agent', 'ops');
  await expect(highlighted.nth(1)).toHaveAttribute('data-agent', 'triage');
  await page.locator('#btnNewAgent').hover();
  await expect(highlighted).toHaveCount(0);
});

test('the variable dashboard typeface loads from the daemon', async ({ page, fleet }) => {
  const font = await page.request.get(`${fleet.baseURL}/assets/archivo.woff2`);
  expect(font.headers()['content-type']).toBe('font/woff2');
  expect(await page.evaluate(async () => (await document.fonts.load('850 52px Archivo')).length)).toBeGreaterThan(0);
});

test('an agent can need an answer, have a tripped routine and still be working', async ({ page }) => {
  await page.route('**/api/agents', (route) => route.fulfill({ json: [{
    name: 'ops', kind: 'ops', waiting: 1, running: 2,
    routines: [{ name: 'patrol', description: 'Fleet health', circuit_tripped: true }],
  }] }));
  await page.reload();
  const ops = agentRow(page, 'ops');
  await expect(ops.locator('.status-cell')).toHaveText(['Needs you', 'Routine tripped', '2 working']);
  await expect(page.locator('.routine-link')).toContainText('Tripped');
  for (const name of ['Working 1', 'Needs attention 1']) {
    await page.locator('#statusFilters').getByRole('button', { name }).click();
    await expect(ops).toBeVisible();
  }
});

test('the wordmark stays legible while the three logo bars move and settle', async ({ page }) => {
  await page.emulateMedia({ reducedMotion: 'no-preference' });
  const brand = page.locator('.brand');
  const word = brand.locator('.wordmark');
  const bars = brand.locator('path');
  const before = await word.boundingBox();
  // Paused from inside the page as it starts, since on a busy machine it's over before a request gets there.
  await brand.evaluate((el) => {
    const pause = () => {
      for (const animation of el.getAnimations({ subtree: true })) animation.pause();
    };
    el.addEventListener('animationstart', pause, { once: true });
  });
  await brand.hover();
  await expect(word).toHaveCSS('color', 'rgb(255, 255, 255)');
  expect(await bars.evaluateAll((paths) => paths.map((p) => getComputedStyle(p).animationDelay)))
    .toEqual(['0s', '0.024s', '0.048s']);
  await page.mouse.move(0, 0);
  await expect(bars.first()).toHaveCSS('animation-name', 'fleet-shift');
  await brand.evaluate((el) => {
    for (const animation of el.getAnimations({ subtree: true })) animation.finish();
  });
  await expect(bars.first()).toHaveCSS('transform', 'none');
  expect(await word.boundingBox()).toEqual(before);
  await page.emulateMedia({ reducedMotion: 'reduce' });
  await brand.hover();
  await expect(bars.first()).toHaveCSS('animation-name', 'none');
  await expect(word).toHaveCSS('color', 'rgb(255, 255, 255)');
});
