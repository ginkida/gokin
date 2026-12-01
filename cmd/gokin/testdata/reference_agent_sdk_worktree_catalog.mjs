import assert from 'node:assert/strict';
import { execFileSync } from 'node:child_process';
import { mkdirSync, mkdtempSync, realpathSync, rmSync, writeFileSync } from 'node:fs';
import { tmpdir } from 'node:os';
import { dirname, join } from 'node:path';
import { pathToFileURL } from 'node:url';

const { query } = await import(pathToFileURL(join(
  process.env.GOKIN_AGENT_SDK_REFERENCE, 'node_modules/@anthropic-ai/claude-agent-sdk/sdk.mjs',
)).href);
const root = realpathSync(mkdtempSync(join(tmpdir(), 'gokin-sdk-worktree-catalog-')));
const primary = join(root, 'repo');
const linked = join(root, 'linked');
const own = join(root, 'own');
const mixed = join(root, 'mixed');
const git = (...args) => execFileSync('git', args, { cwd: primary, stdio: 'pipe' });
const write = (path, text) => {
  mkdirSync(dirname(path), { recursive: true });
  writeFileSync(path, text, { mode: 0o600 });
};
const catalogFixture = (directory, label) => {
  write(join(directory, '.claude', 'agents', label + '-agent.md'),
    `---\nname: ${label}-agent\ndescription: Fixture agent\ntools: Read\n---\nInspect the fixture.\n`);
  write(join(directory, '.claude', 'skills', label + '-skill', 'SKILL.md'),
    `---\nname: ${label}-skill\ndescription: Fixture skill\n---\nInspect the fixture.\n`);
  write(join(directory, '.claude', 'commands', label + '-command.md'), 'Inspect the fixture.');
};
mkdirSync(primary);
git('init', '-qb', 'main');
git('-c', 'user.name=Fixture', '-c', 'user.email=fixture@example.invalid', 'commit', '--allow-empty', '-qm', 'base');
git('worktree', 'add', '--detach', linked);
git('worktree', 'add', '--detach', own);
git('worktree', 'add', '--detach', mixed);
catalogFixture(primary, 'fixture-parent');
catalogFixture(own, 'fixture-local');
mkdirSync(join(mixed, '.claude', 'skills'), { recursive: true });
const config = join(root, 'gokin.yaml');
write(config, 'api: {active_provider: glm, glm_key: fixture-local-key}\nmodel: {provider: glm, name: glm-5.3, fallback_providers: []}\nhooks: {enabled: false}\nmcp: {enabled: false}\n');
const env = {
  ...Object.fromEntries(Object.entries(process.env).filter(([key]) => !/(KEY|TOKEN|SECRET|PASSWORD|CREDENTIAL|AUTHORIZATION|CLAUDECODE)/i.test(key))),
  HOME: root, CLAUDE_CONFIG_DIR: join(root, 'claude'), XDG_CONFIG_HOME: join(root, 'config'),
  XDG_DATA_HOME: join(root, 'data'), ANTHROPIC_API_KEY: 'fixture-not-a-real-key',
  ANTHROPIC_BASE_URL: 'http://127.0.0.1:9', CLAUDE_CODE_DISABLE_NONESSENTIAL_TRAFFIC: '1',
  DISABLE_TELEMETRY: '1',
};
try {
  for (const [cwd, settings, expectedAgents, expectedCommands, launchName] of [
    [linked, ['project'], ['fixture-parent-agent'], ['fixture-parent-command', 'fixture-parent-skill']],
    [own, ['project'], ['fixture-local-agent'], ['fixture-local-command', 'fixture-local-skill']],
    [mixed, ['project'], ['fixture-parent-agent'], ['fixture-parent-command']],
    [linked, [], [], []],
    [primary, ['project'], ['fixture-parent-agent'], ['fixture-parent-command', 'fixture-parent-skill'], 'fixture-launch'],
  ]) {
    const done = Promise.withResolvers();
    const q = query({
      prompt: (async function* () { await done.promise; })(),
      options: {
        cwd, settingSources: settings, env, persistSession: false,
        pathToClaudeCodeExecutable: process.env.GOKIN_REFERENCE_BINARY,
        extraArgs: {
          ...(process.env.GOKIN_USE_CLAUDE_REFERENCE === '1' ? {} : { config }),
          ...(launchName ? { worktree: launchName } : {}),
        },
        stderr: message => process.stderr.write(message),
      },
    });
    const timer = setTimeout(() => q.close(), 8000);
    try {
      const agents = (await q.supportedAgents()).map(entry => entry.name).filter(name => name.startsWith('fixture-')).sort();
      const commands = (await q.supportedCommands()).map(entry => entry.name).filter(name => name.startsWith('fixture-')).sort();
      assert.deepEqual(agents, expectedAgents);
      assert.deepEqual(commands, expectedCommands);
      console.log(JSON.stringify({ checkout: launchName ?? cwd.split('/').at(-1), settings, agents, commands }));
    } finally {
      clearTimeout(timer);
      done.resolve();
      q.close();
    }
  }
} finally {
  rmSync(root, {recursive: true, force: true, maxRetries: 5});
}
