import assert from 'node:assert/strict';
import {createServer} from 'node:http';
import {mkdtempSync, mkdirSync, readFileSync, realpathSync, rmSync, writeFileSync} from 'node:fs';
import {tmpdir} from 'node:os';
import {join} from 'node:path';
import {pathToFileURL} from 'node:url';

const prefix = process.env.GOKIN_AGENT_SDK_REFERENCE;
const {query} = await import(pathToFileURL(join(prefix, 'node_modules/@anthropic-ai/claude-agent-sdk/sdk.mjs')).href);
const root = realpathSync(mkdtempSync(join(tmpdir(), 'gokin-sdk-flag-hooks-')));
const work = join(root, 'work');
mkdirSync(work);
const config = join(root, 'config.yaml');
const fixtureConfig = `api: {active_provider: glm, glm_key: fixture-local-key}
model: {provider: glm, name: glm-5.3-flash, fallback_providers: [], thinking_mode: off}
engine: {mode: tools}
context: {enable_auto_summary: false}
done_gate: {enabled: false}
memory: {enabled: false}
session_memory: {enabled: false}
hooks: {enabled: true}
mcp: {enabled: false}
permission: {enabled: true, rules: {write: ask}}
`;
writeFileSync(config, fixtureConfig, {mode:0o600});

const hook = (marker, matcher = 'Write') => ({
  matcher, hooks:[{type:'command',command:`printf '%s\\n' ${marker} >> hook-log.txt`}],
});
const initial = {PreToolUse:[hook('launch-pre')]};
const live = {PreToolUse:[hook('launch-pre'),hook('live-pre')], PostToolUse:[hook('live-post')]};
const replacement = {PostToolUse:[hook('replacement-post')]};
const predictions = [
  ['launch-pre'],
  ['launch-pre','live-pre','replacement-post'],
  ['launch-pre','replacement-post'],
  ['launch-pre','replacement-post'],
  ['launch-pre'],
];
let turn = 0;
const calls = predictions.map(() => 0);
const file = index => join(work,`turn-${index}.txt`);
const server = createServer(async (req, res) => {
  let body = '';
  for await (const chunk of req) body += chunk;
  const request = JSON.parse(body);
  const index = turn;
  const call = ++calls[index];
  const toolCall = call === 1;
  res.writeHead(200, {'Content-Type':'text/event-stream'});
  const emit = (event, data) => res.write(`event: ${event}\ndata: ${JSON.stringify(data)}\n\n`);
  emit('message_start', {type:'message_start',message:{id:`hooks-${index}-${call}`,type:'message',
    role:'assistant',model:request.model,content:[],usage:{input_tokens:8,output_tokens:0}}});
  emit('content_block_start', {type:'content_block_start',index:0,content_block:toolCall
    ? {type:'tool_use',id:`write-${index}`,name:'write',input:{}}
    : {type:'text',text:''}});
  emit('content_block_delta', {type:'content_block_delta',index:0,delta:toolCall
    ? {type:'input_json_delta',partial_json:JSON.stringify({file_path:file(index),content:'HOOK_OK'})}
    : {type:'text_delta',text:'HOOK_OK'}});
  emit('content_block_stop', {type:'content_block_stop',index:0});
  emit('message_delta', {type:'message_delta',delta:{stop_reason:toolCall?'tool_use':'end_turn',stop_sequence:null},usage:{output_tokens:4}});
  emit('message_stop', {type:'message_stop'});
  res.end();
});
await new Promise(resolve => server.listen(0,'127.0.0.1',resolve));

function gate() {
  let resolve;
  const promise = new Promise(done => { resolve = done; });
  return {promise, resolve};
}
const prompts = predictions.map(gate);
const results = predictions.map(gate);
async function* input() {
  for (const gate of prompts) {
    const content = await gate.promise;
    if (content === undefined) return;
    yield {type:'user',message:{role:'user',content}};
  }
}

const abortController = new AbortController();
const timer = setTimeout(() => abortController.abort(), 30000);
const env = Object.fromEntries(Object.entries(process.env).filter(([key]) =>
  !/(KEY|TOKEN|SECRET|PASSWORD|CREDENTIAL|AUTHORIZATION|CLAUDECODE)/i.test(key)));
let q, reading, count = 0;
const approvals = [];
try {
  q = query({prompt:input(),options:{
    cwd:work,pathToClaudeCodeExecutable:process.env.GOKIN_REFERENCE_BINARY,abortController,
    settingSources:[], settingsDelivery:'initialize', settings:{hooks:initial},
    env:{...env,HOME:root,XDG_CONFIG_HOME:join(root,'config'),XDG_DATA_HOME:join(root,'data'),CLAUDE_CONFIG_DIR:join(root,'claude')},
    extraArgs:{config,'base-url':`http://127.0.0.1:${server.address().port}`,
      'no-session-persistence':null,'no-self-review':null,tools:'read,write','deferred-schemas=false':null},
    canUseTool: async (name, updatedInput) => {
      assert.equal(name, 'Write');
      approvals.push(turn);
      if (turn === 1) await q.applyFlagSettings({hooks:replacement});
      return {behavior:'allow',updatedInput};
    },
    stderr:message => process.stderr.write(message),
  }});
  reading = (async () => {
    try {
      for await (const message of q) {
        if (message.type === 'result') results[count++]?.resolve(message);
      }
    } finally {
      for (const gate of results) gate.resolve();
    }
  })();
  reading.catch(() => {});
  assert.equal((await q.initializationResult()).settings_applied, true);
  for (const [index] of predictions.entries()) {
    if (index === 1) await q.applyFlagSettings({hooks:live});
    if (index === 3) await assert.rejects(q.applyFlagSettings({hooks:{PreToolUse:[hook('invalid','[')]}}), /hooks matcher/);
    if (index === 4) await q.applyFlagSettings({hooks:null});
    turn = index;
    prompts[index].resolve(`Write the fixture file for turn ${index}.`);
    assert.equal((await results[index].promise)?.result, 'HOOK_OK');
    assert.equal(readFileSync(file(index),'utf8'), 'HOOK_OK');
    const log = readFileSync(join(work,'hook-log.txt'),'utf8').trim().split('\n');
    const previousCount = predictions.slice(0,index).flat().length;
    const observed = log.slice(previousCount);
    const expected = predictions[index];
    const preCount = expected.filter(marker => marker.endsWith('-pre')).length;
    assert.deepEqual(observed.slice(0,preCount).sort(), expected.slice(0,preCount).sort());
    assert.deepEqual(observed.slice(preCount), expected.slice(preCount));
  }
  assert.deepEqual(approvals,[0,1,2,3,4]);
  assert.equal(readFileSync(config,'utf8'),fixtureConfig);
  console.log(JSON.stringify({turns:count,approvals,passed:true}));
} catch (error) {
  console.error(error);
  process.exitCode = 1;
} finally {
  clearTimeout(timer);
  for (const gate of prompts) gate.resolve();
  q?.close();
  await reading?.catch(() => {});
  server.closeAllConnections();
  await new Promise(resolve => server.close(resolve));
  rmSync(root,{recursive:true,force:true});
}
