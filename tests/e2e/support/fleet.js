// Test harness: boots an isolated `fleet daemon` per test and exposes helpers.
//
// Runs come from `script`-harness agents (plain /bin/sh), so every session is real
// (real runtime, SQLite, WS, `fleet ask` parking, web.token auth) yet finishes in milliseconds.
import { test as base, expect } from '@playwright/test';
import { spawn } from 'node:child_process';
import { mkdtemp, mkdir, readFile, rm, writeFile } from 'node:fs/promises';
import { existsSync } from 'node:fs';
import { createServer } from 'node:net';
import { tmpdir } from 'node:os';
import path from 'node:path';
import { fileURLToPath } from 'node:url';

const repoRoot = path.resolve(path.dirname(fileURLToPath(import.meta.url)), '../../..');
export const FLEET_BIN = process.env.FLEET_BIN || path.join(repoRoot, 'target/fleet');

const TERMINAL = ['completed', 'failed', 'timed_out', 'skipped', 'cancelled', 'interrupted', 'parked'];

export const AGENTS = {
  'perf-check': {
    description: 'Checks p95 latency against baseline',
    script: `
echo "FLEET_SESSION_ID=sess-perf"
if [ -n "\${FLEET_RESUME_SESSION_ID:-}" ]; then
  echo "FLEET_SUMMARY=Follow-up done on $FLEET_RESUME_SESSION_ID"
  exit 0
fi
echo 'FLEET_TOOL={"id":"t1","name":"Bash","input":{"command":"curl -s localhost:8080/metrics | grep p95","description":"Read p95"}}'
"${FLEET_BIN}" memory append "p95 baseline is 118ms" --agent >/dev/null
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
  'ops': {
    description: 'Fleet operations coordinator',
    channel: 'telegram_default',
    capabilities: ['dispatch_agents', 'manage_schedules', 'write_shared_memory'],
    script: `
echo "FLEET_SESSION_ID=sess-ops"
if [ -n "\${FLEET_RESUME_SESSION_ID:-}" ]; then
  echo "FLEET_SUMMARY=still here: $FLEET_RESUME_PROMPT"
  exit 0
fi
marker=$(printf '%s' "\${FLEET_BRIEFING:-}" | grep -o 'MARKER-[A-Z][A-Z]*' | head -1)
echo "FLEET_SUMMARY=heard: \${FLEET_MESSAGE:-nothing} | memory: \${marker:-none}"`,
  },
  'nightly': {
    description: 'Nightly dependency workspace',
    script: `echo "FLEET_SUMMARY=audited"`,
    routines: {
      audit: {
        description: 'Nightly dependency audit',
        schedule: '0 3 * * *',
        script: `echo "FLEET_SUMMARY=audited"`,
      },
    },
  },
  'long-haul': {
    description: 'Long-running agent used for live supervision',
    overlap: 'allow',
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

function agentFile(name, { description, script, channel = null, capabilities = [], overlap = 'skip' }) {
  const capsYaml = capabilities.length ? `[${capabilities.join(', ')}]` : '[]';
  return `---
name: ${name}
description: ${description}
harness: script
model: null
effort: null
repo: null
workspace: readonly
delivery: report
permissions: workspace-write
handoff_default: null
channel: ${channel || 'null'}
capabilities: ${capsYaml}
overlap: ${overlap}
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

function routineFile(name, { description, schedule = null, script }) {
  return `---
name: ${name}
description: ${description}
schedule: ${schedule ? JSON.stringify(schedule) : 'null'}
overlap: skip
missed_schedule: coalesce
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
    throw new Error(`fleet binary not found at ${FLEET_BIN}; run \`make build\` (or \`make e2e\`) first`);
  }
  const home = reuse?.home || await mkdtemp(path.join(tmpdir(), 'fleet-e2e-'));
  const agentsDir = path.join(home, 'agents');
  if (!reuse) {
    await mkdir(agentsDir, { recursive: true });
    for (const [name, def] of Object.entries(AGENTS)) {
      const agentDir = path.join(agentsDir, name);
      await mkdir(agentDir, { recursive: true });
      await writeFile(path.join(agentDir, 'agent.md'), agentFile(name, def));
      if (def.routines) {
        const routinesDir = path.join(agentDir, 'routines');
        await mkdir(routinesDir, { recursive: true });
        for (const [rName, rDef] of Object.entries(def.routines)) {
          await writeFile(path.join(routinesDir, `${rName}.md`), routineFile(rName, rDef));
        }
      }
    }
  }
  const port = reuse?.port || await freePort();
  const baseEnv = Object.fromEntries(
    Object.entries(process.env).filter(([k]) => !k.startsWith('FLEET_')),
  );
  const env = {
    ...baseEnv,
    HOME: home,
    FLEET_HOME: home,
    FLEET_AGENTS_DIR: agentsDir,
    FLEET_ADMIN_SOCKET: path.join(home, 'admin.sock'),
    FLEET_AGENT_SOCKET: path.join(home, 'agent.sock'),
    FLEET_PORT: String(port),
    FLEET_DISABLE_MACOS_NOTIFICATIONS: '1',
    RUST_LOG: process.env.RUST_LOG || 'warn',
  };
  const proc = spawn(FLEET_BIN, ['daemon'], { env, stdio: ['ignore', 'pipe', 'pipe'] });
  let log = '';
  proc.stdout.on('data', (d) => { log += d; });
  proc.stderr.on('data', (d) => { log += d; });

  const baseURL = `http://127.0.0.1:${port}`;
  const tokenPath = path.join(home, 'web.token');
  const deadline = Date.now() + 10_000;
  let token = '';
  for (;;) {
    if (proc.exitCode !== null) throw new Error(`fleet daemon exited early (${proc.exitCode}):\n${log}`);
    try {
      if (!token && existsSync(tokenPath)) {
        token = (await readFile(tokenPath, 'utf8')).trim();
      }
      if (token) {
        const res = await fetch(`${baseURL}/api/health`, {
          headers: { authorization: `Bearer ${token}` },
        });
        if (res.ok) break;
      }
    } catch (_) { /* not listening yet */ }
    if (Date.now() > deadline) throw new Error(`fleet daemon never became ready:\n${log}`);
    await new Promise((r) => setTimeout(r, 40));
  }
  return { home, port, baseURL, token, env, proc, log: () => log };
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
    this.token = daemon.token;
  }

  async restart() {
    await killDaemon(this.daemon);
    const next = await startDaemon({ home: this.daemon.home, port: this.daemon.port });
    const log = this.daemon.log;
    Object.assign(this.daemon, next, { log: () => log() + next.log() });
    this.token = next.token;
  }

  async writeMemory(p, content) {
    return this.api('/api/memory/file', { method: 'PUT', body: { path: p, content } });
  }

  async api(p, { method = 'GET', body } = {}) {
    const headers = { authorization: `Bearer ${this.token}` };
    if (body) headers['content-type'] = 'application/json';
    const res = await fetch(this.baseURL + p, {
      method,
      headers,
      body: body ? JSON.stringify(body) : undefined,
    });
    const text = await res.text();
    if (!res.ok) throw new Error(`${method} ${p} -> ${res.status}: ${text}`);
    return text ? JSON.parse(text) : null;
  }

  async trigger(agent) {
    return this.api(`/api/agents/${encodeURIComponent(agent)}/run`, { method: 'POST', body: {} });
  }

  async waitForRun(id, statuses = TERMINAL, timeoutMs = 10_000) {
    const deadline = Date.now() + timeoutMs;
    for (;;) {
      const { session: s } = await this.api(`/api/sessions/${encodeURIComponent(id)}`);
      if (statuses.includes(s.status)) return s;
      if (Date.now() > deadline) throw new Error(`session ${id} stuck in ${s.status}, wanted ${statuses.join('|')}`);
      await new Promise((r) => setTimeout(r, 50));
    }
  }

  async runToEnd(agent, statuses) {
    const s = await this.trigger(agent);
    return this.waitForRun(s.id, statuses);
  }

  async message(agent, text, mode) {
    const resp = await this.api(`/api/agents/${encodeURIComponent(agent)}/messages`, { method: 'POST', body: { text, mode } });
    return { ...resp, run_id: resp.session_id };
  }

  async pendingMessages() {
    return this.api('/api/questions?pending=true');
  }
}

export const test = base.extend({
  // biome-ignore lint/correctness/noEmptyPattern: Playwright requires object destructuring for fixture arguments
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
  page: async ({ page, context, fleet }, use) => {
    const errors = [];
    const watch = (p) => p.on('pageerror', (e) => errors.push(`${p.url()}: ${e.message}`));
    watch(page);
    context.on('page', watch);
    // Authenticate browser context through the real /auth?token=... cookie exchange.
    await page.goto(`${fleet.baseURL}/auth?token=${encodeURIComponent(fleet.token)}`);
    await use(page);
    for (const p of context.pages()) await p.close();
    expect(errors, 'uncaught errors in the dashboard').toEqual([]);
  },
});

export { expect };

export const agentRow = (page, name) => page.locator(`.agent-row[data-agent="${name}"]`);
export const session = (page, runId) => page.locator(`.session[data-run-id="${runId}"]`);

export async function openAgent(page, fleet, name, panel) {
  await page.goto(`${fleet.baseURL}/#/agents/${encodeURIComponent(name)}${panel ? `/${panel}` : ''}`);
  await expect(page.locator('#agentName')).toHaveText(name);
}

export async function openMonitors(page, fleet) {
  await page.goto(`${fleet.baseURL}/#/monitors`);
  await expect(page.locator('#view-roster')).toHaveClass(/active/);
}
