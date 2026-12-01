import assert from 'node:assert/strict';
import { createServer } from 'node:http';
import { mkdirSync, mkdtempSync, realpathSync, rmSync, writeFileSync } from 'node:fs';
import { tmpdir } from 'node:os';
import { join } from 'node:path';
import { pathToFileURL } from 'node:url';

const { query } = await import(pathToFileURL(join(
  process.env.GOKIN_AGENT_SDK_REFERENCE, 'node_modules/@anthropic-ai/claude-agent-sdk/sdk.mjs',
)).href);
const root = realpathSync(mkdtempSync(join(tmpdir(), 'gokin-sdk-mcp-cold-')));
const cwd = join(root, 'work');
const config = join(root, 'fixture.yml');
mkdirSync(cwd);

const requests = [];
const tools = ['read_widget', 'blocked'].map(name => ({ name, inputSchema: { type: 'object' } }));
const http = createServer((req, res) => {
  let input = '';
  req.on('data', chunk => { input += chunk; });
  req.on('end', () => {
    if (req.method !== 'POST' || !input) return res.writeHead(405).end();
    const rpc = JSON.parse(input);
    if (!rpc.method) {
      requests.push([req.url, 'unexpected model request']);
      return res.writeHead(400).end();
    }
    requests.push([req.url, rpc.method]);
    if (rpc.id === undefined) return res.writeHead(202).end();
    const response = { jsonrpc: '2.0', id: rpc.id };
    switch (rpc.method) {
      case 'initialize':
        response.result = { protocolVersion: '2025-11-25', serverInfo: { name: 'cold fixture', version: '1' }, capabilities: { tools: {} } };
        break;
      case 'tools/list':
        response.result = { tools };
        break;
      case 'tools/call':
        assert.equal(rpc.params.name, 'read_widget');
        response.result = { content: [{ type: 'text', text: rpc.params.arguments.value }] };
        break;
      default:
        response.error = { code: -32601, message: 'Unsupported fixture method' };
    }
    res.writeHead(200, { 'Content-Type': 'application/json' }).end(JSON.stringify(response));
  });
});
await new Promise((resolve, reject) => {
  http.once('error', reject);
  http.listen(0, '127.0.0.1', resolve);
});
const base = `http://127.0.0.1:${http.address().port}`;
const server = (name, path, extra = {}) => ({
  name, transport: 'http', url: base + path, auto_connect: false, ...extra,
});
writeFileSync(config, [
  'api: {active_provider: glm, glm_key: fixture-local-key}',
  'model: {provider: glm, name: glm-5.3-flash, fallback_providers: []}',
  'hooks: {enabled: false}',
  `mcp: ${JSON.stringify({ enabled: true, servers: [
    server('cold.server', '/cold', { allowed_tools: ['read_widget'] }),
    server('paused', '/paused', { paused: true }),
    server('other', '/other'),
    server('alias.test', '/collision-first'),
    server('alias_test', '/collision-second'),
  ] })}`,
].join('\n'), { mode: 0o600 });

const env = Object.fromEntries(Object.entries(process.env).filter(
  ([key]) => !/(KEY|TOKEN|SECRET|PASSWORD|CREDENTIAL|AUTHORIZATION|CLAUDECODE)/i.test(key),
));
const keepOpen = Promise.withResolvers();
const abortController = new AbortController();
const timer = setTimeout(() => abortController.abort(), 26000);
let q;
try {
  q = query({
    prompt: (async function* () { await keepOpen.promise; })(),
    options: {
      cwd, abortController, pathToClaudeCodeExecutable: process.env.GOKIN_REFERENCE_BINARY,
      env: { ...env, HOME: root, XDG_CONFIG_HOME: join(root, 'config'), XDG_DATA_HOME: join(root, 'data'), CLAUDE_CONFIG_DIR: join(root, 'claude') },
      extraArgs: { config, 'base-url': base + '/model', 'no-session-persistence': null },
      stderr: text => process.stderr.write(text),
    },
  });
  await q.initializationResult();
  const status = async name => (await q.mcpServerStatus()).find(server => server.name === name);
  const call = async (tool, value) => (await q.request({
    subtype: 'mcp_call', tool, arguments: { value },
  })).response;
  assert.equal((await status('cold.server')).status, 'pending');
  assert.equal((await status('paused')).status, 'disabled');
  await assert.rejects(call('mcp__unknown__read_widget', 'unknown'), /unavailable/);
  await assert.rejects(call('mcp__paused__read_widget', 'paused'), /disabled/);
  await assert.rejects(call('mcp__cold_server__blocked', 'blocked'), /unavailable/);
  await assert.rejects(call('mcp__alias_test__read_widget', 'collision'), /ambiguous/);
  assert.deepEqual(requests, []);
  assert.deepEqual(await call('mcp__cold_server__read_widget', 'cold'), { content: [{ type: 'text', text: 'cold' }] });
  assert.deepEqual(await call('mcp__cold.server__read_widget', 'warm'), { content: [{ type: 'text', text: 'warm' }] });
  assert.equal((await status('cold.server')).status, 'connected');
  assert.deepEqual((await status('cold.server')).tools.map(tool => tool.name), ['read_widget']);
  assert.ok(requests.every(([path]) => path === '/cold'), JSON.stringify(requests));
  assert.equal(requests.filter(([, method]) => method === 'initialize').length, 1);
  assert.equal(requests.filter(([, method]) => method === 'tools/call').length, 2);
  console.log(JSON.stringify({ mode: 'mcp-call-cold', requests, passed: true }));
} finally {
  clearTimeout(timer);
  keepOpen.resolve();
  q?.close();
  http.closeAllConnections();
  await new Promise(resolve => http.close(resolve));
  rmSync(root, { recursive: true, force: true });
}
