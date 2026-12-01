import assert from 'node:assert/strict';
import { spawn } from 'node:child_process';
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
const mode = process.argv[2];
assert.ok(['ready', 'claimed', 'nested-ready'].includes(mode));
const nested = mode === 'nested-ready';
const ready = mode !== 'claimed';
const root = await realpath(await mkdtemp(join(tmpdir(), 'gokin-report-restart-')));
const cwd = join(root, 'work');
const config = join(root, 'config.yaml');
const env = Object.fromEntries(Object.entries(process.env).filter(([key]) =>
  !/(KEY|TOKEN|SECRET|PASSWORD|CREDENTIAL|AUTHORIZATION|CLAUDECODE)/i.test(key)));
Object.assign(env, { HOME: root, XDG_CONFIG_HOME: join(root, 'config'),
  XDG_DATA_HOME: join(root, 'data'), CLAUDE_CONFIG_DIR: join(root, 'claude') });

let releaseChild, admitReport, admitParent, releaseHeld;
const childGate = new Promise(resolve => { releaseChild = resolve; });
const reportAdmitted = new Promise(resolve => { admitReport = resolve; });
const parentWaiting = new Promise(resolve => { admitParent = resolve; });
const held = new Promise(resolve => { releaseHeld = resolve; });
let resumed = false;
let requests = 0;
let reportRequests = 0;
const server = createServer(async (request, response) => {
  let data = '';
  for await (const chunk of request) data += chunk;
  if (request.url.includes('count_tokens')) {
    response.writeHead(200, { 'Content-Type': 'application/json' }).end('{"input_tokens":10}');
    return;
  }
  const input = JSON.parse(data);
  const last = JSON.stringify(input.messages.at(-1).content);
  const parent = JSON.stringify(input.system ?? '').includes('RESTART_PARENT_ACTOR');
  const id = `fixture-${++requests}`;
  const launch = last.includes('Start recoverable task');
  const launchLeaf = parent && last.includes('Spawn recoverable leaf');
  let text = 'ROOT_ESTABLISHED';
  if (last.includes('Return the restart payload')) {
    await childGate;
    text = 'RESTART_CHILD_PAYLOAD';
  } else if (last.includes('Hold foreground across the crash')) {
    releaseChild();
    await held;
  } else if (parent && !launchLeaf) {
    admitParent();
    await held;
  } else if (last.includes('<task-notification>')) {
    reportRequests++;
    assert.ok(last.includes('<result>RESTART_CHILD_PAYLOAD</result>'));
    if (!resumed) {
      admitReport();
      await held;
    }
    text = 'RECOVERED_REPORT';
  } else if (last.includes('Resume safely after restart')) {
    text = 'RESUMED_USER_TURN';
  }
  response.writeHead(200, { 'Content-Type': 'text/event-stream' });
  const emit = (type, fields = {}) => response.write(`event: ${type}\ndata: ${JSON.stringify({ type, ...fields })}\n\n`);
  const toolID = launchLeaf ? 'restart-leaf-task' : 'restart-task';
  const task = launch || launchLeaf;
  emit('message_start', { message: { id, type: 'message', role: 'assistant', model: input.model,
    content: [], usage: { input_tokens: 10, output_tokens: 0 } } });
  emit('content_block_start', { index: 0, content_block: task ?
    { type: 'tool_use', id: toolID, name: 'task', input: {} } : { type: 'text', text: '' } });
  emit('content_block_delta', { index: 0, delta: task ? { type: 'input_json_delta', partial_json: JSON.stringify({
    subagent_type: nested && launch ? 'fixture-parent' : 'fixture-worker', description: 'Restart report fixture',
    prompt: nested && launch ? 'Spawn recoverable leaf' : 'Return the restart payload', run_in_background: true,
  }) } : { type: 'text_delta', text } });
  emit('content_block_stop', { index: 0 });
  emit('message_delta', { delta: { stop_reason: task ? 'tool_use' : 'end_turn' }, usage: { output_tokens: 3 } });
  emit('message_stop');
  response.end();
});

try {
  await mkdir(cwd);
  await writeFile(config, 'api: {active_provider: glm, glm_key: fixture-local-key}\nmodel: {provider: glm, name: glm-5.3-flash, fallback_providers: []}\nengine: {mode: tools}\nmemory: {enabled: false}\nsession_memory: {enabled: false}\nhooks: {enabled: false}\nmcp: {enabled: false}\nsession: {enabled: true, auto_load: false}\n', { mode: 0o600 });
  await new Promise(resolve => server.listen(0, '127.0.0.1', resolve));
  const address = `http://127.0.0.1:${server.address().port}`;
  const agents = {
    'fixture-worker': { description: 'Restart fixture', prompt: 'Return text for the fixture', tools: ['Read'] },
    'fixture-parent': { description: 'Restart parent', prompt: 'RESTART_PARENT_ACTOR', tools: ['Task', 'Read'] },
  };
  const first = spawn(binary, ['--input-format', 'stream-json', '--output-format', 'stream-json', '--verbose',
    '--config', config, '--base-url', address, '--no-plugins', '--no-self-review', '--deferred-schemas=false',
    '--tools', 'task,read', '--allowedTools', 'Task,Agent,Read', '--agents', JSON.stringify(agents)], { cwd, env });
  first.stderr.pipe(process.stderr);
  const exit = new Promise((resolve, reject) => {
    first.once('error', reject);
    first.once('close', (code, signal) => resolve({ code, signal }));
  });
  const user = content => ({ type: 'user', message: { role: 'user', content } });
  const send = content => first.stdin.write(JSON.stringify(user(content)) + '\n');
  let sessionID, finishedRunID;
  try {
    send('Start recoverable task.');
    for await (const line of createInterface({ input: first.stdout })) {
      const frame = JSON.parse(line);
      if (frame.type === 'result') {
        assert.equal(frame.is_error, false);
        assert.equal(frame.result, 'ROOT_ESTABLISHED');
        sessionID = frame.session_id;
        if (mode === 'ready') send('Hold foreground across the crash.');
        else {
          if (nested) await parentWaiting;
          releaseChild();
        }
      } else if (frame.type === 'system' && frame.subtype === 'task_notification') {
        assert.equal(frame.status, 'completed');
        assert.equal(frame.tool_use_id, nested ? 'restart-leaf-task' : 'restart-task');
        finishedRunID = frame.run_id;
        if (mode === 'claimed') await reportAdmitted;
        first.kill('SIGKILL');
      }
    }
    assert.deepEqual(await exit, { code: null, signal: 'SIGKILL' });
  } finally {
    first.stdin.destroy();
    if (first.exitCode === null && first.signalCode === null) first.kill();
  }
  assert.ok(sessionID && finishedRunID);
  assert.equal(reportRequests, mode === 'claimed' ? 1 : 0);

  async function reconnect(expectReport) {
    resumed = true;
    let endPrompts;
    const promptsDone = new Promise(resolve => { endPrompts = resolve; });
    async function* prompts() {
      yield user('Resume safely after restart.');
      await promptsDone;
    }
    const results = [];
    let stderr = '';
    for await (const frame of query({ prompt: prompts(), options: {
      cwd, env, resume: sessionID, pathToClaudeCodeExecutable: binary, agents,
      allowedTools: ['Task', 'Agent', 'Read'], stderr: data => { stderr += data; },
      extraArgs: { config, 'base-url': address, 'no-plugins': null, 'no-self-review': null,
        'deferred-schemas=false': null, tools: 'task,read' },
    } })) {
      if (frame.type !== 'result') continue;
      assert.equal(frame.is_error, false, stderr);
      results.push(frame);
      if (results.length === (expectReport ? 2 : 1)) setTimeout(endPrompts, 200);
    }
    assert.deepEqual(results.map(frame => frame.result).sort(),
      (expectReport ? ['RECOVERED_REPORT', 'RESUMED_USER_TURN'] : ['RESUMED_USER_TURN']).sort());
    if (expectReport) {
      assert.equal(results.find(frame => frame.result === 'RECOVERED_REPORT').origin?.runId, finishedRunID);
    }
    return stderr;
  }
  const warning = await reconnect(ready);
  assert.equal(warning.includes('may have run before exit'), mode === 'claimed');
  await reconnect(false);
  assert.equal(reportRequests, 1);
  console.log(JSON.stringify({ mode, sigkill: true, recoveredOriginalRun: ready,
    claimedNotReplayed: mode === 'claimed', secondReconnectNoReplay: true }));
} finally {
  releaseChild();
  releaseHeld();
  server.closeAllConnections();
  await new Promise(resolve => server.close(resolve));
  await rm(root, { recursive: true, force: true });
}
