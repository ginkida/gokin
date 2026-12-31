import assert from 'node:assert/strict';
import { mkdtemp, mkdir, realpath, rm, writeFile } from 'node:fs/promises';
import { createServer } from 'node:http';
import { tmpdir } from 'node:os';
import { join } from 'node:path';
import { pathToFileURL } from 'node:url';

const mode = process.argv[2];
assert.ok(['targeted', 'all'].includes(mode));
const { query } = await import(pathToFileURL(join(process.env.GOKIN_AGENT_SDK_REFERENCE,
  'node_modules/@anthropic-ai/claude-agent-sdk/sdk.mjs')));
const binary = process.env.GOKIN_REFERENCE_BINARY;
const root = await realpath(await mkdtemp(join(tmpdir(), 'gokin-live-foreground-')));
const cwd = join(root, 'work');
const config = join(root, 'config.yaml');
const env = Object.fromEntries(Object.entries(process.env).filter(([key]) =>
  !/(KEY|TOKEN|SECRET|PASSWORD|CREDENTIAL|AUTHORIZATION|CLAUDECODE)/i.test(key)));
Object.assign(env, { HOME: root, XDG_CONFIG_HOME: join(root, 'config'),
  XDG_DATA_HOME: join(root, 'data'), CLAUDE_CONFIG_DIR: join(root, 'claude'),
  CLAUDE_CODE_DISABLE_BACKGROUND_TASKS: '0' });

const gates = Array.from({ length: 2 }, () => {
  let release, entered;
  const ready = new Promise(resolve => { entered = resolve; });
  const output = new Promise(resolve => { release = resolve; });
  return { release, entered, ready, output };
});
let resumeInput, finishInput, childID;
const resume = new Promise(resolve => { resumeInput = resolve; });
const finished = new Promise(resolve => { finishInput = resolve; });
const requests = [];
const server = createServer(async (request, response) => {
  let body = '';
  for await (const chunk of request) body += chunk;
  if (request.url.includes('count_tokens')) {
    response.writeHead(200, { 'Content-Type': 'application/json' }).end('{"input_tokens":10}');
    return;
  }
  const input = JSON.parse(body);
  const last = JSON.stringify(input.messages.at(-1).content);
  const child = JSON.stringify(input.system ?? '').includes('PROMOTION_CHILD_ACTOR');
  const isResume = last.includes('Resume promoted worker') || last.includes('Finish resumed worker');
  const call = !child && (last.includes('Start promotable worker') || last.includes('Resume promoted worker'));
  requests.push({ child, isResume, last });
  if (child) {
    const gate = gates[isResume ? 1 : 0];
    gate.entered();
    await gate.output;
  }
  const id = `fixture-${requests.length}`;
  const text = child ? (isResume ? 'RESUMED_CHILD_REPORT' : 'PROMOTED_CHILD_REPORT') :
    last.includes('<task-notification>') ? 'ROOT_READ_REPORT' : 'ROOT_CONTINUED';
  const type = call ? 'tool_use' : 'text';
  const args = isResume ? { resume: childID, prompt: 'Finish resumed worker' } :
    { subagent_type: 'fixture-worker', prompt: 'Finish initial worker' };
  response.writeHead(200, { 'Content-Type': 'text/event-stream' });
  const emit = (type, fields = {}) => response.write(`event: ${type}\ndata: ${JSON.stringify({ type, ...fields })}\n\n`);
  emit('message_start', { message: { id, type: 'message', role: 'assistant', model: input.model,
    content: [], usage: { input_tokens: 10, output_tokens: 0 } } });
  emit('content_block_start', { index: 0, content_block: call ?
    { type, id: isResume ? 'resume-worker' : 'start-worker', name: 'task', input: {} } : { type, text: '' } });
  emit('content_block_delta', { index: 0, delta: call ? { type: 'input_json_delta', partial_json: JSON.stringify({
    ...args, description: 'Promotable worker', run_in_background: false,
  }) } : { type: 'text_delta', text } });
  emit('content_block_stop', { index: 0 });
  emit('message_delta', { delta: { stop_reason: call ? 'tool_use' : 'end_turn' }, usage: { output_tokens: 3 } });
  emit('message_stop');
  response.end();
});

try {
  await mkdir(cwd);
  await writeFile(config, 'api: {active_provider: glm, glm_key: fixture-local-key}\nmodel: {provider: glm, name: glm-5.3-flash, fallback_providers: []}\nengine: {mode: tools}\nmemory: {enabled: false}\nsession_memory: {enabled: false}\nhooks: {enabled: false}\nmcp: {enabled: false}\nsession: {enabled: true, auto_load: false}\n', { mode: 0o600 });
  await new Promise(resolve => server.listen(0, '127.0.0.1', resolve));
  async function* prompts() {
    const user = content => ({ type: 'user', message: { role: 'user', content } });
    yield user('Start promotable worker.');
    await resume;
    yield user('Resume promoted worker.');
    await finished;
  }
  const stream = query({ prompt: prompts(), options: { cwd, env, pathToClaudeCodeExecutable: binary, forwardSubagentText: true,
    allowedTools: ['Task', 'Agent', 'Read'],
    agents: { 'fixture-worker': { description: 'Backgrounding probe', prompt: 'PROMOTION_CHILD_ACTOR', tools: ['Read'] } },
    extraArgs: { config, 'base-url': `http://127.0.0.1:${server.address().port}`, 'no-plugins': null,
      'no-self-review': null, 'deferred-schemas=false': null, tools: 'task,read' }, stderr: data => process.stderr.write(data),
  } });

  const starts = [], promoted = [], terminal = [], delegated = [], results = [], snapshots = [];
  for await (const frame of stream) {
    if (frame.type === 'system' && frame.subtype === 'task_started') {
      const stage = starts.length;
      starts.push(frame);
      childID ??= frame.task_id;
      assert.equal(frame.task_id, childID);
      assert.equal(frame.is_backgrounded, false);
      await gates[stage].ready;
      assert.equal(await stream.backgroundTasks('not-a-running-tool'), false);
      assert.equal(await stream.backgroundTasks(mode === 'targeted' ? frame.tool_use_id : undefined), true);
      assert.equal(await stream.backgroundTasks(frame.tool_use_id), false);
    } else if (frame.type === 'system' && frame.subtype === 'task_updated' && frame.patch.is_backgrounded) {
      promoted.push(frame);
    } else if (frame.type === 'system' && frame.subtype === 'task_notification') {
      assert.equal(frame.status, 'completed');
      terminal.push(frame);
    } else if (frame.type === 'system' && frame.subtype === 'background_tasks_changed') {
      snapshots.push(frame.tasks);
    } else if (frame.type === 'assistant' && frame.agent_id) {
      delegated.push(frame);
    } else if (frame.type === 'result') {
      assert.equal(frame.is_error, false, JSON.stringify(requests));
      results.push(frame);
      if (frame.result === 'ROOT_CONTINUED') {
        const stage = (results.length - 1) / 2;
        assert.equal(delegated.length, stage);
        gates[stage].release();
      } else if (results.length === 2) {
        resumeInput();
      } else {
        finishInput();
      }
    }
  }
  assert.deepEqual(results.map(frame => frame.result), ['ROOT_CONTINUED', 'ROOT_READ_REPORT', 'ROOT_CONTINUED', 'ROOT_READ_REPORT']);
  assert.equal(starts.length, 2);
  assert.deepEqual(starts.map(frame => frame.tool_use_id), ['start-worker', 'resume-worker']);
  assert.ok(starts[1].run_id > starts[0].run_id);
  assert.deepEqual(promoted.map(frame => frame.run_id), starts.map(frame => frame.run_id));
  assert.deepEqual(terminal.map(frame => frame.run_id), starts.map(frame => frame.run_id));
  assert.deepEqual(results.filter(frame => frame.origin).map(frame => frame.origin.runId), starts.map(frame => frame.run_id));
  assert.deepEqual(delegated.map(frame => frame.agent_id), [childID, childID]);
  assert.deepEqual(delegated.map(frame => frame.parent_tool_use_id), ['start-worker', 'start-worker']);
  assert.equal(requests.filter(request => request.child).length, 2);
  assert.equal(requests.filter(request => request.last.includes('Agent spawned in background')).length, 2);
  assert.equal(snapshots.filter(tasks => tasks.length === 1 && tasks[0].task_id === childID).length, 2);
  assert.deepEqual(snapshots.at(-1), []);
  console.log(JSON.stringify({ mode, continuedBeforeChild: true, unchangedTaskID: true, resumedAndPromoted: true, runs: starts.length }));
} finally {
  for (const gate of gates) gate.release();
  resumeInput();
  finishInput();
  server.closeAllConnections();
  await new Promise(resolve => server.close(resolve));
  await rm(root, { recursive: true, force: true });
}
