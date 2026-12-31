import assert from 'node:assert/strict';
import { mkdtemp, mkdir, readFile, realpath, rm, writeFile } from 'node:fs/promises';
import { createServer } from 'node:http';
import { tmpdir } from 'node:os';
import { join } from 'node:path';
import { pathToFileURL } from 'node:url';

const mode = process.argv[2];
assert.ok(['targeted', 'all', 'explicit-stop', 'foreground'].includes(mode));
const explicit = mode === 'explicit-stop';
const foreground = mode === 'foreground';
const { query } = await import(pathToFileURL(join(process.env.GOKIN_AGENT_SDK_REFERENCE,
  'node_modules/@anthropic-ai/claude-agent-sdk/sdk.mjs')));
const root = await realpath(await mkdtemp(join(tmpdir(), 'gokin-sdk-shell-')));
const cwd = join(root, 'work');
const config = join(root, 'config.yaml');
const env = Object.fromEntries(Object.entries(process.env).filter(([key]) =>
  !/(KEY|TOKEN|SECRET|PASSWORD|CREDENTIAL|AUTHORIZATION|CLAUDECODE)/i.test(key)));
Object.assign(env, { HOME: root, XDG_CONFIG_HOME: join(root, 'config'),
  XDG_DATA_HOME: join(root, 'data'), CLAUDE_CONFIG_DIR: join(root, 'claude'),
  CLAUDE_CODE_DISABLE_BACKGROUND_TASKS: '0' });
let closeInput;
const holdInput = new Promise(resolve => { closeInput = resolve; });
const requests = [];
const command = 'echo started >> started; printf SHELL_BEFORE; ' +
  'while [ ! -f release ]; do sleep 0.05; done; printf SHELL_AFTER; ls expected-missing-file; cd subdir';
const server = createServer(async (request, response) => {
  let body = '';
  for await (const chunk of request) body += chunk;
  if (request.url.includes('count_tokens')) {
    response.writeHead(200, { 'Content-Type': 'application/json' }).end('{"input_tokens":10}');
    return;
  }
  const input = JSON.parse(body);
  const last = JSON.stringify(input.messages.at(-1).content);
  const launch = requests.length === 0 && last.includes('Run the shell fixture');
  requests.push(last);
  const type = launch ? 'tool_use' : 'text';
  const text = last.includes('<task-notification>') ? 'REPORT_READ' : 'ROOT_RETURNED';
  response.writeHead(200, { 'Content-Type': 'text/event-stream' });
  const emit = (type, fields = {}) => response.write(`event: ${type}\ndata: ${JSON.stringify({ type, ...fields })}\n\n`);
  emit('message_start', { message: { id: `fixture-${requests.length}`, type: 'message', role: 'assistant',
    model: input.model, content: [], usage: { input_tokens: 10, output_tokens: 0 } } });
  emit('content_block_start', { index: 0, content_block: launch ?
    { type, id: 'bash-fixture', name: 'bash', input: {} } : { type, text: '' } });
  emit('content_block_delta', { index: 0, delta: launch ?
    { type: 'input_json_delta', partial_json: JSON.stringify({ command, description: 'Wait for release',
      run_in_background: explicit }) } : { type: 'text_delta', text } });
  emit('content_block_stop', { index: 0 });
  emit('message_delta', { delta: { stop_reason: launch ? 'tool_use' : 'end_turn' }, usage: { output_tokens: 3 } });
  emit('message_stop');
  response.end();
});

const abortController = new AbortController();
const deadline = setTimeout(() => abortController.abort(), 20_000);
let stream;
try {
  await mkdir(join(cwd, 'subdir'), { recursive: true });
  await writeFile(config, 'api: {active_provider: glm, glm_key: fixture-local-key}\nmodel: {provider: glm, name: glm-5.3-flash, fallback_providers: []}\nengine: {mode: tools}\nmemory: {enabled: false}\nsession_memory: {enabled: false}\nhooks: {enabled: false}\nmcp: {enabled: false}\nsession: {enabled: true, auto_load: false}\n', { mode: 0o600 });
  await new Promise(resolve => server.listen(0, '127.0.0.1', resolve));
  async function* prompts() {
    yield { type: 'user', message: { role: 'user', content: 'Run the shell fixture.' } };
    await holdInput;
  }
  stream = query({ prompt: prompts(), options: { cwd, env, abortController,
    pathToClaudeCodeExecutable: process.env.GOKIN_REFERENCE_BINARY,
    allowedTools: ['Bash'], extraArgs: { config, 'base-url': `http://127.0.0.1:${server.address().port}`,
      'no-plugins': null, 'no-self-review': null, 'deferred-schemas=false': null, tools: 'bash' },
    stderr: data => process.stderr.write(data),
  } });
  let start, notification, update, progress;
  const results = [];
  for await (const frame of stream) {
    if (frame.type === 'system' && frame.subtype === 'task_started') {
      assert.equal(start, undefined, JSON.stringify({ previous: start, current: frame, requests }));
      start = frame;
      assert.equal(start.task_type, 'local_bash');
      assert.equal(start.tool_use_id, 'bash-fixture');
      assert.equal(start.is_backgrounded, explicit);
      const waitUntil = Date.now() + 5_000;
      for (;;) {
        try { if ((await readFile(join(cwd, 'started'), 'utf8')).includes('started')) break; }
        catch (err) { if (err.code !== 'ENOENT') throw err; }
        assert.ok(Date.now() < waitUntil, 'Bash process never reached its gate');
        await new Promise(resolve => setTimeout(resolve, 20));
      }
      if (foreground) {
        await writeFile(join(cwd, 'release'), '');
      } else if (!explicit) {
        assert.equal(await stream.backgroundTasks('wrong-tool'), false);
        assert.equal(await stream.backgroundTasks(mode === 'targeted' ? start.tool_use_id : undefined), true);
        assert.equal(await stream.backgroundTasks(start.tool_use_id), false);
      }
    } else if (frame.type === 'system' && frame.subtype === 'task_updated' && frame.patch.is_backgrounded) {
      update = frame;
    } else if (frame.type === 'system' && frame.subtype === 'task_progress') {
      assert.ok(start && !notification);
      assert.equal(frame.task_id, start.task_id);
      assert.equal(frame.run_id, start.run_id);
      assert.equal(frame.tool_use_id, start.tool_use_id);
      assert.equal(frame.usage.total_tokens, 0);
      assert.equal(frame.usage.tool_uses, 0);
      assert.ok(frame.usage.duration_ms > 0);
      progress = frame;
      if (mode === 'targeted' && results.length === 1) await writeFile(join(cwd, 'release'), '');
    } else if (frame.type === 'system' && frame.subtype === 'task_notification') {
      assert.equal(notification, undefined);
      notification = frame;
      assert.equal(frame.status, explicit ? 'stopped' : 'completed');
      assert.equal(frame.task_id, start.task_id);
      assert.equal(frame.run_id, start.run_id);
      assert.equal(frame.tool_use_id, start.tool_use_id);
      const output = await readFile(frame.output_file, 'utf8');
      assert.match(output, /SHELL_BEFORE/);
      if (explicit) assert.doesNotMatch(output, /SHELL_AFTER/);
      else assert.match(output, /SHELL_AFTER/);
    } else if (frame.type === 'result') {
      assert.equal(frame.is_error, false, JSON.stringify(requests));
      results.push(frame);
      if (results.length === 1) {
        assert.ok(start, JSON.stringify(requests));
        assert.equal(frame.result, 'ROOT_RETURNED');
        assert.equal(notification, undefined);
        if (foreground) {
          closeInput();
        } else if (explicit) {
          await stream.stopTask(start.task_id);
        } else if (mode !== 'targeted' || progress) {
          await writeFile(join(cwd, 'release'), '');
        }
      } else {
        assert.equal(frame.result, 'REPORT_READ');
        assert.equal(frame.origin.runId, start.run_id);
        closeInput();
      }
    }
  }
  assert.ok(start);
  assert.equal(await readFile(join(cwd, 'started'), 'utf8'), 'started\n');
  assert.equal(results.length, foreground ? 1 : 2);
  if (foreground) {
    assert.equal(notification, undefined);
    assert.match(requests[1], /SHELL_AFTER/);
    assert.match(requests[1], /STDERR/);
  } else {
    assert.ok(notification);
    assert.match(requests[1], /background/);
    assert.ok(requests[1].includes(start.task_id));
    if (!explicit) {
      assert.equal(update.run_id, start.run_id);
      assert.match(requests[2], /SHELL_AFTER/);
    }
    if (mode === 'targeted') assert.ok(progress, 'the promoted shell never emitted progress');
  }
  console.log(JSON.stringify({ mode, startedOnce: true, report: !foreground, outputVerified: true }));
} finally {
  clearTimeout(deadline);
  await writeFile(join(cwd, 'release'), '').catch(() => {});
  closeInput();
  stream?.close();
  server.closeAllConnections();
  await new Promise(resolve => server.close(resolve));
  await rm(root, { recursive: true, force: true });
}
