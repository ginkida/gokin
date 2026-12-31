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
const root = await realpath(await mkdtemp(join(tmpdir(), 'gokin-sdk-stop-task-')));
const cwd = join(root, 'work');
const config = join(root, 'config.yaml');
const env = Object.fromEntries(Object.entries(process.env).filter(([key]) =>
  !/(KEY|TOKEN|SECRET|PASSWORD|CREDENTIAL|AUTHORIZATION|CLAUDECODE)/i.test(key)));
Object.assign(env, { HOME: root, XDG_CONFIG_HOME: join(root, 'config'),
  XDG_DATA_HOME: join(root, 'data'), CLAUDE_CONFIG_DIR: join(root, 'claude') });

const partial = 'Stopped agent partial reply';
let partialWritten, releaseOther, askToResume, finishInput;
const partialGate = new Promise(resolve => { partialWritten = resolve; });
const otherGate = new Promise(resolve => { releaseOther = resolve; });
const resumeGate = new Promise(resolve => { askToResume = resolve; });
const inputDone = new Promise(resolve => { finishInput = resolve; });
let stopID, resumedContext, rounds = 0;
const reports = [];
const server = createServer(async (request, response) => {
  let body = '';
  for await (const chunk of request) body += chunk;
  if (request.url.includes('count_tokens')) {
    response.writeHead(200, { 'Content-Type': 'application/json' }).end('{"input_tokens":10}');
    return;
  }
  const input = JSON.parse(body);
  const last = JSON.stringify(input.messages.at(-1).content);
  const id = `fixture-${++rounds}`;
  if (last.includes('Finish the other agent')) await otherGate;
  response.writeHead(200, { 'Content-Type': 'text/event-stream' });
  const emit = (type, fields = {}, callback) =>
    response.write(`event: ${type}\ndata: ${JSON.stringify({ type, ...fields })}\n\n`, callback);
  const text = (value, incomplete = false) => {
    emit('content_block_start', { index: 0, content_block: { type: 'text', text: '' } });
    emit('content_block_delta', { index: 0, delta: { type: 'text_delta', text: value } },
      incomplete ? partialWritten : undefined);
    if (!incomplete) emit('content_block_stop', { index: 0 });
  };
  const task = (index, toolID, args) => {
    emit('content_block_start', { index, content_block: { type: 'tool_use', id: toolID, name: 'task', input: {} } });
    emit('content_block_delta', { index, delta: { type: 'input_json_delta',
      partial_json: JSON.stringify({ run_in_background: true, ...args }) } });
    emit('content_block_stop', { index });
  };
  emit('message_start', { message: { id, type: 'message', role: 'assistant', model: input.model,
    content: [], usage: { input_tokens: 10, output_tokens: 0 } } });
  let stopReason = 'end_turn';
  if (last.includes('<task-notification>')) {
    reports.push(last);
    text('ROOT_ACK_TASK_REPORT');
  } else if (last.includes('Start two background workers')) {
    task(0, 'stop-first', { subagent_type: 'worker', description: 'Stop first worker', prompt: 'Wait to be stopped' });
    task(1, 'keep-second', { subagent_type: 'worker', description: 'Let second worker finish', prompt: 'Finish the other agent' });
    stopReason = 'tool_use';
  } else if (last.includes('Request background resume')) {
    task(0, 'resume-first', { resume: stopID, description: 'Resume first worker', prompt: 'Read your previous partial reply' });
    stopReason = 'tool_use';
  } else if (last.includes('Wait to be stopped')) {
    text(partial, true);
    return;
  } else if (last.includes('Finish the other agent')) {
    text('OTHER_FINISHED');
  } else if (last.includes('Read your previous partial reply')) {
    resumedContext = input.messages;
    text('RESUME_FINISHED');
  } else {
    text('ROOT_OK');
  }
  emit('message_delta', { delta: { stop_reason: stopReason }, usage: { output_tokens: 3 } });
  emit('message_stop');
  response.end();
});

try {
  await mkdir(cwd);
  await writeFile(config, 'api: {active_provider: glm, glm_key: fixture-local-key}\nmodel: {provider: glm, name: glm-5.3-flash, fallback_providers: []}\nengine: {mode: tools}\nmemory: {enabled: false}\nsession_memory: {enabled: false}\nhooks: {enabled: false}\nmcp: {enabled: false}\nsession: {enabled: true, auto_load: false}\n', { mode: 0o600 });
  await new Promise(resolve => server.listen(0, '127.0.0.1', resolve));
  async function* prompts() {
    const user = content => ({ type: 'user', message: { role: 'user', content } });
    yield user('Start two background workers.');
    await resumeGate;
    yield user('Request background resume.');
    await inputDone;
  }
  const stream = query({ prompt: prompts(), options: { cwd, env, pathToClaudeCodeExecutable: binary, forwardSubagentText: true,
    allowedTools: ['Task', 'Agent', 'Read'],
    agents: { worker: { description: 'Fixture worker', prompt: 'Follow the assigned fixture prompt', tools: ['Read'] } },
    extraArgs: { config, 'base-url': `http://127.0.0.1:${server.address().port}`, 'no-plugins': null,
      'no-self-review': null, 'deferred-schemas=false': null, tools: 'task,read' },
    stderr: data => process.stderr.write(data),
  } });
  const starts = new Map();
  const updates = new Map();
  const notifications = [];
  const snapshots = [];
  const assistant = [];
  const results = [];
  const automaticResults = [];
  for await (const frame of stream) {
    if (frame.type === 'system' && frame.subtype === 'task_started') {
      starts.set(frame.tool_use_id, frame);
    } else if (frame.type === 'system' && frame.subtype === 'task_updated') {
      updates.set(frame.run_id, frame.patch);
    } else if (frame.type === 'system' && frame.subtype === 'task_notification') {
      notifications.push(frame);
      if (frame.tool_use_id === 'stop-first') releaseOther();
      if (frame.tool_use_id === 'keep-second') askToResume();
    } else if (frame.type === 'system' && frame.subtype === 'background_tasks_changed') {
      snapshots.push(frame.tasks);
    } else if (frame.type === 'assistant' && frame.agent_id) {
      assistant.push(frame);
    } else if (frame.type === 'result' && frame.origin?.kind === 'task-notification') {
      assert.equal(frame.is_error, false);
      assert.equal(frame.result, 'ROOT_ACK_TASK_REPORT');
      automaticResults.push(frame);
    } else if (frame.type === 'result') {
      assert.equal(frame.is_error, false);
      assert.equal(frame.result, 'ROOT_OK');
      results.push(frame);
      if (results.length === 1) {
        const first = starts.get('stop-first');
        const other = starts.get('keep-second');
        assert.ok(first && other && first.task_id !== other.task_id);
        stopID = first.task_id;
        await stream.reinitialize();
        await stream.stopTask('unknown-fixture-task');
        await Promise.race([partialGate, delay(5000, undefined, { ref: false }).then(() => {
          throw new Error('stoppable child did not reach its response stream');
        })]);
        await delay(200);
        await stream.stopTask(stopID);
      }
    }
    if (results.length === 2 && notifications.length === 3 && automaticResults.length === 3) finishInput();
  }
  assert.equal(rounds, 10);
  assert.deepEqual(notifications.map(frame => [frame.tool_use_id, frame.status]),
    [['stop-first', 'stopped'], ['keep-second', 'completed'], ['resume-first', 'completed']]);
  for (const frame of notifications) {
    const start = starts.get(frame.tool_use_id);
    assert.equal(start.task_type, 'local_agent');
    assert.equal(start.is_backgrounded, true);
    assert.equal(start.spawn_depth, 1);
    assert.equal(frame.task_id, start.task_id);
    assert.equal(frame.run_id, start.run_id);
    assert.equal(frame.summary, start.description);
    assert.equal(typeof frame.output_file, 'string');
    assert.ok(updates.get(frame.run_id)?.end_time > 0);
    assert.equal(updates.get(frame.run_id)?.status, frame.status === 'stopped' ? 'killed' : 'completed');
  }
  const resumed = starts.get('resume-first');
  assert.equal(resumed.task_id, stopID);
  assert.ok(resumed.run_id > starts.get('stop-first').run_id);
  assert.deepEqual(automaticResults.map(frame => frame.origin.runId), notifications.map(frame => frame.run_id));
  assert.ok(reports[0].includes('<status>stopped</status>'));
  assert.ok(!reports[0].includes(partial));
  assert.ok(reports[1].includes('<result>OTHER_FINISHED</result>'));
  assert.ok(reports[2].includes('<result>RESUME_FINISHED</result>'));
  assert.ok(JSON.stringify(resumedContext).includes(partial));
  assert.equal(snapshots.filter(tasks => tasks.length === 2).length, 2);
  assert.ok(snapshots.some(tasks => tasks.length === 1 && tasks[0].task_id === starts.get('keep-second').task_id));
  assert.deepEqual(snapshots.at(-1), []);
  assert.equal(assistant.length, 3);
  const [aborted, completed, continued] = assistant;
  assert.equal(aborted.aborted, true);
  assert.deepEqual(aborted.message.content, [{ type: 'text', text: partial }]);
  assert.equal(completed.parent_tool_use_id, 'keep-second');
  assert.equal(continued.agent_id, stopID);
  assert.equal(continued.parent_tool_use_id, 'stop-first');
  const saved = JSON.parse(execFileSync(binary, ['sessions', 'messages', results[0].session_id, '--delegated'],
    { cwd, env, encoding: 'utf8' }));
  assert.deepEqual(saved.filter(frame => frame.type === 'assistant').map(frame => frame.uuid), assistant.map(frame => frame.uuid));
  console.log(JSON.stringify({ stopTaskScoped: true, liveSet: true, reinitializeSnapshot: true,
    runIDOnResume: true, rootContinued: true, savedFrames: saved.length }));
} finally {
  releaseOther();
  askToResume();
  finishInput();
  server.closeAllConnections();
  await new Promise(resolve => server.close(resolve));
  await rm(root, { recursive: true, force: true });
}
