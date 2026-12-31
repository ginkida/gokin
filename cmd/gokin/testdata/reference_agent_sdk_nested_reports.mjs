import assert from 'node:assert/strict';
import { execFileSync } from 'node:child_process';
import { mkdir, mkdtemp, realpath, rm, writeFile } from 'node:fs/promises';
import { createServer } from 'node:http';
import { tmpdir } from 'node:os';
import { join } from 'node:path';
import { pathToFileURL } from 'node:url';

const { query } = await import(pathToFileURL(join(process.env.GOKIN_AGENT_SDK_REFERENCE,
  'node_modules/@anthropic-ai/claude-agent-sdk/sdk.mjs')));
const mode = process.argv[2];
assert.ok(['live-foreground', 'live-background', 'final-active', 'late'].includes(mode));
const live = mode.startsWith('live-');
const foreground = mode === 'live-foreground';
const binary = process.env.GOKIN_REFERENCE_BINARY;
const root = await realpath(await mkdtemp(join(tmpdir(), 'gokin-nested-report-')));
const cwd = join(root, 'work');
const config = join(root, 'config.yaml');
const env = Object.fromEntries(Object.entries(process.env).filter(([key]) =>
  !/(KEY|TOKEN|SECRET|PASSWORD|CREDENTIAL|AUTHORIZATION|CLAUDECODE)/i.test(key)));
Object.assign(env, { HOME: root, XDG_CONFIG_HOME: join(root, 'config'),
  XDG_DATA_HOME: join(root, 'data'), CLAUDE_CONFIG_DIR: join(root, 'claude') });

let releaseLeaf, releaseParent, finishInput;
const leafGate = new Promise(resolve => { releaseLeaf = resolve; });
const parentGate = new Promise(resolve => { releaseParent = resolve; });
const inputGate = new Promise(resolve => { finishInput = resolve; });
const requests = [];
const server = createServer(async (request, response) => {
  let body = '';
  for await (const chunk of request) body += chunk;
  if (request.url.includes('count_tokens')) {
    response.writeHead(200, { 'Content-Type': 'application/json' }).end('{"input_tokens":10}');
    return;
  }
  const input = JSON.parse(body);
  const system = JSON.stringify(input.system ?? '');
  const messages = input.messages;
  const blocks = messages.at(-1).content;
  const last = JSON.stringify(blocks);
  const actor = system.includes('NESTED_PARENT_ACTOR') ? 'parent' : system.includes('NESTED_LEAF_ACTOR') ? 'leaf' : 'root';
  const report = last.includes('<task-notification>');
  const toolResults = Array.isArray(blocks) ? blocks.filter(block => block.type === 'tool_result') : [];
  const leafReport = last.includes('<result>LEAF_PAYLOAD</result>');
  requests.push({ actor, report, leafReport, last });
  let text;
  let call;
  if (actor === 'root' && last.includes('Begin nested report fixture')) {
    call = ['parent-task', 'task', { subagent_type: 'fixture-parent', description: 'Parent fixture',
      prompt: 'Spawn the nested leaf', run_in_background: !foreground }];
  } else if (actor === 'parent' && last.includes('Spawn the nested leaf')) {
    call = ['leaf-task', 'task', { subagent_type: 'fixture-leaf', description: 'Leaf fixture',
      prompt: 'Return the leaf payload', run_in_background: true }];
  } else if (actor === 'parent' && toolResults.some(block => block.tool_use_id === 'leaf-task')) {
    if (mode !== 'late') {
      releaseLeaf();
      await parentGate;
    }
    if (live) call = ['parent-read', 'read', { file_path: 'sample.txt' }];
    else text = 'PARENT_FINISHED';
  } else if (actor === 'parent') {
    const pairedRead = Array.isArray(blocks) && blocks.findIndex(block => block.type === 'tool_result' && block.tool_use_id === 'parent-read');
    const notice = Array.isArray(blocks) && blocks.findIndex(block => block.text?.includes('<result>LEAF_PAYLOAD</result>'));
    assert.ok(report && pairedRead >= 0 && notice > pairedRead, JSON.stringify({ mode, blocks }));
    text = 'PARENT_SYNTHESIS';
  } else if (actor === 'leaf') {
    await leafGate;
    text = 'LEAF_PAYLOAD';
  } else {
    text = report ? (leafReport ? 'ROOT_LEAF_REPORT' : 'ROOT_PARENT_REPORT') : 'ROOT_INITIAL';
  }
  const id = `fixture-${requests.length}-${actor}`;
  response.writeHead(200, { 'Content-Type': 'text/event-stream' });
  const emit = (type, fields = {}) => response.write(`event: ${type}\ndata: ${JSON.stringify({ type, ...fields })}\n\n`);
  emit('message_start', { message: { id, type: 'message', role: 'assistant', model: input.model,
    content: [], usage: { input_tokens: 10, output_tokens: 0 } } });
  if (call) {
    const [toolID, name, args] = call;
    emit('content_block_start', { index: 0, content_block: { type: 'tool_use', id: toolID, name, input: {} } });
    emit('content_block_delta', { index: 0, delta: { type: 'input_json_delta', partial_json: JSON.stringify(args) } });
  } else {
    emit('content_block_start', { index: 0, content_block: { type: 'text', text: '' } });
    emit('content_block_delta', { index: 0, delta: { type: 'text_delta', text } });
  }
  emit('content_block_stop', { index: 0 });
  emit('message_delta', { delta: { stop_reason: call ? 'tool_use' : 'end_turn' }, usage: { output_tokens: 3 } });
  emit('message_stop');
  response.end();
});

try {
  await mkdir(cwd);
  await writeFile(join(cwd, 'sample.txt'), 'fixture read result\n');
  await writeFile(config, 'api: {active_provider: glm, glm_key: fixture-local-key}\nmodel: {provider: glm, name: glm-5.3-flash, fallback_providers: []}\nengine: {mode: tools}\nmemory: {enabled: false}\nsession_memory: {enabled: false}\nhooks: {enabled: false}\nmcp: {enabled: false}\nsession: {enabled: true, auto_load: false}\n', { mode: 0o600 });
  await new Promise(resolve => server.listen(0, '127.0.0.1', resolve));
  async function* prompts() {
    yield { type: 'user', message: { role: 'user', content: 'Begin nested report fixture.' } };
    await inputGate;
  }
  const options = { cwd, env, pathToClaudeCodeExecutable: binary, forwardSubagentText: true, allowedTools: ['Task', 'Agent', 'Read'],
    agents: {
      'fixture-parent': { description: 'Parent fixture', prompt: 'NESTED_PARENT_ACTOR', tools: ['Task', 'Read'] },
      'fixture-leaf': { description: 'Leaf fixture', prompt: 'NESTED_LEAF_ACTOR', tools: ['Read'] },
    },
    extraArgs: { config, 'base-url': `http://127.0.0.1:${server.address().port}`, 'no-plugins': null,
      'no-self-review': null, 'deferred-schemas=false': null, tools: 'task,read' },
    stderr: data => process.stderr.write(data),
  };
  const liveFrames = [];
  const terminal = new Map();
  const starts = new Map();
  const results = [];
  const expectedResults = foreground ? 1 : live ? 2 : 3;
  for await (const frame of query({ prompt: prompts(), options })) {
    if (frame.type === 'system' && frame.subtype === 'task_started') starts.set(frame.tool_use_id, frame);
    if (frame.type === 'system' && frame.subtype === 'task_notification') {
      assert.equal(frame.status, 'completed', JSON.stringify(requests));
      terminal.set(frame.tool_use_id, frame);
      if (frame.tool_use_id === 'leaf-task') releaseParent();
    }
    if (frame.type === 'assistant' && frame.agent_id) liveFrames.push(frame);
    if (frame.type === 'result') {
      assert.equal(frame.is_error, false, JSON.stringify(requests));
      results.push(frame);
      if (mode === 'late' && frame.result === 'ROOT_PARENT_REPORT') releaseLeaf();
      if (results.length === expectedResults) finishInput();
    }
  }
  const expected = foreground ? ['ROOT_INITIAL'] : live ? ['ROOT_INITIAL', 'ROOT_PARENT_REPORT'] :
    mode === 'late' ? ['ROOT_INITIAL', 'ROOT_PARENT_REPORT', 'ROOT_LEAF_REPORT'] :
      ['ROOT_INITIAL', 'ROOT_LEAF_REPORT', 'ROOT_PARENT_REPORT'];
  assert.deepEqual(results.map(frame => frame.result), expected, JSON.stringify(requests));
  const leafStart = starts.get('leaf-task');
  assert.equal(leafStart.spawn_depth, 2);
  assert.equal(leafStart.parent_task_id, liveFrames.find(frame => frame.parent_tool_use_id === 'parent-task').agent_id);
  for (const result of results.slice(1)) {
    const callID = result.result === 'ROOT_LEAF_REPORT' ? 'leaf-task' : 'parent-task';
    assert.equal(result.origin?.runId, terminal.get(callID)?.run_id);
  }
  const deliveries = requests.filter(request => request.leafReport).map(request => request.actor);
  assert.deepEqual(deliveries, [live ? 'parent' : 'root'], JSON.stringify(requests));
  const saved = JSON.parse(execFileSync(binary, ['sessions', 'messages', results[0].session_id, '--delegated'],
    { cwd, env, encoding: 'utf8' }));
  assert.deepEqual(saved.filter(frame => frame.type === 'assistant').map(frame => frame.uuid), liveFrames.map(frame => frame.uuid));
  assert.ok(saved.some(frame => frame.agent_id === leafStart.task_id && frame.parent_agent_id === leafStart.parent_task_id));
  console.log(JSON.stringify({ mode, recipient: deliveries[0], pairedToolRead: live, savedNestedFrames: saved.length }));
} finally {
  releaseLeaf();
  releaseParent();
  finishInput();
  server.closeAllConnections();
  await new Promise(resolve => server.close(resolve));
  await rm(root, { recursive: true, force: true });
}
