import assert from 'node:assert/strict';
import { execFileSync } from 'node:child_process';
import { mkdtemp, mkdir, realpath, rm, writeFile } from 'node:fs/promises';
import { createServer } from 'node:http';
import { tmpdir } from 'node:os';
import { join } from 'node:path';
import { pathToFileURL } from 'node:url';

const { query } = await import(pathToFileURL(join(process.env.GOKIN_AGENT_SDK_REFERENCE,
  'node_modules/@anthropic-ai/claude-agent-sdk/sdk.mjs')));
const binary = process.env.GOKIN_REFERENCE_BINARY;
const forward = process.argv[2] !== 'default';
const root = await realpath(await mkdtemp(join(tmpdir(), 'gokin-sdk-delegated-')));
const cwd = join(root, 'work');
const config = join(root, 'config.yaml');
const fixture = join(cwd, 'fixture.txt');
const env = Object.fromEntries(Object.entries(process.env).filter(([key]) =>
  !/(KEY|TOKEN|SECRET|PASSWORD|CREDENTIAL|AUTHORIZATION|CLAUDECODE)/i.test(key)));
delete env.CLAUDE_CODE_FORWARD_SUBAGENT_TEXT;
Object.assign(env, { HOME: root, XDG_CONFIG_HOME: join(root, 'config'),
  XDG_DATA_HOME: join(root, 'data'), CLAUDE_CONFIG_DIR: join(root, 'claude') });

const scenarios = [
  ['tool_use', 'parent-task', 'task', { subagent_type: 'fixture-delegator', description: 'Start delegate', prompt: 'Delegate the file read' }],
  ['tool_use', 'nested-task', 'task', { subagent_type: 'fixture-reader', description: 'Start nested reader', prompt: 'Read the sample file' }],
  ['tool_use', 'nested-read', 'read', { file_path: 'fixture.txt' }],
  ['text', 'LEAF_REPORT'],
  ['text', 'PARENT_REPORT'],
  ['text', 'ROOT_REPORT'],
];
let rounds = 0;
const requests = [];
const server = createServer(async (request, response) => {
  const chunks = [];
  for await (const chunk of request) chunks.push(chunk);
  if (request.url.includes('count_tokens')) {
    response.writeHead(200, { 'Content-Type': 'application/json' }).end('{"input_tokens":10}');
    return;
  }
  const input = JSON.parse(Buffer.concat(chunks).toString());
  requests.push({ tools: input.tools?.map(tool => tool.name), last: input.messages?.at(-1) });
  const [type, value, name, args] = scenarios[rounds++] ?? ['text', 'Unexpected fixture round'];
  response.writeHead(200, { 'Content-Type': 'text/event-stream' });
  const emit = (kind, fields = {}) => response.write(`event: ${kind}\ndata: ${JSON.stringify({ type: kind, ...fields })}\n\n`);
  emit('message_start', { message: { id: `fixture-${rounds}`, type: 'message', role: 'assistant',
    model: input.model, content: [], usage: { input_tokens: 10, output_tokens: 0 } } });
  emit('content_block_start', { index: 0,
    content_block: type === 'tool_use' ? { type, id: value, name, input: {} } : { type, text: '' } });
  emit('content_block_delta', { index: 0, delta: type === 'tool_use'
    ? { type: 'input_json_delta', partial_json: JSON.stringify(args) }
    : { type: 'text_delta', text: value } });
  emit('content_block_stop', { index: 0 });
  emit('message_delta', { delta: { stop_reason: type === 'tool_use' ? 'tool_use' : 'end_turn' }, usage: { output_tokens: 2 } });
  emit('message_stop');
  response.end();
});

try {
  await mkdir(cwd);
  await writeFile(fixture, 'child-only file content\n');
  await writeFile(config, 'api: {active_provider: glm, glm_key: fixture-local-key}\nmodel: {provider: glm, name: glm-5.3-flash, fallback_providers: []}\nengine: {mode: tools}\nmemory: {enabled: false}\nsession_memory: {enabled: false}\nhooks: {enabled: false}\nmcp: {enabled: false}\nsession: {enabled: true, auto_load: false}\n', { mode: 0o600 });
  await new Promise(resolve => server.listen(0, '127.0.0.1', resolve));
  const stream = query({ prompt: 'Use the delegate to inspect the sample.', options: {
    cwd, env, pathToClaudeCodeExecutable: binary, ...(forward ? { forwardSubagentText: true } : {}),
    allowedTools: ['Task', 'Agent', 'Read'],
    agents: {
      'fixture-delegator': { description: 'Delegates the file read', prompt: 'Run the leaf agent', tools: ['Task', 'Read'] },
      'fixture-reader': { description: 'Reads the fixture', prompt: 'Read the file and report back', tools: ['Read'] },
    },
    extraArgs: { config, 'base-url': `http://127.0.0.1:${server.address().port}`,
      'no-plugins': null, 'no-self-review': null, 'deferred-schemas=false': null, tools: 'task,read' },
    stderr: data => process.stderr.write(data),
  } });
  const live = [];
  let sessionID;
  for await (const frame of stream) {
    if (frame.agent_id && (frame.type === 'user' || frame.type === 'assistant')) live.push(frame);
    if (frame.type === 'result') {
      assert.equal(frame.is_error, false);
      assert.equal(frame.result, 'ROOT_REPORT', JSON.stringify(requests));
      sessionID = frame.session_id;
    }
  }
  assert.equal(rounds, scenarios.length, JSON.stringify(requests));
  const sessions = (...args) => JSON.parse(execFileSync(binary, ['sessions', ...args],
    { cwd, env, encoding: 'utf8' }));
  const saved = sessions('messages', sessionID, '--delegated');
  const expectedLive = forward ? saved : saved.filter(row => row.message.content.some(
    block => block.type === 'tool_use' || block.type === 'tool_result' || row.type === 'user' && block.type === 'text'));
  assert.deepEqual(expectedLive.map(row => row.uuid), live.map(row => row.uuid));
  assert.ok(saved.some(row => JSON.stringify(row.message).includes('LEAF_REPORT')));
  assert.equal(live.some(row => row.type === 'assistant' && row.message.content.some(
    block => block.type === 'text' && block.text === 'LEAF_REPORT')), forward);
  assert.ok(saved.some(row => row.type === 'user' && JSON.stringify(row.message).includes('child-only file content')));
  const parent = saved.find(row => row.parent_tool_use_id === 'parent-task');
  const leaf = saved.find(row => row.parent_tool_use_id === 'nested-task');
  assert.ok(parent && leaf, JSON.stringify(saved));
  assert.deepEqual(parent.message.content, [{ type: 'text', text: 'Delegate the file read' }]);
  assert.deepEqual(leaf.message.content, [{ type: 'text', text: 'Read the sample file' }]);
  assert.equal(parent.parent_agent_id, null);
  assert.equal(leaf.parent_agent_id, parent.agent_id);
  assert.notEqual(leaf.agent_id, parent.agent_id);
  const leafRows = saved.filter(row => row.agent_id === leaf.agent_id);
  assert.deepEqual(sessions('messages', sessionID, '--agent', leaf.agent_id, '--offset', '1', '--limit', '1'),
    leafRows.slice(1, 2));
  assert.deepEqual(sessions('messages', sessionID, '--agent', 'unrelated-agent'), []);
  const main = sessions('messages', sessionID, '--with-ids');
  assert.ok(main.every(row => !saved.some(child => child.uuid === row.uuid)));
  assert.ok(!JSON.stringify(main).includes('child-only file content'));
  console.log(JSON.stringify({ parentAgent: true, nestedAgent: true, savedFrames: saved.length, providerRounds: rounds }));
} finally {
  server.closeAllConnections();
  await new Promise(resolve => server.close(resolve));
  await rm(root, { recursive: true, force: true });
}
