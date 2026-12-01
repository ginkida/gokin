import assert from 'node:assert/strict';
import {createServer} from 'node:http';
import {existsSync,mkdirSync,mkdtempSync,readFileSync,realpathSync,rmSync,writeFileSync} from 'node:fs';
import {tmpdir} from 'node:os';
import {join} from 'node:path';
import {pathToFileURL} from 'node:url';

const {query} = await import(pathToFileURL(join(process.env.GOKIN_AGENT_SDK_REFERENCE,
  'node_modules/@anthropic-ai/claude-agent-sdk/sdk.mjs')).href);
const root=realpathSync(mkdtempSync(join(tmpdir(),'gokin-permission-grant-')));
const work=join(root,'work');
const files=process.argv[2]==='file-permission-grants';
mkdirSync(join(work,'.claude'),{recursive:true});
const settings=join(work,'.claude','settings.local.json');
const original={showTurnDuration:false,permissions:{deny:['Read(/untouched.txt)']}};
writeFileSync(settings,JSON.stringify(original));
const config=join(root,'config.yaml');
writeFileSync(config,`api: {active_provider: glm, glm_key: fixture-local-key}
model: {provider: glm, name: glm-5.3-flash, fallback_providers: [], thinking_mode: off}
engine: {mode: tools}
context: {enable_auto_summary: false}
done_gate: {enabled: false}
memory: {enabled: false}
session_memory: {enabled: false}
hooks: {enabled: false, trusted_workspaces: [${JSON.stringify(work)}]}
mcp: {enabled: false}
permission: {enabled: true, rules: {bash: ask${files?', read: ask, edit: ask, write: ask':''}}}
`,{mode:0o600});

const readPath='note [1].txt', writePath='write [2].txt';
if(files){
  writeFileSync(join(work,readPath),'fixture original');
  writeFileSync(join(work,'note 1.txt'),'fixture lookalike');
}
const readInput={tool:'read', args:{file_path:readPath}, rule:{toolName:'Read',ruleContent:'/note \\[1\\].txt'}};
const editInput={tool:'edit', args:{file_path:readPath,old_string:'fixture original',new_string:'fixture edited'},
  rule:{toolName:'Edit',ruleContent:'/note \\[1\\].txt'}};
const turns=files?[
  {...readInput,offer:'localSettings'},
  readInput,
  {...editInput,offer:'session'},
  {tool:'read',args:{file_path:'note 1.txt'},rule:{toolName:'Read',ruleContent:'/note 1.txt'},
    offer:'session',decline:true},
  {tool:'write',args:{file_path:writePath,content:'fixture write'},
    rule:{toolName:'Edit',ruleContent:'/write \\[2\\].txt'},offer:'localSettings'},
  {tool:'write',args:{file_path:'rejected.txt',content:'fixture reject'},
    rule:{toolName:'Edit',ruleContent:'/rejected.txt'},offer:'localSettings',broaden:true},
  readInput,
  {...editInput,offer:'session',decline:true},
]:[
  {command:'touch local.txt',offer:'localSettings'},
  {command:'touch local.txt'},
  {command:'touch session.txt',offer:'session'},
  {command:'touch session.txt'},
  {command:'touch missing-directory/local.txt',offer:'localSettings'},
  {command:'touch rejected.txt',offer:'localSettings',broaden:true},
  {command:'touch revoked-local.txt',offer:'localSettings'},
  {command:'touch revoked-session-trigger.txt',remove:'session',removeCommand:'touch session.txt'},
  {command:'touch session.txt',offer:'session',decline:true},
  {command:'touch revoked-local-trigger.txt',remove:'localSettings',removeCommand:'touch revoked-local.txt'},
  {command:'touch revoked-local.txt',offer:'localSettings',decline:true},
  {command:'touch local.txt'},
  {command:'touch revoked-local.txt',offer:'localSettings',decline:true},
];
let current=0;
const requests=turns.map(()=>[]);
const http=createServer((req,res)=>{
  let body='';
  req.on('data',chunk=>body+=chunk);
  req.on('end',()=>{
    const request=JSON.parse(body);
    requests[current].push(request);
    const tool=requests[current].length===1;
    res.writeHead(200,{'Content-Type':'text/event-stream'});
    const emit=(type,data)=>res.write(`event: ${type}\ndata: ${JSON.stringify({type,...data})}\n\n`);
    emit('message_start',{message:{id:`grant-${current}-${requests[current].length}`,type:'message',
      role:'assistant',model:request.model,content:[],usage:{input_tokens:8,output_tokens:0}}});
    if(tool){
      emit('content_block_start',{index:0,content_block:{type:'tool_use',id:`grant-tool-${current}`,name:turns[current].tool??'bash',input:{}}});
      emit('content_block_delta',{index:0,delta:{type:'input_json_delta',
        partial_json:JSON.stringify(turns[current].args??{command:turns[current].command,description:'Use temporary fixture only'})}});
    }else{
      emit('content_block_start',{index:0,content_block:{type:'text',text:''}});
      emit('content_block_delta',{index:0,delta:{type:'text_delta',text:'GRANT_FIXTURE_OK'}});
    }
    emit('content_block_stop',{index:0});
    emit('message_delta',{delta:{stop_reason:tool?'tool_use':'end_turn',stop_sequence:null},usage:{output_tokens:4}});
    emit('message_stop',{});
    res.end();
  });
});
await new Promise(resolve=>http.listen(0,'127.0.0.1',resolve));
const env=Object.fromEntries(Object.entries(process.env).filter(([key])=>
  !/(KEY|TOKEN|SECRET|PASSWORD|CREDENTIAL|AUTHORIZATION|CLAUDECODE)/i.test(key)));
const abortController=new AbortController();
const timer=setTimeout(()=>abortController.abort(),35000);
const prompted=[];
const acceptedOffers=[];
const options={
  cwd:work,pathToClaudeCodeExecutable:process.env.GOKIN_REFERENCE_BINARY,abortController,settingSources:['local'],
  env:{...env,HOME:root,XDG_CONFIG_HOME:join(root,'config'),XDG_DATA_HOME:join(root,'data'),CLAUDE_CONFIG_DIR:join(root,'claude')},
  extraArgs:{config,'base-url':`http://127.0.0.1:${http.address().port}`,
    'no-session-persistence':null,'no-self-review':null,tools:files?'read,edit,write':'bash','deferred-schemas=false':null},
  canUseTool:async(name,input,{suggestions})=>{
    const turn=turns[current];
    assert.equal(name,files?turn.tool[0].toUpperCase()+turn.tool.slice(1):'Bash');
    prompted.push(current);
    if(files)assert.deepEqual(input,turn.args);
    else assert.equal(input.command,turn.command);
    const ruleOffers=suggestions?.filter(rule=>rule.type==='addRules');
    assert.deepEqual(ruleOffers?.map(rule=>rule.destination),['session','localSettings']);
    acceptedOffers.push(current);
    if(turn.remove){
      return {behavior:'allow',updatedInput:input,updatedPermissions:[{
        type:'removeRules',behavior:'allow',destination:turn.remove,
        rules:[{toolName:'Bash',ruleContent:turn.removeCommand}],
      }]};
    }
    const rule=ruleOffers.find(rule=>rule.destination===turn.offer);
    assert.deepEqual(rule?.rules,[turn.rule??{toolName:'Bash',ruleContent:turn.command}]);
    if(turn.decline)return {behavior:'deny',message:'Decline the fixture command after restart.'};
    return {behavior:'allow',updatedInput:input,updatedPermissions:[
      turn.broaden?{...rule,rules:[{toolName:turn.rule?.toolName??'Bash'}]}:rule,
    ]};
  },
  stderr:message=>process.stderr.write(message),
};
function gate(){
  let resolve;
  const promise=new Promise(done=>resolve=done);
  return {promise,resolve};
}
const prompts=turns.slice(0,-2).map(gate);
const results=turns.slice(0,-2).map(gate);
async function* input(){
  for(const prompt of prompts){
    const content=await prompt.promise;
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
      for await(const message of q) if(message.type==='result')results[i++]?.resolve(message);
    }finally{
      for(const result of results) result.resolve();
    }
  })();
  reading.catch(()=>{});
  await q.initializationResult();
  for(const [i,prompt] of prompts.entries()){
    current=i;
    if(!files&&i===1)rmSync(join(work,'local.txt'));
    if(!files&&i===3)rmSync(join(work,'session.txt'));
    if(!files&&i===8)rmSync(join(work,'session.txt'));
    if(!files&&i===10)rmSync(join(work,'revoked-local.txt'));
    prompt.resolve(`Run fixture command for step ${i}.`);
    assert.equal((await results[i].promise)?.result,'GRANT_FIXTURE_OK');
    if(!files&&i===1)assert.equal(existsSync(join(work,'local.txt')),true);
    if(!files&&i===3)assert.equal(existsSync(join(work,'session.txt')),true);
    if(!files&&i===4)assert.equal(existsSync(join(work,'missing-directory','local.txt')),false);
    if(!files&&i===8)assert.equal(existsSync(join(work,'session.txt')),false);
    if(!files&&i===10)assert.equal(existsSync(join(work,'revoked-local.txt')),false);
    if(i===0||i===2||i===4||!files&&i===6){
      const {state}=await q.listPermissionRules();
      const destination=turns[i].offer;
      const expected=turns[i].rule??{toolName:'Bash',ruleContent:turns[i].command};
      assert.ok(state.rules.some(row=>row.source===destination&&row.rule===`${expected.toolName}(${expected.ruleContent})`),`grant step ${i}`);
    }
    if(turns[i].remove){
      assert.equal(existsSync(join(work,i===7?'revoked-session-trigger.txt':'revoked-local-trigger.txt')),true);
      const {state}=await q.listPermissionRules();
      assert.ok(!state.rules.some(row=>row.source===turns[i].remove&&row.rule===`Bash(${turns[i].removeCommand})`));
      assert.ok(state.rules.some(row=>row.source==='localSettings'&&row.rule==='Bash(touch local.txt)'));
    }
  }
  await reading;
  assert.equal(existsSync(join(work,'rejected.txt')),false);
  assert.deepEqual(JSON.parse(readFileSync(settings,'utf8')),{...original,
    permissions:{...original.permissions,allow:files?['Read(/note \\[1\\].txt)','Edit(/write \\[2\\].txt)']:
      ['Bash(touch local.txt)','Bash(touch missing-directory/local.txt)']}});
  if(!files)rmSync(join(work,'local.txt'));
  current=turns.length-2;
  const restarted=query({prompt:'Run the persisted fixture command again.',options});
  for await(const message of restarted){
    if(message.type==='result')assert.equal(message.result,'GRANT_FIXTURE_OK');
  }
  if(!files){
    assert.equal(existsSync(join(work,'local.txt')),true);
  }
  current=turns.length-1;
  const later=query({prompt:'Try the previous session fixture command.',options});
  for await(const message of later){
    if(message.type==='result')assert.equal(message.result,'GRANT_FIXTURE_OK');
  }
  if(files){
    assert.equal(readFileSync(join(work,readPath),'utf8'),'fixture edited');
    assert.equal(readFileSync(join(work,writePath),'utf8'),'fixture write');
  }else assert.equal(existsSync(join(work,'revoked-local.txt')),false);
  assert.deepEqual(prompted,files?[0,2,3,4,5,7]:[0,2,4,5,6,7,8,9,10,12]);
  assert.deepEqual(acceptedOffers,prompted);
  console.log(JSON.stringify({turns:turns.length,prompted,passed:true}));
}catch(error){
  console.error(error);
  process.exitCode=1;
}finally{
  clearTimeout(timer);
  for(const prompt of prompts)prompt.resolve();
  q?.close();
  await reading?.catch(()=>{});
  http.closeAllConnections();
  await new Promise(resolve=>http.close(resolve));
  rmSync(root,{recursive:true,force:true});
}
