import assert from 'node:assert/strict';
import { execFileSync } from 'node:child_process';
import { randomUUID } from 'node:crypto';
import { mkdir, mkdtemp, realpath, rm, writeFile } from 'node:fs/promises';
import { createServer } from 'node:http';
import { tmpdir } from 'node:os';
import { join } from 'node:path';
import { setTimeout as delay } from 'node:timers/promises';
import { pathToFileURL } from 'node:url';

const binary = process.env.GOKIN_REFERENCE_BINARY;
const reference = process.argv.includes('--reference');
const openText = process.argv.includes('--open-text');
const root = await realpath(await mkdtemp(join(tmpdir(), 'gokin-sdk-abort-')));
const cwd = join(root, 'work');
const cfg = join(root, 'config.yaml');
const prefix = 'The captured partial ans';
const hostUUID = randomUUID();
const env = Object.fromEntries(Object.entries(process.env).filter(([key]) =>
  !/(KEY|TOKEN|SECRET|PASSWORD|CREDENTIAL|AUTHORIZATION|CLAUDECODE)/i.test(key)));
Object.assign(env, { HOME: root, XDG_CONFIG_HOME: join(root, 'config'),
  XDG_DATA_HOME: join(root, 'data'), CLAUDE_CONFIG_DIR: join(root, 'claude'),
  CLAUDE_CODE_DISABLE_NONESSENTIAL_TRAFFIC: '1', DISABLE_TELEMETRY: '1', DISABLE_ERROR_REPORTING: '1' });
process.env.CLAUDE_CONFIG_DIR = env.CLAUDE_CONFIG_DIR;
const { query, getSessionMessages } = await import(pathToFileURL(join(process.env.GOKIN_AGENT_SDK_REFERENCE,
  'node_modules/@anthropic-ai/claude-agent-sdk/sdk.mjs')));
const abortController = new AbortController();
const watchdog = setTimeout(() => abortController.abort(), 30_000);

let signalPartial;
const partialSent = new Promise(resolve => { signalPartial = resolve; });
let rounds = 0;
let resumed;
const server = createServer(async (request, response) => {
  let body = '';
  for await (const chunk of request) body += chunk;
  if (request.url.includes('count_tokens')) {
    response.writeHead(200, { 'Content-Type': 'application/json' }).end('{"input_tokens":10}');
    return;
  }
  if (request.method !== 'POST' || !request.url.startsWith('/v1/messages')) {
    response.writeHead(404, { 'Content-Type': 'application/json' }).end('{}');
    return;
  }
  const payload = JSON.parse(body);
  const prompt = JSON.stringify(payload.messages ?? []);
  const continuation = prompt.includes('Finish from that partial answer.');
  const initial = !continuation && prompt.includes('Begin the interrupted answer.');
  if (initial || continuation) rounds++;
  if (continuation) resumed = payload;
  response.writeHead(200, { 'Content-Type': 'text/event-stream' });
  const emit = (type, fields = {}, callback) =>
    response.write(`event: ${type}\ndata: ${JSON.stringify({ type, ...fields })}\n\n`, callback);
  emit('message_start', { message: { id: `fixture-${rounds}`, type: 'message', role: 'assistant',
    model: payload.model, content: [], usage: { input_tokens: 10, output_tokens: 0 } } });
  emit('content_block_start', { index: 0, content_block: { type: 'text', text: '' } });
  emit('content_block_delta', { index: 0, delta: { type: 'text_delta',
    text: initial ? prefix : continuation ? 'RESUMED_OK' : 'Auxiliary fixture' } });
  if (initial) {
    if (openText) {
      response.write(': wait for interrupt\n\n', signalPartial);
      return;
    }
    // The provider proposed a tool call but the round has no terminal event.
    emit('content_block_stop', { index: 0 });
    emit('content_block_start', { index: 1, content_block: { type: 'tool_use', id: 'aborted-read',
      name: reference ? 'Read' : 'read', input: {} } });
    emit('content_block_delta', { index: 1, delta: { type: 'input_json_delta',
      partial_json: JSON.stringify({ file_path: join(cwd, 'fixture.txt') }) } });
    emit('content_block_stop', { index: 1 }, signalPartial);
    return;
  }
  emit('content_block_stop', { index: 0 });
  emit('message_delta', { delta: { stop_reason: 'end_turn', stop_sequence: null }, usage: { output_tokens: 2 } });
  emit('message_stop');
  response.end();
});

try {
  await mkdir(cwd);
  await writeFile(join(cwd, 'fixture.txt'), 'The proposed tool should not run.\n');
  await writeFile(cfg, 'api: {active_provider: glm, glm_key: fixture-local-key}\nmodel: {provider: glm, name: glm-5.3-flash, fallback_providers: []}\nengine: {mode: tools}\nmemory: {enabled: false}\nsession_memory: {enabled: false}\nhooks: {enabled: false}\nmcp: {enabled: false}\nsession: {enabled: true, auto_load: false}\n', { mode: 0o600 });
  await new Promise(resolve => server.listen(0, '127.0.0.1', resolve));
  const endpoint = `http://127.0.0.1:${server.address().port}`;
  const options = { cwd, env, abortController, pathToClaudeCodeExecutable: binary, includePartialMessages: true,
    allowedTools: ['Read'],
    extraArgs: reference ? { bare: null } :
      { config: cfg, 'base-url': endpoint, bare: null, tools: 'read', 'deferred-schemas=false': null, 'no-self-review': null },
    stderr: data => process.stderr.write(data) };
  if (reference) Object.assign(env, { ANTHROPIC_API_KEY: 'fixture-local-key', ANTHROPIC_BASE_URL: endpoint });
  let finishInput;
  const inputDone = new Promise(resolve => { finishInput = resolve; });
  async function* prompts() {
    yield { type: 'user', uuid: hostUUID, message: { role: 'user', content: 'Begin the interrupted answer.' } };
    await inputDone;
  }
  const stream = query({ prompt: prompts(), options });
  const frames = [];
  let interrupt;
  let interruptError;
  let streamError;
  try {
    for await (const frame of stream) {
      frames.push(frame);
      if (frame.type === 'stream_event' && frame.event.type === 'message_start' && !interrupt) {
        interrupt = partialSent.then(() => delay(200)).then(() => stream.interrupt()).catch(error => {
          interruptError = error;
        });
      }
      if (frame.type === 'result') {
        await interrupt;
        finishInput();
      }
    }
  } catch (error) {
    if (!reference) throw error;
    streamError = error.message;
  }
  if (!abortController.signal.aborted) await interrupt;
  const partial = frames.filter(frame => frame.type === 'assistant' && frame.aborted);
  const result = frames.find(frame => frame.type === 'result');
  if (reference) {
    const sessionID = result?.session_id ?? frames.find(frame => frame.session_id)?.session_id;
    const persisted = sessionID ? await getSessionMessages(sessionID, { dir: cwd }) : [];
    console.log(JSON.stringify({ rounds, streamError, aborted: partial.length, stopReason: partial[0]?.message.stop_reason ?? null,
      storedUUID: !!partial[0] && persisted.some(row => row.uuid === partial[0].uuid),
      assistants: frames.filter(frame => frame.type === 'assistant')
        .map(frame => ({ aborted: frame.aborted ?? false, stopReason: frame.message.stop_reason, content: frame.message.content })),
      savedText: persisted.some(row => JSON.stringify(row.message).includes(prefix)),
      interruptError: interruptError?.message,
      emitted: frames.map(frame => frame.type === 'stream_event' ? frame.event.type : frame.type) }));
  } else {
    assert.ifError(interruptError);
    assert.equal(partial.length, 1, JSON.stringify(frames));
    assert.equal(partial[0].message.stop_reason, null);
    assert.deepEqual(partial[0].message.content, [{ type: 'text', text: prefix }]);
    assert.equal(result.is_error, true);
    assert.equal(rounds, 1);
    assert.ok(!frames.some(frame => frame.type === 'user' || frame.event?.content_block?.type === 'tool_use'));
    const sessions = (...args) => JSON.parse(execFileSync(binary, ['sessions', ...args],
      { cwd, env, encoding: 'utf8' }));
    const saved = sessions('messages', result.session_id, '--with-ids');
    assert.deepEqual(saved.map(row => row.uuid), [hostUUID, partial[0].uuid]);
    assert.equal(saved[1].aborted, true);
    assert.equal(saved[1].message.parts[0].text, prefix);
    const { sessionId } = sessions('fork', result.session_id, '--up-to', partial[0].uuid);
    const branch = sessions('messages', sessionId, '--with-ids');
    assert.equal(branch[1].aborted, true);
    assert.notEqual(branch[1].uuid, partial[0].uuid);
    let resumedResult;
    for await (const frame of query({ prompt: 'Finish from that partial answer.', options: { ...options, resume: sessionId } })) {
      if (frame.type === 'result') resumedResult = frame;
    }
    assert.equal(resumedResult?.result, 'RESUMED_OK');
    assert.equal(rounds, 2);
    const wire = JSON.stringify(resumed.messages);
    assert.ok(wire.includes(prefix));
    assert.ok(!wire.includes('aborted-read'));
    console.log(JSON.stringify({ abortedFrame: true, matchedSavedUUID: true, forkResumed: true, proposedToolOmitted: true }));
  }
} finally {
  clearTimeout(watchdog);
  server.closeAllConnections();
  await new Promise(resolve => server.close(resolve));
  await rm(root, { recursive: true, force: true });
}
