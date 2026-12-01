import assert from 'node:assert/strict';
import {createServer} from 'node:http';
import {existsSync, mkdtempSync, mkdirSync, readFileSync, realpathSync, writeFileSync} from 'node:fs';
import {tmpdir} from 'node:os';
import {join} from 'node:path';
import {pathToFileURL} from 'node:url';

const prefix = process.env.GOKIN_AGENT_SDK_REFERENCE;
const {query} = await import(pathToFileURL(join(prefix, 'node_modules/@anthropic-ai/claude-agent-sdk/sdk.mjs')).href);
const mode = process.argv[2];
const root = realpathSync(mkdtempSync(join(tmpdir(), 'gokin-sdk-mode-')));
const work = join(root, 'work');
mkdirSync(work);
const effect = join(work, 'approved.txt');
const config = join(root, 'config.yaml');
writeFileSync(config, `api: {active_provider: glm, glm_key: fixture-local-key}
model: {provider: glm, name: glm-5.3-flash, fallback_providers: []}
engine: {mode: tools}
context: {enable_auto_summary: false}
done_gate: {enabled: false}
memory: {enabled: false}
session_memory: {enabled: false}
hooks: {enabled: false}
mcp: {enabled: false}
permission: {enabled: true, rules: {write: ask}}
`, {mode:0o600});

let requests = 0;
const server = createServer((req, res) => {
  let body = '';
  req.on('data', chunk => body += chunk);
  req.on('end', () => {
    assert.ok(String(req.headers['x-api-key'] ?? req.headers.authorization).includes('fixture-local-key'));
    requests++;
    const request = JSON.parse(body);
    const declaration = (request.tools ?? []).find(tool => tool.name === 'write');
    if (requests === 1) {
      assert.equal(Boolean(declaration), mode!=='dontAsk');
    } else {
      assert.ok(request.messages.flatMap(message => Array.isArray(message.content) ? message.content : [])
        .some(block => block.type === 'tool_result' && block.tool_use_id === 'mode-write'));
    }
    res.writeHead(200, {'Content-Type':'text/event-stream'});
    const emit = (event, data) => res.write(`event: ${event}\ndata: ${JSON.stringify(data)}\n\n`);
    emit('message_start', {type:'message_start', message:{id:`mode-${requests}`,type:'message',role:'assistant',model:'glm-5.3-flash',content:[],usage:{input_tokens:8,output_tokens:0}}});
    if (requests === 1) {
      emit('content_block_start', {type:'content_block_start',index:0,content_block:{type:'tool_use',id:'mode-write',name:'write',input:{}}});
      emit('content_block_delta', {type:'content_block_delta',index:0,delta:{type:'input_json_delta',
        partial_json:JSON.stringify({file_path:effect, content:'SDK_MODE_OK'})}});
    } else {
      emit('content_block_start', {type:'content_block_start',index:0,content_block:{type:'text',text:''}});
      emit('content_block_delta', {type:'content_block_delta',index:0,delta:{type:'text_delta',text:'SDK_MODE_RESULT'}});
    }
    emit('content_block_stop', {type:'content_block_stop',index:0});
    emit('message_delta', {type:'message_delta',delta:{stop_reason:requests===1?'tool_use':'end_turn',stop_sequence:null},usage:{output_tokens:4}});
    emit('message_stop', {type:'message_stop'});
    res.end();
  });
});
await new Promise(resolve => server.listen(0, '127.0.0.1', resolve));
let startInput, finishInput, approvalStarted, approvalCanceled;
const start = new Promise(resolve => startInput = resolve);
const finish = new Promise(resolve => finishInput = resolve);
const waiting = new Promise(resolve => approvalStarted = resolve);
const canceled = new Promise(resolve => approvalCanceled = resolve);
async function* prompts() {
  await start;
  yield {type:'user',message:{role:'user',content:'Write approved.txt with SDK_MODE_OK.'}};
  await finish;
}

const abortController = new AbortController();
const timer = setTimeout(() => abortController.abort(), 30000);
const env = Object.fromEntries(Object.entries(process.env).filter(([key]) =>
  !/(KEY|TOKEN|SECRET|PASSWORD|CREDENTIAL|AUTHORIZATION|CLAUDECODE)/i.test(key)));
let q, reading, readError, callbacks = 0;
const messages = [];
try {
  q = query({prompt:prompts(),options:{
    cwd:work,pathToClaudeCodeExecutable:process.env.GOKIN_REFERENCE_BINARY,abortController,
    env:{...env,HOME:root,XDG_CONFIG_HOME:join(root,'config'),XDG_DATA_HOME:join(root,'data'),CLAUDE_CONFIG_DIR:join(root,'claude')},
    permissionMode:mode==='default'?'acceptEdits':'default',
    allowDangerouslySkipPermissions:mode==='bypassPermissions',
    extraArgs:{config,'base-url':`http://127.0.0.1:${server.address().port}`,
      'no-session-persistence':null,'no-self-review':null,'tools':'write','deferred-schemas=false':null},
    canUseTool:async (name, input, options) => {
      assert.equal(name, 'Write');
      assert.equal(options.toolUseID, 'mode-write');
      callbacks++;
      if (mode === 'pending') {
        approvalStarted();
        await new Promise(resolve => {
          if (options.signal.aborted)resolve();
          else options.signal.addEventListener('abort',resolve,{once:true});
        });
        approvalCanceled();
      }
      if(mode==='plan')assert.deepEqual(options.suggestions,[]);
      return ['default','plan'].includes(mode)?{behavior:'deny',message:'fixture standard approval denied'}:
        {behavior:'allow',updatedInput:input};
    },
    stderr:message => process.stderr.write(message),
  }});
  reading = (async () => {
    try {
      for await (const message of q) {
        messages.push(message);
        if (message.type==='result')finishInput();
      }
    } catch(error) {
      readError=error;
    }
  })();
  await q.initializationResult();
  if (mode === 'default') {
    await assert.rejects(q.setPermissionMode('bypassPermissions'),/bypass|policy/i);
    await assert.rejects(q.setPermissionMode('auto'),/auto/i);
  }
  if (mode !== 'pending')await q.setPermissionMode(mode);
  startInput();
  if (mode === 'pending') {
    await waiting;
    await q.setPermissionMode('dontAsk');
    await canceled;
  }
  await reading;
  const result = messages.find(message => message.type==='result');
  assert.ok(result,String(readError));
  const init = messages.find(message => message.type==='system'&&message.subtype==='init');
  assert.equal(init.permissionMode,mode==='pending'?'default':mode);
  const success = ['acceptEdits','bypassPermissions'].includes(mode);
  assert.equal(existsSync(effect),success);
  if (success) {
    assert.equal(readFileSync(effect,'utf8'),'SDK_MODE_OK');
    assert.equal(result.result,'SDK_MODE_RESULT');
    assert.equal(readError,undefined);
  } else {
    assert.ok(result.gokin.incomplete || result.is_error);
    if (readError)assert.match(String(readError),/Claude Code returned an error result:/);
  }
  assert.equal(callbacks,['default','plan','pending','bypassPermissions'].includes(mode)?1:0);
  console.log(JSON.stringify({mode,requests,callbacks,passed:true}));
} catch(error) {
  console.error(error);
  process.exitCode=1;
} finally {
  clearTimeout(timer);
  startInput();
  finishInput();
  q?.close();
  await reading;
  server.closeAllConnections();
  await new Promise(resolve => server.close(resolve));
}
