import assert from 'node:assert/strict';
import { mkdirSync, mkdtempSync, readFileSync, realpathSync, rmSync, symlinkSync, writeFileSync } from 'node:fs';
import { createServer } from 'node:http';
import { tmpdir } from 'node:os';
import { dirname, join } from 'node:path';
import { pathToFileURL } from 'node:url';

const { query } = await import(pathToFileURL(join(
  process.env.GOKIN_AGENT_SDK_REFERENCE, 'node_modules/@anthropic-ai/claude-agent-sdk/sdk.mjs',
)).href);
const reference = process.env.GOKIN_CLAUDE_REFERENCE_BINARY;
const excluded = process.argv[2] === 'path-rules-excluded';
const root = realpathSync(mkdtempSync(join(tmpdir(), 'gokin-sdk-path-rules-')));
const cwd = join(root, 'work');
const user = join(root, 'claude');
const config = join(root, 'fixture.yaml');
function write(relative, content) {
  const path = join(cwd, relative);
  mkdirSync(dirname(path), { recursive: true });
  writeFileSync(path, content, { mode: 0o600 });
}
write('../fixture.yaml', [
  'api: {active_provider: glm, glm_key: fixture-local-key}',
  'model: {provider: glm, name: glm-5.3, fallback_providers: []}',
  'engine: {mode: tools}',
  'tools: {require_read_before_edit: false}',
  'context: {enable_auto_summary: false}',
  'done_gate: {enabled: false}',
  'session: {enabled: false}',
  'mcp: {enabled: false}',
  'hooks: {enabled: false}',
  'memory: {enabled: false}',
  'session_memory: {enabled: false}',
].join('\n'));
const entries = [
  ['src/reader.ts', 'MATCH_READ'], ['src/write.txt', 'MATCH_WRITE'],
  ['src/edit.txt', 'MATCH_EDIT'], ['src/shell file.txt', 'MATCH_BASH'],
  ['src/missing.txt', 'MATCH_MISSING'], ['src/denied.txt', 'MATCH_DENIED'],
];
for (const [file, marker] of entries) {
  if (!/write|missing/.test(file)) write(file, 'old contents\n');
  const pattern = marker === 'MATCH_READ' ? '{src,lib}/**/*.ts' : file;
  write(`.claude/rules/group/${marker}.md`, `---\npaths: [${JSON.stringify(pattern)}]\n---\nRULE_${marker}\n`);
}
write('../claude/rules/user.md', '---\npaths: ["src/**/*.ts"]\n---\nRULE_MATCH_USER\n');
write('unmatched.md', 'unmatched fixture\n');
symlinkSync(cwd, join(root, 'linked-work'), 'dir');
symlinkSync('src', join(cwd, 'linked-src'), 'dir');
const use = (tool, args) => ({ type: 'tool_use', name: reference ? tool : tool.toLowerCase(), input: args });
const read = path => use('Read', { file_path: join(cwd, path) });
const actions = [
  read('unmatched.md'), use('Read', { file_path: join(reference ? root : cwd, reference ? 'linked-work/src/reader.ts' : 'linked-src/reader.ts') }),
  read('src/reader.ts'), read('src/reader.ts'),
  use('Write', { file_path: join(cwd, 'src/write.txt'), content: 'created fixture\n' }),
  use('Edit', { file_path: join(cwd, 'src/edit.txt'), old_string: 'old contents', new_string: 'edited fixture' }),
  use('Bash', { command: "head -n 1 'src/shell file.txt'", description: 'Read one fixture' }),
  read('src/missing.txt'), read('src/denied.txt'),
];
const markers = [];
const toolResults = [];
const failures = [];
const server = createServer(async (req, res) => {
  try {
    assert.equal(req.headers['x-api-key'], 'fixture-local-key');
    let body = '';
    for await (const chunk of req) body += chunk;
    const request = JSON.parse(body);
    toolResults.push((request.messages.at(-1)?.content ?? []).filter?.(block => block.type === 'tool_result')
      ?.map(block => [block.tool_use_id, JSON.stringify(block.content).slice(0, 280)]) ?? []);
    const counts = Object.fromEntries([...entries.map(([, name]) => name), 'MATCH_USER'].map(name => [
      name, (JSON.stringify(request).match(new RegExp('RULE_' + name, 'g')) ?? []).length,
    ]));
    markers.push(counts);
    const index = markers.length - 1;
    const content = actions[index] ? { ...actions[index], id: `fixture-call-${index}` } : { type: 'text', text: 'FIXTURE_RULES_OK' };
    res.writeHead(200, { 'Content-Type': 'text/event-stream' });
    const emit = (event, value) => res.write(`event: ${event}\ndata: ${JSON.stringify(value)}\n\n`);
    emit('message_start', { type: 'message_start', message: {
      id: `fixture-path-rules-${index}`, type: 'message', role: 'assistant', model: request.model, content: [],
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
  q = query({ prompt: 'Read and edit the test fixtures in order.', options: {
    cwd, env, pathToClaudeCodeExecutable: reference ?? process.env.GOKIN_REFERENCE_BINARY,
    settingSources: excluded ? [] : ['user', 'project'],
    allowedTools: ['Read', 'Write', 'Edit', 'Bash'],
    disallowedTools: ['Read(./src/denied.txt)'],
    ...(reference ? { tools: ['Read', 'Write', 'Edit', 'Bash'], persistSession: false,
      systemPrompt: { type: 'preset', preset: 'claude_code' } } : {
      extraArgs: { config, 'base-url': url, 'no-self-review': null, 'deferred-schemas=false': null, tools: 'read,write,edit,bash' },
    }),
    stderr: value => process.stderr.write(value),
  }});
  let result;
  for await (const message of q) if (message.type === 'result') result = message.result;
  assert.equal(result, 'FIXTURE_RULES_OK');
  if (reference) {
    console.log(JSON.stringify({ markers, toolResults }));
  } else {
    assert.equal(markers.length, actions.length + 1);
    assert.equal(readFileSync(join(cwd, 'src/write.txt'), 'utf8'), 'created fixture\n');
    assert.equal(readFileSync(join(cwd, 'src/edit.txt'), 'utf8'), 'edited fixture\n');
    const activation = { MATCH_READ: 3, MATCH_USER: 3, MATCH_WRITE: 5, MATCH_EDIT: 6, MATCH_BASH: 7, MATCH_MISSING: 8 };
    for (const [index, counts] of markers.entries()) {
      for (const [name, count] of Object.entries(counts)) {
        assert.equal(count, !excluded && index >= activation[name] ? 1 : 0, `round ${index + 1}: ${name}`);
      }
    }
    console.log(JSON.stringify({ requests: markers.length, excluded, passed: true }));
  }
} catch (error) {
  for (const failure of failures) console.error(failure);
  console.error(JSON.stringify({ markers, toolResults }));
  console.error(error);
  process.exitCode = 1;
} finally {
  clearTimeout(timer);
  q?.close();
  server.closeAllConnections();
  await new Promise(resolve => server.close(resolve));
  rmSync(root, { recursive: true, force: true, maxRetries: 5 });
}
