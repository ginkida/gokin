import assert from 'node:assert/strict';
import {createServer} from 'node:http';
import {mkdtempSync, mkdirSync, readFileSync, realpathSync, writeFileSync} from 'node:fs';
import {tmpdir} from 'node:os';
import {join} from 'node:path';
import {pathToFileURL} from 'node:url';

const prefix = process.env.GOKIN_AGENT_SDK_REFERENCE;
const {query} = await import(pathToFileURL(join(prefix, 'node_modules/@anthropic-ai/claude-agent-sdk/sdk.mjs')).href);
const mode = process.argv[2] ?? 'set-model';
const checkContext = mode === 'context-usage';
const checkUsage = mode === 'session-usage';
const reportCache = checkContext || checkUsage;
const switchModel = mode === 'set-model' || checkContext || checkUsage;
const provider = mode === 'thinking-deepseek' ? 'deepseek' : 'glm';
const initial = {
  'thinking-budget':'glm-5.2',
  'thinking-deepseek':'deepseek-v4-pro',
}[mode] ?? 'glm-5.3-flash';
const alternate = checkContext ? 'glm-5.1' : 'glm-5.2';
const launchThinking = {
  'thinking-budget':{type:'enabled',budgetTokens:4096,display:'omitted'},
  'thinking-disabled':{type:'disabled'},
  'thinking-adaptive':{type:'adaptive',display:'omitted'},
  'thinking-deepseek':{type:'enabled',budgetTokens:4096},
}[mode];
const root = realpathSync(mkdtempSync(join(tmpdir(), 'gokin-sdk-model-')));
const work = join(root, 'work');
mkdirSync(work);
const config = join(root, 'config.yaml');
const reasoning = switchModel ? '' : ', max_output_tokens: 16384, thinking_mode: off, reasoning_effort: high';
const fixtureConfig = `api: {active_provider: ${provider}, ${provider}_key: fixture-local-key}
model: {provider: ${provider}, name: ${initial}, fallback_providers: []${reasoning}}
engine: {mode: tools}
context: {enable_auto_summary: false}
done_gate: {enabled: false}
memory: {enabled: false}
session_memory: {enabled: false}
hooks: {enabled: false}
mcp: {enabled: false}
permission: {enabled: true, rules: {write: ask}}
`;
writeFileSync(config, fixtureConfig, {mode:0o600});
const output = join(work, 'model-control.txt');
const requests = [];
const server = createServer((req, res) => {
  let body = '';
  req.on('data', chunk => body += chunk);
  req.on('end', () => {
    const request = JSON.parse(body);
    const authorized = String(req.headers['x-api-key'] ?? req.headers.authorization).includes('fixture-local-key');
    requests.push({request, authorized});
    const toolCall = requests.length === 1;
    res.writeHead(200, {'Content-Type':'text/event-stream'});
    const emit = (event, data) => res.write(`event: ${event}\ndata: ${JSON.stringify(data)}\n\n`);
    emit('message_start', {type:'message_start', message:{id:`model-${requests.length}`,type:'message',
      role:'assistant',model:request.model,content:[],usage:{input_tokens:reportCache?8+requests.length:8,
        output_tokens:0,...(reportCache?{cache_creation_input_tokens:5,cache_read_input_tokens:13}:{})}}});
    if (toolCall) {
      emit('content_block_start', {type:'content_block_start',index:0,content_block:{type:'tool_use',id:'model-write',name:'write',input:{}}});
      emit('content_block_delta', {type:'content_block_delta',index:0,delta:{type:'input_json_delta',
        partial_json:JSON.stringify({file_path:output, content:'MODEL_CONTROL_OK'})}});
    } else {
      emit('content_block_start', {type:'content_block_start',index:0,content_block:{type:'text',text:''}});
      emit('content_block_delta', {type:'content_block_delta',index:0,delta:{type:'text_delta',text:'MODEL_CONTROL_OK'}});
    }
    emit('content_block_stop', {type:'content_block_stop',index:0});
    emit('message_delta', {type:'message_delta',delta:{stop_reason:toolCall?'tool_use':'end_turn',stop_sequence:null},usage:{output_tokens:4}});
    emit('message_stop', {type:'message_stop'});
    res.end();
  });
});
await new Promise(resolve => server.listen(0, '127.0.0.1', resolve));

function gate() {
  let resolve;
  const promise = new Promise(done => { resolve = done; });
  return {promise, resolve};
}
const prompts = Array.from({length:checkContext || checkUsage ? 7 : 6}, gate);
const results = prompts.map(gate);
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
let q, reading, callbacks = 0, resultCount = 0;
const messages = [];
try {
  q = query({prompt:input(),options:{
    cwd:work,pathToClaudeCodeExecutable:process.env.GOKIN_REFERENCE_BINARY,abortController,
    thinking:launchThinking,
    env:{...env,HOME:root,XDG_CONFIG_HOME:join(root,'config'),XDG_DATA_HOME:join(root,'data'),CLAUDE_CONFIG_DIR:join(root,'claude')},
    extraArgs:{config,'base-url':`http://127.0.0.1:${server.address().port}`,
      'no-session-persistence':null,'no-self-review':null,'tools':'write','deferred-schemas=false':null},
    canUseTool: async (name, updatedInput) => {
      assert.equal(name,'Write');
      callbacks++;
      if (checkContext) {
        const waiting = await q.getContextUsage({detail:'summary'});
        assert.equal(waiting.apiUsage.input_tokens,9);
        assert.equal(waiting.model,initial);
        assert.ok(waiting.categories.find(row => row.id==='system_prompt').tokens>0);
      }
      if (switchModel) await q.setModel(alternate);
      else await q.setMaxThinkingTokens(12000);
      return {behavior:'allow',updatedInput};
    },
    stderr:message => process.stderr.write(message),
  }});
  reading = (async () => {
    try {
      for await (const message of q) {
        messages.push(message);
        if (message.type === 'result') results[resultCount++]?.resolve(message);
      }
    } finally {
      for (const gate of results) gate.resolve();
    }
  })();
  reading.catch(() => {});
  await q.initializationResult();
  const getUsage = () => q.usage_EXPERIMENTAL_MAY_CHANGE_DO_NOT_RELY_ON_THIS_API_YET({skipBehaviors:true});
  if (checkUsage) {
    const empty = await getUsage();
    assert.deepEqual(empty.session.model_usage,{});
    assert.equal(empty.session.total_cost_usd,0);
    assert.equal(empty.rate_limits_available,false);
    assert.equal(empty.behaviors,null);
  }
  let emptyContext;
  if (checkContext) {
    emptyContext = await q.getContextUsage({detail:'summary'});
    assert.equal(emptyContext.model,initial);
    assert.equal(emptyContext.apiUsage,null);
    assert.ok(emptyContext.categories.some(row => row.id==='system_prompt'));
    assert.ok(emptyContext.categories.find(row => row.id==='system_tools').tokens>0);
    assert.equal(requests.length,0);
  }
  async function turn(index, text) {
    prompts[index].resolve(text);
    const result = await results[index].promise;
    assert.equal(result?.result,'MODEL_CONTROL_OK');
    return result.session_id;
  }
  const session = await turn(0,'First fixture request 712803. Write model-control.txt.');
  if (checkContext) {
    const report = await q.getContextUsage();
    assert.equal(report.gokin.detail,'full');
    assert.equal(report.gokin.estimated,true);
    assert.ok(report.categories.find(row => row.id==='messages').tokens>
      emptyContext.categories.find(row => row.id==='messages').tokens);
    assert.equal(report.totalTokens,report.categories.filter(row => row.kind==='used').reduce((sum,row) => sum+row.tokens,0));
    assert.equal(report.categories.find(row => row.kind==='free').tokens,report.maxTokens-report.totalTokens);
    assert.deepEqual(report.apiUsage,{input_tokens:10,output_tokens:4,cache_creation_input_tokens:5,cache_read_input_tokens:13});
    assert.equal(report.gridRows.length,10);
    assert.ok(report.gridRows.every(row => row.length===10));
    assert.equal(requests.length,2);
  }
  assert.equal(await turn(1,'Use the selection from the tool callback.'),session);
  if (checkUsage) {
    const live = await getUsage();
    const turns = messages.filter(message => message.type==='result');
    assert.deepEqual(turns[0].usage,{input_tokens:19,output_tokens:8,cache_creation_input_tokens:10,cache_read_input_tokens:26});
    assert.deepEqual(turns[1].usage,{input_tokens:11,output_tokens:4,cache_creation_input_tokens:5,cache_read_input_tokens:13});
    const modelUsage = turns[1].modelUsage;
    assert.deepEqual(live.session.model_usage,modelUsage);
    assert.deepEqual(Object.keys(modelUsage).sort(),[initial,alternate].sort());
    assert.equal(modelUsage[initial].inputTokens,19);
    assert.equal(modelUsage[initial].cacheReadInputTokens,26);
    assert.equal(modelUsage[initial].cacheCreationInputTokens,10);
    assert.equal(modelUsage[alternate].inputTokens,11);
    assert.equal(modelUsage[alternate].provider,'glm');
    assert.equal(modelUsage[alternate].costBasis,'list');
    assert.ok(modelUsage[initial].costUSD>0);
    assert.ok(modelUsage[alternate].costUSD>0);
    assert.equal(turns[1].total_cost_usd,modelUsage[initial].costUSD+modelUsage[alternate].costUSD);
    assert.equal(live.session.total_cost_usd,turns[1].total_cost_usd);
    assert.equal(live.gokin.line_counts_available,false);
    assert.equal(requests.length,3);
  }
  if (checkContext) {
    const updated = await q.getContextUsage({detail:'summary'});
    assert.equal(updated.model,alternate);
    assert.ok(updated.maxTokens<emptyContext.maxTokens);
    assert.equal(updated.apiUsage.input_tokens,11);
    assert.equal(requests.length,3);
    await assert.rejects(q.getContextUsage({detail:'invalid'}), /summary or full/);
  }
  if (switchModel) {
    await assert.rejects(q.setModel('deepseek-v4-pro'), /not active provider/);
    assert.equal(await turn(2,'Use the selection after the rejected control.'),session);
    await q.setModel();
    assert.equal(await turn(3,'Use the implicit default.'),session);
    await q.setModel(alternate);
    assert.equal(await turn(4,'Use the explicit selection.'),session);
    await q.setModel('default');
    assert.equal(await turn(5,'Use the explicit default.'),session);
  } else {
    await assert.rejects(q.setMaxThinkingTokens(-1), /nonnegative/);
    await q.setMaxThinkingTokens(undefined,'omitted');
    assert.equal(await turn(2,'Use the budget retained after the display-only request.'),session);
    await assert.rejects(q.setMaxThinkingTokens(8192,'highlights'), /unavailable/);
    assert.equal(await turn(3,'Use the budget from the supported part of the request.'),session);
    await q.setMaxThinkingTokens(0);
    assert.equal(await turn(4,'Use the lowest reasoning setting.'),session);
    await q.setMaxThinkingTokens(null,null);
    assert.equal(await turn(5,'Use the launch reasoning setting.'),session);
  }
  if (checkContext) {
    assert.ok((await q.supportedCommands()).some(command => command.name === 'context'));
    const controlReport = await q.getContextUsage({detail:'summary'});
    const providerRequests = requests.length;
    prompts[6].resolve('/context');
    const outcome = await results[6].promise;
    assert.equal(outcome?.is_error,false);
    assert.equal(outcome.num_turns,0);
    assert.match(outcome.result,/Context usage/);
    const reportFrames = messages.filter(message => message.type === 'assistant' && message.context_usage);
    assert.equal(reportFrames.length,1);
    const frame = reportFrames[0];
    assert.equal(frame.parent_tool_use_id,null);
    assert.equal(frame.context_usage.model,controlReport.model);
    assert.equal(frame.context_usage.total_tokens,controlReport.totalTokens);
    assert.equal(frame.context_usage.raw_max_tokens,controlReport.rawMaxTokens);
    assert.ok(frame.context_usage.categories.some(row => row.kind === 'free'));
    assert.equal(requests.length,providerRequests);
  }
  if (checkUsage) {
    assert.ok((await q.supportedCommands()).some(command => command.name === 'usage'));
    const baselineUsage = await getUsage();
    const providerRequests = requests.length;
    prompts[6].resolve('/usage');
    const outcome = await results[6].promise;
    assert.equal(outcome?.is_error,false);
    assert.equal(outcome.num_turns,0);
    assert.match(outcome.result,/Session usage/);
    const reports = messages.filter(message => message.type === 'assistant' && message.usage_report);
    assert.equal(reports.length,1);
    assert.equal(reports[0].parent_tool_use_id,null);
    assert.deepEqual(reports[0].usage_report.session,baselineUsage.session);
    assert.equal(reports[0].usage_report.rate_limits,null);
    assert.equal(requests.length,providerRequests);
  }
  await reading;

  const expected = switchModel ? [initial, initial, alternate, alternate, initial, alternate, initial] : Array(7).fill(initial);
  assert.deepEqual(requests.map(({request}) => request.model),expected);
  if (!switchModel) {
    const startBudget = {'thinking-budget':4096, 'thinking-disabled':'low', 'thinking-adaptive':'high', 'thinking-deepseek':'high'}[mode];
    const lowest = ['thinking-budget','thinking-deepseek'].includes(mode) ? 'disabled' : 'low';
    const actual = requests.map(({request}) =>
      request.thinking?.budget_tokens ?? request.output_config?.effort ?? request.thinking?.type);
    const expected = mode === 'thinking-budget'
      ? [startBudget,startBudget,12000,12000,8192,lowest,startBudget]
      : [startBudget,startBudget,'max','max','high',lowest,startBudget];
    assert.deepEqual(actual,expected);
  }
  assert.ok(requests.every(({authorized}) => authorized));
  assert.ok(requests.every(({request}) => JSON.stringify(request.messages).includes('712803')));
  assert.deepEqual(messages.filter(message => message.type === 'assistant').map(message => message.message.model),expected);
  assert.equal(readFileSync(output,'utf8'),'MODEL_CONTROL_OK');
  assert.equal(readFileSync(config,'utf8'),fixtureConfig);
  assert.equal(callbacks,1);
  console.log(JSON.stringify({mode,models:expected,turns:resultCount,passed:true}));
} catch(error) {
  console.error(error);
  process.exitCode=1;
} finally {
  clearTimeout(timer);
  for (const gate of prompts) gate.resolve();
  q?.close();
  await reading?.catch(() => {});
  server.closeAllConnections();
  await new Promise(resolve => server.close(resolve));
}
