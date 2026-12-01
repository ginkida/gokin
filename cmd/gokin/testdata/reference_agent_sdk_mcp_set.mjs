import assert from 'node:assert/strict';
import {createServer} from 'node:http';
import {mkdtempSync,mkdirSync,writeFileSync,readFileSync,realpathSync,existsSync} from 'node:fs';
import {tmpdir} from 'node:os';
import {join} from 'node:path';
import {pathToFileURL} from 'node:url';
import {fileURLToPath} from 'node:url';
const prefix=process.env.GOKIN_AGENT_SDK_REFERENCE;
const {query,tool,createSdkMcpServer}=await import(pathToFileURL(join(prefix,'node_modules/@anthropic-ai/claude-agent-sdk/sdk.mjs')).href);
const {z}=await import(pathToFileURL(join(prefix,'node_modules/zod/index.js')).href);
const sdk=JSON.parse(readFileSync(join(prefix,'node_modules/@anthropic-ai/claude-agent-sdk/package.json'),'utf8')).version;
const mode=process.argv[2]??'add';
const setExternal=mode.startsWith('external-set-');
const configuredOverride=mode==='external-set-configured';
const configuredAdmin=mode==='configured-control';
const externalStdio=['external-argv','external-set-stdio'].includes(mode);
const externalSSE=['external-sse','external-set-sse'].includes(mode);
const externalMode=setExternal||configuredAdmin||['external-argv','external-http','external-sse'].includes(mode);
assert.ok(externalMode||['add','remove','clear','retain','deny','ask','pending-deny','reconnect','disable','reenable','pending-reconnect','disable-running'].includes(mode));
const root=realpathSync(mkdtempSync(join(tmpdir(),'gokin-sdk-mcp-set-')));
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
permission: {enabled: true, rules: {mcp__fixture__echo: ${externalMode?'ask':'allow'}}}
`,{mode:0o600});
let calls=0,requests=0,permissions=0;
let toolStarted,releaseTool;
const started=new Promise(resolve=>toolStarted=resolve);
const toolReleased=new Promise(resolve=>releaseTool=resolve);
const server=createSdkMcpServer({name:'fixture',version:'1.0.0',tools:[tool('echo','Dynamic echo',{value:z.string()},async args=>{
  if(mode==='disable-running'){
    calls++;
    toolStarted();
    await toolReleased;
    return {content:[{type:'text',text:'LATE_FIXTURE_RESULT'}]};
  }
  calls++;assert.equal(args.value,'payload');writeFileSync(join(work,'effect.txt'),args.value);
  return {content:[{type:'text',text:'SET_ECHO_OK'}]};
})]});
const policy=permission_policy=>({...server,tools:[{name:'echo',permission_policy}]});
const pending=['pending-deny','pending-reconnect'].includes(mode);
const expectedCalls=externalMode||['add','clear','ask','reconnect','reenable'].includes(mode)?1:0;
const schemaDenied=['remove','deny','retain','disable'].includes(mode);
let sseStream;
const credential='fixture-mcp-header';
const replacementCredential='fixture-replacement-header';
let handshakes=0;
let credentialExpected=credential;
const externalRPC=(req,res)=>{
  assert.equal(req.headers['x-fixture-secret'],credentialExpected);
  if(req.method==='GET'&&req.url==='/fixture-events'){
    res.writeHead(200,{'Content-Type':'text/event-stream'});
    sseStream=res;
    res.write('event: endpoint\ndata: /fixture-post\n\n');
    return;
  }
  if(req.method!=='POST'){res.writeHead(405).end();return;}
  let body='';
  req.on('data',chunk=>body+=chunk);
  req.on('end',()=>{
    const rpc=JSON.parse(body);
    if(rpc.id===undefined){res.writeHead(202).end();return;}
    const reply={jsonrpc:'2.0',id:rpc.id};
    switch(rpc.method){
      case 'initialize':
        handshakes++;
        reply.result={protocolVersion:'2025-11-25',serverInfo:{name:'remote-fixture',version:'1'},capabilities:{tools:{}}};
        break;
      case 'tools/list':
        reply.result={tools:[{name:'echo',description:'Dynamic echo',inputSchema:{type:'object',properties:{value:{type:'string'}},required:['value']}}]};
        if(configuredOverride)reply.result.tools.push({name:'excluded',description:'Excluded fixture tool',inputSchema:{type:'object'}});
        break;
      case 'tools/call':
        calls++;
        writeFileSync(join(work,'effect.txt'),rpc.params.arguments.value);
        reply.result={content:[{type:'text',text:'SET_ECHO_OK'}]};
        break;
      default:
        reply.error={code:-32601,message:'Unsupported'};
    }
    if(req.url==='/fixture-post'){
      sseStream.write('event: message\ndata: '+JSON.stringify(reply)+'\n\n');
      res.writeHead(202).end();
    }else{
      res.writeHead(200,{'Content-Type':'application/json'}).end(JSON.stringify(reply));
    }
  });
};
const http=createServer((req,res)=>{
  if(req.url.startsWith('/fixture-')){externalRPC(req,res);return;}
  let body='';req.on('data',b=>body+=b);req.on('end',()=>{
    assert.ok(String(req.headers['x-api-key']??req.headers.authorization).includes('fixture-local-key'));
    requests++;const request=JSON.parse(body);
    res.writeHead(200,{'Content-Type':'text/event-stream'});
    const emit=(event,data)=>res.write(`event: ${event}\ndata: ${JSON.stringify(data)}\n\n`);
    emit('message_start',{type:'message_start',message:{id:'mcp-set-fixture',type:'message',role:'assistant',model:'glm-5.3-flash',content:[],usage:{input_tokens:8,output_tokens:0}}});
    if(requests===1){
      const declaration=request.tools.find(t=>t.name==='mcp__fixture__echo'||t.description?.includes('Dynamic echo'));
      if(configuredOverride)assert.ok(!request.tools.some(t=>t.description?.includes('Excluded fixture tool')));
      assert.equal(Boolean(declaration),!schemaDenied,'dynamic schema did not match the applied set');
      emit('content_block_start',{type:'content_block_start',index:0,content_block:{type:'tool_use',id:'set-call',name:declaration?.name??'mcp__fixture__echo',input:{}}});
      emit('content_block_delta',{type:'content_block_delta',index:0,delta:{type:'input_json_delta',partial_json:JSON.stringify({value:'payload'})}});
    }else{
      const results=request.messages.flatMap(m=>Array.isArray(m.content)?m.content:[]).filter(b=>b.type==='tool_result');
      assert.ok(results.some(r=>r.tool_use_id==='set-call'));
      if(mode==='disable-running'){
        assert.match(JSON.stringify(results.find(r=>r.tool_use_id==='set-call').content),/MCP call failed/);
        assert.ok(!body.includes('LATE_FIXTURE_RESULT'));
      }
      if(expectedCalls)assert.ok(body.includes('SET_ECHO_OK'));
      emit('content_block_start',{type:'content_block_start',index:0,content_block:{type:'text',text:''}});
      emit('content_block_delta',{type:'content_block_delta',index:0,delta:{type:'text_delta',text:'SDK_SET_OK'}});
    }
    emit('content_block_stop',{type:'content_block_stop',index:0});
    emit('message_delta',{type:'message_delta',delta:{stop_reason:requests===1?'tool_use':'end_turn',stop_sequence:null},usage:{output_tokens:4}});
    emit('message_stop',{type:'message_stop'});res.end();
  });
});
await new Promise(r=>http.listen(0,'127.0.0.1',r));
const address=`http://127.0.0.1:${http.address().port}`;
if(configuredOverride||configuredAdmin){
  const native={name:'fixture',transport:'http',url:address+'/fixture-http',headers:{'X-Fixture-Secret':credential},
    auto_connect:true,allowed_tools:['echo'],permission_level:'high'};
  writeFileSync(config,readFileSync(config,'utf8').replace('mcp: {enabled: false}',`mcp: ${JSON.stringify({enabled:true,servers:[native]})}`));
}
const external=externalStdio?{command:process.execPath,
  args:[fileURLToPath(new URL('./reference_sdk_stdio_server.mjs',import.meta.url))],
  env:{SDK_FIXTURE_VALUE:'literal-${SDK_FIXTURE_OTHER}',SDK_FIXTURE_OTHER:'explicit'}}
  :{type:externalSSE?'sse':'http',url:address+(externalSSE?'/fixture-events':'/fixture-http'),
    headers:{'X-Fixture-Secret':configuredOverride?replacementCredential:credential}};
let releasePrompt,finishInput,permissionStarted,releasePermission,resultReady;
const promptAllowed=new Promise(r=>releasePrompt=r),inputDone=new Promise(r=>finishInput=r);
const permissionWaiting=new Promise(r=>permissionStarted=r),permissionAllowed=new Promise(r=>releasePermission=r);
const resultReceived=new Promise(r=>resultReady=r);
async function* prompts(){await promptAllowed;yield {type:'user',message:{role:'user',content:'Use fixture echo with value payload.'}};await inputDone;}
const abortController=new AbortController();const timer=setTimeout(()=>abortController.abort(),30000);
const env=Object.fromEntries(Object.entries(process.env).filter(([k])=>!/(KEY|TOKEN|SECRET|PASSWORD|CREDENTIAL|AUTHORIZATION|CLAUDECODE)/i.test(k)));
let q,reading,readError;const messages=[];
try{
  q=query({prompt:prompts(),options:{cwd:work,pathToClaudeCodeExecutable:process.env.GOKIN_REFERENCE_BINARY,abortController,
    env:{...env,HOME:root,XDG_CONFIG_HOME:join(root,'config'),XDG_DATA_HOME:join(root,'data'),CLAUDE_CONFIG_DIR:join(root,'claude')},
    mcpServers:setExternal||configuredAdmin?{}:externalMode?{fixture:external,...(mode==='external-http'?{invalid:{type:'http',url:'file:///not-an-http-endpoint'}}:{})}
      :mode==='add'?{}:{fixture:['clear','retain','ask'].includes(mode)?policy('always_deny'):pending?policy('always_ask'):server},
    ...(externalMode?{mcpServersDelivery:mode==='external-argv'?'argv':'initialize'}:{}),
    canUseTool:async(name,input,options)=>{
      assert.equal(name,'mcp__fixture__echo');assert.equal(options.toolUseID,'set-call');
      assert.deepEqual(options.mcpServer,configuredAdmin?undefined:{name:'fixture',source:externalMode?'dynamic':'sdk'});
      permissions++;assert.ok(mode==='ask'||pending||externalMode);
      if(pending){permissionStarted();await permissionAllowed;}
      return {behavior:'allow',updatedInput:input};
    },
    extraArgs:{config,'base-url':`http://127.0.0.1:${http.address().port}`,'no-session-persistence':null,'no-self-review':null,'deferred-schemas=false':null},
    stderr:s=>process.stderr.write(s),
  }});
  reading=(async()=>{try{for await(const message of q){messages.push(message);if(message.type==='result'){finishInput();resultReady(message);}}}catch(error){readError=error;resultReady(undefined);}})();
  const initialized=await q.initializationResult();
  if(externalMode&&!setExternal&&!externalStdio&&!configuredAdmin)assert.equal(initialized.mcp_servers_applied,true);
  if(mode==='external-http')assert.ok(initialized.mcp_errors.invalid);
  const changes=await q.setMcpServers(externalMode||mode==='remove'?{}:{fixture:mode==='deny'?policy('always_deny'):mode==='ask'||pending?policy('always_ask'):mode==='clear'?{...server,tools:[]}:server});
  assert.deepEqual(changes.added,mode==='add'?['fixture']:[]);assert.deepEqual(changes.removed,mode==='remove'?['fixture']:[]);assert.deepEqual(changes.errors,{});
  if(setExternal){
    if(configuredOverride){
      const original=await q.mcpServerStatus();
      assert.equal(original[0]?.status,'connected');
      assert.equal(original[0].source,undefined);
      assert.equal(handshakes,1);
      credentialExpected=replacementCredential;
    }
    const initial=await q.setMcpServers({fixture:external,invalid:{type:'http',url:'file:///nowhere'}});
    assert.deepEqual(initial.added,['fixture']);
    assert.ok(initial.errors.invalid);
    const identical=await q.setMcpServers({fixture:external});
    assert.deepEqual(identical,{added:[],removed:[],errors:{}});
    if(mode==='external-set-http'){
      assert.equal(handshakes,1);
      const malformed=await q.setMcpServers({fixture:{...external,url:'file:///nowhere'}});
      assert.ok(malformed.errors.fixture);
      assert.deepEqual(malformed.removed,[]);
      assert.equal((await q.mcpServerStatus())[0].status,'connected');
      credentialExpected=replacementCredential;
      const changed=await q.setMcpServers({fixture:{...external,headers:{'X-Fixture-Secret':replacementCredential}}});
      assert.deepEqual(changed,{added:['fixture'],removed:[],errors:{}});
      assert.equal(handshakes,2);
    }else{
      assert.deepEqual(await q.setMcpServers({}),{added:[],removed:['fixture'],errors:{}});
      assert.deepEqual(await q.mcpServerStatus(),[]);
      assert.deepEqual(await q.setMcpServers({fixture:external}),{added:['fixture'],removed:[],errors:{}});
    }
  }
  if(mode==='reconnect')await q.reconnectMcpServer('fixture');
  if(configuredAdmin){
    assert.equal(handshakes,1);
    await q.toggleMcpServer('fixture',false);
    await q.toggleMcpServer('fixture',false);
    const [disabled]=await q.mcpServerStatus();
    assert.equal(disabled.status,'disabled');
    assert.equal(disabled.tools,undefined);
    await assert.rejects(q.reconnectMcpServer('fixture'),/disabled/);
    assert.equal(handshakes,1);
    await q.toggleMcpServer('fixture',true);
    await q.toggleMcpServer('fixture',true);
    assert.equal(handshakes,2);
    await q.reconnectMcpServer('fixture');
    assert.equal(handshakes,3);
  }
  if(['disable','reenable'].includes(mode)){
    await q.toggleMcpServer('fixture',false);
    await q.toggleMcpServer('fixture',false);
    const [disabled]=await q.mcpServerStatus();
    assert.equal(disabled.status,'disabled');assert.equal(disabled.tools,undefined);
    await assert.rejects(q.reconnectMcpServer('fixture'),/disabled/);
    assert.deepEqual((await q.setMcpServers({fixture:server})).errors,{});
    assert.equal((await q.mcpServerStatus())[0].status,'disabled');
    if(mode==='reenable')await q.toggleMcpServer('fixture',true);
  }
  const statuses=await q.mcpServerStatus();
  if(mode==='remove')assert.deepEqual(statuses,[]);
  else{assert.equal(statuses.length,1);assert.equal(statuses[0].source,configuredAdmin?undefined:externalMode?'dynamic':'sdk');assert.equal(statuses[0].status,mode==='disable'?'disabled':'connected');}
  if(configuredOverride)assert.deepEqual(statuses[0].tools.map(tool=>tool.name),['echo']);
  assert.ok(!JSON.stringify(statuses).includes(credential));
  assert.ok(!JSON.stringify(statuses).includes(replacementCredential));
  releasePrompt();
  if(mode==='disable-running'){
    await started;
    await q.toggleMcpServer('fixture',false);
    assert.equal((await q.mcpServerStatus())[0].status,'disabled');
  }
  if(pending){
    await permissionWaiting;
    if(mode==='pending-reconnect')await q.reconnectMcpServer('fixture');
    else assert.deepEqual((await q.setMcpServers({fixture:policy('always_deny')})).errors,{});
    releasePermission();
  }
  const result=await resultReceived;
  releaseTool();
  await reading;
  assert.ok(result, String(readError));assert.equal(result.result,'SDK_SET_OK');assert.equal(requests,2);assert.equal(calls,externalStdio?0:mode==='disable-running'?1:expectedCalls);
  if(result.is_error)assert.match(String(readError),/Claude Code returned an error result:/);
  else assert.equal(readError,undefined);
  if(mode==='disable-running'){
    const returned=messages.filter(m=>m.type==='user').flatMap(m=>m.message.content)
      .find(block=>block.type==='tool_result'&&block.tool_use_id==='set-call');
    assert.equal(returned?.is_error,true);
    assert.match(JSON.stringify(returned.content),/MCP call failed/);
  }
  assert.equal(permissions,mode==='ask'||pending||externalMode?1:0);
  assert.equal(existsSync(join(work,'effect.txt')),expectedCalls===1);
  if(expectedCalls)assert.equal(readFileSync(join(work,'effect.txt'),'utf8'),'payload');
  if(['deny','retain'].includes(mode)||pending){assert.equal(result.gokin.incomplete,true);assert.ok(result.permission_denials.some(d=>d.tool_use_id==='set-call'));}
  const init=messages.find(m=>m.type==='system'&&m.subtype==='init');
  assert.equal(init.mcp_servers.length,mode==='remove'?0:1);
  console.log(JSON.stringify({mode,sdk,calls,requests,permissions,passed:true}));
}catch(error){console.error(error);process.exitCode=1;}
finally{clearTimeout(timer);finishInput();releasePrompt();releasePermission();releaseTool();q?.close();await reading;http.closeAllConnections();await new Promise(r=>http.close(r));}
