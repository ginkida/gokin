import assert from 'node:assert/strict';
import {createServer} from 'node:http';
import {mkdtempSync,mkdirSync,writeFileSync,readFileSync,realpathSync,existsSync} from 'node:fs';
import {tmpdir} from 'node:os';
import {join} from 'node:path';
import {pathToFileURL} from 'node:url';
const prefix=process.env.GOKIN_AGENT_SDK_REFERENCE;
const {query,tool,createSdkMcpServer}=await import(pathToFileURL(join(prefix,'node_modules/@anthropic-ai/claude-agent-sdk/sdk.mjs')).href);
const {z}=await import(pathToFileURL(join(prefix,'node_modules/zod/index.js')).href);
const sdk=JSON.parse(readFileSync(join(prefix,'node_modules/@anthropic-ai/claude-agent-sdk/package.json'),'utf8')).version;
const mode=process.argv[2]??'allow';
const name=mode==='hyphen'?'fixture-host':mode==='namespace'?'fixture_with_under':'fixture';
const canonical=`mcp__${name}__echo`;
const policyMode=mode.startsWith('policy-');
const listPolicy=['policy-deny','policy-ask','policy-allow-native-ask'].includes(mode);
const policyDenied=mode==='policy-deny'||mode==='policy-deny-bypass'||mode==='policy-ask-dont-ask';
const policyNeedsUI=policyMode&&!policyDenied;
const succeeds=['allow','hyphen','namespace','ask-allow','status'].includes(mode)||policyMode&&!policyDenied&&mode!=='policy-ask-deny';
const root=realpathSync(mkdtempSync(join(tmpdir(),'gokin-sdk-mcp-')));
const work=join(root,'work');mkdirSync(work,{mode:0o700});
const config=join(root,'config.yaml');
writeFileSync(config,`api: {active_provider: glm, glm_key: fixture-local-key}
model: {provider: glm, name: glm-5.3-flash, fallback_providers: []}
engine: {mode: tools}
context: {enable_auto_summary: false}
done_gate: {enabled: false}
memory: {enabled: false}
session_memory: {enabled: false}
hooks: {enabled: false}
mcp: {enabled: false}
permission: {enabled: true, rules: {${canonical}: ${mode==='deny'?'deny':mode.startsWith('ask-')||mode==='policy-allow-native-ask'?'ask':'allow'}}}
`,{mode:0o600});
let calls=0,requests=0,permissions=0,aborted=false;
let signalStarted;const started=new Promise(r=>signalStarted=r);
let releaseModel;const modelAllowed=new Promise(r=>releaseModel=r);
const sdkServer=createSdkMcpServer({name,version:'1.0.0',tools:[tool('echo','Echo the fixture value',{value:z.string()},async(args,extra)=>{
  calls++;assert.equal(args.value,mode==='policy-updated'?'changed':'payload');
  if(mode==='cancel'||mode==='timeout'){
    signalStarted();await new Promise(r=>{if(extra.signal.aborted){aborted=true;r();}else extra.signal.addEventListener('abort',()=>{aborted=true;r();},{once:true});});
    return {content:[{type:'text',text:'canceled'}],isError:true};
  }
  if(mode==='error')return {content:[{type:'text',text:'MCP_FIXTURE_FAILURE'}],isError:true};
  writeFileSync(join(work,'mcp-effect.txt'),args.value);
  return {content:[{type:'text',text:'MCP_ECHO_'+args.value}]};
})]});
const http=createServer((req,res)=>{
  let body='';req.on('data',b=>body+=b);req.on('end',async()=>{
    if(mode==='status'||listPolicy)await modelAllowed;
    assert.ok(String(req.headers['x-api-key']??req.headers.authorization).includes('fixture-local-key'));
    requests++;const request=JSON.parse(body);
    res.writeHead(200,{'Content-Type':'text/event-stream'});
    const emit=(event,data)=>res.write(`event: ${event}\ndata: ${JSON.stringify(data)}\n\n`);
    emit('message_start',{type:'message_start',message:{id:'mcp-fixture',type:'message',role:'assistant',model:'glm-5.3-flash',content:[],usage:{input_tokens:12,output_tokens:0}}});
    if(requests===1){
      const declared=request.tools.find(t=>t.name===canonical||t.description?.includes('Echo the fixture value'));
      if(!['deny','capability-deny'].includes(mode)&&!policyDenied)assert.ok(declared,JSON.stringify(request.tools.map(t=>t.name)));
      else assert.equal(declared,undefined,'denied late tool remained in model schemas');
      emit('content_block_start',{type:'content_block_start',index:0,content_block:{type:'tool_use',id:'sdk-mcp-call',name:declared?.name??canonical,input:{}}});
      emit('content_block_delta',{type:'content_block_delta',index:0,delta:{type:'input_json_delta',partial_json:JSON.stringify({value:'payload'})}});
      emit('content_block_stop',{type:'content_block_stop',index:0});
    }else{
      const results=request.messages.flatMap(m=>Array.isArray(m.content)?m.content:[]).filter(b=>b.type==='tool_result');
      assert.ok(results.some(r=>r.tool_use_id==='sdk-mcp-call'));
      if(succeeds)assert.ok(body.includes(mode==='policy-updated'?'MCP_ECHO_changed':'MCP_ECHO_payload'));
      if(mode==='error')assert.ok(body.includes('MCP_FIXTURE_FAILURE'));
      emit('content_block_start',{type:'content_block_start',index:0,content_block:{type:'text',text:''}});
      emit('content_block_delta',{type:'content_block_delta',index:0,delta:{type:'text_delta',text:'SDK_MCP_OK'}});
      emit('content_block_stop',{type:'content_block_stop',index:0});
    }
    emit('message_delta',{type:'message_delta',delta:{stop_reason:requests===1?'tool_use':'end_turn',stop_sequence:null},usage:{output_tokens:4}});
    emit('message_stop',{type:'message_stop'});res.end();
  });
});
await new Promise(r=>http.listen(0,'127.0.0.1',r));
const abortController=new AbortController();const timer=setTimeout(()=>abortController.abort(),30000);
const env=Object.fromEntries(Object.entries(process.env).filter(([k])=>!/(KEY|TOKEN|SECRET|PASSWORD|CREDENTIAL|AUTHORIZATION|CLAUDECODE)/i.test(k)));
let q;
try{
  q=query({prompt:'Call the fixture echo tool with value payload.',options:{cwd:work,pathToClaudeCodeExecutable:process.env.GOKIN_REFERENCE_BINARY,abortController,
    env:{...env,HOME:root,XDG_CONFIG_HOME:join(root,'config'),XDG_DATA_HOME:join(root,'data'),CLAUDE_CONFIG_DIR:join(root,'claude')},
    mcpServers:{[name]:mode==='unsupported-setting'?{...sdkServer,disableAutoBackground:true}:mode==='timeout'?{...sdkServer,timeout:1000}:policyMode?{...sdkServer,tools:[{name:'echo',permission_policy:mode.startsWith('policy-deny')?'always_deny':mode==='policy-unknown'?'unrecognized':mode==='policy-allow-native-ask'?'always_allow':'always_ask'}]}:sdkServer},
    extraArgs:{config,'base-url':`http://127.0.0.1:${http.address().port}`,'no-session-persistence':null,'no-self-review':null,'deferred-schemas=false':null,...(mode==='bare'?{bare:null}:{}),...(mode==='capability-deny'?{'disallowed-tools':canonical}:{}),...(mode.endsWith('-bypass')?{'permission-mode':'bypassPermissions'}:mode==='policy-ask-dont-ask'?{'permission-mode':'dontAsk'}:{})},
    ...(mode.startsWith('ask-')||policyMode?{canUseTool:async(toolName,input,options)=>{assert.equal(toolName,canonical);assert.equal(input.value,'payload');assert.equal(options.toolUseID,'sdk-mcp-call');assert.deepEqual(options.mcpServer,{name,source:'sdk'});permissions++;return {behavior:mode==='ask-deny'||mode==='policy-ask-deny'?'deny':'allow',updatedInput:mode==='policy-updated'?{value:'changed'}:input,message:'fixture deny'};}}:{}),
    stderr:s=>process.stderr.write(s),
  }});
  if(listPolicy){
    await q.initializationResult();
    const rows=(await q.listPermissionRules()).state.rules.filter(rule=>rule.source==='mcpServerPolicy');
    const expected=mode==='policy-allow-native-ask'?[]:[{behavior:mode==='policy-deny'?'deny':'ask',
      source:'mcpServerPolicy',rule:canonical,editability:'readonly',
      description:{prefix:'Any use of the ',emphasis:canonical,suffix:' tool'}}];
    assert.deepEqual(rows,expected);
    releaseModel();
  }
  if(mode==='status'){
    await q.initializationResult();
    const statuses=await q.mcpServerStatus();
    assert.equal(statuses.length,1);const status=statuses[0];
    assert.equal(status.name,name);assert.equal(status.status,'connected');assert.equal(status.source,'sdk');
    assert.deepEqual(status.serverInfo,{name,version:'1.0.0'});
    assert.equal(status.tools.length,1);assert.equal(status.tools[0].name,'echo');assert.equal(status.tools[0].description,'Echo the fixture value');
    assert.equal(status.config,undefined);assert.equal(status.error,undefined);
    const footprint=await q.getContextUsage({detail:'summary'});
    const usage=footprint.mcpTools.find(tool=>tool.name===canonical);
    assert.equal(usage?.serverName,name);assert.equal(usage.isLoaded,true);assert.ok(usage.tokens>0);
    assert.equal(footprint.categories.find(row=>row.id==='mcp_tools').tokens,usage.tokens);
    releaseModel();
  }
  const interrupt=mode==='cancel'?started.then(()=>q.interrupt()):undefined;
  const messages=[];let error;
  try{for await(const message of q)messages.push(message);}catch(e){error=e;}
  if(calls>0)await interrupt;
  if(['unsupported-setting','bare'].includes(mode)){
    assert.ok(error,'unsupported startup must fail');assert.equal(requests,0);assert.equal(calls,0);assert.equal(existsSync(join(work,'mcp-effect.txt')),false);
  }else{
  const result=messages.filter(m=>m.type==='result').at(-1);
  if(mode==='cancel'){assert.equal(result?.is_error,true,JSON.stringify({requests,result,error:String(error)}));assert.equal(aborted,true);assert.equal(requests,1);}
  else{if(error)throw error;assert.equal(requests,2);assert.equal(result?.result,'SDK_MCP_OK');}
  assert.equal(calls,['deny','ask-deny','capability-deny','policy-ask-deny'].includes(mode)||policyDenied?0:1);
  assert.equal(permissions,mode.startsWith('ask-')||policyNeedsUI?1:0);
  if(succeeds)assert.equal(readFileSync(join(work,'mcp-effect.txt'),'utf8'),mode==='policy-updated'?'changed':'payload');
  else assert.equal(existsSync(join(work,'mcp-effect.txt')),false);
  const init=messages.find(m=>m.type==='system'&&m.subtype==='init');
  assert.ok(init.mcp_servers.some(s=>s.name===name&&s.status==='connected'),JSON.stringify(init));
  const initialized=await q.initializationResult();
  assert.equal(initialized.mcp_errors,undefined,JSON.stringify(initialized));
  assert.ok(!initialized.sdk_mcp_manifests_parked||Object.values(initialized.sdk_mcp_manifests_parked).every(s=>s==='not_honoured'));
  const callsOnWire=messages.filter(m=>m.type==='assistant').flatMap(m=>m.message.content).filter(b=>b.type==='tool_use');
  assert.ok(callsOnWire.some(c=>c.id==='sdk-mcp-call'&&c.name===canonical));
  if(mode==='timeout')assert.equal(aborted,true);
  if(['error','timeout'].includes(mode))assert.ok(messages.filter(m=>m.type==='user').flatMap(m=>m.message.content).some(r=>r.type==='tool_result'&&r.tool_use_id==='sdk-mcp-call'&&r.is_error===true));
  if(['deny','ask-deny','capability-deny','policy-ask-deny'].includes(mode)||policyDenied){assert.equal(result.gokin.incomplete,true);assert.ok(result.permission_denials.some(d=>d.tool_use_id==='sdk-mcp-call'));}
  }
  console.log(JSON.stringify({mode,sdk,calls,requests,permissions,passed:true}));
}catch(e){console.error(e);process.exitCode=1;}
finally{clearTimeout(timer);q?.close();http.closeAllConnections();await new Promise(r=>http.close(r));}
