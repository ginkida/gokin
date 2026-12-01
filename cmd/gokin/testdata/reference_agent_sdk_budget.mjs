import assert from 'node:assert/strict';
import {createServer} from 'node:http';
import {existsSync, mkdtempSync, mkdirSync, realpathSync, writeFileSync} from 'node:fs';
import {tmpdir} from 'node:os';
import {join} from 'node:path';
import {pathToFileURL} from 'node:url';

const prefix = process.env.GOKIN_AGENT_SDK_REFERENCE;
const {query} = await import(pathToFileURL(join(prefix, 'node_modules/@anthropic-ai/claude-agent-sdk/sdk.mjs')).href);
const mode = process.argv[2];
const crossing = mode === 'crossing';
const clear = mode === 'clear';
const root = realpathSync(mkdtempSync(join(tmpdir(),'gokin-sdk-budget-')));
const work = join(root,'work');
mkdirSync(work);
const effect = join(work,'over-budget.txt');
const config = join(root,'config.yaml');
writeFileSync(config,`api: {active_provider: glm, glm_key: fixture-local-key}
model: {provider: glm, name: glm-5.3-flash, fallback_providers: []}
engine: {mode: tools}
context: {enable_auto_summary: false}
done_gate: {enabled: false}
memory: {enabled: false}
session_memory: {enabled: false}
hooks: {enabled: false}
mcp: {enabled: false}
`,{mode:0o600});
const requests = [];
const server = createServer((req,res) => {
  let body='';
  req.on('data',chunk => body+=chunk);
  req.on('end',() => {
    const payload=JSON.parse(body);
    requests.push({payload,authorized:String(req.headers['x-api-key']??req.headers.authorization).includes('fixture-local-key')});
    const write=crossing&&requests.length===2;
    res.writeHead(200,{'Content-Type':'text/event-stream'});
    const emit=(event,data)=>res.write(`event: ${event}\ndata: ${JSON.stringify(data)}\n\n`);
    emit('message_start',{type:'message_start',message:{id:`budget-${requests.length}`,type:'message',
      role:'assistant',model:payload.model,content:[],usage:{input_tokens:crossing?8:0,output_tokens:0}}});
    if(write){
      emit('content_block_start',{type:'content_block_start',index:0,
        content_block:{type:'tool_use',id:'budget-write',name:'write',input:{}}});
      emit('content_block_delta',{type:'content_block_delta',index:0,delta:{type:'input_json_delta',
        partial_json:JSON.stringify({file_path:effect,content:'must not execute over budget'})}});
    }else{
      emit('content_block_start',{type:'content_block_start',index:0,content_block:{type:'text',text:''}});
      emit('content_block_delta',{type:'content_block_delta',index:0,delta:{type:'text_delta',text:'SDK_BUDGET_OK'}});
    }
    emit('content_block_stop',{type:'content_block_stop',index:0});
    emit('message_delta',{type:'message_delta',delta:{stop_reason:write?'tool_use':'end_turn',stop_sequence:null},usage:{output_tokens:4}});
    emit('message_stop',{type:'message_stop'});
    res.end();
  });
});
await new Promise(resolve=>server.listen(0,'127.0.0.1',resolve));

function gate() {
  let resolve;
  const promise=new Promise(done=>{resolve=done;});
  return {promise,resolve};
}
const prompts=Array.from({length:clear?3:2},gate);
const results=prompts.map(gate);
async function* input() {
  for(const pending of prompts){
    const content=await pending.promise;
    if(content===undefined)return;
    yield {type:'user',message:{role:'user',content}};
  }
}
const abortController=new AbortController();
const timer=setTimeout(()=>abortController.abort(),30000);
const env=Object.fromEntries(Object.entries(process.env).filter(([key])=>
  !/(KEY|TOKEN|SECRET|PASSWORD|CREDENTIAL|AUTHORIZATION|CLAUDECODE)/i.test(key)));
let q, reading, error, resultCount=0;
try{
  q=query({prompt:input(),options:{
    cwd:work,pathToClaudeCodeExecutable:process.env.GOKIN_REFERENCE_BINARY,abortController,
    maxBudgetUsd:crossing?0.000005:0.000002,permissionMode:'acceptEdits',
    env:{...env,HOME:root,XDG_CONFIG_HOME:join(root,'config'),XDG_DATA_HOME:join(root,'data'),CLAUDE_CONFIG_DIR:join(root,'claude')},
    extraArgs:{config,'base-url':`http://127.0.0.1:${server.address().port}`,
      'no-session-persistence':null,'no-self-review':null,tools:'write','deferred-schemas=false':null},
    stderr:message=>process.stderr.write(message),
  }});
  reading=(async()=>{
    try{
      for await(const message of q){
        if(message.type==='result')results[resultCount++]?.resolve(message);
      }
    }catch(caught){error=caught;}
    finally{for(const result of results)result.resolve();}
  })();
  await q.initializationResult();
  prompts[0].resolve('First budget fixture prompt 809040.');
  const first=await results[0].promise;
  assert.equal(first?.result,'SDK_BUDGET_OK');
  assert.ok(first.total_cost_usd>0);
  prompts[1].resolve(clear?'/clear':'Second budget fixture prompt.');
  const second=await results[1].promise;
  if(clear){
    assert.match(second?.result??'',/Started a fresh conversation/);
    assert.notEqual(second.session_id,first.session_id);
    assert.equal(second.total_cost_usd,0);
    prompts[2].resolve('First prompt in the cleared conversation.');
    const third=await results[2].promise;
    assert.equal(third?.result,'SDK_BUDGET_OK');
    assert.equal(third.session_id,second.session_id);
    assert.equal(third.total_cost_usd,first.total_cost_usd);
    assert.equal(requests.length,2);
    assert.ok(!JSON.stringify(requests[1].payload.messages).includes('809040'));
  }else{
    assert.equal(second?.subtype,'error_max_budget_usd',String(error));
    assert.equal(second.gokin.error.kind,'budget_exceeded');
    assert.equal(requests.length,crossing?2:1);
    const expectedTurnCost=crossing?first.total_cost_usd:0;
    assert.ok(Math.abs(second.gokin.cost.estimated_usd-expectedTurnCost)<1e-12);
    assert.ok(Math.abs(second.total_cost_usd-first.total_cost_usd-expectedTurnCost)<1e-12);
  }
  await reading;
  assert.ok(requests.every(({authorized})=>authorized));
  assert.equal(existsSync(effect),false);
  console.log(JSON.stringify({mode,requests:requests.length,results:resultCount,passed:true}));
}catch(caught){
  console.error(caught);
  process.exitCode=1;
}finally{
  clearTimeout(timer);
  for(const prompt of prompts)prompt.resolve();
  q?.close();
  await reading;
  server.closeAllConnections();
  await new Promise(resolve=>server.close(resolve));
}
