import { defineConfig, devices } from '@playwright/test';

// Journey tests drive the real dashboard served by a real `fleet daemon`.
// Each test gets its own daemon (temp FLEET_HOME, free port), so tests are
// fully isolated and safe to run in parallel. See support/fleet.js.
export default defineConfig({
  testDir: './journeys',
  fullyParallel: true,
  forbidOnly: !!process.env.CI,
  retries: 0, // determinism comes from the script harness, not from retries
  workers: process.env.CI ? 2 : undefined,
  timeout: 30_000,
  expect: { timeout: 8_000 },
  reporter: process.env.CI ? [['list'], ['html', { open: 'never' }]] : 'list',
  use: {
    ...devices['Desktop Chrome'],
    viewport: { width: 1440, height: 900 },
    trace: 'retain-on-failure',
    screenshot: 'only-on-failure',
  },
});
