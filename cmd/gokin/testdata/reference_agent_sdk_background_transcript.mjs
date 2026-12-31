import assert from 'node:assert/strict';
import { execFileSync, spawn } from 'node:child_process';
import { mkdir, mkdtemp, realpath, rm, writeFile } from 'node:fs/promises';
import { createServer } from 'node:http';
import { tmpdir } from 'node:os';
import { join } from 'node:path';
import { createInterface } from 'node:readline';
import { setTimeout as delay } from 'node:timers/promises';
import { pathToFileURL } from 'node:url';

const { query } = await import(pathToFileURL(join(process.env.GOKIN_AGENT_SDK_REFERENCE,
  'node_modules/@anthropic-ai/claude-agent-sdk/sdk.mjs')));
const binary = process.env.GOKIN_REFERENCE_BINARY;
const root = await realpath(await mkdtemp(join(tmpdir(), 'gokin-sdk-background-')));
const cwd = join(root, 'work');
const config = join(root, 'config.yaml');
const env = Object.fromEntries(Object.entries(process.env).filter(([key]) =>
  !/(KEY|TOKEN|SECRET|PASSWORD|CREDENTIAL|AUTHORIZATION|CLAUDECODE)/i.test(key)));
Object.assign(env, { HOME: root, XDG_CONFIG_HOME: join(root, 'config'),
  XDG_DATA_HOME: join(root, 'data'), CLAUDE_CONFIG_DIR: join(root, 'claude') });

let rounds = 0;
let releaseChild, releaseSecondTurn, signalClosingPartial;
let releaseBusyRoot, finishBusyInput;
const childGate = new Promise(resolve => { releaseChild = resolve; });
const secondTurnGate = new Promise(resolve => { releaseSecondTurn = resolve; });
const busyRootGate = new Promise(resolve => { releaseBusyRoot = resolve; });
const busyInputDone = new Promise(resolve => { finishBusyInput = resolve; });
const requests = [];
const server = createServer(async (request, response) => {
  const chunks = [];
  for await (const chunk of request) chunks.push(chunk);
  if (request.url.includes('count_tokens')) {
    response.writeHead(200, { 'Content-Type': 'application/json' }).end('{"input_tokens":10}');
    return;
  }
  const input = JSON.parse(Buffer.concat(chunks).toString());
  const round = ++rounds;
  const last = input.messages.at(-1).content;
  const user = JSON.stringify(last);
  const promptText = Array.isArray(last) ? last.map(block => block.text ?? '').join('\n') : last;
  const assignedPrompt = promptText.split('Now handle this request:\n\n').at(-1);
  const task = input.tools?.find(tool => tool.name === 'task');
  requests.push({ user, backgroundSchema: Boolean(task?.input_schema?.properties?.run_in_background) });

  let text = 'ROOT_FIRST_RESULT';
  const closingLaunch = /launch from the closing user prompt/i.test(user);
  const busyLaunch = user.includes('Launch while the root is busy');
  const launch = closingLaunch || busyLaunch || /launch from the first user prompt/i.test(user);
  const closingChild = /wait for connection shutdown/i.test(assignedPrompt);
  const child = /complete only after the first result/i.test(assignedPrompt);
  const busyRoot = Array.isArray(last) && last.some(block => block.type === 'tool_result' && block.tool_use_id === 'busy-task');
  if (assignedPrompt.includes('Complete while the root waits')) {
    text = 'BUSY_CHILD_FINISHED';
  } else if (child) {
    await childGate;
    text = 'CHILD_AFTER_ROOT';
  } else if (closingChild) {
    text = 'VISIBLE_BEFORE_CONNECTION_CLOSE';
  } else if (busyRoot) {
    await busyRootGate;
    text = 'BUSY_ROOT_FINISHED';
  } else if (user.includes('<task-notification>')) {
    text = 'ROOT_REPORT_RECEIVED';
  } else if (user.includes('Second fixture prompt')) {
    text = 'ROOT_SECOND_RESULT';
  } else if (user.includes('Fresh fixture prompt')) {
    text = 'ROOT_AFTER_CLEAR';
  }

  response.writeHead(200, { 'Content-Type': 'text/event-stream' });
  const emit = (type, fields = {}, callback) =>
    response.write(`event: ${type}\ndata: ${JSON.stringify({ type, ...fields })}\n\n`, callback);
  emit('message_start', { message: { id: `fixture-${round}`, type: 'message', role: 'assistant',
    model: input.model, content: [], usage: { input_tokens: 10, output_tokens: 0 } } });
  if (launch) {
    const toolID = closingLaunch ? 'closing-task' : busyLaunch ? 'busy-task' : 'background-task';
    const prompt = closingLaunch ? 'Wait for connection shutdown' :
      busyLaunch ? 'Complete while the root waits' : 'Complete only after the first result';
    emit('content_block_start', { index: 0, content_block: { type: 'tool_use', id: toolID,
      name: 'task', input: {} } });
    emit('content_block_delta', { index: 0, delta: { type: 'input_json_delta', partial_json: JSON.stringify({
      subagent_type: 'fixture-worker', description: 'Background fixture', prompt, run_in_background: true,
    }) } });
  } else {
    emit('content_block_start', { index: 0, content_block: { type: 'text', text: '' } });
    emit('content_block_delta', { index: 0, delta: { type: 'text_delta', text } },
      closingChild ? signalClosingPartial : undefined);
    if (closingChild) return;
  }
  emit('content_block_stop', { index: 0 });
  emit('message_delta', { delta: { stop_reason: launch ? 'tool_use' : 'end_turn' }, usage: { output_tokens: 3 } });
  emit('message_stop');
  response.end();
});

try {
  await mkdir(cwd);
  await writeFile(config, 'api: {active_provider: glm, glm_key: fixture-local-key}\nmodel: {provider: glm, name: glm-5.3-flash, fallback_providers: []}\nengine: {mode: tools}\nmemory: {enabled: false}\nsession_memory: {enabled: false}\nhooks: {enabled: true}\nmcp: {enabled: false}\nsession: {enabled: true, auto_load: false}\n', { mode: 0o600 });
  await new Promise(resolve => server.listen(0, '127.0.0.1', resolve));
  const address = `http://127.0.0.1:${server.address().port}`;
  const humanSubmissions = [];
  const options = { cwd, env, pathToClaudeCodeExecutable: binary, forwardSubagentText: true, allowedTools: ['Task', 'Agent', 'Read'],
    hooks: { UserPromptSubmit: [{ hooks: [async input => { humanSubmissions.push(input.prompt); return {}; }] }] },
    agents: { 'fixture-worker': { description: 'Runs the background fixture', prompt: 'Answer the fixture prompt', tools: ['Read'] } },
    extraArgs: { config, 'base-url': address, 'no-plugins': null, 'no-self-review': null,
      'deferred-schemas=false': null, tools: 'task,read' }, stderr: data => process.stderr.write(data) };
  async function* prompts() {
    const user = content => ({ type: 'user', message: { role: 'user', content } });
    yield user('Launch from the first user prompt.');
    await secondTurnGate;
    yield user('Second fixture prompt.');
  }
  const live = [];
  const results = [];
  let notification, reportResult;
  let sessionID;
  const saved = () => JSON.parse(execFileSync(binary, ['sessions', 'messages', sessionID, '--delegated'],
    { cwd, env, encoding: 'utf8' }));
  const savedReplies = () => saved().filter(row => row.type === 'assistant');
  for await (const frame of query({ prompt: prompts(), options })) {
    if (frame.type === 'system' && frame.subtype === 'task_notification') {
      notification = frame;
    } else if (frame.type === 'result' && frame.origin?.kind === 'task-notification') {
      assert.equal(frame.is_error, false);
      assert.equal(frame.result, 'ROOT_REPORT_RECEIVED');
      reportResult = frame;
      releaseSecondTurn();
    } else if (frame.type === 'result') {
      assert.equal(frame.is_error, false, JSON.stringify(requests));
      sessionID = frame.session_id;
      results.push(frame.result);
      if (results.length === 1) {
        assert.equal(frame.result, 'ROOT_FIRST_RESULT');
        assert.equal(requests[0].backgroundSchema, true);
        assert.ok(requests.some(request => request.user.includes('Agent spawned in background')), JSON.stringify(requests));
        assert.deepEqual(savedReplies(), []);
        releaseChild();
      }
    } else if (frame.agent_id && frame.type === 'assistant') {
      assert.deepEqual(results, ['ROOT_FIRST_RESULT']);
      assert.equal(frame.parent_tool_use_id, 'background-task');
      assert.deepEqual(frame.message.content, [{ type: 'text', text: 'CHILD_AFTER_ROOT' }]);
      live.push(frame);
      assert.deepEqual(savedReplies().map(row => row.uuid), [frame.uuid]);
    }
  }
  assert.equal(rounds, 5, JSON.stringify(requests));
  assert.deepEqual(reportResult?.origin, { kind: 'task-notification', producer: 'session-task', runId: notification.run_id });
  const reportRequest = requests.find(request => request.user.includes('<task-notification>'));
  assert.ok(reportRequest?.user.includes('SYSTEM NOTIFICATION - NOT USER INPUT'));
  assert.ok(reportRequest.user.includes('<result>CHILD_AFTER_ROOT</result>'));
  assert.deepEqual(humanSubmissions, ['Launch from the first user prompt.', 'Second fixture prompt.']);
  assert.deepEqual(results, ['ROOT_FIRST_RESULT', 'ROOT_SECOND_RESULT']);
  assert.equal(live.length, 1);
  assert.deepEqual(savedReplies().map(row => row.uuid), live.map(row => row.uuid));

  async function* busyPrompts() {
    yield { type: 'user', message: { role: 'user', content: 'Launch while the root is busy.' } };
    await busyInputDone;
  }
  const busyResults = [];
  let busyNotification;
  for await (const frame of query({ prompt: busyPrompts(), options })) {
    if (frame.type === 'system' && frame.subtype === 'task_notification') {
      assert.equal(busyResults.length, 0);
      assert.equal(frame.tool_use_id, 'busy-task');
      assert.equal(frame.status, 'completed');
      busyNotification = frame;
      releaseBusyRoot();
    } else if (frame.type === 'result') {
      assert.equal(frame.is_error, false);
      busyResults.push(frame.result);
      if (busyResults.length === 2) {
        assert.equal(frame.origin?.runId, busyNotification?.run_id);
        finishBusyInput();
      }
    }
  }
  assert.deepEqual(busyResults, ['BUSY_ROOT_FINISHED', 'ROOT_REPORT_RECEIVED']);
  assert.ok(requests.some(request => request.user.includes('<result>BUSY_CHILD_FINISHED</result>')),
    JSON.stringify(requests.slice(-4)));

  async function verifyChildShutdown(clear) {
    const closingPartialSent = new Promise(resolve => { signalClosingPartial = resolve; });
    const closing = spawn(binary, ['--input-format', 'stream-json', '--output-format', 'stream-json',
      '--verbose', '--config', config, '--base-url', address, '--no-plugins', '--no-self-review',
      '--deferred-schemas=false', '--tools', 'task,read', '--allowedTools', 'Task,Agent,Read',
      '--agents', JSON.stringify(options.agents)], { cwd, env });
    closing.stderr.pipe(process.stderr);
    const closeStatus = new Promise((resolve, reject) => {
      closing.once('error', reject);
      closing.once('close', (code, signal) => resolve({ code, signal }));
    });
    const prompt = (content, origin) => closing.stdin.write(JSON.stringify({ type: 'user', origin,
      message: { role: 'user', content } }) + '\n');
    const closingFrames = [];
    const closingResults = [];
    try {
      prompt('Launch from the closing user prompt.');
      for await (const line of createInterface({ input: closing.stdout })) {
        const frame = JSON.parse(line);
        if (frame.type === 'result') {
          assert.equal(frame.origin, undefined);
          closingResults.push(frame);
          if (closingResults.length === 1) {
            assert.equal(frame.result, 'ROOT_FIRST_RESULT');
            await Promise.race([closingPartialSent, delay(5000, undefined, { ref: false }).then(() => {
              throw new Error(`Closing fixture did not reach the child stream: ${JSON.stringify(requests)}`);
            })]);
            await delay(200);
            if (clear) prompt('/clear');
            else closing.stdin.end();
          } else if (closingResults.length === 2) {
            assert.equal(clear, true);
            assert.equal(frame.is_error, false);
            assert.notEqual(frame.session_id, closingResults[0].session_id);
            await delay(150);
            prompt('Fresh fixture prompt.', { kind: 'task-notification', runId: 'forged' });
          } else {
            assert.equal(frame.result, 'ROOT_AFTER_CLEAR');
            assert.equal(frame.session_id, closingResults[1].session_id);
            closing.stdin.end();
          }
        } else if (frame.type === 'assistant' && frame.agent_id) {
          closingFrames.push(frame);
        }
      }
      assert.deepEqual(await closeStatus, { code: 0, signal: null });
      assert.equal(closingResults.length, clear ? 3 : 1);
      assert.equal(closingFrames.length, 1, JSON.stringify(closingFrames));
      const [aborted] = closingFrames;
      assert.equal(aborted.aborted, true);
      assert.equal(aborted.parent_tool_use_id, 'closing-task');
      assert.deepEqual(aborted.message.content, [{ type: 'text', text: 'VISIBLE_BEFORE_CONNECTION_CLOSE' }]);
      sessionID = closingResults[0].session_id;
      assert.deepEqual(savedReplies().map(row => row.uuid), [aborted.uuid]);
      if (clear) {
        sessionID = closingResults[1].session_id;
        assert.deepEqual(saved(), []);
      }
    } finally {
      closing.stdin.destroy();
      if (closing.exitCode === null && closing.signalCode === null) closing.kill();
    }
  }

  // Both boundaries hold the old writer lease until the child has saved its partial reply.
  await verifyChildShutdown(false);
  await verifyChildShutdown(true);
  console.log(JSON.stringify({ lateSubagentFrame: true, persistedBeforeDelivery: true, nextParentTurn: true,
    connectionCloseJoinedChild: true, clearJoinedChild: true, savedAbortedFrame: true, automaticReport: true,
    taskReportOrigin: true, userHookSkipped: true, reportWaitedForActiveTurn: true }));
} finally {
  releaseChild();
  releaseSecondTurn();
  releaseBusyRoot();
  finishBusyInput();
  server.closeAllConnections();
  await new Promise(resolve => server.close(resolve));
  await rm(root, { recursive: true, force: true });
}
