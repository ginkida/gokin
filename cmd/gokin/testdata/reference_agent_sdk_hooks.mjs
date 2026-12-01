// Uses the official SDK's default process transport and synthetic local model.
import assert from 'node:assert/strict';
import {createServer} from 'node:http';
import {mkdtempSync, mkdirSync, writeFileSync, readFileSync, realpathSync, existsSync} from 'node:fs';
import {tmpdir} from 'node:os';
import {join} from 'node:path';
import {pathToFileURL} from 'node:url';
const prefix = process.env.GOKIN_AGENT_SDK_REFERENCE;
const {query} = await import(pathToFileURL(join(prefix, 'node_modules/@anthropic-ai/claude-agent-sdk/sdk.mjs')).href);
const sdk = JSON.parse(readFileSync(join(prefix, 'node_modules/@anthropic-ai/claude-agent-sdk/package.json'), 'utf8')).version;
const mode = process.argv[2];
const root = realpathSync(mkdtempSync(join(tmpdir(), 'gokin-sdk-hooks-')));
const work = join(root, 'work'); mkdirSync(work, {mode: 0o700});
const config = join(root, 'config.yaml');
writeFileSync(config, `api: {active_provider: glm, glm_key: fixture-local-key}
model: {provider: glm, name: glm-5.3-flash, fallback_providers: []}
engine: {mode: tools}
context: {enable_auto_summary: false}
done_gate: {enabled: false}
memory: {enabled: false}
session_memory: {enabled: false}
hooks: {enabled: ${mode !== 'disabled'}}
mcp: {enabled: false}
permission: {enabled: true, rules: {bash: ${mode === 'hard-deny' ? 'deny' : 'allow'}}}
`, {mode: 0o600});
let requests = 0;
let sawPromptContext = false, sawPostContext = false;
const command = mode === 'tool-failure' ? 'exit 9' : 'printf ORIGINAL > original.txt';
const server = createServer((req, res) => {
  let body = '';
  req.on('data', b => body += b);
  req.on('end', () => {
    if (!String(req.headers['x-api-key'] ?? req.headers.authorization).includes('fixture-local-key')) {
      res.writeHead(403); res.end('{}'); return;
    }
    requests++;
    const request = JSON.parse(body);
    if (requests === 1) sawPromptContext = body.includes('SDK_PROMPT_CONTEXT');
    if (requests === 2) sawPostContext = body.includes('SDK_POST_CONTEXT');
    res.writeHead(200, {'Content-Type': 'text/event-stream'});
    const emit = (event, data) => res.write(`event: ${event}\ndata: ${JSON.stringify(data)}\n\n`);
    emit('message_start', {type: 'message_start', message: {id: 'hook-fixture', type: 'message', role: 'assistant', model: 'glm-5.3-flash', content: [], usage: {input_tokens: 12, output_tokens: 0}}});
    if (requests === 1) {
      if (mode !== 'hard-deny') assert.ok(request.tools.some(t => t.name === 'bash'));
      emit('content_block_start', {type: 'content_block_start', index: 0, content_block: {type: 'tool_use', id: 'hook-tool-id', name: 'bash', input: {}}});
      emit('content_block_delta', {type: 'content_block_delta', index: 0, delta: {type: 'input_json_delta', partial_json: JSON.stringify({command})}});
      emit('content_block_stop', {type: 'content_block_stop', index: 0});
    } else {
      emit('content_block_start', {type: 'content_block_start', index: 0, content_block: {type: 'text', text: ''}});
      emit('content_block_delta', {type: 'content_block_delta', index: 0, delta: {type: 'text_delta', text: 'SDK_HOOKS_OK'}});
      emit('content_block_stop', {type: 'content_block_stop', index: 0});
    }
    emit('message_delta', {type: 'message_delta', delta: {stop_reason: requests === 1 ? 'tool_use' : 'end_turn', stop_sequence: null}, usage: {output_tokens: 4}});
    emit('message_stop', {type: 'message_stop'}); res.end();
  });
});
await new Promise(r => server.listen(0, '127.0.0.1', r));
const abortController = new AbortController();
const timer = setTimeout(() => abortController.abort(), 30000);
const events = [];
let signalStarted;
const started = new Promise(r => signalStarted = r);
let callbackAborted = false;
const hooks = {
  UserPromptSubmit: [{hooks: [async input => {
    assert.equal(input.hook_event_name, 'UserPromptSubmit');
    assert.equal(input.prompt, 'Run the fixture command.');
    events.push('prompt');
    return {hookSpecificOutput: {hookEventName: 'UserPromptSubmit', additionalContext: 'SDK_PROMPT_CONTEXT'}};
  }]}],
  PreToolUse: [{matcher: 'Bash', onFailure: mode === 'error-continue' ? 'continue' : 'block', hooks: [async (input, id, options) => {
    assert.equal(input.hook_event_name, 'PreToolUse');
    assert.equal(input.tool_name, 'Bash');
    assert.equal(input.tool_use_id, 'hook-tool-id');
    assert.equal(id, 'hook-tool-id');
    assert.equal(input.tool_input.command, command);
    assert.equal(realpathSync(input.cwd), work);
    events.push('pre');
    if (mode === 'cancel') {
      signalStarted();
      await new Promise(r => {
        if (options.signal.aborted) { callbackAborted = true; r(); }
        else options.signal.addEventListener('abort', () => { callbackAborted = true; r(); }, {once: true});
      });
      return {hookSpecificOutput: {hookEventName: 'PreToolUse', permissionDecision: 'allow'}};
    }
    if (mode.startsWith('error-')) throw new Error('fixture callback failed');
    if (mode === 'invalid-block') return {hookSpecificOutput: {hookEventName: 'PreToolUse', permissionDecision: 'invalid'}};
    if (mode === 'deny') return {hookSpecificOutput: {hookEventName: 'PreToolUse', permissionDecision: 'deny', permissionDecisionReason: 'fixture hook refusal'}};
    if (mode === 'updated') return {hookSpecificOutput: {hookEventName: 'PreToolUse', permissionDecision: 'allow', updatedInput: {command: 'printf CHANGED > changed.txt'}}};
    return {hookSpecificOutput: {hookEventName: 'PreToolUse', permissionDecision: 'allow'}};
  }]}],
  PostToolUse: [{matcher: 'Bash', hooks: [async (input, id) => {
    assert.equal(input.hook_event_name, 'PostToolUse');
    assert.equal(id, 'hook-tool-id');
    assert.equal(input.tool_input.command, mode === 'updated' ? 'printf CHANGED > changed.txt' : command);
    events.push('post');
    return {hookSpecificOutput: {hookEventName: 'PostToolUse', additionalContext: 'SDK_POST_CONTEXT'}};
  }]}],
  PostToolUseFailure: [{matcher: 'Bash', hooks: [async (input, id) => {
    assert.equal(input.hook_event_name, 'PostToolUseFailure');
    assert.equal(id, 'hook-tool-id');
    assert.ok(input.error.length > 0);
    events.push('failure'); return {};
  }]}],
  Stop: [{hooks: [async input => {
    assert.equal(input.hook_event_name, 'Stop'); events.push('stop'); return {};
  }]}],
};
if (mode === 'unsupported') hooks.SessionStart = [{hooks: [async () => ({})]}];
const env = Object.fromEntries(Object.entries(process.env).filter(([k]) => !/(KEY|TOKEN|SECRET|PASSWORD|CREDENTIAL|AUTHORIZATION|CLAUDECODE)/i.test(k)));
let q;
try {
  q = query({prompt: 'Run the fixture command.', options: {
    cwd: work, pathToClaudeCodeExecutable: process.env.GOKIN_REFERENCE_BINARY, abortController,
    env: {...env, HOME: root, XDG_CONFIG_HOME: join(root, 'config'), XDG_DATA_HOME: join(root, 'data'), CLAUDE_CONFIG_DIR: join(root, 'claude')},
    extraArgs: {config, 'base-url': `http://127.0.0.1:${server.address().port}`, 'no-session-persistence': null, tools: 'bash', 'no-self-review': null, 'deferred-schemas=false': null},
    hooks, stderr: s => process.stderr.write(s),
  }});
  const interrupt = mode === 'cancel' ? started.then(() => q.interrupt()) : undefined;
  const messages = []; let error;
  try { for await (const message of q) messages.push(message); } catch (e) { error = e; }
  if (events.includes('pre')) await interrupt;
  const blockedAtInit = mode === 'unsupported' || mode === 'disabled';
  if (blockedAtInit) {
    assert.ok(error, 'invalid initialization must fail'); assert.equal(requests, 0); assert.deepEqual(events, []);
  } else {
    if (mode === 'cancel') {
      const result = messages.filter(m => m.type === 'result').at(-1);
      assert.equal(result?.is_error, true, JSON.stringify({events, requests, result, error: String(error)}));
      assert.equal(callbackAborted, true); assert.equal(requests, 1);
    } else if (['deny', 'error-block', 'invalid-block'].includes(mode)) {
      assert.match(String(error), /Claude Code returned an error result:.*hook/);
      assert.equal(requests, 2);
      const result = messages.filter(m => m.type === 'result').at(-1);
      assert.equal(result?.is_error, true);
    } else {
      if (error) throw error;
      assert.equal(requests, 2);
      const result = messages.filter(m => m.type === 'result').at(-1);
      assert.equal(result.result, 'SDK_HOOKS_OK');
      assert.ok(events.includes('stop'));
    }
    assert.equal(events.filter(e => e === 'prompt').length, 1);
    assert.equal(events.filter(e => e === 'pre').length, 1);
    assert.equal(sawPromptContext, true);
    const runs = ['allow', 'updated', 'error-continue'].includes(mode);
    assert.equal(events.filter(e => e === 'post').length, runs ? 1 : 0, JSON.stringify(events));
    assert.equal(sawPostContext, runs);
    if (mode === 'tool-failure') assert.equal(events.filter(e => e === 'failure').length, 1);
  }
  if (['allow', 'error-continue'].includes(mode)) assert.equal(readFileSync(join(work, 'original.txt'), 'utf8'), 'ORIGINAL');
  else assert.equal(existsSync(join(work, 'original.txt')), false);
  if (mode === 'updated') assert.equal(readFileSync(join(work, 'changed.txt'), 'utf8'), 'CHANGED');
  else assert.equal(existsSync(join(work, 'changed.txt')), false);
  console.log(JSON.stringify({mode, sdk, requests, events, passed: true}));
} catch (error) { console.error(error); process.exitCode = 1; }
finally { clearTimeout(timer); q?.close(); server.closeAllConnections(); await new Promise(r => server.close(r)); }
