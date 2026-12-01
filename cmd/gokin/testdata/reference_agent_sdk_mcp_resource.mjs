import assert from 'node:assert/strict';
import { createServer } from 'node:http';
import { mkdirSync, mkdtempSync, realpathSync, rmSync, writeFileSync } from 'node:fs';
import { tmpdir } from 'node:os';
import { join } from 'node:path';
import { pathToFileURL } from 'node:url';

const { query, createSdkMcpServer, tool } = await import(pathToFileURL(join(
  process.env.GOKIN_AGENT_SDK_REFERENCE, 'node_modules/@anthropic-ai/claude-agent-sdk/sdk.mjs',
)).href);
const mode = process.argv[2] ?? 'mcp-read-resource';
const callMode = mode === 'mcp-call';
const root = realpathSync(mkdtempSync(join(tmpdir(), 'gokin-sdk-mcp-app-')));
const cwd = join(root, 'work');
const config = join(root, 'fixture.yml');
mkdirSync(cwd);
writeFileSync(config, [
  'api: {active_provider: glm, glm_key: fixture-local-key}',
  'model: {provider: glm, name: glm-5.3-flash, fallback_providers: []}',
  'context: {enable_auto_summary: false}',
  'done_gate: {enabled: false}',
  'memory: {enabled: false}',
  'session_memory: {enabled: false}',
  'mcp: {enabled: false}',
  `hooks: {enabled: ${callMode}}`,
  ...(callMode ? ['permission: {enabled: true, rules: {mcp__widget__app_only: ask, mcp__widget__blocked: deny}}'] : []),
].join('\n'), { mode: 0o600 });

const uri = 'ui://fixture/widget.html';
const html = '<main>Fixture widget</main>';
const ui = { csp: { resourceDomains: ['https://assets.example.invalid'] }, permissions: {} };
const toolUI = { resourceUri: uri, visibility: ['model', 'app'], label: 'Fixture label' };
function widgetTool(name, description, meta) {
  return { name, description, inputSchema: { type: 'object' }, _meta: meta };
}
let modelCalls = 0;
const reads = [];
const calls = [];
let prompts = 0;
let postHooks = 0;
const http = createServer((req, res) => {
  if (req.method !== 'POST') return res.writeHead(405).end();
  let input = '';
  req.on('data', chunk => { input += chunk; });
  req.on('end', () => {
    if (req.url !== '/widget' && req.url !== '/decoy') {
      modelCalls++;
      assert.ok(String(req.headers['x-api-key'] ?? req.headers.authorization).includes('fixture-local-key'));
      const request = JSON.parse(input);
      const declarations = request.tools.map(tool => tool.description);
      assert.ok(declarations.some(description => description?.includes('SDK_WIDGET_BOTH')), JSON.stringify(declarations));
      for (const hidden of ['SDK_WIDGET_APP_ONLY', 'SDK_WIDGET_NO_AUDIENCE']) {
        assert.ok(!declarations.some(description => description?.includes(hidden)), hidden);
      }
      assert.ok(!input.includes('ui://fixture/widget.html') && !input.includes('Fixture label'));
      assert.ok(!input.includes('HOST_TOOL_RESULT'));
      res.writeHead(200, { 'Content-Type': 'text/event-stream' });
      function emit(event, data) { res.write(`event: ${event}\ndata: ${JSON.stringify(data)}\n\n`); }
      emit('message_start', { type: 'message_start', message: {
        id: 'mcp-app-fixture', role: 'assistant', model: 'glm-5.3-flash', content: [], usage: { input_tokens: 9 },
      } });
      emit('content_block_start', { type: 'content_block_start', index: 0, content_block: { type: 'text', text: '' } });
      emit('content_block_delta', { type: 'content_block_delta', index: 0, delta: { type: 'text_delta', text: 'MCP_APP_OK' } });
      emit('content_block_stop', { type: 'content_block_stop', index: 0 });
      emit('message_delta', { type: 'message_delta', delta: { stop_reason: 'end_turn' }, usage: { output_tokens: 3 } });
      emit('message_stop', { type: 'message_stop' });
      return res.end();
    }
    assert.equal(req.headers['x-fixture'], req.url.slice(1));
    const rpc = JSON.parse(input);
    if (rpc.id === undefined) return res.writeHead(202).end();
    const reply = { jsonrpc: '2.0', id: rpc.id };
    switch (rpc.method) {
      case 'initialize':
        reply.result = { protocolVersion: '2025-11-25', serverInfo: { name: req.url.slice(1), version: '1' }, capabilities: { tools: {}, resources: {} } };
        break;
      case 'tools/list':
        reply.result = { tools: req.url === '/widget' ? [
          widgetTool('both', 'SDK_WIDGET_BOTH', { ui: toolUI, private: 'do not forward' }),
          widgetTool('app_only', 'SDK_WIDGET_APP_ONLY', { ui: { resourceUri: uri, visibility: ['app'] } }),
          widgetTool('bad_audience', 'SDK_WIDGET_NO_AUDIENCE', { ui: { visibility: 'model' } }),
          widgetTool('wrong_uri', 'Invalid URI fixture', { ui: { resourceUri: 'file:///private/file', visibility: ['app'] } }),
          widgetTool('too_big', 'Oversized metadata fixture', { ui: { resourceUri: uri, visibility: ['model'], label: 'x'.repeat(4100) } }),
          widgetTool('legacy', 'Legacy UI fixture', { 'ui/resourceUri': uri }),
          ...(callMode ? [widgetTool('blocked', 'Denied fixture tool', { ui: { visibility: ['app'] } })] : []),
        ] : [] };
        break;
      case 'tools/call':
        calls.push([req.url, rpc.params.name, rpc.params.arguments.value]);
        reply.result = {
          content: [{ type: 'text', text: 'HOST_TOOL_RESULT', _meta: { preserve: true } }],
          structuredContent: { echo: rpc.params.arguments.value },
          _meta: { widget: true },
        };
        break;
      case 'resources/read': {
        const requested = rpc.params.uri;
        reads.push([req.url, requested]);
        if (requested === uri) {
          reply.result = { contents: [
            { uri, mimeType: 'text/html;profile=mcp-app', text: html, _meta: { ui, custom: { enabled: true }, 'com.anthropic/private': 'discard-me' }, ignored: true },
            { uri: 'ui://fixture/asset', mimeType: 'application/octet-stream', blob: 'AAH/' },
            { uri: 'ui://fixture/empty', text: '' },
          ] };
        } else if (requested === 'ui://fixture/large') {
          reply.result = { contents: [{ uri: requested, text: 'x'.repeat((8 << 20) + 1) }] };
        } else {
          reply.error = { code: -32002, message: 'fixture resource missing' };
        }
        break;
      }
      default:
        reply.error = { code: -32601, message: 'Unsupported fixture method' };
    }
    res.writeHead(200, { 'Content-Type': 'application/json' }).end(JSON.stringify(reply));
  });
});
await new Promise((resolve, reject) => {
  http.once('error', reject);
  http.listen(0, '127.0.0.1', resolve);
});
const base = `http://127.0.0.1:${http.address().port}`;
const env = Object.fromEntries(Object.entries(process.env).filter(
  ([key]) => !/(KEY|TOKEN|SECRET|PASSWORD|CREDENTIAL|AUTHORIZATION|CLAUDECODE)/i.test(key),
));
const promptReady = Promise.withResolvers();
const abortController = new AbortController();
const timer = setTimeout(() => abortController.abort(), 26000);
let q;
try {
  q = query({
    prompt: (async function* () {
      await promptReady.promise;
      yield { type: 'user', message: { role: 'user', content: 'Return the fixture result.' } };
    })(),
    options: {
      cwd, abortController, pathToClaudeCodeExecutable: process.env.GOKIN_REFERENCE_BINARY,
      mcpServers: {
        widget: { type: 'http', url: base + '/widget', headers: { 'X-Fixture': 'widget' } },
        decoy: { type: 'http', url: base + '/decoy', headers: { 'X-Fixture': 'decoy' } },
        embedded: createSdkMcpServer({ name: 'embedded', tools: [
          tool('sample', 'Unused fixture tool', {}, async () => {
            throw new Error('Resource reads never invoke tools');
          }),
        ] }),
      },
      mcpServersDelivery: 'initialize',
      canUseTool: async (name, input, details) => {
        assert.ok(callMode);
        assert.equal(name, 'mcp__widget__app_only');
        assert.equal(details.mcpServer.name, 'widget');
        prompts++;
        if (input.value === 'deny') return { behavior: 'deny', message: 'fixture permission denial' };
        return {
          behavior: 'allow',
          updatedInput: input.value === 'change-input' ? { value: 'rewritten-input' } : input,
        };
      },
      ...(callMode ? { hooks: {
        PreToolUse: [{ matcher: 'mcp__widget__app_only', hooks: [async input => {
          if (input.tool_input.value === 'hook-deny') {
            return { hookSpecificOutput: { hookEventName: 'PreToolUse', permissionDecision: 'deny', permissionDecisionReason: 'fixture hook denial' } };
          }
          return {};
        }] }],
        PostToolUse: [{ matcher: 'mcp__widget__app_only', hooks: [async input => {
          postHooks++;
          if (input.tool_input.value === 'replace-plain') {
            assert.equal(input.tool_response, '{"echo":"replace-plain"}');
          } else {
            assert.equal(input.tool_response[0].text, 'HOST_TOOL_RESULT');
          }
          if (input.tool_input.value.startsWith('replace-')) {
            return { hookSpecificOutput: { hookEventName: 'PostToolUse', updatedMCPToolOutput: [{ type: 'text', text: 'HOOK_REPLACEMENT' }] } };
          }
          return {};
        }] }],
      } } : {}),
      env: { ...env, HOME: root, XDG_CONFIG_HOME: join(root, 'config'), XDG_DATA_HOME: join(root, 'data'), CLAUDE_CONFIG_DIR: join(root, 'claude') },
      extraArgs: { config, 'base-url': base, 'no-session-persistence': null, 'no-self-review': null, 'deferred-schemas=false': null },
      stderr: text => process.stderr.write(text),
    },
  });
  const initialized = await q.initializationResult();
  const status = await q.mcpServerStatus();
  assert.equal(status.find(server => server.name === 'widget')?.status, 'connected');
  assert.equal(status.find(server => server.name === 'decoy')?.status, 'connected');
  assert.equal(status.find(server => server.name === 'embedded')?.status, 'connected');
  const widgetTools = status.find(server => server.name === 'widget').tools;
  const discoveredURI = widgetTools.find(tool => tool.name === 'both')?._meta?.ui?.resourceUri;
  assert.deepEqual(Object.fromEntries(widgetTools.map(tool => [tool.name, tool._meta])), {
    both: { ui: toolUI },
    app_only: { ui: { resourceUri: uri, visibility: ['app'] } },
    bad_audience: { ui: { visibility: [] } },
    wrong_uri: { ui: { visibility: ['app'] } },
    too_big: { ui: { visibility: ['model'] } },
    legacy: { 'ui/resourceUri': uri },
    ...(callMode ? { blocked: { ui: { visibility: ['app'] } } } : {}),
  });
  await assert.rejects(q.readMcpResource('widget', 'file:///private/file'), /ui:\/\//);
  await assert.rejects(q.readMcpResource('Widget', uri), /not available/);
  await assert.rejects(q.readMcpResource('embedded', uri), /SDK host/);
  assert.deepEqual(await q.readMcpResource('widget', discoveredURI), { contents: [
    { uri, mimeType: 'text/html;profile=mcp-app', text: html, _meta: { ui, custom: { enabled: true } } },
    { uri: 'ui://fixture/asset', mimeType: 'application/octet-stream', blob: 'AAH/' },
    { uri: 'ui://fixture/empty', text: '' },
  ] });
  await assert.rejects(q.readMcpResource('widget', 'ui://fixture/missing'), /fixture resource missing/);
  await assert.rejects(q.readMcpResource('widget', 'ui://fixture/large'), /exceeds|limit|large/i);
  await q.toggleMcpServer('widget', false);
  await assert.rejects(q.readMcpResource('widget', uri), /disabled/);
  await q.toggleMcpServer('widget', true);
  assert.deepEqual(reads, [['/widget', uri], ['/widget', 'ui://fixture/missing'], ['/widget', 'ui://fixture/large']]);
  if (callMode) {
    assert.ok(initialized.capabilities.includes('mcp_call_result_not_for_model_v1'));
    assert.ok(initialized.capabilities.includes('mcp_call_check_permissions_v1'));
    async function call(value, flags = {}, name = 'mcp__widget__app_only') {
      return (await q.request({ subtype: 'mcp_call', tool: name, arguments: { value }, ...flags })).response;
    }
    const checked = { check_permissions: true, result_not_for_model: true };
    await assert.rejects(call('deny', checked), /The tool did not run.*fixture permission denial/);
    await assert.rejects(call('hook-deny', checked), /The tool did not run.*fixture hook denial/);
    await assert.rejects(call('blocked', checked, 'mcp__widget__blocked'), /The tool did not run/);
    await assert.rejects(call('invalid', { check_permissions: 'yes' }), /booleans/);
    await assert.rejects(call('staged', { input_files: [] }), /unsupported/);
    assert.deepEqual(await call('change-input', checked), {
      content: [{ type: 'text', text: 'HOST_TOOL_RESULT', _meta: { preserve: true } }],
      structuredContent: { echo: 'rewritten-input' },
      _meta: { widget: true },
    });
    assert.deepEqual(await call('replace-output', checked), {
      content: [{ type: 'text', text: 'HOOK_REPLACEMENT' }],
    });
    assert.deepEqual(await call('replace-plain', { check_permissions: true }), {
      content: [{ type: 'text', text: 'HOOK_REPLACEMENT' }],
    });
    assert.deepEqual(await call('unchecked'), {
      content: '{"echo":"unchecked"}', structuredContent: { echo: 'unchecked' }, _meta: { widget: true },
    });
    assert.equal(prompts, 4);
    assert.equal(postHooks, 3);
    assert.deepEqual(calls, [
      ['/widget', 'app_only', 'rewritten-input'],
      ['/widget', 'app_only', 'replace-output'],
      ['/widget', 'app_only', 'replace-plain'],
      ['/widget', 'app_only', 'unchecked'],
    ]);
  }
  assert.equal(modelCalls, 0);
  promptReady.resolve();
  const messages = [];
  for await (const message of q) messages.push(message);
  const init = messages.find(message => message.type === 'system' && message.subtype === 'init');
  assert.ok(init?.capabilities.includes('mcp_read_resource_v1'));
  assert.ok(init.capabilities.includes('mcp_tool_ui_meta_v1'));
  if (callMode) {
    assert.ok(init.capabilities.includes('mcp_call_result_not_for_model_v1'));
    assert.ok(init.capabilities.includes('mcp_call_check_permissions_v1'));
  }
  assert.equal(messages.find(message => message.type === 'result')?.result, 'MCP_APP_OK');
  assert.equal(modelCalls, 1);
  assert.ok(!JSON.stringify(messages).includes(html));
  console.log(JSON.stringify({ mode, reads: reads.length, calls: calls.length, modelCalls, passed: true }));
} finally {
  clearTimeout(timer);
  promptReady.resolve();
  q?.close();
  http.closeAllConnections();
  await new Promise(resolve => http.close(resolve));
  rmSync(root, { recursive: true, force: true });
}
