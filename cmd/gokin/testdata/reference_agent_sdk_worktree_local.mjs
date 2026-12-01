import assert from 'node:assert/strict';
import { execFileSync } from 'node:child_process';
import { mkdirSync, mkdtempSync, realpathSync, rmSync, writeFileSync } from 'node:fs';
import { createServer } from 'node:http';
import { tmpdir } from 'node:os';
import { dirname, join } from 'node:path';
import { pathToFileURL } from 'node:url';

const { query } = await import(pathToFileURL(join(
  process.env.GOKIN_AGENT_SDK_REFERENCE, 'node_modules/@anthropic-ai/claude-agent-sdk/sdk.mjs',
)).href);
const reference = process.env.GOKIN_CLAUDE_REFERENCE_BINARY;
const mode = process.argv[2];
const modes = {
  'worktree-local-nested': { role: 'root', markers: ['ROOT', 'NESTED'] },
  'worktree-local-linked': { role: 'root', markers: ['ROOT', 'LINKED'] },
  'worktree-local-excluded': { role: 'project', markers: ['PROJECT'], sources: ['user', 'project'] },
  'worktree-local-legacy': { role: 'nested', markers: ['NESTED'] },
  'worktree-local-untrusted': { markers: [], trusted: false },
};
const scenario = modes[mode];
const nativeFallback = !reference && process.platform === 'win32';
const parent = realpathSync(mkdtempSync(join(tmpdir(), 'gokin-sdk-worktree-local-')));
const repo = join(parent, 'main checkout');
const linked = join(parent, 'linked checkout');
const nested = join(repo, 'packages', 'nested');
const user = join(parent, 'claude');
const config = join(parent, 'fixture.yaml');
const cwd = mode === 'worktree-local-linked' ? linked : nested;
const cleanEnv = {
  ...Object.fromEntries(Object.entries(process.env).filter(
    ([key]) => !/(KEY|TOKEN|SECRET|PASSWORD|CREDENTIAL|AUTHORIZATION|CLAUDECODE|^GIT_)/i.test(key),
  )),
  HOME: parent, CLAUDE_CONFIG_DIR: user, XDG_CONFIG_HOME: join(parent, 'config'), XDG_DATA_HOME: join(parent, 'data'),
};
function write(path, value) {
  mkdirSync(dirname(path), { recursive: true });
  writeFileSync(path, value, { mode: 0o600 });
}
function git(...args) {
  execFileSync('git', ['-c', `core.hooksPath=${process.platform === 'win32' ? 'NUL' : '/dev/null'}`,
    '-c', 'user.name=Fixture', '-c', 'user.email=fixture@example.invalid', ...args],
    { cwd: repo, env: cleanEnv, stdio: 'pipe' });
}
function settings(dir, name, role, marker) {
  const hook = { hookSpecificOutput: { hookEventName: 'UserPromptSubmit', additionalContext: 'FIXTURE_HOOK_' + marker } };
  write(join(dir, '.claude', name), JSON.stringify({
    agent: 'fixture-' + role,
    hooks: { UserPromptSubmit: [{ hooks: [
      { type: 'command', command: "printf '%s' '" + JSON.stringify(hook) + "'" },
    ] }] },
  }));
}
const tools = { root: 'Read', nested: 'Grep', linked: 'Write', project: 'Glob' };
const requests = [];
const failures = [];
const server = createServer(async (req, res) => {
  try {
    assert.equal(req.headers['x-api-key'], 'fixture-local-key');
    let body = '';
    for await (const chunk of req) body += chunk;
    const request = JSON.parse(body);
    requests.push({
      tools: (request.tools ?? []).map(tool => tool.name.toLowerCase()).sort(),
      role: JSON.stringify(request.system ?? '').match(/FIXTURE_ROLE_(ROOT|NESTED|LINKED|PROJECT)/)?.[1],
      hooks: [...new Set((JSON.stringify(request.messages).match(/FIXTURE_HOOK_(ROOT|NESTED|LINKED|PROJECT)/g) ?? [])
        .map(name => name.replace('FIXTURE_HOOK_', '')))].sort(),
    });
    res.writeHead(200, { 'Content-Type': 'text/event-stream' });
    const emit = (event, data) => res.write(`event: ${event}\ndata: ${JSON.stringify(data)}\n\n`);
    emit('message_start', { type: 'message_start', message: {
      id: 'fixture-worktree-local', type: 'message', role: 'assistant', model: request.model, content: [],
      usage: { input_tokens: 15, output_tokens: 0 },
    }});
    emit('content_block_start', { type: 'content_block_start', index: 0, content_block: { type: 'text', text: '' } });
    emit('content_block_delta', { type: 'content_block_delta', index: 0, delta: { type: 'text_delta', text: 'FIXTURE_WORKTREE_OK' } });
    emit('content_block_stop', { type: 'content_block_stop', index: 0 });
    emit('message_delta', { type: 'message_delta', delta: { stop_reason: 'end_turn' }, usage: { output_tokens: 4 } });
    emit('message_stop', { type: 'message_stop' });
    res.end();
  } catch (error) {
    failures.push(error);
    res.writeHead(400).end('{}');
  }
});
let q;
const timer = setTimeout(() => q?.close(), 24_000);
try {
  mkdirSync(nested, { recursive: true });
  git('init', '-q');
  git('commit', '--allow-empty', '--no-gpg-sign', '-qm', 'fixture');
  git('worktree', 'add', '-qb', 'fixture-linked', linked);
  for (const [role, tool] of Object.entries(tools)) {
    write(join(user, 'agents', role + '.md'),
      `---\nname: fixture-${role}\ndescription: Fixture profile\ntools: ${tool}\n---\nFIXTURE_ROLE_${role.toUpperCase()}\n`);
  }
  if (mode !== 'worktree-local-legacy') settings(repo, 'settings.local.json', 'root', 'ROOT');
  settings(nested, 'settings.local.json', 'nested', 'NESTED');
  settings(nested, 'settings.json', 'project', 'PROJECT');
  settings(linked, 'settings.local.json', 'linked', 'LINKED');
  write(config, [
    'api: {active_provider: glm, glm_key: fixture-local-key}',
    'model: {provider: glm, name: glm-5.3, fallback_providers: []}',
    'engine: {mode: tools}',
    'context: {enable_auto_summary: false}',
    'done_gate: {enabled: false}',
    'session: {enabled: false}',
    'mcp: {enabled: false}',
    'memory: {enabled: false}',
    'session_memory: {enabled: false}',
    `hooks: {enabled: true, trusted_workspaces: ${JSON.stringify(scenario.trusted === false ? [] : [cwd])}}`,
  ].join('\n'));
  await new Promise((resolve, reject) => server.listen(0, '127.0.0.1', resolve).once('error', reject));
  const url = `http://127.0.0.1:${server.address().port}`;
  q = query({ prompt: 'Report the test checkout status.', options: {
    cwd, pathToClaudeCodeExecutable: reference ?? process.env.GOKIN_REFERENCE_BINARY,
    env: {
      ...cleanEnv,
      ...(reference ? { ANTHROPIC_API_KEY: 'fixture-local-key', ANTHROPIC_BASE_URL: url,
        CLAUDE_CODE_DISABLE_NONESSENTIAL_TRAFFIC: '1', ENABLE_TOOL_SEARCH: 'false' } : {}),
    },
    settingSources: scenario.sources ?? ['user', 'project', 'local'],
    allowedTools: Object.values(tools),
    ...(reference ? { tools: Object.values(tools), persistSession: false, systemPrompt: { type: 'preset', preset: 'claude_code' } } : {
      extraArgs: { config, 'base-url': url, 'no-self-review': null, 'deferred-schemas=false': null, tools: 'read,grep,write,glob' },
    }),
    stderr: value => process.stderr.write(value),
  }});
  let result;
  for await (const message of q) if (message.type === 'result') result = message.result;
  assert.equal(result, 'FIXTURE_WORKTREE_OK');
  assert.equal(requests.length, 1);
  const request = requests[0];
  if (!reference) {
    const role = nativeFallback && scenario.role === 'root' ? (mode === 'worktree-local-linked' ? 'linked' : 'nested') : scenario.role;
    assert.deepEqual(request.tools, (role ? [tools[role].toLowerCase()] : Object.values(tools).map(tool => tool.toLowerCase())).sort());
    assert.equal(request.role, role?.toUpperCase());
    const hooks = scenario.markers.filter(marker => !nativeFallback || marker !== 'ROOT');
    if (mode === 'worktree-local-nested' || mode === 'worktree-local-legacy') hooks.push('PROJECT');
    assert.deepEqual(request.hooks, hooks.sort());
  }
  console.log(JSON.stringify({ mode, ...request, passed: true }));
} catch (error) {
  for (const failure of failures) console.error(failure);
  console.error(JSON.stringify(requests), error);
  process.exitCode = 1;
} finally {
  clearTimeout(timer);
  q?.close();
  server.closeAllConnections();
  await new Promise(resolve => server.close(resolve));
  rmSync(parent, { recursive: true, force: true, maxRetries: 5 });
}
