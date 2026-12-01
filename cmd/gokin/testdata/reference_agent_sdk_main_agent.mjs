import assert from 'node:assert/strict';
import { randomUUID } from 'node:crypto';
import { execFile } from 'node:child_process';
import { promisify } from 'node:util';
import { mkdirSync, mkdtempSync, readFileSync, realpathSync, rmSync, unlinkSync, writeFileSync } from 'node:fs';
import { createServer } from 'node:http';
import { tmpdir } from 'node:os';
import { join } from 'node:path';
import { pathToFileURL } from 'node:url';

const { query } = await import(pathToFileURL(join(
  process.env.GOKIN_AGENT_SDK_REFERENCE, 'node_modules/@anthropic-ai/claude-agent-sdk/sdk.mjs',
)).href);
const root = realpathSync(mkdtempSync(join(tmpdir(), 'gokin-sdk-main-agent-')));
const work = join(root, 'work');
const agentsDir = join(work, '.claude', 'agents');
const config = join(root, 'fixture.yaml');
const data = join(root, 'data');
const mode = process.argv[2];
const settings = mode === 'main-agent-settings';
const userConfig = join(root, 'claude');
mkdirSync(userConfig, { recursive: true });
mkdirSync(agentsDir, { recursive: true });
writeFileSync(config, [
  'api: {active_provider: glm, glm_key: fixture-local-key}',
  'model: {provider: glm, name: glm-5.3, fallback_providers: []}',
  'engine: {mode: tools}',
  'context: {enable_auto_summary: false}',
  'done_gate: {enabled: false}',
  'session: {enabled: true, auto_load: false}',
  'mcp: {enabled: false}',
  settings ? `hooks: {enabled: false, trusted_workspaces: [${JSON.stringify(work)}]}` : 'hooks: {enabled: false}',
  'memory: {enabled: false}',
  'session_memory: {enabled: false}',
].join('\n'), { mode: 0o600 });
const name = 'fixture-reviewer';
const role = {
  description: 'Main session review',
  model: 'haiku', effort: 'xhigh',
  tools: ['Read', 'Write'], disallowedTools: ['Write'],
  initialPrompt: 'MAIN_AGENT_INITIAL_FIXTURE',
  prompt: 'MAIN_AGENT_ROLE_FIXTURE',
};
const markdown = tools =>
  `---\nname: ${name}\ndescription: Main session review\ntools: ${tools}\nmodel: haiku\neffort: xhigh\ninitialPrompt: MAIN_AGENT_INITIAL_FIXTURE\n---\nMAIN_AGENT_ROLE_FIXTURE\n`;
const roleFile = join(agentsDir, 'reviewer.md');
const resume = mode === 'main-agent-resume';
const cli = mode === 'main-agent-cli';
const override = mode === 'main-agent-sdk-override';
if (resume || cli || settings) writeFileSync(roleFile, markdown('Read'));
if (settings || cli) writeFileSync(join(userConfig, 'settings.json'), JSON.stringify({ agent: 'Plan' }));
if (settings) {
  writeFileSync(join(work, '.claude', 'settings.json'), JSON.stringify({ agent: 'Explore' }));
  writeFileSync(join(work, '.claude', 'settings.local.json'), JSON.stringify({ agent: name }));
}
const env = Object.fromEntries(Object.entries(process.env).filter(
  ([key]) => !/(KEY|TOKEN|SECRET|PASSWORD|CREDENTIAL|AUTHORIZATION|CLAUDECODE|^GIT_)/i.test(key),
));
const requests = [];
const serverErrors = [];
const server = createServer(async (req, res) => {
  try {
    assert.equal(req.headers['x-api-key'], 'fixture-local-key');
    let body = '';
    for await (const chunk of req) body += chunk;
    const request = JSON.parse(body);
    requests.push(request);
    const index = requests.length;
    assert.deepEqual(request.tools.map(tool => tool.name), ['read']);
    if (index === 4 && resume) {
      assert.equal(request.model, 'glm-5.3');
      assert.doesNotMatch(JSON.stringify(request.system), /MAIN_AGENT_ROLE_FIXTURE/);
      assert.match(JSON.stringify(request.system), /You are Gokin/);
    } else {
      assert.equal(request.model, resume || cli || settings ? 'glm-5.3-flash' : 'glm-5.3');
      assert.equal(request.output_config.effort, 'max');
      assert.match(JSON.stringify(request.system), override ? /EXPLICIT_MAIN_SYSTEM/ : /MAIN_AGENT_ROLE_FIXTURE/);
      if (override) assert.doesNotMatch(JSON.stringify(request.system), /MAIN_AGENT_ROLE_FIXTURE/);
      assert.doesNotMatch(JSON.stringify(request.system), /You are Gokin/);
    }
    const current = JSON.stringify(request.messages.at(-1));
    const expected = [/MAIN_AGENT_INITIAL_FIXTURE/, /FIRST_MAIN_AGENT_REQUEST/, /SECOND_MAIN_AGENT_REQUEST/, /FALLBACK_MAIN_AGENT_REQUEST/];
    assert.match(current, expected[index - 1]);
    if (index === 1) {
      assert.doesNotMatch(current, /FIRST_MAIN_AGENT_REQUEST/);
    } else {
      assert.doesNotMatch(current, /MAIN_AGENT_INITIAL_FIXTURE/);
      assert.match(JSON.stringify(request.messages), /MAIN_AGENT_INITIAL_FIXTURE/);
    }
    res.writeHead(200, { 'Content-Type': 'text/event-stream' });
    const emit = (event, data) => res.write(`event: ${event}\ndata: ${JSON.stringify(data)}\n\n`);
    emit('message_start', { type: 'message_start', message: {
      id: `fixture-main-${index}`, type: 'message', role: 'assistant', model: request.model, content: [],
      usage: { input_tokens: 15, output_tokens: 0 },
    }});
    emit('content_block_start', { type: 'content_block_start', index: 0, content_block: { type: 'text', text: '' } });
    emit('content_block_delta', { type: 'content_block_delta', index: 0, delta: { type: 'text_delta', text: 'MAIN_AGENT_OK' } });
    emit('content_block_stop', { type: 'content_block_stop', index: 0 });
    emit('message_delta', { type: 'message_delta', delta: { stop_reason: 'end_turn' }, usage: { output_tokens: 3 } });
    emit('message_stop', { type: 'message_stop' });
    res.end();
  } catch (error) {
    serverErrors.push(String(error));
    res.writeHead(400).end('{}');
  }
});
const id = randomUUID();
const options = {
  cwd: work, pathToClaudeCodeExecutable: process.env.GOKIN_REFERENCE_BINARY,
  env: { ...env, HOME: root, XDG_CONFIG_HOME: join(root, 'config'), XDG_DATA_HOME: data, CLAUDE_CONFIG_DIR: userConfig },
  extraArgs: { config, 'no-self-review': null, 'deferred-schemas=false': null, tools: 'read,write,bash' },
};
let q;
const timer = setTimeout(() => q?.close(), 35_000);
async function run(prompt, launch, { afterResult, fallback = false } = {}) {
  let stderr = '';
  q = query({ prompt, options: { ...options, ...launch, stderr: value => { stderr += value; process.stderr.write(value); } } });
  const results = [];
  for await (const message of q) {
    if (message.type === 'system' && message.subtype === 'init') {
      assert.equal(message.agent, fallback ? undefined : name);
      assert.deepEqual(message.tools, ['Read']);
    }
    if (message.type === 'result') {
      results.push(message);
      afterResult?.();
    }
  }
  q.close();
  if (fallback) assert.match(stderr, /Saved main agent.*unavailable/);
  assert.ok(results.length > 0);
  for (const message of results) {
    assert.equal(message.result, 'MAIN_AGENT_OK');
    assert.equal(message.session_id, id);
  }
  return results;
}
try {
  await new Promise((resolve, reject) => server.listen(0, '127.0.0.1', resolve).once('error', reject));
  options.extraArgs['base-url'] = `http://127.0.0.1:${server.address().port}`;
  if (cli) {
    const { stdout } = await promisify(execFile)(process.env.GOKIN_REFERENCE_BINARY, [
      '--print', '--config', config, '--base-url', options.extraArgs['base-url'],
      '--agent', name, '--no-session-persistence', '--no-self-review',
      '--deferred-schemas=false', '--tools', 'read,write,bash', '--output-format', 'json',
      '--', 'FIRST_MAIN_AGENT_REQUEST',
    ], { cwd: work, env: options.env, timeout: 25_000 });
    const result = JSON.parse(stdout);
    assert.equal(result.result, 'MAIN_AGENT_OK');
  } else if (settings) {
    await run('FIRST_MAIN_AGENT_REQUEST', { sessionId: id });
  } else if (resume) {
    await run('FIRST_MAIN_AGENT_REQUEST', { sessionId: id, agent: name });
    const stateFile = join(data, 'gokin', 'sessions', `${id}.json`);
    const state = JSON.parse(readFileSync(stateFile, 'utf8'));
    assert.equal(state.run_policy.main_agent, name);
    assert.deepEqual(state.run_policy.tool_ceiling, ['read']);
    assert.doesNotMatch(state.system_instruction, /MAIN_AGENT_ROLE_FIXTURE/);
    // A wider definition on disk cannot widen the saved session's tool floor.
    writeFileSync(roleFile, markdown('Read, Write'));
    writeFileSync(join(userConfig, 'settings.json'), JSON.stringify({ agent: 'Explore' }));
    await run('SECOND_MAIN_AGENT_REQUEST', { resume: id });
    unlinkSync(roleFile);
    await run('FALLBACK_MAIN_AGENT_REQUEST', { resume: id }, { fallback: true });
    q = query({ prompt: 'This explicit missing agent must stop before the model request.', options: {
      ...options, agent: name, stderr: value => process.stderr.write(value),
    }});
    await assert.rejects(async () => {
      for await (const message of q) if (message.type === 'result' && !message.is_error) throw new Error('unexpected successful result');
    }, /main agent.*unavailable/);
  } else {
    const first = Promise.withResolvers();
    async function* prompts() {
      yield { type: 'user', message: { role: 'user', content: 'FIRST_MAIN_AGENT_REQUEST' } };
      await first.promise;
      yield { type: 'user', message: { role: 'user', content: 'SECOND_MAIN_AGENT_REQUEST' } };
    }
    const results = await run(prompts(), { sessionId: id, agent: name, agents: { [name]: role }, model: 'glm-5.3', ...(override ? { systemPrompt: 'EXPLICIT_MAIN_SYSTEM' } : {}) }, { afterResult: first.resolve });
    assert.equal(results.length, 2);
  }
  assert.equal(requests.length, cli || settings ? 2 : resume ? 4 : 3);
  console.log(JSON.stringify({ mode, requests: requests.length, passed: true }));
} catch (error) {
  console.error(String(error), serverErrors);
  process.exitCode = 1;
} finally {
  clearTimeout(timer);
  q?.close();
  server.closeAllConnections();
  await new Promise(resolve => server.close(resolve));
  rmSync(root, { recursive: true, force: true, maxRetries: 5 });
}
