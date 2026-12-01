import assert from 'node:assert/strict';
import {randomUUID} from 'node:crypto';
import {mkdtempSync, mkdirSync, readFileSync, realpathSync, writeFileSync} from 'node:fs';
import {createServer} from 'node:http';
import {tmpdir} from 'node:os';
import {join} from 'node:path';
import {pathToFileURL} from 'node:url';

const prefix = process.env.GOKIN_AGENT_SDK_REFERENCE;
const {query} = await import(pathToFileURL(join(prefix, 'node_modules/@anthropic-ai/claude-agent-sdk/sdk.mjs')).href);
const usagePersistence = process.argv[2] === 'usage-persistence';
const root = realpathSync(mkdtempSync(join(tmpdir(), 'gokin-sdk-title-')));
const work = join(root, 'work');
mkdirSync(work);
const data = join(root, 'data');
const config = join(root, 'config.yaml');
writeFileSync(config, `api: {active_provider: glm, glm_key: fixture-local-key}
model: {provider: glm, name: glm-5.3-flash, fallback_providers: []}
engine: {mode: tools}
context: {enable_auto_summary: false}
done_gate: {enabled: false}
memory: {enabled: false}
session_memory: {enabled: false}
session: {enabled: true, auto_load: false}
hooks: {enabled: false}
mcp: {enabled: false}
`, {mode:0o600});
const sessionID = randomUUID();
const sessionFile = join(data,'gokin','sessions',sessionID+'.json');
const state = () => JSON.parse(readFileSync(sessionFile,'utf8'));
const requests = [];
const server = createServer((req, res) => {
  let body = '';
  req.on('data', chunk => body += chunk);
  req.on('end', () => {
    const request = JSON.parse(body);
    const authorized = String(req.headers['x-api-key'] ?? req.headers.authorization).includes('fixture-local-key');
    requests.push({request,authorized});
    res.writeHead(200, {'Content-Type':'text/event-stream'});
    const emit = (event, data) => res.write(`event: ${event}\ndata: ${JSON.stringify(data)}\n\n`);
    emit('message_start', {type:'message_start',message:{type:'message',role:'assistant',id:`title-${requests.length}`,
      model:request.model,content:[],usage:{input_tokens:8,output_tokens:0}}});
    emit('content_block_start',{type:'content_block_start',index:0,content_block:{type:'text',text:''}});
    emit('content_block_delta',{type:'content_block_delta',index:0,delta:{type:'text_delta',text:'SESSION_TITLE_OK'}});
    emit('content_block_stop',{type:'content_block_stop',index:0});
    emit('message_delta',{type:'message_delta',delta:{stop_reason:'end_turn',stop_sequence:null},usage:{output_tokens:4}});
    emit('message_stop',{type:'message_stop'});
    res.end();
  });
});
await new Promise(resolve => server.listen(0,'127.0.0.1',resolve));
const env = Object.fromEntries(Object.entries(process.env).filter(([key]) =>
  !/(KEY|TOKEN|SECRET|PASSWORD|CREDENTIAL|AUTHORIZATION|CLAUDECODE)/i.test(key)));
const abortController = new AbortController();
const timer = setTimeout(() => abortController.abort(), 30000);
const options = {
  cwd:work,pathToClaudeCodeExecutable:process.env.GOKIN_REFERENCE_BINARY,abortController,
  ...(usagePersistence?{maxBudgetUsd:0.000004}:{}),
  env:{...env,HOME:root,XDG_CONFIG_HOME:join(root,'config'),XDG_DATA_HOME:data,CLAUDE_CONFIG_DIR:join(root,'claude')},
  extraArgs:{config,'base-url':`http://127.0.0.1:${server.address().port}`,'no-self-review':null,tools:'read'},
  stderr:message => process.stderr.write(message),
};
let send, q, reading;
async function* heldInput(go,content) {
  if (await go) yield {type:'user',message:{role:'user',content}};
}
function startQuery(content, queryOptions, expectedID=sessionID) {
  const go = new Promise(resolve => { send = resolve; });
  q = query({prompt:heldInput(go,content),options:{...options,...queryOptions}});
  reading = drain(q,expectedID);
  reading.catch(() => {});
}
async function drain(q,expectedID) {
  let result;
  for await (const message of q) if (message.type === 'result') result=message;
  assert.equal(result?.result,'SESSION_TITLE_OK');
  if (expectedID !== null) assert.equal(result?.session_id,expectedID);
  return result;
}
const usage = () => q.usage_EXPERIMENTAL_MAY_CHANGE_DO_NOT_RELY_ON_THIS_API_YET({skipBehaviors:true});
try {
  startQuery('Remember the fixture value 601833.',{sessionId:sessionID,title:'Initial fixture title'});
  await q.initializationResult();
  assert.equal(state().title,'Initial fixture title');
  await assert.rejects(q.renameSession('Wrong session title',randomUUID()),/no longer the active session/);
  await assert.rejects(q.renameSession('  ',sessionID),/nonempty string/);
  assert.equal(state().title,'Initial fixture title');
  const title = 'Saved project review';
  await q.renameSession(title,sessionID);
  assert.equal(state().title,title);
  assert.equal(state().summary,title);
  send(true);
  const first = await reading;
  q.close();

  startQuery('Recall the fixture value.',{resume:title,title:'Must preserve prior title'});
  await q.initializationResult();
  let beforeResume;
  if (usagePersistence) {
    beforeResume = (await usage()).session;
    assert.deepEqual(beforeResume.model_usage,first.modelUsage);
    assert.equal(beforeResume.total_cost_usd,first.total_cost_usd);
    assert.ok(beforeResume.total_duration_ms>0);
    assert.equal(requests.length,1);
  }
  send(true);
  const resumed = await reading;
  assert.equal(state().title,title);
  assert.equal(requests.length,2);
  assert.ok(requests.every(({authorized}) => authorized));
  assert.ok(JSON.stringify(requests[1].request.messages).includes('601833'));
  assert.ok(JSON.stringify(requests[1].request.messages).includes('SESSION_TITLE_OK'));
  if (usagePersistence) {
    const model = 'glm-5.3-flash';
    assert.equal(resumed.modelUsage[model].inputTokens,16);
    assert.equal(resumed.usage.input_tokens,8);
    assert.equal(resumed.total_cost_usd,2*first.total_cost_usd);
    const source = readFileSync(sessionFile,'utf8');
    q.close();
    startQuery('Continue in the fork.',{resume:sessionID,forkSession:true},null);
    await q.initializationResult();
    const beforeFork = (await usage()).session;
    assert.deepEqual(beforeFork.model_usage,resumed.modelUsage);
    assert.equal(beforeFork.total_cost_usd,resumed.total_cost_usd);
    assert.ok(beforeFork.total_duration_ms>beforeResume.total_duration_ms);
    assert.equal(requests.length,2);
    send(true);
    const forked = await reading;
    assert.notEqual(forked.session_id,sessionID);
    assert.equal(forked.modelUsage[model].inputTokens,24);
    assert.equal(forked.usage.input_tokens,8);
    assert.ok(Math.abs(forked.total_cost_usd-3*first.total_cost_usd)<1e-12);
    const forkState = JSON.parse(readFileSync(join(data,'gokin','sessions',forked.session_id+'.json'),'utf8'));
    assert.deepEqual(forkState.sdk_usage.models,forked.modelUsage);
    assert.equal(readFileSync(sessionFile,'utf8'),source);
    assert.equal(requests.length,3);
  }
  console.log(JSON.stringify({startupTitle:true,rename:true,staleRejected:true,resumedByTitle:true,usagePersistence,passed:true}));
} catch (error) {
  console.error(error);
  process.exitCode=1;
} finally {
  clearTimeout(timer);
  send(false);
  q?.close();
  await reading?.catch(() => {});
  server.closeAllConnections();
  await new Promise(resolve => server.close(resolve));
}
