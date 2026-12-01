import assert from 'node:assert/strict';
import { mkdirSync, mkdtempSync, realpathSync, rmSync, writeFileSync } from 'node:fs';
import { createServer } from 'node:http';
import { tmpdir } from 'node:os';
import { dirname, join } from 'node:path';
import { pathToFileURL } from 'node:url';

const { query } = await import(pathToFileURL(join(
  process.env.GOKIN_AGENT_SDK_REFERENCE, 'node_modules/@anthropic-ai/claude-agent-sdk/sdk.mjs',
)).href);
const reference = process.env.GOKIN_CLAUDE_REFERENCE_BINARY;
const scenarios = {
  'agents-md-default': { start: ['ROOT_AGENTS', 'DOT_AGENTS', 'USER_CLAUDE'], nested: ['CHILD_AGENTS', 'CHILD_DOT_AGENTS'], local: ['CHILD_LOCAL'] },
  'agents-md-claude-default': { claude: true, start: ['ROOT_CLAUDE', 'USER_CLAUDE'], nested: [], local: ['CHILD_LOCAL'] },
  'agents-md-local-default': { localFile: true, start: ['ROOT_LOCAL', 'USER_CLAUDE'], nested: [], local: ['CHILD_LOCAL'] },
  'agents-md-both': { claude: true, configure: 'claude-md-and-agents-md',
    start: ['ROOT_CLAUDE', 'ROOT_AGENTS', 'DOT_AGENTS', 'USER_CLAUDE'], nested: ['CHILD_AGENTS', 'CHILD_DOT_AGENTS'], local: ['CHILD_AGENTS_GUARDED', 'CHILD_LOCAL'] },
  'agents-md-claude-only': { configure: 'claude-md', start: ['USER_CLAUDE'], nested: [], local: ['CHILD_LOCAL'] },
  'agents-md-managed-only': { configure: 'managed-only', claude: true, localFile: true, start: [], nested: [], local: ['CHILD_LOCAL'] },
  'agents-md-excluded': { settingSources: [], start: [], nested: [], local: [] },
  'agents-md-project-only': { settingSources: ['project'], localFile: true, start: [], nested: [], local: [] },
  'agents-md-project-agents': { settingSources: ['project'], start: ['ROOT_AGENTS', 'DOT_AGENTS'],
    nested: ['CHILD_AGENTS', 'CHILD_DOT_AGENTS'], local: [] },
  'agents-md-root-claude-excluded': { claude: true, exclusions: ['**/CLAUDE.md'], start: ['ROOT_AGENTS', 'DOT_AGENTS'],
    nested: ['CHILD_AGENTS', 'CHILD_DOT_AGENTS'], local: ['CHILD_LOCAL'] },
  'agents-md-glob-excluded': { exclusions: ['**/AGENTS.md', '**/CLAUDE.local.md'], start: ['USER_CLAUDE'], nested: [], local: [] },
};
const mode = process.argv[2];
const scenario = scenarios[mode];
const root = realpathSync(mkdtempSync(join(tmpdir(), 'gokin-sdk-agents-md-')));
const cwd = join(root, 'work');
const user = join(root, 'claude');
const config = join(root, 'fixture.yaml');
function write(path, text) {
  mkdirSync(dirname(path), { recursive: true });
  writeFileSync(path, text, { mode: 0o600 });
}
const markers = ['ROOT_AGENTS', 'DOT_AGENTS', 'ROOT_CLAUDE', 'ROOT_LOCAL', 'USER_CLAUDE',
  'CHILD_AGENTS', 'CHILD_DOT_AGENTS', 'CHILD_AGENTS_GUARDED', 'CHILD_LOCAL'];
const text = marker => `FIXTURE_${marker}_INSTRUCTION\n`;
write(join(cwd, 'AGENTS.md'), text('ROOT_AGENTS'));
write(join(cwd, '.claude', 'AGENTS.md'), text('DOT_AGENTS'));
write(join(cwd, 'feature', 'AGENTS.md'), text('CHILD_AGENTS'));
write(join(cwd, 'feature', '.claude', 'AGENTS.md'), text('CHILD_DOT_AGENTS'));
write(join(cwd, 'guard', 'AGENTS.md'), text('CHILD_AGENTS_GUARDED'));
write(join(cwd, 'guard', 'CLAUDE.local.md'), text('CHILD_LOCAL'));
write(join(user, 'CLAUDE.md'), text('USER_CLAUDE'));
if (scenario.claude) write(join(cwd, 'CLAUDE.md'), text('ROOT_CLAUDE') + (mode === 'agents-md-both' ? '@AGENTS.md\n' : ''));
if (scenario.localFile) write(join(cwd, 'CLAUDE.local.md'), text('ROOT_LOCAL'));
write(join(user, 'settings.json'), JSON.stringify({
  ...(scenario.configure ? { pluginConfigs: { 'cc-plugin-agents-md@builtin': { options: { instructionFiles: scenario.configure } } } } : {}),
  ...(scenario.exclusions ? { claudeMdExcludes: scenario.exclusions } : {}),
}));
write(join(cwd, 'GOKIN.local.md'), 'FIXTURE_NATIVE_INSTRUCTIONS\n');
write(join(cwd, 'feature', 'file.txt'), 'First read fixture\n');
write(join(cwd, 'guard', 'file.txt'), 'Second read fixture\n');
write(config, [
  'api: {active_provider: glm, glm_key: fixture-local-key}',
  'model: {provider: glm, name: glm-5.3, fallback_providers: []}',
  'engine: {mode: tools}',
  'context: {enable_auto_summary: false}',
  'done_gate: {enabled: false}',
  'session: {enabled: false}',
  'mcp: {enabled: false}',
  'hooks: {enabled: false}',
  'memory: {enabled: false}',
  'session_memory: {enabled: false}',
].join('\n'));
const reads = ['feature/file.txt', 'guard/file.txt', 'feature/file.txt'];
const traces = [];
const failures = [];
const server = createServer(async (req, res) => {
  try {
    assert.equal(req.headers['x-api-key'], 'fixture-local-key');
    let body = '';
    for await (const chunk of req) body += chunk;
    const request = JSON.parse(body);
    const raw = JSON.stringify(request);
    const index = traces.length;
    traces.push(Object.fromEntries(markers.map(marker => [
      marker, (raw.match(new RegExp('FIXTURE_' + marker + '_INSTRUCTION', 'g')) ?? []).length,
    ])));
    if (!reference) assert.match(raw, /FIXTURE_NATIVE_INSTRUCTIONS/);
    const content = reads[index] ? { type: 'tool_use', id: `read-${index}`, name: reference ? 'Read' : 'read',
      input: { file_path: join(cwd, reads[index]) } } : { type: 'text', text: 'FIXTURE_AGENTS_OK' };
    res.writeHead(200, { 'Content-Type': 'text/event-stream' });
    const emit = (event, value) => res.write(`event: ${event}\ndata: ${JSON.stringify(value)}\n\n`);
    emit('message_start', { type: 'message_start', message: {
      id: `fixture-${index}`, type: 'message', role: 'assistant', model: request.model, content: [],
      usage: { input_tokens: 15, output_tokens: 0 },
    }});
    const usesTool = content.type === 'tool_use';
    emit('content_block_start', { type: 'content_block_start', index: 0,
      content_block: usesTool ? { ...content, input: {} } : { type: 'text', text: '' },
    });
    emit('content_block_delta', { type: 'content_block_delta', index: 0, delta: usesTool
      ? { type: 'input_json_delta', partial_json: JSON.stringify(content.input) }
      : { type: 'text_delta', text: content.text },
    });
    emit('content_block_stop', { type: 'content_block_stop', index: 0 });
    emit('message_delta', { type: 'message_delta', delta: { stop_reason: usesTool ? 'tool_use' : 'end_turn' }, usage: { output_tokens: 4 } });
    emit('message_stop', { type: 'message_stop' });
    res.end();
  } catch (error) {
    failures.push(error);
    res.writeHead(400).end('{}');
  }
});
let q;
const timer = setTimeout(() => q?.close(), 25_000);
try {
  await new Promise((resolve, reject) => server.listen(0, '127.0.0.1', resolve).once('error', reject));
  const url = `http://127.0.0.1:${server.address().port}`;
  const env = {
    ...Object.fromEntries(Object.entries(process.env).filter(
      ([key]) => !/(KEY|TOKEN|SECRET|PASSWORD|CREDENTIAL|AUTHORIZATION|CLAUDECODE|^GIT_)/i.test(key),
    )),
    HOME: root, CLAUDE_CONFIG_DIR: user, XDG_CONFIG_HOME: join(root, 'config'), XDG_DATA_HOME: join(root, 'data'),
    ...(reference ? { ANTHROPIC_API_KEY: 'fixture-local-key', ANTHROPIC_BASE_URL: url, CLAUDE_CODE_DISABLE_NONESSENTIAL_TRAFFIC: '1', ENABLE_TOOL_SEARCH: 'false' } : {}),
  };
  q = query({ prompt: 'Read the fixture files.', options: {
    cwd, env, pathToClaudeCodeExecutable: reference ?? process.env.GOKIN_REFERENCE_BINARY,
    settingSources: scenario.settingSources,
    allowedTools: ['Read'],
    ...(reference ? { tools: ['Read'], persistSession: false, systemPrompt: { type: 'preset', preset: 'claude_code' } } : {
      extraArgs: { config, 'base-url': url, 'no-self-review': null, 'deferred-schemas=false': null, tools: 'read' },
    }),
    stderr: value => process.stderr.write(value),
  }});
  let result;
  for await (const message of q) if (message.type === 'result') result = message.result;
  assert.equal(result, 'FIXTURE_AGENTS_OK');
  if (reference) {
    console.log(JSON.stringify({ mode, traces }));
  } else {
    assert.equal(traces.length, reads.length + 1);
    for (const [index, counts] of traces.entries()) {
      const expected = [...scenario.start, ...(index >= 1 ? scenario.nested : []), ...(index >= 2 ? scenario.local : [])];
      for (const [marker, count] of Object.entries(counts)) assert.equal(count, expected.includes(marker) ? 1 : 0, `round ${index}: ${marker}`);
    }
    console.log(JSON.stringify({ mode, requests: traces.length, passed: true }));
  }
} catch (error) {
  for (const failure of failures) console.error(failure);
  console.error(JSON.stringify({ mode, traces }));
  console.error(error);
  process.exitCode = 1;
} finally {
  clearTimeout(timer);
  q?.close();
  server.closeAllConnections();
  await new Promise(resolve => server.close(resolve));
  rmSync(root, { recursive: true, force: true, maxRetries: 5 });
}
