import assert from 'node:assert/strict';
import {createServer} from 'node:http';
import {existsSync,mkdirSync,mkdtempSync,readFileSync,realpathSync,rmSync,writeFileSync} from 'node:fs';
import {tmpdir} from 'node:os';
import {join} from 'node:path';
import {pathToFileURL} from 'node:url';

const {query}=await import(pathToFileURL(join(process.env.GOKIN_AGENT_SDK_REFERENCE,
  'node_modules/@anthropic-ai/claude-agent-sdk/sdk.mjs')).href);
const root=realpathSync(mkdtempSync(join(tmpdir(),'gokin-directory-approval-')));
const work=join(root,'work'), outside=join(root,'outside'), other=join(root,'other'), launch=join(root,'launch');
for(const dir of [work,outside,other,launch])mkdirSync(dir);
const launchFile=join(launch,'fixture.txt');
writeFileSync(launchFile,'LAUNCH_DIRECTORY_FIXTURE');
const config=join(root,'config.yaml');
const configText=`api: {active_provider: glm, glm_key: fixture-local-key}
model: {provider: glm, name: glm-5.3-flash, fallback_providers: [], thinking_mode: off}
engine: {mode: tools}
context: {enable_auto_summary: false}
done_gate: {enabled: false}
memory: {enabled: false}
session_memory: {enabled: false}
hooks: {enabled: false}
mcp: {enabled: false}
`;
writeFileSync(config,configText,{mode:0o600});
const steps=[
  {path:join(outside,'one.txt'), marker:'FIRST_DIRECTORY_FIXTURE',dir:outside},
  {path:join(outside,'two.txt'), marker:'SECOND_DIRECTORY_FIXTURE'},
  {path:join(other,'unapproved.txt'), marker:'UNAPPROVED_DIRECTORY_FIXTURE',dir:other,broaden:true},
  {path:join(work,'asked.txt'), marker:'ASKED_FIXTURE',revoke:'localSettings'},
  {path:join(work,'asked.txt'), marker:'ASKED_FIXTURE',revoke:'session'},
  {path:join(outside,'three.txt'), marker:'THIRD_DIRECTORY_FIXTURE',dir:outside},
  {path:join(outside,'one.txt'), marker:'FIRST_DIRECTORY_FIXTURE',dir:outside,decline:true},
];
for(const {path,marker} of steps)writeFileSync(path,marker);

let step=0;
const calls=steps.map(()=>[]);
const provider=createServer((req,res)=>{
  let body='';
  req.on('data',data=>body+=data);
  req.on('end',()=>{
    const request=JSON.parse(body);
    calls[step].push(request);
    const callTool=calls[step].length===1;
    const id=`directory-${step}`;
    const emit=(type,fields)=>res.write(`event: ${type}\ndata: ${JSON.stringify({type,...fields})}\n\n`);
    res.writeHead(200,{'Content-Type':'text/event-stream'});
    emit('message_start',{message:{id,type:'message',role:'assistant',model:request.model,content:[],
      usage:{input_tokens:8,output_tokens:0}}});
    if(callTool){
      emit('content_block_start',{index:0,content_block:{type:'tool_use',id,name:'read',input:{}}});
      emit('content_block_delta',{index:0,delta:{type:'input_json_delta',
        partial_json:JSON.stringify({file_path:steps[step].path})}});
    }else{
      emit('content_block_start',{index:0,content_block:{type:'text',text:''}});
      emit('content_block_delta',{index:0,delta:{type:'text_delta',text:'DIRECTORY_FIXTURE_DONE'}});
    }
    emit('content_block_stop',{index:0});
    emit('message_delta',{delta:{stop_reason:callTool?'tool_use':'end_turn',stop_sequence:null},usage:{output_tokens:4}});
    emit('message_stop',{});
    res.end();
  });
});
await new Promise(resolve=>provider.listen(0,'127.0.0.1',resolve));
const env=Object.fromEntries(Object.entries(process.env).filter(([key])=>
  !/(KEY|TOKEN|SECRET|PASSWORD|CREDENTIAL|AUTHORIZATION|CLAUDECODE)/i.test(key)));
const abortController=new AbortController();
const timer=setTimeout(()=>abortController.abort(),30000);
const prompts=[];
const options={
  cwd:work,pathToClaudeCodeExecutable:process.env.GOKIN_REFERENCE_BINARY,abortController,settingSources:[],
  additionalDirectories:[launch],settingsDelivery:'initialize',settings:{permissions:{ask:['Read(./asked.txt)']}},
  env:{...env,HOME:root,XDG_CONFIG_HOME:join(root,'config'),XDG_DATA_HOME:join(root,'data'),CLAUDE_CONFIG_DIR:join(root,'claude')},
  extraArgs:{config,'base-url':`http://127.0.0.1:${provider.address().port}`,
    'no-session-persistence':null,'no-self-review':null,tools:'read','deferred-schemas=false':null},
  canUseTool:async(name,input,{suggestions})=>{
    const expected=steps[step];
    assert.equal(name,'Read');
    assert.equal(input.file_path,expected.path);
    prompts.push(step);
    if(expected.revoke){
      return {behavior:'allow',updatedInput:input,updatedPermissions:[{
        type:'removeDirectories',destination:expected.revoke,directories:[outside,launch],
      }]};
    }
    const offer={type:'addDirectories',destination:'session',directories:[expected.dir]};
    assert.deepEqual(suggestions,[offer]);
    if(expected.decline)return {behavior:'deny',message:'Decline fixture directory.'};
    return {behavior:'allow',updatedInput:input,updatedPermissions:[
      expected.broaden?{...offer,directories:[root]}:offer,
    ]};
  },
  stderr:message=>process.stderr.write(message),
};

function gate(){
  let resolve;
  const promise=new Promise(done=>resolve=done);
  return {promise,resolve};
}
function checkRead(index,visible){
  const results=calls[index][1]?.messages.flatMap(message=>Array.isArray(message.content)?message.content:[]);
  const result=results?.findLast(block=>block.type==='tool_result');
  assert.ok(result,`tool result for step ${index}`);
  assert.equal(JSON.stringify(result).includes(steps[index].marker),visible,`read visibility for step ${index}: ${JSON.stringify(result)}`);
}
const inputs=steps.slice(0,-1).map(gate);
const results=inputs.map(gate);
async function* input(){
  for(const gate of inputs){
    const content=await gate.promise;
    if(content===undefined)return;
    yield {type:'user',message:{role:'user',content}};
  }
}
let q,reading;
try{
  q=query({prompt:input(),options});
  reading=(async()=>{
    let i=0;
    try{
      for await(const message of q)if(message.type==='result')results[i++]?.resolve(message);
    }finally{
      for(const result of results)result.resolve();
    }
  })();
  reading.catch(()=>{});
  await q.initializationResult();
  const launchOnly=[{path:launch,source:'cliArg'}];
  const withGrant=[...launchOnly,{path:outside,source:'session'}];
  assert.deepEqual((await q.listPermissionRules()).state.workspaceDirectories,launchOnly);
  assert.equal(await q.readFile(steps[0].path),null);
  for(let index=0;index<inputs.length;index++){
    step=index;
    inputs[index].resolve(`Read temporary fixture ${index}.`);
    assert.equal((await results[index].promise)?.result,'DIRECTORY_FIXTURE_DONE');
    checkRead(index,[0,1,4,5].includes(index));
    if(index===0){
      assert.deepEqual((await q.listPermissionRules()).state.workspaceDirectories,withGrant);
      assert.equal((await q.readFile(steps[1].path))?.contents,steps[1].marker);
      assert.equal(await q.readFile(steps[2].path),null);
    }else if(index===3){
      assert.deepEqual((await q.listPermissionRules()).state.workspaceDirectories,withGrant);
    }else if(index===4){
      assert.deepEqual((await q.listPermissionRules()).state.workspaceDirectories,launchOnly);
      assert.equal(await q.readFile(steps[0].path),null);
      assert.equal((await q.readFile(launchFile))?.contents,'LAUNCH_DIRECTORY_FIXTURE');
    }
  }
  await reading;
  assert.equal(readFileSync(config,'utf8'),configText);
  assert.equal(existsSync(join(work,'.claude','settings.local.json')),false);
  step=steps.length-1;
  const restarted=query({prompt:'Read from the previously approved directory.',options});
  for await(const message of restarted){
    if(message.type==='result')assert.equal(message.result,'DIRECTORY_FIXTURE_DONE');
  }
  checkRead(step,false);
  assert.deepEqual(prompts,[0,2,3,4,5,6]);
  console.log(JSON.stringify({turns:steps.length,prompts,passed:true}));
}catch(error){
  console.error(error);
  process.exitCode=1;
}finally{
  clearTimeout(timer);
  for(const gate of inputs)gate.resolve();
  q?.close();
  await reading?.catch(()=>{});
  provider.closeAllConnections();
  await new Promise(resolve=>provider.close(resolve));
  rmSync(root,{recursive:true,force:true});
}
