import assert from 'node:assert/strict';
import { execFileSync } from 'node:child_process';
import { mkdir, mkdtemp, realpath, rm, writeFile } from 'node:fs/promises';
import { createServer } from 'node:http';
import { tmpdir } from 'node:os';
import { join } from 'node:path';
import { setTimeout as delay } from 'node:timers/promises';
import { pathToFileURL } from 'node:url';

const { query } = await import(pathToFileURL(join(process.env.GOKIN_AGENT_SDK_REFERENCE,
  'node_modules/@anthropic-ai/claude-agent-sdk/sdk.mjs')));
const binary = process.env.GOKIN_REFERENCE_BINARY;
const root = await realpath(await mkdtemp(join(tmpdir(), 'gokin-interrupted-agent-')));
const cwd = join(root, 'work');
const config = join(root, 'config.yaml');
const prefix = 'Visible before the child answer was interr';
const env = Object.fromEntries(Object.entries(process.env).filter(([key]) =>
  !/(KEY|TOKEN|SECRET|PASSWORD|CREDENTIAL|AUTHORIZATION|CLAUDECODE)/i.test(key)));
Object.assign(env, { HOME: root, XDG_CONFIG_HOME: join(root, 'config'),
  XDG_DATA_HOME: join(root, 'data'), CLAUDE_CONFIG_DIR: join(root, 'claude') });

let signalPartial;
const partialSent = new Promise(resolve => { signalPartial = resolve; });
let agentID, resumedHistory;
const observed = [];
let rounds = 0;
const server = createServer(async (request, response) => {
  let body = '';
  for await (const chunk of request) body += chunk;
  if (request.url.includes('count_tokens')) {
    response.writeHead(200, { 'Content-Type': 'application/json' }).end('{"input_tokens":10}');
    return;
  }
  const payload = JSON.parse(body);
  const round = ++rounds;
  observed.push(payload.messages);
  response.writeHead(200, { 'Content-Type': 'text/event-stream' });
  const emit = (type, fields = {}, callback) =>
    response.write(`event: ${type}\ndata: ${JSON.stringify({ type, ...fields })}\n\n`, callback);
  const text = (index, value) => {
    emit('content_block_start', { index, content_block: { type: 'text', text: '' } });
    emit('content_block_delta', { index, delta: { type: 'text_delta', text: value } });
    emit('content_block_stop', { index });
  };
  const tool = (index, id, name, input, callback) => {
    emit('content_block_start', { index, content_block: { type: 'tool_use', id, name, input: {} } });
    emit('content_block_delta', { index, delta: { type: 'input_json_delta', partial_json: JSON.stringify(input) } });
    emit('content_block_stop', { index }, callback);
  };
  emit('message_start', { message: { id: `fixture-${round}`, type: 'message', role: 'assistant',
    model: payload.model, content: [], usage: { input_tokens: 10, output_tokens: 0 } } });
  if (round === 1) {
    tool(0, 'first-delegate', 'task', {
      subagent_type: 'fixture-operator', prompt: 'Start the child reply.', description: 'Start child fixture',
    });
  } else if (round === 2) {
    text(0, prefix);
    tool(1, 'proposed-read', 'read', { file_path: 'fixture.txt' }, signalPartial);
    return;
  } else if (round === 3) {
    tool(0, 'resume-delegate', 'task', { resume: agentID, prompt: 'Continue the child reply.', description: 'Resume child fixture' });
  } else if (round === 4) {
    resumedHistory = payload.messages;
    text(0, 'CHILD_CONTINUED');
  } else {
    text(0, 'ROOT_OK');
  }
  emit('message_delta', { delta: { stop_reason: round === 1 || round === 3 ? 'tool_use' : 'end_turn',
    stop_sequence: null }, usage: { output_tokens: 3 } });
  emit('message_stop');
  response.end();
});

try {
  await mkdir(cwd);
  await writeFile(join(cwd, 'fixture.txt'), 'UNEXECUTED_READ_MARKER\n');
  await writeFile(config, 'api: {active_provider: glm, glm_key: fixture-local-key}\nmodel: {provider: glm, name: glm-5.3-flash, fallback_providers: []}\nengine: {mode: tools}\nmemory: {enabled: false}\nsession_memory: {enabled: false}\nhooks: {enabled: false}\nmcp: {enabled: false}\nsession: {enabled: true, auto_load: false}\n', { mode: 0o600 });
  await new Promise(resolve => server.listen(0, '127.0.0.1', resolve));
  const options = { cwd, env, pathToClaudeCodeExecutable: binary, includePartialMessages: true, forwardSubagentText: true,
    allowedTools: ['Task', 'Agent', 'Read'],
    agents: { 'fixture-operator': { description: 'Works on the fixture', prompt: 'Answer the child prompt', tools: ['Read'] } },
    extraArgs: { config, 'base-url': `http://127.0.0.1:${server.address().port}`,
      'no-plugins': null, 'no-self-review': null, 'deferred-schemas=false': null, tools: 'task,read' },
    stderr: data => process.stderr.write(data) };
  let finishInput;
  const inputDone = new Promise(resolve => { finishInput = resolve; });
  async function* prompts() {
    yield { type: 'user', message: { role: 'user', content: 'Launch a child and interrupt it.' } };
    await inputDone;
  }
  const stream = query({ prompt: prompts(), options });
  const live = [];
  let result, interrupt;
  for await (const frame of stream) {
    if (frame.type === 'system' && frame.subtype === 'task_started' && frame.tool_use_id === 'first-delegate' && !interrupt) {
      interrupt = partialSent.then(() => delay(200)).then(() => stream.interrupt());
      interrupt.catch(() => {});
    }
    if (frame.type === 'assistant' && frame.agent_id) live.push(frame);
    if (frame.type === 'result') {
      result = frame;
      await interrupt;
      finishInput();
    }
  }
  assert.equal(result?.is_error, true);
  assert.equal(rounds, 2, JSON.stringify(observed));
  assert.equal(live.length, 1, JSON.stringify(live));
  const [cut] = live;
  agentID = cut.agent_id;
  assert.equal(cut.aborted, true);
  assert.equal(cut.parent_tool_use_id, 'first-delegate');
  assert.equal(cut.message.stop_reason, null);
  assert.deepEqual(cut.message.content, [{ type: 'text', text: prefix }]);
  const messages = () => JSON.parse(execFileSync(binary, ['sessions', 'messages', result.session_id, '--agent', agentID],
    { cwd, env, encoding: 'utf8' }));
  assert.deepEqual(messages().map(frame => [frame.type, frame.message.content[0].text]),
    [['user', 'Start the child reply.'], ['assistant', prefix]]);
  assert.equal(messages()[1].uuid, cut.uuid);

  const continuation = [];
  for await (const frame of query({ prompt: 'Resume the interrupted child.', options: { ...options, resume: result.session_id } })) {
    if (frame.type === 'assistant' && frame.agent_id) continuation.push(frame);
    if (frame.type === 'result') assert.equal(frame.result, 'ROOT_OK', JSON.stringify(observed));
  }
  assert.equal(rounds, 5, JSON.stringify(observed));
  assert.equal(continuation.length, 1, JSON.stringify(continuation));
  assert.equal(continuation[0].agent_id, agentID);
  assert.equal(continuation[0].parent_tool_use_id, 'first-delegate');
  const wire = JSON.stringify(resumedHistory);
  assert.ok(wire.includes(prefix), wire);
  assert.ok(!wire.includes('proposed-read') && !wire.includes('UNEXECUTED_READ_MARKER'), wire);
  const journal = messages();
  assert.deepEqual(journal.filter(frame => frame.type === 'assistant').map(frame => frame.uuid), [cut.uuid, continuation[0].uuid]);
  assert.deepEqual(journal.filter(frame => frame.type === 'user').map(frame =>
    [frame.parent_tool_use_id, frame.message.content[0].text]),
  [['first-delegate', 'Start the child reply.'], ['first-delegate', 'Continue the child reply.']]);
  console.log(JSON.stringify({ interruptedChild: true, sameAgentAfterRestart: true, originalParentCall: true, resumedPartialText: true }));
} finally {
  server.closeAllConnections();
  await new Promise(resolve => server.close(resolve));
  await rm(root, { recursive: true, force: true });
}
