import assert from 'node:assert/strict';
import { randomUUID } from 'node:crypto';
import { mkdirSync, mkdtempSync, readFileSync, realpathSync, rmSync, unlinkSync, writeFileSync } from 'node:fs';
import { createServer } from 'node:http';
import { tmpdir } from 'node:os';
import { join } from 'node:path';
import { pathToFileURL } from 'node:url';

const { query } = await import(pathToFileURL(join(
  process.env.GOKIN_AGENT_SDK_REFERENCE, 'node_modules/@anthropic-ai/claude-agent-sdk/sdk.mjs',
)).href);
const root = realpathSync(mkdtempSync(join(tmpdir(), 'gokin-sdk-agent-allowlist-')));
const work = join(root, 'work');
const data = join(root, 'data');
const agents = join(work, '.claude', 'agents');
const config = join(root, 'fixture.yaml');
const rolePath = join(agents, 'coordinator.md');
mkdirSync(agents, { recursive: true });
writeFileSync(config, [
  'api: {active_provider: glm, glm_key: fixture-local-key}',
  'model: {provider: glm, name: glm-5.3, fallback_providers: []}',
  'engine: {mode: tools}',
  'context: {enable_auto_summary: false}',
  'done_gate: {enabled: false}',
  'session: {enabled: true, auto_load: false}',
  'mcp: {enabled: false}',
  'hooks: {enabled: false}',
  'memory: {enabled: false}',
  'session_memory: {enabled: false}',
].join('\n'), { mode: 0o600 });
const definition = (name, description, tools, prompt) =>
  `---\nname: ${name}\ndescription: ${description}\ntools: ${tools}\n---\n${prompt}\n`;
const writeRole = tools => writeFileSync(rolePath, definition('fixture-coordinator', 'Delegates reviews', tools, 'FIXTURE_COORDINATOR_SYSTEM'));
writeRole('Agent(fixture-reviewer), Read');
writeFileSync(join(agents, 'reviewer.md'), definition('fixture-reviewer', 'Reviews fixtures', '[]', 'FIXTURE_REVIEWER_SYSTEM'));
writeFileSync(join(agents, 'hidden.md'), definition('fixture-hidden', 'Hidden fixture agent', '[]', 'FIXTURE_HIDDEN_SYSTEM'));
const env = {
  ...Object.fromEntries(Object.entries(process.env).filter(
    ([key]) => !/(KEY|TOKEN|SECRET|PASSWORD|CREDENTIAL|AUTHORIZATION|CLAUDECODE|^GIT_)/i.test(key),
  )),
  HOME: root, XDG_CONFIG_HOME: join(root, 'config'), XDG_DATA_HOME: data, CLAUDE_CONFIG_DIR: join(root, 'claude'),
};
const parentCall = (id, type) => ({
  type: 'tool_use', id, name: 'task',
  input: { subagent_type: type, description: 'Check agent restrictions', prompt: 'Report the fixture marker' },
});
const serverErrors = [];
let requests = 0;
const server = createServer(async (req, res) => {
  try {
    assert.equal(req.headers['x-api-key'], 'fixture-local-key');
    let body = '';
    for await (const chunk of req) body += chunk;
    const request = JSON.parse(body);
    const index = ++requests;
    const system = JSON.stringify(request.system);
    assert.doesNotMatch(system, /FIXTURE_HIDDEN_SYSTEM/);
    const history = JSON.stringify(request.messages);
    if (index === 3) {
      assert.match(system, /FIXTURE_REVIEWER_SYSTEM/);
      assert.deepEqual(request.tools ?? [], []);
    } else {
      if (index <= 5) assert.match(system, /FIXTURE_COORDINATOR_SYSTEM/);
      else assert.doesNotMatch(system, /FIXTURE_COORDINATOR_SYSTEM/);
      const task = request.tools.find(tool => tool.name === 'task');
      assert.ok(task, 'main session exposes Task');
      assert.deepEqual(task.input_schema.properties.subagent_type.enum, ['fixture-reviewer']);
      assert.match(task.description, /Reviews fixtures/);
      assert.doesNotMatch(task.description, /fixture-hidden|Hidden fixture agent/);
    }
    let content;
    switch (index) {
      case 1:
        content = parentCall('denied-agent', 'fixture-hidden');
        break;
      case 2:
        assert.match(history, /unknown agent type.*fixture-hidden/);
        content = parentCall('allowed-agent', 'fixture-reviewer');
        break;
      case 3:
        content = { type: 'text', text: 'FIXTURE_CHILD_OK' };
        break;
      case 4:
        assert.match(history, /FIXTURE_CHILD_OK/);
        content = { type: 'text', text: 'FIXTURE_FIRST_OK' };
        break;
      case 5:
        content = { type: 'text', text: 'FIXTURE_RESUME_OK' };
        break;
      case 6:
        content = { type: 'text', text: 'FIXTURE_FALLBACK_OK' };
        break;
      default:
        throw new Error(`unexpected provider call ${index}`);
    }
    res.writeHead(200, { 'Content-Type': 'text/event-stream' });
    const emit = (event, value) => res.write(`event: ${event}\ndata: ${JSON.stringify(value)}\n\n`);
    emit('message_start', { type: 'message_start', message: {
      id: `fixture-allowlist-${index}`, type: 'message', role: 'assistant', model: request.model, content: [],
      usage: { input_tokens: 15, output_tokens: 0 },
    }});
    const usesTool = content.type === 'tool_use';
    emit('content_block_start', { type: 'content_block_start', index: 0,
      content_block: usesTool ? { ...content, input: {} } : { type: 'text', text: '' },
    });
    emit('content_block_delta', { type: 'content_block_delta', index: 0, delta: usesTool
      ? { type: 'input_json_delta', partial_json: JSON.stringify(content.input) }
      : { type: 'text_delta', text: content.text },
    });
    emit('content_block_stop', { type: 'content_block_stop', index: 0 });
    emit('message_delta', { type: 'message_delta', delta: { stop_reason: usesTool ? 'tool_use' : 'end_turn' }, usage: { output_tokens: 4 } });
    emit('message_stop', { type: 'message_stop' });
    res.end();
  } catch (error) {
    serverErrors.push(error);
    res.writeHead(400).end('{}');
  }
});
const id = randomUUID();
async function run(prompt, launch, want) {
  const q = query({ prompt, options: {
    cwd: work, env, pathToClaudeCodeExecutable: process.env.GOKIN_REFERENCE_BINARY,
    allowedTools: ['Task', 'Read'], ...launch,
    extraArgs: {
      config, 'base-url': `http://127.0.0.1:${server.address().port}`,
      'no-self-review': null, 'deferred-schemas=false': null, tools: 'task,read',
    },
    stderr: value => process.stderr.write(value),
  }});
  const timer = setTimeout(() => q.close(), 12_000);
  try {
    const results = [];
    for await (const message of q) if (message.type === 'result') results.push(message);
    assert.equal(results.length, 1);
    assert.equal(results[0].session_id, id);
    assert.equal(results[0].result, want);
  } finally {
    clearTimeout(timer);
    q.close();
  }
}
try {
  await new Promise((resolve, reject) => server.listen(0, '127.0.0.1', resolve).once('error', reject));
  await run('Delegate a fixture review', { sessionId: id, agent: 'fixture-coordinator' }, 'FIXTURE_FIRST_OK');
  const state = JSON.parse(readFileSync(join(data, 'gokin', 'sessions', `${id}.json`), 'utf8'));
  assert.deepEqual(state.run_policy.subagent_ceiling, ['fixture-reviewer']);
  writeRole('Task, Read');
  await run('Resume after relaxing the profile', { resume: id }, 'FIXTURE_RESUME_OK');
  unlinkSync(rolePath);
  await run('Resume after removing the profile', { resume: id }, 'FIXTURE_FALLBACK_OK');
  assert.equal(requests, 6);
  console.log(JSON.stringify({ requests, passed: true }));
} catch (error) {
  for (const serverError of serverErrors) console.error(serverError);
  console.error(error);
  process.exitCode = 1;
} finally {
  server.closeAllConnections();
  await new Promise(resolve => server.close(resolve));
  rmSync(root, { recursive: true, force: true, maxRetries: 5 });
}
