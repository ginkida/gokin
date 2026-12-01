import assert from 'node:assert/strict';
import { spawn } from 'node:child_process';
import { mkdtemp, mkdir, realpath, rm, writeFile } from 'node:fs/promises';
import { createServer } from 'node:http';
import { tmpdir } from 'node:os';
import { join } from 'node:path';
import { createInterface } from 'node:readline';

const upstream = process.argv[2] === 'claude';
const binary = process.env.GOKIN_REFERENCE_BINARY;
const root = await realpath(await mkdtemp(join(tmpdir(), 'gokin-sdk-task-output-')));
const cwd = join(root, 'work');
const config = join(root, 'config.yaml');
const env = Object.fromEntries(Object.entries(process.env).filter(([key]) =>
  !/(KEY|TOKEN|SECRET|PASSWORD|CREDENTIAL|AUTHORIZATION|CLAUDECODE)/i.test(key)));
Object.assign(env, { HOME: root, XDG_CONFIG_HOME: join(root, 'config'),
  XDG_DATA_HOME: join(root, 'data'), CLAUDE_CONFIG_DIR: join(root, 'claude'),
  CLAUDE_CODE_DISABLE_NONESSENTIAL_TRAFFIC: '1', CLAUDE_CODE_DISABLE_BACKGROUND_TASKS: '0' });
const shell = 'printf BEFORE; while [ ! -f release ]; do sleep 0.05; done; printf %12000s x; printf AFTER; exit 7';
let modelCalls = 0;
const server = createServer(async (request, response) => {
  let body = '';
  for await (const chunk of request) body += chunk;
  if (request.url.includes('count_tokens')) {
    response.writeHead(200, { 'Content-Type': 'application/json' }).end('{"input_tokens":10}');
    return;
  }
  const input = JSON.parse(body);
  const launch = modelCalls++ === 0;
  const text = JSON.stringify(input.messages.at(-1).content).includes('task-notification') ? 'REPORT' : 'ROOT';
  const type = launch ? 'tool_use' : 'text';
  const tool = upstream ? 'Bash' : 'bash';
  response.writeHead(200, { 'Content-Type': 'text/event-stream' });
  const emit = (type, fields = {}) => response.write(`event: ${type}\ndata: ${JSON.stringify({ type, ...fields })}\n\n`);
  emit('message_start', { message: { id: `fixture-${modelCalls}`, type: 'message', role: 'assistant',
    model: input.model, content: [], usage: { input_tokens: 10, output_tokens: 0 } } });
  emit('content_block_start', { index: 0, content_block: launch ?
    { type, id: 'shell-output', name: tool, input: {} } : { type, text: '' } });
  emit('content_block_delta', { index: 0, delta: launch ?
    { type: 'input_json_delta', partial_json: JSON.stringify({ command: shell, description: 'Shell output fixture',
      run_in_background: true }) } : { type: 'text_delta', text } });
  emit('content_block_stop', { index: 0 });
  emit('message_delta', { delta: { stop_reason: launch ? 'tool_use' : 'end_turn' }, usage: { output_tokens: 3 } });
  emit('message_stop');
  response.end();
});

let child, timeout, closed;
try {
  await mkdir(cwd);
  await writeFile(config, 'api: {active_provider: glm, glm_key: fixture-local-key}\nmodel: {provider: glm, name: glm-5.3-flash, fallback_providers: []}\nengine: {mode: tools}\nmemory: {enabled: false}\nsession_memory: {enabled: false}\nhooks: {enabled: false}\nmcp: {enabled: false}\nsession: {enabled: true, auto_load: false}\n', { mode: 0o600 });
  await new Promise(resolve => server.listen(0, '127.0.0.1', resolve));
  const url = `http://127.0.0.1:${server.address().port}`;
  const args = ['--input-format', 'stream-json', '--output-format', 'stream-json', '--verbose', '--allowedTools', 'Bash'];
  if (upstream) {
    args.push('--print', '--model', 'claude-haiku-4-5');
    Object.assign(env, { ANTHROPIC_API_KEY: 'local-fixture-key', ANTHROPIC_BASE_URL: url });
  } else {
    args.push('--config', config, '--base-url', url, '--no-plugins', '--no-self-review', '--deferred-schemas=false', '--tools', 'bash');
  }
  child = spawn(binary, args, { cwd, env });
  child.stderr.pipe(process.stderr);
  closed = new Promise((resolve, reject) => {
    child.once('error', reject);
    child.once('close', (code, signal) => resolve({ code, signal }));
  });
  timeout = setTimeout(() => child.kill(), 24_000);
  const records = createInterface({ input: child.stdout });
  const pending = new Map();
  const frames = [];
  let frameReady;
  records.on('line', line => {
    const frame = JSON.parse(line);
    if (frame.type === 'control_response') {
      pending.get(frame.response.request_id)?.(frame.response);
      pending.delete(frame.response.request_id);
    } else {
      frames.push(frame);
      frameReady?.();
    }
  });
  const send = frame => child.stdin.write(JSON.stringify(frame) + '\n');
  let next = 0;
  const request = (subtype, fields = {}) => {
    const id = 'control-' + (++next);
    return Promise.race([closed.then(status => { throw new Error(JSON.stringify(status)); }), new Promise(resolve => {
      pending.set(id, resolve);
      send({ type: 'control_request', request_id: id, request: { subtype, ...fields } });
    })]);
  };
  const find = async predicate => {
    for (;;) {
      const match = frames.find(predicate);
      if (match) return match;
      await Promise.race([closed.then(status => { throw new Error(JSON.stringify({ status, frames })); }),
        new Promise(resolve => { frameReady = resolve; })]);
    }
  };
  const get = task_id => request('get_task_output', { task_id });

  assert.equal((await request('initialize')).subtype, 'success');
  send({ type: 'user', message: { role: 'user', content: 'Run the shell output fixture.' } });
  const start = await find(frame => frame.subtype === 'task_started' && frame.tool_use_id === 'shell-output');
  const initial = await find(frame => frame.type === 'result');
  assert.equal(initial.result, 'ROOT');
  const rootCalls = modelCalls;
  assert.equal((await get('../unsafe')).subtype, 'error');
  assert.deepEqual((await get('bzzzzzzzz')).response, { output: '', total_bytes: 0, truncated: false });
  let running;
  for (let attempt = 0; attempt < 50; attempt++) {
    const reply = await get(start.task_id);
    assert.equal(reply.subtype, 'success', JSON.stringify(reply));
    running = reply.response;
    if (running.output) break;
    await new Promise(resolve => setTimeout(resolve, 20));
  }
  assert.deepEqual(running, { output: 'BEFORE', total_bytes: 6, truncated: false });
  assert.equal(modelCalls, rootCalls);
  await writeFile(join(cwd, 'release'), '');
  await find(frame => frame.subtype === 'task_notification' && frame.task_id === start.task_id);
  const report = await find(frame => frame.origin?.kind === 'task-notification' && frame.type === 'result');
  assert.equal(report.result, 'REPORT');
  const reportCalls = modelCalls;
  const ended = (await get(start.task_id)).response;
  const full = 'BEFORE' + ' '.repeat(11999) + 'xAFTER\n[exited with code 7]\n';
  assert.deepEqual(ended, { output: full.slice(-8192), total_bytes: full.length, truncated: true });
  assert.deepEqual((await get(start.task_id)).response, ended);
  assert.equal(modelCalls, reportCalls);
  child.stdin.end();
  assert.deepEqual(await closed, { code: 0, signal: null });
  const resumed = spawn(binary, [...args, '--resume', start.session_id], { cwd, env });
  resumed.stderr.pipe(process.stderr);
  const resumeExit = new Promise((resolve, reject) => {
    resumed.once('error', reject);
    resumed.once('close', (code, signal) => resolve({ code, signal }));
  });
  const resumeTimeout = setTimeout(() => resumed.kill(), 9_000);
  const resumeRequest = (request_id, request) => resumed.stdin.write(
    JSON.stringify({ type: 'control_request', request_id, request }) + '\n');
  let resumedOutput;
  try {
    resumeRequest('initialize', { subtype: 'initialize' });
    for await (const line of createInterface({ input: resumed.stdout })) {
      const frame = JSON.parse(line);
      if (frame.type !== 'control_response') continue;
      assert.equal(frame.response.subtype, 'success', line);
      if (frame.response.request_id === 'initialize') {
        resumeRequest('read', { subtype: 'get_task_output', task_id: start.task_id });
      } else if (frame.response.request_id === 'read') {
        resumedOutput = frame.response.response;
        resumed.stdin.end();
      }
    }
    assert.deepEqual(await resumeExit, { code: 0, signal: null });
    assert.deepEqual(resumedOutput, ended);
    assert.equal(modelCalls, reportCalls);
  } finally {
    clearTimeout(resumeTimeout);
    resumed.kill();
    await resumeExit.catch(() => {});
  }
  console.log(JSON.stringify({ upstream, running: running.output, tailBytes: ended.output.length,
    totalBytes: ended.total_bytes, terminalExitCode: 7, afterReconnect: true, noModelCallsFromPolling: true }));
} finally {
  clearTimeout(timeout);
  await writeFile(join(cwd, 'release'), '').catch(() => {});
  child?.kill();
  await closed?.catch(() => {});
  server.closeAllConnections();
  await new Promise(resolve => server.close(resolve));
  await rm(root, { recursive: true, force: true });
}
