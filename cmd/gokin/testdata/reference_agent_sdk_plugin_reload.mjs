import assert from 'node:assert/strict';
import { createServer } from 'node:http';
import { mkdirSync, mkdtempSync, realpathSync, rmSync, writeFileSync } from 'node:fs';
import { tmpdir } from 'node:os';
import { join } from 'node:path';
import { pathToFileURL } from 'node:url';

const { query } = await import(pathToFileURL(join(
  process.env.GOKIN_AGENT_SDK_REFERENCE, 'node_modules/@anthropic-ai/claude-agent-sdk/sdk.mjs',
)).href);
const root = realpathSync(mkdtempSync(join(tmpdir(), 'gokin-sdk-plugins-')));
const cwd = join(root, 'work');
const plugin = join(root, 'plugin');
const config = join(root, 'fixture.yml');
mkdirSync(cwd);
mkdirSync(join(plugin, '.claude-plugin'), { recursive: true });
writeFileSync(join(plugin, '.claude-plugin', 'plugin.json'), JSON.stringify({ name: 'fixture', version: '1.3.0' }));
writeFileSync(config, [
  'api: {active_provider: glm, glm_key: fixture-local-key}',
  'model: {provider: glm, name: glm-5.3-flash, fallback_providers: []}',
  'context: {enable_auto_summary: false}',
  'done_gate: {enabled: false}',
  'memory: {enabled: false}',
  'session_memory: {enabled: false}',
  'mcp: {enabled: false}',
  'hooks: {enabled: false}',
].join('\n'), { mode: 0o600 });

const env = Object.fromEntries(Object.entries(process.env).filter(
  ([key]) => !/(KEY|TOKEN|SECRET|PASSWORD|CREDENTIAL|AUTHORIZATION|CLAUDECODE)/i.test(key),
));
const promptReady = Promise.withResolvers();
const started = Promise.withResolvers();
const finish = Promise.withResolvers();
const received = Promise.withResolvers();
const closeInput = Promise.withResolvers();
let requests = 0;
let q;
let consume;
const abortController = new AbortController();
const timer = setTimeout(() => abortController.abort(), 26000);
const server = createServer((req, res) => {
  req.resume();
  req.on('end', async () => {
    requests++;
    started.resolve();
    await finish.promise;
    res.writeHead(200, { 'Content-Type': 'text/event-stream' });
    function emit(event, data) { res.write(`event: ${event}\ndata: ${JSON.stringify(data)}\n\n`); }
    emit('message_start', { type: 'message_start', message: {
      id: 'fixture-message', role: 'assistant', model: 'glm-5.3-flash', content: [], usage: { input_tokens: 10 },
    } });
    emit('content_block_start', { type: 'content_block_start', index: 0, content_block: { type: 'text', text: '' } });
    emit('content_block_delta', { type: 'content_block_delta', index: 0, delta: { type: 'text_delta', text: 'PLUGIN_FIXTURE_OK' } });
    emit('content_block_stop', { type: 'content_block_stop', index: 0 });
    emit('message_delta', { type: 'message_delta', delta: { stop_reason: 'end_turn' }, usage: { output_tokens: 4 } });
    emit('message_stop', { type: 'message_stop' });
    res.end();
  });
});
await new Promise((resolve, reject) => {
  server.once('error', reject);
  server.listen(0, '127.0.0.1', resolve);
});
try {
  q = query({
    prompt: (async function* () {
      await promptReady.promise;
      yield { type: 'user', message: { role: 'user', content: 'Return the fixture result.' } };
      await closeInput.promise;
    })(),
    options: {
      cwd, abortController,
      pathToClaudeCodeExecutable: process.env.GOKIN_REFERENCE_BINARY,
      plugins: [{ type: 'local', path: plugin }],
      env: { ...env, HOME: root, XDG_CONFIG_HOME: join(root, 'config'), XDG_DATA_HOME: join(root, 'data'), CLAUDE_CONFIG_DIR: join(root, 'claude') },
      extraArgs: { config, 'base-url': `http://127.0.0.1:${server.address().port}`, 'no-session-persistence': null, 'no-self-review': null },
      stderr: text => process.stderr.write(text),
    },
  });
  consume = (async () => {
    for await (const message of q) {
      if (message.type === 'result') received.resolve(message);
    }
  })();
  consume.catch(err => received.reject(err));
  received.promise.catch(() => {});
  await q.initializationResult();
  const first = await q.reloadPlugins({ holdOnCacheImpact: true });
  assert.equal(first.held, false);
  assert.deepEqual(first.plugins, [{ name: 'fixture', version: '1.3.0', path: plugin, source: 'fixture@inline' }]);
  assert.ok(Array.isArray(first.commands) && Array.isArray(first.agents));
  assert.deepEqual(first.mcpServers, []);
  assert.equal(first.error_count, 0);
  promptReady.resolve();
  await Promise.race([started.promise, consume]);
  assert.equal(requests, 1);
  await assert.rejects(q.reloadPlugins({ refuseIfBusy: true }), { errorCode: 'reload_plugins_busy' });
  finish.resolve();
  assert.equal((await received.promise).result, 'PLUGIN_FIXTURE_OK');

  writeFileSync(join(plugin, '.lsp.json'), JSON.stringify({
    sample: { command: 'fixture-lsp-never-started', extensionToLanguage: { '.test': 'fixture' } },
  }));
  const held = await q.reloadPlugins({ holdOnCacheImpact: true });
  assert.equal(held.held, true);
  assert.deepEqual(held.cache_impact, { mcp_servers_added: [], mcp_servers_removed: [], lsp_tool_change: 'adds' });
  assert.deepEqual(held.plugins, first.plugins);
  assert.equal((await q.reloadPlugins({ holdOnCacheImpact: true })).held, true);
  const applied = await q.reloadPlugins();
  assert.equal(applied.held, undefined);
  assert.equal(applied.error_count, 0);
  assert.equal((await q.reloadPlugins({ holdOnCacheImpact: true })).held, false);
  assert.equal(requests, 1);
  closeInput.resolve();
  await consume;
  console.log(JSON.stringify({ mode: 'reload-plugins', requests, passed: true }));
} finally {
  clearTimeout(timer);
  promptReady.resolve();
  finish.resolve();
  closeInput.resolve();
  q?.close();
  server.closeAllConnections();
  await new Promise(resolve => server.close(resolve));
  rmSync(root, { recursive: true, force: true });
}
