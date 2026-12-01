import assert from 'node:assert/strict';
import { execFileSync } from 'node:child_process';
import { randomUUID } from 'node:crypto';
import { mkdtemp, mkdir, realpath, rm, writeFile } from 'node:fs/promises';
import { createServer } from 'node:http';
import { tmpdir } from 'node:os';
import { join } from 'node:path';
import { pathToFileURL } from 'node:url';

const { query } = await import(pathToFileURL(join(process.env.GOKIN_AGENT_SDK_REFERENCE,
  'node_modules/@anthropic-ai/claude-agent-sdk/sdk.mjs')));
const binary = process.env.GOKIN_REFERENCE_BINARY;
const root = await realpath(await mkdtemp(join(tmpdir(), 'gokin-sdk-uuids-')));
const cwd = join(root, 'work');
const config = join(root, 'config.yaml');
const env = Object.fromEntries(Object.entries(process.env).filter(([key]) =>
  !/(KEY|TOKEN|SECRET|PASSWORD|CREDENTIAL|AUTHORIZATION|CLAUDECODE)/i.test(key)));
Object.assign(env, { HOME: root, XDG_CONFIG_HOME: join(root, 'config'),
  XDG_DATA_HOME: join(root, 'data'), CLAUDE_CONFIG_DIR: join(root, 'claude') });

let rounds = 0;
let notebookRound = 0;
let notebookScenario = false;
let resumedRequest;
const notebooks = ['first.ipynb', 'second.ipynb'].map(name => join(cwd, name));
const server = createServer(async (request, response) => {
  const chunks = [];
  for await (const chunk of request) chunks.push(chunk);
  if (request.url.includes('count_tokens')) {
    response.writeHead(200, { 'Content-Type': 'application/json' }).end('{"input_tokens":10}');
    return;
  }
  const round = ++rounds;
  const step = notebookScenario ? ++notebookRound : 0;
  if (step === 4) resumedRequest = JSON.parse(Buffer.concat(chunks).toString());
  response.writeHead(200, { 'Content-Type': 'text/event-stream' });
  const emit = (type, fields = {}) => response.write(`event: ${type}\ndata: ${JSON.stringify({ type, ...fields })}\n\n`);
  emit('message_start', { message: { id: `fixture-${round}`, type: 'message', role: 'assistant',
    model: 'glm-5.3-flash', content: [], usage: { input_tokens: 10, output_tokens: 0 } } });
  if (step === 1 || step === 2) {
    for (const [index, path] of notebooks.entries()) {
      const id = `fixture-${step}-${index}`;
      const name = step === 1 ? 'read' : 'notebook_edit';
      const input = step === 1 ? { file_path: path } : { notebook_path: path, cell_id: 'cell-0', new_source: `print(${index + 10})` };
      emit('content_block_start', { index, content_block: { type: 'tool_use', id, name, input: {} } });
      emit('content_block_delta', { index, delta: { type: 'input_json_delta', partial_json: JSON.stringify(input) } });
      emit('content_block_stop', { index });
    }
  } else {
    emit('content_block_start', { index: 0, content_block: { type: 'text', text: '' } });
    emit('content_block_delta', { index: 0, delta: { type: 'text_delta', text: `Fixture reply ${round}.` } });
    emit('content_block_stop', { index: 0 });
  }
  emit('message_delta', { delta: { stop_reason: step === 1 || step === 2 ? 'tool_use' : 'end_turn' }, usage: { output_tokens: 2 } });
  emit('message_stop');
  response.end();
});

try {
  await mkdir(cwd);
  await writeFile(config, 'api: {active_provider: glm, glm_key: fixture-local-key}\nmodel: {provider: glm, name: glm-5.3-flash, fallback_providers: []}\nengine: {mode: tools}\nmemory: {enabled: false}\nsession_memory: {enabled: false}\nhooks: {enabled: false}\nmcp: {enabled: false}\nsession: {enabled: true, auto_load: false}\n', { mode: 0o600 });
  await new Promise(resolve => server.listen(0, '127.0.0.1', resolve));
  const hostIDs = [randomUUID(), randomUUID()];
  async function* prompts() {
    for (const [index, uuid] of hostIDs.entries()) {
      yield { type: 'user', uuid, message: { role: 'user', content: `Fixture prompt ${index + 1}` } };
    }
  }
  const stream = query({ prompt: prompts(), options: { cwd, env, pathToClaudeCodeExecutable: binary,
    extraArgs: { config, 'base-url': `http://127.0.0.1:${server.address().port}`, 'bare': null, tools: '' },
    stderr: data => process.stderr.write(data) } });
  const assistant = [];
  let sessionID;
  let finished = 0;
  for await (const frame of stream) {
    if (frame.type === 'assistant' && !frame.parent_tool_use_id) assistant.push(frame.uuid);
    if (frame.type === 'result') {
      assert.equal(frame.is_error, false);
      sessionID = frame.session_id;
      finished++;
    }
  }
  assert.equal(finished, 2);
  assert.equal(assistant.length, 2);
  const sessions = (...args) => JSON.parse(execFileSync(binary, ['sessions', ...args],
    { cwd, env, encoding: 'utf8' }));
  const original = sessions('messages', sessionID, '--with-ids');
  assert.deepEqual(original.map(message => message.uuid), [hostIDs[0], assistant[0], hostIDs[1], assistant[1]]);
  for (const [index, id] of [hostIDs[0], assistant[0]].entries()) {
    const { sessionId } = sessions('fork', sessionID, '--up-to', id);
    const branch = sessions('messages', sessionId, '--with-ids');
    assert.equal(branch.length, index + 1);
    assert.deepEqual(branch.map(message => message.message.parts), original.slice(0, index + 1).map(message => message.message.parts));
    assert.ok(branch.every((message, position) => message.uuid !== original[position].uuid));
  }
  assert.deepEqual(sessions('messages', sessionID, '--with-ids'), original);

  const doc = { cells: [{ cell_type: 'code', source: ['print(0)'], metadata: {}, outputs: [],
    execution_count: null }], metadata: {}, nbformat: 4, nbformat_minor: 4 };
  for (const path of notebooks) await writeFile(path, JSON.stringify(doc));
  notebookScenario = true;
  const notebookOptions = { cwd, env, pathToClaudeCodeExecutable: binary,
    permissionMode: 'bypassPermissions', allowDangerouslySkipPermissions: true,
    extraArgs: { config, 'base-url': `http://127.0.0.1:${server.address().port}`,
      'no-plugins': null, 'no-self-review': null, 'deferred-schemas=false': null, tools: 'read,notebook_edit' },
    stderr: data => process.stderr.write(data) };
  const notebookStream = query({ prompt: 'Update both notebook cells.', options: notebookOptions });
  const updates = [];
  const notebookFrames = [];
  let notebookSession;
  for await (const frame of notebookStream) {
    if (frame.type === 'user') notebookFrames.push(frame.message.content);
    if (frame.type === 'user' && frame.tool_use_result?.notebook_path) {
      updates.push({ uuid: frame.uuid, toolID: frame.message.content[0].tool_use_id });
    }
    if (frame.type === 'result') {
      assert.equal(frame.is_error, false);
      notebookSession = frame.session_id;
    }
  }
  assert.equal(notebookRound, 3);
  assert.equal(updates.length, 2, JSON.stringify(notebookFrames));
  assert.notEqual(updates[0].uuid, updates[1].uuid);
  const withFrames = sessions('messages', notebookSession, '--with-ids');
  const firstFrameIndex = withFrames.findIndex(frame => frame.uuid === updates[0].uuid);
  assert.ok(firstFrameIndex > 0);
  assert.equal(withFrames[firstFrameIndex + 1].uuid, updates[1].uuid);
  assert.equal(withFrames[firstFrameIndex].message.parts[0].function_response.id, updates[0].toolID);
  assert.deepEqual(sessions('messages', notebookSession, '--with-ids', '--offset', String(firstFrameIndex), '--limit', '1'),
    [withFrames[firstFrameIndex]]);
  const { sessionId: toolBranchID } = sessions('fork', notebookSession, '--up-to', updates[0].uuid);
  const branch = sessions('messages', toolBranchID, '--with-ids');
  assert.equal(branch.length, firstFrameIndex + 1);
  assert.equal(branch.at(-1).message.parts[0].function_response.id, updates[0].toolID);
  assert.deepEqual(sessions('messages', notebookSession, '--with-ids'), withFrames);
  let branchResumed = false;
  for await (const frame of query({ prompt: 'Continue from the retained result.',
    options: { ...notebookOptions, resume: toolBranchID } })) {
    if (frame.type === 'result') {
      assert.equal(frame.is_error, false);
      branchResumed = true;
    }
  }
  assert.ok(branchResumed);
  assert.equal(notebookRound, 4);
  const blocks = resumedRequest.messages.flatMap(message => Array.isArray(message.content) ? message.content : []);
  assert.ok(blocks.some(block => block.type === 'tool_result' && block.tool_use_id === updates[0].toolID));
  assert.ok(!blocks.some(block => block.tool_use_id === updates[1].toolID || block.id === updates[1].toolID));
  console.log(JSON.stringify({ hostUserUUIDs: 2, streamedAssistantUUIDs: 2, splitToolResults: 2, exactForks: 3, branchResumed }));
} finally {
  server.closeAllConnections();
  await new Promise(resolve => server.close(resolve));
  await rm(root, { recursive: true, force: true });
}
