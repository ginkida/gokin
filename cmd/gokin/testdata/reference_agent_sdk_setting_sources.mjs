import assert from 'node:assert/strict';
import { mkdirSync, mkdtempSync, realpathSync, rmSync, writeFileSync } from 'node:fs';
import { createServer } from 'node:http';
import { tmpdir } from 'node:os';
import { dirname, join } from 'node:path';
import { pathToFileURL } from 'node:url';

const { query } = await import(pathToFileURL(join(
  process.env.GOKIN_AGENT_SDK_REFERENCE, 'node_modules/@anthropic-ai/claude-agent-sdk/sdk.mjs',
)).href);
const cases = {
  'sources-default': { expected: ['user', 'project', 'local'] },
  'sources-empty': { selected: [], expected: [] },
  'sources-user': { selected: ['user'], expected: ['user'] },
  'sources-project': { selected: ['project'], expected: ['project'] },
  'sources-local': { selected: ['local'], expected: ['local'] },
  'sources-reverse': { selected: ['local', 'project', 'user'], expected: ['user', 'project', 'local'] },
  'sources-invalid': { selected: ['managed'] },
};
const mode = process.argv[2];
const { selected, expected } = cases[mode];
const root = realpathSync(mkdtempSync(join(tmpdir(), 'gokin-sdk-setting-sources-')));
const work = join(root, 'work');
const user = join(root, 'claude');
const extra = join(root, 'additional');
const config = join(root, 'fixture.yaml');
function write(path, content) {
  mkdirSync(dirname(path), { recursive: true });
  writeFileSync(path, content, { mode: 0o600 });
}
write(config, [
  'api: {active_provider: glm, glm_key: fixture-local-key}',
  'model: {provider: glm, name: glm-5.3, fallback_providers: []}',
  'engine: {mode: tools}',
  'context: {enable_auto_summary: false}',
  'done_gate: {enabled: false}',
  'session: {enabled: false}',
  'mcp: {enabled: false}',
  `hooks: {enabled: true, trusted_workspaces: [${JSON.stringify(work)}]}`,
  'memory: {enabled: false}',
  'session_memory: {enabled: false}',
].join('\n'));
const settings = (path, scope) => write(path, JSON.stringify({
  hooks: { UserPromptSubmit: [{ hooks: [{ type: 'command', command: "printf '%s' '" + JSON.stringify({
    hookSpecificOutput: { hookEventName: 'UserPromptSubmit', additionalContext: 'FIXTURE_HOOK_' + scope.toUpperCase() },
  }) + "'" }] }] },
}));
settings(join(user, 'settings.json'), 'user');
settings(join(work, '.claude', 'settings.json'), 'project');
settings(join(work, '.claude', 'settings.local.json'), 'local');
write(join(user, 'CLAUDE.md'), 'FIXTURE_INSTRUCTION_USER\n');
write(join(work, 'CLAUDE.md'), 'FIXTURE_INSTRUCTION_PROJECT\n');
write(join(work, 'CLAUDE.local.md'), 'FIXTURE_INSTRUCTION_LOCAL\n');
write(join(work, '.claude', 'rules', 'fixture.md'), 'FIXTURE_RULE_PROJECT\n');
write(join(work, '.claude', 'rules', 'scoped.md'), '---\npaths: ["src/**"]\n---\nFIXTURE_PATH_SCOPED_RULE\n');
write(join(user, 'rules', 'fixture.md'), 'FIXTURE_RULE_USER\n');
write(join(work, 'GOKIN.local.md'), 'FIXTURE_NATIVE_INSTRUCTIONS\n');
for (const [dir, scope] of [[user, 'user'], [join(work, '.claude'), 'project'], [join(extra, '.claude'), 'additional']]) {
  write(join(dir, 'agents', scope + '.md'), `---\nname: fixture-${scope}-agent\ndescription: Fixture agent\n---\nFixture body\n`);
  write(join(dir, 'commands', 'fixture-' + scope + '-command.md'), '---\ndescription: Fixture command\n---\nFixture body\n');
  const skill = 'fixture-' + scope + '-skill';
  write(join(dir, 'skills', skill, 'SKILL.md'), `---\nname: ${skill}\ndescription: Fixture skill\n---\nFixture body\n`);
}
const env = {
  ...Object.fromEntries(Object.entries(process.env).filter(
    ([key]) => !/(KEY|TOKEN|SECRET|PASSWORD|CREDENTIAL|AUTHORIZATION|CLAUDECODE|^GIT_)/i.test(key),
  )),
  HOME: root, CLAUDE_CONFIG_DIR: user, XDG_CONFIG_HOME: join(root, 'config'), XDG_DATA_HOME: join(root, 'data'),
};
const failures = [];
let requests = 0;
const server = createServer(async (req, res) => {
  try {
    assert.equal(req.headers['x-api-key'], 'fixture-local-key');
    let body = '';
    for await (const chunk of req) body += chunk;
    const request = JSON.parse(body);
    requests++;
    assert.ok(expected, 'invalid selection reached the provider');
    const context = JSON.stringify(request);
    for (const scope of ['user', 'project', 'local']) {
      const upper = scope.toUpperCase();
      for (const kind of scope === 'local' ? ['INSTRUCTION', 'HOOK'] : ['INSTRUCTION', 'HOOK', 'RULE']) {
        assert.equal(context.includes('FIXTURE_' + kind + '_' + upper), expected.includes(scope), kind + ' ' + scope);
      }
    }
    assert.match(context, /FIXTURE_NATIVE_INSTRUCTIONS/);
    assert.doesNotMatch(context, /FIXTURE_PATH_SCOPED_RULE/);
    res.writeHead(200, { 'Content-Type': 'text/event-stream' });
    const emit = (event, value) => res.write(`event: ${event}\ndata: ${JSON.stringify(value)}\n\n`);
    emit('message_start', { type: 'message_start', message: {
      id: 'fixture-sources', type: 'message', role: 'assistant', model: request.model, content: [],
      usage: { input_tokens: 10, output_tokens: 0 },
    }});
    emit('content_block_start', { type: 'content_block_start', index: 0, content_block: { type: 'text', text: '' } });
    emit('content_block_delta', { type: 'content_block_delta', index: 0, delta: { type: 'text_delta', text: 'FIXTURE_SOURCES_OK' } });
    emit('content_block_stop', { type: 'content_block_stop', index: 0 });
    emit('message_delta', { type: 'message_delta', delta: { stop_reason: 'end_turn' }, usage: { output_tokens: 3 } });
    emit('message_stop', { type: 'message_stop' });
    res.end();
  } catch (error) {
    failures.push(error);
    res.writeHead(400).end('{}');
  }
});
let q;
const timer = setTimeout(() => q?.close(), 22_000);
try {
  await new Promise((resolve, reject) => server.listen(0, '127.0.0.1', resolve).once('error', reject));
  q = query({ prompt: 'Check selected source configuration', options: {
    cwd: work, env, pathToClaudeCodeExecutable: process.env.GOKIN_REFERENCE_BINARY,
    settingSources: selected,
    agents: { 'fixture-sdk-agent': { description: 'Explicit agent', prompt: 'Fixture SDK definition' } },
    extraArgs: { config, 'base-url': `http://127.0.0.1:${server.address().port}`,
      'add-dir': extra, 'no-self-review': null, 'deferred-schemas=false': null, tools: 'read,skill,task' },
    stderr: value => process.stderr.write(value),
  }});
  if (!expected) {
    await assert.rejects(async () => {
      for await (const message of q) {
        if (message.type === 'result' && !message.is_error) throw new Error('unexpected successful result');
      }
    }, /setting-sources/);
    assert.equal(requests, 0);
  } else {
    const sources = ['user', 'project', 'additional'].filter(scope => expected.includes(scope === 'additional' ? 'project' : scope));
    const agents = (await q.supportedAgents()).map(entry => entry.name).filter(name => name.startsWith('fixture-')).sort();
    assert.deepEqual(agents, ['fixture-sdk-agent', ...sources.map(scope => 'fixture-' + scope + '-agent')].sort());
    const commands = (await q.supportedCommands()).map(entry => entry.name).filter(name => name.startsWith('fixture-')).sort();
    assert.deepEqual(commands, sources.flatMap(scope => ['fixture-' + scope + '-command', 'fixture-' + scope + '-skill']).sort());
    const results = [];
    for await (const message of q) if (message.type === 'result') results.push(message);
    assert.equal(results.length, 1);
    assert.equal(results[0].result, 'FIXTURE_SOURCES_OK');
    assert.equal(requests, 1);
  }
  console.log(JSON.stringify({ mode, requests, passed: true }));
} catch (error) {
  for (const failure of failures) console.error(failure);
  console.error(error);
  process.exitCode = 1;
} finally {
  clearTimeout(timer);
  q?.close();
  server.closeAllConnections();
  await new Promise(resolve => server.close(resolve));
  rmSync(root, { recursive: true, force: true, maxRetries: 5 });
}
