// Test harness: boots an isolated `fleet daemon` per test and exposes helpers.
//
// Runs come from `script`-harness jobs (plain /bin/sh), so every run is real
// (real runner, SQLite, SSE, `fleet ask` parking) yet finishes in milliseconds
// and behaves identically every time.
import { test as base, expect } from '@playwright/test';
import { spawn } from 'node:child_process';
import { mkdtemp, mkdir, rm, writeFile } from 'node:fs/promises';
import { existsSync } from 'node:fs';
import { createServer } from 'node:net';
import { tmpdir } from 'node:os';
import path from 'node:path';
import { fileURLToPath } from 'node:url';

const repoRoot = path.resolve(path.dirname(fileURLToPath(import.meta.url)), '../../..');
export const FLEET_BIN = process.env.FLEET_BIN || path.join(repoRoot, 'target/debug/fleet');

const TERMINAL = ['completed', 'failed', 'timed_out', 'skipped', 'cancelled', 'interrupted', 'waiting_for_human'];

// Deterministic jobs every test can trigger. Each prompt is a /bin/sh script.
export const JOBS = {
  // A routine that calls a tool, saves to memory, records a metric, and gets compacted.
  'perf-check': {
    description: 'Checks p95 latency against baseline',
    script: `
echo "FLEET_SESSION_ID=sess-perf"
if [ -n "\${FLEET_RESUME_SESSION_ID:-}" ]; then
  echo "FLEET_SUMMARY=Follow-up done on $FLEET_RESUME_SESSION_ID"
  exit 0
fi
echo 'FLEET_TOOL={"id":"t1","name":"Bash","input":{"command":"curl -s localhost:8080/metrics | grep p95","description":"Read p95"}}'
"${FLEET_BIN}" memory append "p95 baseline is 118ms" --job >/dev/null
"${FLEET_BIN}" metric record p95 118 --unit ms >/dev/null
echo "FLEET_COMPACT"
echo "FLEET_SUMMARY=p95 steady at 118ms, within baseline"`,
  },
  'infra-check': {
    description: 'Checks disk headroom on the build volume',
    script: `echo "disk usage on build volume at 93%" >&2; exit 1`,
  },
  'triage': {
    description: 'Triages an issue and asks before widening scope',
    script: `
echo "FLEET_SESSION_ID=sess-triage"
if [ -n "\${FLEET_RESUME_SESSION_ID:-}" ]; then
  echo "FLEET_SUMMARY=Resumed after decision and opened the PR"
  exit 0
fi
"${FLEET_BIN}" ask "Include the migration in PR 419 or split it into a follow-up?" --option "Include migration" --option "Split follow-up" --wait-secs 0
[ "$?" -eq 75 ] && exit 0
exit 1`,
  },
  // Runs for two minutes on its own instructions; answers a message straight away, reporting
  // what its session briefing told it (earlier messages carried over, sessions running alongside).
  // The assistant. Replies to each message, says whether its briefing carried a marker from
  // memory, and continues the same session for a follow-up.
  'concierge': {
    description: 'Your assistant',
    script: `
echo "FLEET_SESSION_ID=sess-concierge"
if [ -n "\${FLEET_RESUME_SESSION_ID:-}" ]; then
  echo "FLEET_SUMMARY=still here: $FLEET_RESUME_PROMPT"
  exit 0
fi
marker=$(printf '%s' "\${FLEET_BRIEFING:-}" | grep -o 'MARKER-[A-Z][A-Z]*' | head -1)
echo "FLEET_SUMMARY=heard: \${FLEET_MESSAGE:-nothing} | memory: \${marker:-none}"`,
  },
  // Scheduled for 03:00 so it shows a real next departure but never fires during a test.
  'nightly': {
    description: 'Nightly dependency audit',
    schedule: '0 3 * * *',
    script: `echo "FLEET_SUMMARY=audited"`,
  },
  'long-haul': {
    description: 'Long-running job used for live supervision',
    script: `
if [ -n "\${FLEET_MESSAGE:-}" ]; then
  carried=$(printf '%s\\n' "\${FLEET_BRIEFING:-}" | grep -c '^you:')
  running=$(printf '%s\\n' "\${FLEET_BRIEFING:-}" | grep -c '^- session')
  recall=$(printf '%s\\n' "\${FLEET_BRIEFING:-}" | grep '^you:' | tail -1 | cut -c6-)
  echo "FLEET_SESSION_ID=sess-long-msg-$$"
  echo "FLEET_SUMMARY=carried $carried, running $running, recall: \${recall:-none}"
  exit 0
fi
echo "FLEET_SESSION_ID=sess-long"; echo "warming up"; sleep 120`,
  },
};

function jobFile(name, { description, script, schedule = null }) {
  return `---
name: ${name}
description: ${description}
enabled: true
schedule: ${schedule ? JSON.stringify(schedule) : 'null'}
harness: script
model: null
effort: null
repo: null
workspace: readonly
delivery: report
permissions: workspace-write
overlap: skip
missed_schedule: coalesce
notify: quiet
pre_check: null
post_check: null
secrets: []
env: {}
guardrails:
  timeout_secs: 1800
  max_budget_usd: null
  max_turns: null
  max_consecutive_failures: 5
  ask_park_grace_secs: 2
extra_args: []
---
${script.trim()}
`;
}

function freePort() {
  return new Promise((resolve, reject) => {
    const srv = createServer();
    srv.unref();
    srv.on('error', reject);
    srv.listen(0, '127.0.0.1', () => {
      const { port } = srv.address();
      srv.close(() => resolve(port));
    });
  });
}

async function startDaemon(reuse) {
  if (!existsSync(FLEET_BIN)) {
    throw new Error(`fleet binary not found at ${FLEET_BIN}; run \`cargo build\` (or \`make e2e\`) first`);
  }
  const home = reuse?.home || await mkdtemp(path.join(tmpdir(), 'fleet-e2e-'));
  const jobsDir = path.join(home, 'jobs');
  if (!reuse) {
    await mkdir(jobsDir, { recursive: true });
    for (const [name, def] of Object.entries(JOBS)) {
      await writeFile(path.join(jobsDir, `${name}.md`), jobFile(name, def));
    }
  }
  const port = reuse?.port || await freePort();
  const env = {
    ...process.env,
    HOME: home, // keep the daemon and its runs away from the real ~/.claude, ~/.config, etc.
    FLEET_HOME: home,
    FLEET_JOBS_DIR: jobsDir,
    FLEET_SOCKET: path.join(home, 'fleet.sock'),
    FLEET_PORT: String(port),
    RUST_LOG: process.env.RUST_LOG || 'warn',
  };
  delete env.FLEET_RUN_TOKEN;
  const proc = spawn(FLEET_BIN, ['daemon'], { env, stdio: ['ignore', 'pipe', 'pipe'] });
  let log = '';
  proc.stdout.on('data', (d) => { log += d; });
  proc.stderr.on('data', (d) => { log += d; });

  const baseURL = `http://127.0.0.1:${port}`;
  const deadline = Date.now() + 10_000;
  for (;;) {
    if (proc.exitCode !== null) throw new Error(`fleet daemon exited early (${proc.exitCode}):\n${log}`);
    try {
      const res = await fetch(`${baseURL}/api/overview`);
      if (res.ok) break;
    } catch (_) { /* not listening yet */ }
    if (Date.now() > deadline) throw new Error(`fleet daemon never became ready:\n${log}`);
    await new Promise((r) => setTimeout(r, 40));
  }
  return { home, port, baseURL, env, proc, log: () => log };
}

async function killDaemon(d) {
  if (d.proc.exitCode === null && d.proc.signalCode === null) {
    const exited = new Promise((r) => d.proc.once('exit', r));
    d.proc.kill('SIGTERM');
    const timer = setTimeout(() => d.proc.kill('SIGKILL'), 3000);
    await exited;
    clearTimeout(timer);
  }
}

async function stopDaemon(d) {
  await killDaemon(d);
  await rm(d.home, { recursive: true, force: true });
}

class Fleet {
  constructor(daemon) {
    this.daemon = daemon;
    this.baseURL = daemon.baseURL;
  }

  /** Stop and start the daemon on the same port and home, as `make install` does. */
  async restart() {
    await killDaemon(this.daemon);
    const next = await startDaemon({ home: this.daemon.home, port: this.daemon.port });
    const log = this.daemon.log;
    Object.assign(this.daemon, next, { log: () => log() + next.log() });
  }

  /** Write a memory file through the API, as the Memory panel would. */
  async writeMemory(p, content) {
    return this.api('/api/memory/file', { method: 'PUT', body: { path: p, content } });
  }

  async api(p, { method = 'GET', body } = {}) {
    const res = await fetch(this.baseURL + p, {
      method,
      headers: body ? { 'content-type': 'application/json' } : undefined,
      body: body ? JSON.stringify(body) : undefined,
    });
    const text = await res.text();
    if (!res.ok) throw new Error(`${method} ${p} -> ${res.status}: ${text}`);
    return text ? JSON.parse(text) : null;
  }

  /** Start a job through the API (setup shortcut; journeys that test triggering use the UI). */
  async trigger(job) {
    return this.api(`/api/jobs/${encodeURIComponent(job)}/run`, { method: 'POST', body: { calibration: false } });
  }

  /** Poll the API until the run reaches one of `statuses` (default: any settled state). */
  async waitForRun(id, statuses = TERMINAL, timeoutMs = 10_000) {
    const deadline = Date.now() + timeoutMs;
    for (;;) {
      const { run } = await this.api(`/api/runs/${encodeURIComponent(id)}`);
      if (statuses.includes(run.status)) return run;
      if (Date.now() > deadline) throw new Error(`run ${id} stuck in ${run.status}, wanted ${statuses.join('|')}`);
      await new Promise((r) => setTimeout(r, 50));
    }
  }

  /** Trigger and wait in one step: returns the settled run. */
  async runToEnd(job, statuses) {
    const run = await this.trigger(job);
    return this.waitForRun(run.id, statuses);
  }

  /** Send a message to an agent as the dashboard would. */
  async message(agent, text, mode) {
    return this.api(`/api/agents/${encodeURIComponent(agent)}/messages`, { method: 'POST', body: { text, mode } });
  }

  async pendingMessages() {
    return (await this.api('/api/messages')).filter((m) => m.status === 'pending');
  }
}

export const test = base.extend({
  fleet: async ({}, use, testInfo) => {
    const daemon = await startDaemon();
    try {
      await use(new Fleet(daemon));
    } finally {
      if (testInfo.status !== testInfo.expectedStatus) {
        await testInfo.attach('fleet-daemon.log', { body: daemon.log(), contentType: 'text/plain' });
      }
      await stopDaemon(daemon);
    }
  },
  // Every page starts on the isolated daemon; any uncaught error in any tab fails the test.
  page: async ({ page, context, fleet }, use) => {
    const errors = [];
    const watch = (p) => p.on('pageerror', (e) => errors.push(`${p.url()}: ${e.message}`));
    watch(page);
    context.on('page', watch);
    await page.goto(fleet.baseURL + '/');
    await use(page);
    // Close tabs before the daemon stops so open SSE streams don't stall its graceful shutdown.
    for (const p of context.pages()) await p.close();
    expect(errors, 'uncaught errors in the dashboard').toEqual([]);
  },
});

export { expect };

/** An agent's row on the roster. */
export const agentRow = (page, name) => page.locator(`.agent-row[data-agent="${name}"]`);

/** One session of the open agent's conversation. */
export const session = (page, runId) => page.locator(`.session[data-run-id="${runId}"]`);

/** Open an agent's page straight from its URL. */
export async function openAgent(page, fleet, name, panel) {
  await page.goto(`${fleet.baseURL}/#/agents/${encodeURIComponent(name)}${panel ? '/' + panel : ''}`);
  await expect(page.locator('#agentName')).toHaveText(name);
}
