import assert from 'node:assert/strict';
import {pathToFileURL} from 'node:url';
const {query}=await import(pathToFileURL(process.env.GOKIN_AGENT_SDK_REFERENCE+'/node_modules/@anthropic-ai/claude-agent-sdk/sdk.mjs').href);
const mode=process.argv[2]??'single';
const sdkVersion=JSON.parse(readFileSync(process.env.GOKIN_AGENT_SDK_REFERENCE+'/node_modules/@anthropic-ai/claude-agent-sdk/package.json','utf8')).version;
import {spawn} from 'node:child_process';
import {createServer} from 'node:http';
import {mkdtempSync,writeFileSync,mkdirSync,readFileSync,realpathSync,existsSync} from 'node:fs';
import {tmpdir} from 'node:os';
import {join} from 'node:path';
const root=realpathSync(mkdtempSync(join(tmpdir(),'gokin-agent-sdk-probe-')));
const work=join(root,'work');mkdirSync(work);
writeFileSync(join(work,'alpha.txt'),'SDK_ALPHA_CONTENT');writeFileSync(join(work,'beta.txt'),'SDK_BETA_CONTENT');
const cfg=join(root,'config.yaml');
writeFileSync(cfg,'api: {active_provider: glm, glm_key: fixture-local-key}\nmodel: {provider: glm, name: glm-5.3-flash, fallback_providers: []}\nengine: {mode: tools}\ncontext: {enable_auto_summary: false}\ndone_gate: {enabled: false}\nmemory: {enabled: false}\nsession_memory: {enabled: false}\nhooks: {enabled: false}\nmcp: {enabled: false}\npermission: {enabled: true, rules: {bash: ask}}\n',{mode:0o600});
if(mode==='permission-hard-deny')writeFileSync(cfg,readFileSync(cfg,'utf8').replace('bash: ask','bash: deny'),{mode:0o600});
let requests=0;let wireIDs=[];let signalStarted;const started=new Promise(r=>signalStarted=r);
const server=createServer((req,res)=>{let body='';req.on('data',b=>body+=b);req.on('end',()=>{requests++; if(receiptMode&&requests===2){const content=JSON.stringify(JSON.parse(body).messages);assert.ok(content.includes(cancelQueued?'Third fixture prompt':'Second fixture prompt'));if(cancelQueued)assert.ok(!content.includes('Second fixture prompt'));} if(!String(req.headers['x-api-key']??req.headers.authorization).includes('fixture-local-key')) {res.writeHead(403);res.end('{}');return;} if(mode==='error') {res.writeHead(401,{'Content-Type':'application/json'});res.end(JSON.stringify({error:{type:'authentication_error',message:'fixture denied'}}));return;} if(mode.startsWith('interrupt')&&requests===1) {signalStarted();return;} const text='SDK_REFERENCE_OK';res.writeHead(200,{'Content-Type':'text/event-stream'});const emit=(event,data)=>res.write(`event: ${event}\ndata: ${JSON.stringify(data)}\n\n`);emit('message_start',{type:'message_start',message:{id:'fixture-msg',type:'message',role:'assistant',model:'glm-5.3-flash',content:[],usage:{input_tokens:12,output_tokens:0}}});if((mode.startsWith('tools')||mode.startsWith('permission'))&&requests===1) {
 const request=JSON.parse(body);if(mode!=='permission-hard-deny')assert.ok(request.tools.some(t=>t.name===(mode.startsWith('permission')?'bash':'read')));
 for(const [index,[id,file]] of (mode.startsWith('permission')?[['permission-write','approved.txt']]:[['tool-alpha','alpha.txt'],['tool-beta','beta.txt'],['tool-missing','missing.txt']]).entries()) {
  emit('content_block_start',{type:'content_block_start',index,content_block:{type:'tool_use',id:mode==='tools-no-id'?'':id,name:mode.startsWith('permission')?'bash':'read',input:{}}});
  emit('content_block_delta',{type:'content_block_delta',index,delta:{type:'input_json_delta',partial_json:JSON.stringify(mode.startsWith('permission')?{command:"printf '%s' 'SDK_WRITE_APPROVED' > approved.txt"}:{file_path:join(work,file)})}});
  emit('content_block_stop',{type:'content_block_stop',index});
 }
 emit('message_delta',{type:'message_delta',delta:{stop_reason:'tool_use',stop_sequence:null},usage:{output_tokens:10}});emit('message_stop',{type:'message_stop'});res.end();return;
 }
 if(mode.startsWith('tools')&&requests===2) {
  const request=JSON.parse(body);const blocks=request.messages.flatMap(m=>Array.isArray(m.content)?m.content:[]).filter(b=>b.type==='tool_result');wireIDs=blocks.map(b=>b.tool_use_id);if(mode==='tools-no-id'){assert.equal(new Set(wireIDs).size,3);assert.ok(wireIDs.every(id=>typeof id==='string'&&id.length>0));}else{assert.deepEqual(new Set(wireIDs),new Set(['tool-alpha','tool-beta','tool-missing']));}
 }
emit('content_block_start',{type:'content_block_start',index:0,content_block:{type:'text',text:''}});emit('content_block_delta',{type:'content_block_delta',index:0,delta:{type:'text_delta',text}});emit('content_block_stop',{type:'content_block_stop',index:0});emit('message_delta',{type:'message_delta',delta:{stop_reason:'end_turn',stop_sequence:null},usage:{output_tokens:4}});emit('message_stop',{type:'message_stop'});res.end();});});
await new Promise(r=>server.listen(0,'127.0.0.1',r));
const abortController=new AbortController();const timer=setTimeout(()=>abortController.abort(),30000);
let q;let permissionCalls=0;let callbackAborted=false;const messages=[];let releaseNext;
const next=new Promise(r=>releaseNext=r);
const receiptMode=mode==='interrupt-queued'||mode==='interrupt-cancel-queued';
const cancelQueued=mode==='interrupt-cancel-queued';
const pendingID='4d465b70-e31c-4d2a-bb26-8afda6e6bf54';
let pendingSent, releaseFinal;
const sent=new Promise(resolve=>{pendingSent=resolve;});
const final=new Promise(resolve=>{releaseFinal=resolve;});
async function* prompts(){
 yield {type:'user',message:{role:'user',content:'First fixture prompt'}};
 await (receiptMode?started:next);
 yield {type:'user',...(receiptMode?{uuid:pendingID}:{}),message:{role:'user',content:'Second fixture prompt'}};
 if(receiptMode){
  pendingSent();
  await final;
  if(cancelQueued)yield {type:'user',message:{role:'user',content:'Third fixture prompt'}};
 }
}
const env=Object.fromEntries(Object.entries(process.env).filter(([k])=>!/(KEY|TOKEN|SECRET|PASSWORD|CREDENTIAL|AUTHORIZATION|CLAUDECODE)/i.test(k)));
try {
 q=query({prompt:(mode==='multiple'||mode.startsWith('interrupt'))?prompts():mode.startsWith('permission')?'Create approved.txt with SDK_WRITE_APPROVED.':'Return the fixed fixture response.',options:{cwd:work,pathToClaudeCodeExecutable:process.env.GOKIN_REFERENCE_BINARY,abortController,env:{...env,HOME:root,XDG_CONFIG_HOME:join(root,'config'),XDG_DATA_HOME:join(root,'data'),CLAUDE_CONFIG_DIR:join(root,'claude')},extraArgs:{config:cfg,'base-url':`http://127.0.0.1:${server.address().port}`,'bare':null,'no-session-persistence':null,'tools':mode.startsWith('permission')?'bash':mode.startsWith('tools')?'read':'',...((mode.startsWith('tools')||mode.startsWith('permission'))?{'deferred-schemas=false':null,...(mode.startsWith('permission')?{'no-self-review':null}:{})}:{}),...(mode==='permission-dont-ask'?{'permission-mode':'dontAsk'}:mode.startsWith('tools')?{'permission-mode':'bypassPermissions'}:{})},includePartialMessages:mode==='tools-partial',...(mode.startsWith('permission')?{canUseTool:async(name,input,options)=>{assert.equal(name,'Bash');assert.equal(options.toolUseID,'permission-write');permissionCalls++;if(mode==='permission-cancel'){signalStarted();await new Promise(r=>{if(options.signal.aborted){callbackAborted=true;r();}else options.signal.addEventListener('abort',()=>{callbackAborted=true;r();},{once:true});});return {behavior:'allow',updatedInput:input};}return mode==='permission-changed'?{behavior:'allow',updatedInput:{command:'printf changed > changed.txt'}}:(mode==='permission-allow'||mode==='permission-hard-deny'||mode==='permission-dont-ask')?{behavior:'allow',updatedInput:input}:{behavior:'deny',message:'fixture host refusal',interrupt:mode==='permission-deny-interrupt'};}}:{}),stderr:s=>process.stderr.write(s)}});
 let interrupt;
 if(mode==='interrupt'||mode==='permission-cancel') interrupt=started.then(()=>q.interrupt());
 if(receiptMode)interrupt=sent.then(()=>q.interrupt({cancelQueued})).finally(releaseFinal);
 let error;
 try {
  for await(const message of q) {
   messages.push(message);
   if(message.type==='result') releaseNext();
  }
 }catch(e){error=e;}
 const receipt=await interrupt;
 if(receiptMode)assert.deepEqual(receipt,cancelQueued?{still_queued:[],cancelled:[pendingID]}:{still_queued:[pendingID]});
 const results=messages.filter(m=>m.type==='result');
 if(mode==='permission-cancel'||mode==='permission-deny-interrupt'){if(error)assert.match(String(error),/Claude Code returned an error result:/);assert.equal(results.length,1);assert.equal(results[0].is_error,true,JSON.stringify({requests,result:results[0]}));assert.equal(requests,1);}
 else if(mode==='error'){
  assert.ok(error);assert.match(String(error),/Claude Code returned an error result:.*status 401.*fixture denied/);
  assert.equal(requests,1);assert.equal(results.length,1);assert.equal(results[0].is_error,true);assert.ok(results[0].errors.some(e=>e.includes('fixture denied')));
 }else{
  if(error)throw error;
  const expected=mode==='multiple'||mode.startsWith('interrupt')?2:1;
  assert.equal(results.length,expected);assert.equal(requests,mode.startsWith('tools')||mode.startsWith('permission')?2:expected);
  assert.equal(results.at(-1).subtype,'success');assert.equal(results.at(-1).result,'SDK_REFERENCE_OK');
  assert.equal(new Set(results.map(m=>m.session_id)).size,1);
  const assistants=messages.filter(m=>m.type==='assistant');assert.ok(assistants.some(m=>m.message.content.some(b=>b.type==='text'&&b.text==='SDK_REFERENCE_OK')));
  if(mode.startsWith('interrupt'))assert.equal(results[0].is_error,true);
 }
 const inits=messages.filter(m=>m.type==='system'&&m.subtype==='init');assert.equal(inits.length,1);if(receiptMode)assert.ok(inits[0].capabilities.includes('interrupt_receipt_v1'));assert.deepEqual(inits[0].tools,mode.startsWith('permission')?['Bash']:mode.startsWith('tools')?['Read']:[]);
 if(mode.startsWith('tools')) {
  const calls=messages.filter(m=>m.type==='assistant').flatMap(m=>m.message.content).filter(b=>b.type==='tool_use');
  const results=messages.filter(m=>m.type==='user').flatMap(m=>m.message.content).filter(b=>b.type==='tool_result');
  assert.deepEqual(new Set(calls.map(c=>c.id)),new Set(wireIDs));assert.equal(calls.length,3);assert.ok(calls.every(c=>c.name==='Read'));
  assert.equal(results.length,3);const byID=Object.fromEntries(results.map(r=>[r.tool_use_id,r]));if(mode==='tools-no-id'){for(const call of calls){const alias=call.input.file_path.endsWith('alpha.txt')?'tool-alpha':call.input.file_path.endsWith('beta.txt')?'tool-beta':'tool-missing';byID[alias]=byID[call.id];}}
  assert.ok(String(byID['tool-alpha'].content).includes('SDK_ALPHA_CONTENT'),JSON.stringify(byID));assert.ok(String(byID['tool-beta'].content).includes('SDK_BETA_CONTENT'));assert.equal(byID['tool-missing'].is_error,true);
  if(mode==='tools-partial') {const stream=messages.filter(m=>m.type==='stream_event').map(m=>m.event);assert.ok(stream.some(e=>e.type==='content_block_start'&&e.content_block.type==='tool_use'));assert.ok(stream.some(e=>e.type==='content_block_delta'&&e.delta.type==='text_delta'));}
 }
 if(mode.startsWith('permission')) {
  assert.equal(permissionCalls,mode==='permission-hard-deny'||mode==='permission-dont-ask'?0:1);if(mode==='permission-hard-deny'){assert.equal(results[0].gokin.incomplete,true);assert.ok(results[0].permission_denials.some(d=>d.tool_use_id==='permission-write'));}if(mode==='permission-cancel')assert.equal(callbackAborted,true);
  if(mode==='permission-allow')assert.equal(readFileSync(join(work,'approved.txt'),'utf8'),'SDK_WRITE_APPROVED');
  else if(mode==='permission-changed'){assert.equal(existsSync(join(work,'approved.txt')),false);assert.equal(readFileSync(join(work,'changed.txt'),'utf8'),'changed');}
  else {assert.equal(existsSync(join(work,'approved.txt')),false);assert.equal(existsSync(join(work,'changed.txt')),false);}
 }
 const init=await q.initializationResult();assert.ok(Array.isArray(init.commands));
 console.log(JSON.stringify({mode,requests,results:results.length,sdk:sdkVersion,terminalError:error?String(error):null,passed:true}));
} catch(e){console.error(e);process.exitCode=1;} finally {clearTimeout(timer);q?.close();server.closeAllConnections();await new Promise(r=>server.close(r));}
