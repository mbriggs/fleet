import { test, expect, openAgent, agentRow } from '../support/fleet.js';

async function sampleImage(page, color) {
  const data = await page.evaluate((fill) => {
    const c = document.createElement('canvas');
    c.width = 320;
    c.height = 180;
    const ctx = c.getContext('2d');
    ctx.fillStyle = fill;
    ctx.fillRect(0, 0, 320, 180);
    ctx.fillStyle = '#ffd52a';
    ctx.fillRect(80, 0, 60, 180);
    return c.toDataURL().split(',')[1];
  }, color);
  return { name: 'sample.png', mimeType: 'image/png', buffer: Buffer.from(data, 'base64') };
}

test('an image follows its agent through a reload, decision, menu and reset', async ({ page, fleet }) => {
  await fleet.runToEnd('triage', ['parked']);
  await openAgent(page, fleet, 'triage', 'details');
  await page.locator('#btnAvatar').click();
  await expect(page.locator('#avatarReset')).toBeHidden();
  await page.locator('#avatarFile').setInputFiles(await sampleImage(page, '#154dda'));
  const crop = page.locator('#avatarCrop');
  await expect(crop).toBeVisible();
  const preview = () => crop.evaluate((c) => c.toDataURL());
  const before = await preview();
  await crop.press('ArrowRight');
  expect(await preview()).not.toBe(before);
  await page.locator('#avatarZoom').press('ArrowRight');
  await page.locator('#avatarSave').click();
  const image = page.locator('#agentPlate img');
  await expect(image).toHaveJSProperty('naturalWidth', 160);
  await page.reload();
  await expect(image).toHaveJSProperty('naturalWidth', 160);
  await page.locator('#crumbAgents').click();
  await expect(agentRow(page, 'triage').locator('.plate img')).toHaveJSProperty('naturalHeight', 160);
  await expect(page.locator('#gateStack img.agent-image')).toBeVisible();
  await expect(agentRow(page, 'ops').locator('.plate img')).toHaveCount(0);
  await agentRow(page, 'ops').click();
  await page.locator('.directory-toggle').click();
  await page.locator('#agentIndex a:has(img)').click();
  await page.locator('#agentPlate').click();
  await page.locator('#avatarReset').click();
  await expect(page.locator('#avatarCurrent svg')).toBeVisible();
  await page.locator('#avatarSave').click();
  await expect(image).toHaveCount(0);
  await expect(page.locator('#agentPlate svg')).toBeVisible();
  await expect.poll(async () => (await page.request.get(`${fleet.baseURL}/api/agents/triage/avatar`)).status()).toBe(404);
});

test('avatar replacement and cancellation work on a phone', async ({ page, fleet }) => {
  await page.setViewportSize({ width: 390, height: 740 });
  await openAgent(page, fleet, 'ops');
  const image = page.locator('#agentPlate img');
  const choose = async (color) => {
    await page.locator('#agentPlate').click();
    await page.locator('#avatarFile').setInputFiles(await sampleImage(page, color));
    await expect(page.locator('#avatarSave')).toBeEnabled();
    expect(await page.locator('#avatarDialog').evaluate((el) => el.scrollWidth <= el.clientWidth)).toBe(true);
  };
  await choose('green');
  await page.locator('#avatarSave').click();
  await expect(image).toHaveJSProperty('naturalWidth', 160);
  const src = await image.getAttribute('src');
  await choose('blue');
  await page.keyboard.press('Escape');
  await expect(image).toHaveAttribute('src', src);
  await choose('red');
  await page.locator('#avatarSave').click();
  await expect(image).not.toHaveAttribute('src', src);
  await expect(image).toHaveJSProperty('naturalWidth', 160);
});

test('invalid images are rejected before saving', async ({ page, fleet }) => {
  await openAgent(page, fleet, 'ops');
  await page.locator('#agentPlate').click();
  await page.locator('#avatarFile').setInputFiles({ name: 'bad.png', mimeType: 'image/png', buffer: Buffer.from('bad') });
  await expect(page.locator('#avatarError')).toContainText('Cannot read');
  await expect(page.locator('#avatarSave')).toBeDisabled();
  const url = `${fleet.baseURL}/api/agents/ops/avatar`;
  expect((await fetch(url)).status).toBe(401);
  expect((await fetch(url, { method: 'PUT', body: Buffer.alloc(160 * 160 * 4) })).status).toBe(401);
  expect((await page.request.put(url, { data: Buffer.alloc(1) })).status()).toBe(422);
  expect((await page.request.put(url, { data: Buffer.alloc(160 * 160 * 4 + 1) })).status()).toBe(413);
});
