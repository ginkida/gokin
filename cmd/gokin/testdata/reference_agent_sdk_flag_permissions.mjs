import assert from 'node:assert/strict';
import {execFileSync} from 'node:child_process';
import {createServer} from 'node:http';
import {existsSync, mkdirSync, mkdtempSync, readFileSync, realpathSync, rmSync, writeFileSync} from 'node:fs';
import {tmpdir} from 'node:os';
import {join} from 'node:path';
import {pathToFileURL} from 'node:url';

const prefix = process.env.GOKIN_AGENT_SDK_REFERENCE;
const {query} = await import(pathToFileURL(join(prefix, 'node_modules/@anthropic-ai/claude-agent-sdk/sdk.mjs')).href);
const root = realpathSync(mkdtempSync(join(tmpdir(), 'gokin-sdk-flag-permissions-')));
const bashFiles = process.argv[2] === 'bash-files';
const files = process.argv[2] === 'files' || bashFiles;
const repo = join(root, 'work');
const work = files ? join(repo,'nested') : repo;
const extra = join(root, 'extra');
mkdirSync(extra);
for (const directory of ['launch', 'protected', 'cli-protected']) {
  mkdirSync(join(work, directory), {recursive:true});
}
const config = join(root, 'config.yaml');
const fixtureConfig = `api: {active_provider: glm, glm_key: fixture-local-key}
model: {provider: glm, name: glm-5.3-flash, fallback_providers: [], thinking_mode: off}
engine: {mode: tools}
context: {enable_auto_summary: false}
done_gate: {enabled: false}
memory: {enabled: false}
session_memory: {enabled: false}
hooks: {enabled: false${files ? `, trusted_workspaces: [${JSON.stringify(work)}]` : ''}}
mcp: {enabled: false}
permission: {enabled: true, rules: {write: ask}}
`;
writeFileSync(config, fixtureConfig, {mode:0o600});
if (files) {
  execFileSync('git',['init','-q',repo]);
  for (const dir of [join(root,'claude'),join(work,'.claude'),join(repo,'.claude')]) mkdirSync(dir);
  writeFileSync(join(root,'claude','settings.json'),JSON.stringify({permissions:{
    allow:['Edit(./launch/**)'],deny:['Read(*.tmp)','Read(!sample.tmp)','Read(!always.tmp)'],
  }}));
  writeFileSync(join(work,'.claude','settings.json'),JSON.stringify({permissions:{
    ask:['Edit(/asked.txt)'],deny:['Read(/launch/always.tmp)'],
  }}));
  writeFileSync(join(repo,'.claude','settings.local.json'),JSON.stringify({permissions:{deny:['Read(/protected/**)']}}));
  writeFileSync(join(work,'protected','visible-only-without-policy.txt'),'FIXTURE_PROTECTED');
  if (bashFiles) writeFileSync(join(work,'launch','readable fixture.txt'),'FIXTURE_BASH_VISIBLE');
}

const bashTurns = [
  {command:'cat "launch/readable fixture.txt"',visible:true},
  {command:'printf PERMISSION_OK > asked.txt',path:'asked.txt'},
  {command:'cat < protected/visible-only-without-policy.txt'},
  {command:'printf PERMISSION_OK | tee protected/new.txt',path:'protected/new.txt'},
  {command:'printf PERMISSION_OK > launch/shell-output.txt',path:'launch/shell-output.txt',write:true},
  {command:'cd launch'},
  {command:'cat "readable fixture.txt"',visible:true},
];
const turns = bashFiles ? bashTurns : files ? [
  {path:'launch/from-user.txt',write:true},
  {path:'asked.txt'},
  {path:'protected/from-local.txt'},
  {path:'launch/sample.tmp',write:true},
  {path:'launch/restricted.tmp'},
  {path:'launch/always.tmp'},
  {path:'launch/after-disk-edit.txt',write:true},
] : [
  {path:'launch/first.txt',write:true},
  {path:'live-allow.txt',write:true,update:{permissions:{allow:['Write']}}},
  {path:'asked.txt',write:true,update:{permissions:{allow:['Write'],ask:['Write'],defaultMode:'dontAsk'}}},
  {path:'staged-deny.txt',hidden:true,update:{effortLevel:'low'}},
  {path:'after-invalid.txt',hidden:true,update:{model:'deepseek-v4-pro',permissions:{allow:['Write']}},reject:/active provider/},
  {path:'launch/replacement.txt',write:true,update:{permissions:{deny:['Edit(./other/**)']}}},
  {path:'cli-protected/file.txt',update:{permissions:{allow:['Write']}}},
  {path:'protected/file.txt',update:{permissions:null}},
  {path:'launch/reset.txt',write:true},
];
let current = 0;
const requests = turns.map(() => []);
const server = createServer((req, res) => {
  let body = '';
  req.on('data', chunk => body += chunk);
  req.on('end', () => {
    const request = JSON.parse(body);
    const turn = current;
    const calls = requests[turn];
    calls.push(request);
    const toolCall = calls.length === 1;
    res.writeHead(200, {'Content-Type':'text/event-stream'});
    function emit(event, data) {
      res.write(`event: ${event}\ndata: ${JSON.stringify(data)}\n\n`);
    }
    emit('message_start', {type:'message_start',message:{id:`permissions-${turn}-${calls.length}`,type:'message',
      role:'assistant',model:request.model,content:[],usage:{input_tokens:8,output_tokens:0}}});
    if (toolCall) {
      emit('content_block_start', {type:'content_block_start',index:0,content_block:{type:'tool_use',id:`permission-${turn}`,name:bashFiles?'bash':'write',input:{}}});
      const input = bashFiles ? {command:turns[turn].command,description:'Use fixture file'} :
        {file_path:join(work,turns[turn].path),content:'PERMISSION_OK'};
      emit('content_block_delta', {type:'content_block_delta',index:0,delta:{type:'input_json_delta',
        partial_json:JSON.stringify(input)}});
    } else {
      emit('content_block_start', {type:'content_block_start',index:0,content_block:{type:'text',text:''}});
      emit('content_block_delta', {type:'content_block_delta',index:0,delta:{type:'text_delta',text:'PERMISSION_OK'}});
    }
    emit('content_block_stop', {type:'content_block_stop',index:0});
    emit('message_delta', {type:'message_delta',delta:{stop_reason:toolCall?'tool_use':'end_turn',stop_sequence:null},usage:{output_tokens:4}});
    emit('message_stop', {type:'message_stop'});
    res.end();
  });
});
await new Promise(resolve => server.listen(0,'127.0.0.1',resolve));

function gate() {
  let resolve;
  const promise = new Promise(done => { resolve = done; });
  return {promise, resolve};
}
const prompts = turns.map(gate);
const results = turns.map(gate);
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
const prompted = [];
try {
  q = query({prompt:input(),options:{
    cwd:work,pathToClaudeCodeExecutable:process.env.GOKIN_REFERENCE_BINARY,abortController,
    ...(files ? {settingSources:['user','project','local']} : {
      settingSources:[], settingsDelivery:'initialize',
      settings:{permissions:{allow:['Edit(./launch/**)'],deny:['Edit(./protected/**)']}},
      disallowedTools:['Edit(./cli-protected/**)'],
    }),
    additionalDirectories:[extra],
    ...(bashFiles ? {allowedTools:['Bash']} : {}),
    env:{...env,HOME:root,XDG_CONFIG_HOME:join(root,'config'),XDG_DATA_HOME:join(root,'data'),CLAUDE_CONFIG_DIR:join(root,'claude')},
    extraArgs:{config,'base-url':`http://127.0.0.1:${server.address().port}`,
      'no-session-persistence':null,'no-self-review':null,tools:bashFiles?'read,bash':'read,write','deferred-schemas=false':null},
    canUseTool: async (name, updatedInput) => {
      assert.equal(name, bashFiles?'Bash':'Write');
      assert.equal(current, files ? 1 : 2);
      prompted.push(current);
      if (files) return {behavior:'deny',message:'Decline fixture write.'};
      // The current approval and tool execution remain under the turn's
      // existing rules. The replacement deny is installed for the next turn.
      await q.applyFlagSettings({permissions:{deny:['Write']}});
      const pending = (await q.listPermissionRules()).state.rules;
      assert.ok(pending.some(rule => rule.behavior === 'ask' && rule.rule === 'Write'));
      assert.ok(!pending.some(rule => rule.behavior === 'deny' && rule.rule === 'Write'));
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
  const initialization = await q.initializationResult();
  if (!files) assert.equal(initialization.settings_applied, true);
  const initial = (await q.listPermissionRules()).state;
  assert.equal(initial.originalCwd, work);
  assert.equal(initial.managedOnly, false);
  assert.deepEqual(initial.workspaceDirectories, [{path:extra,source:'cliArg'}]);
  assert.ok(initial.rules.some(rule => rule.behavior === 'deny' && rule.source === 'toolsNarrowing' && rule.rule === (bashFiles?'Write':'Bash')));
  const expectedRules = files ? [
    {behavior:'allow',source:'userSettings',rule:'Edit(./launch/**)',editability:'persistent'},
    ...(bashFiles ? [{behavior:'allow',source:'cliArg',rule:'Bash',editability:'session',
      description:{prefix:'Any use of the ',emphasis:'Bash',suffix:' tool'}}] : []),
    {behavior:'ask',source:'projectSettings',rule:'Edit(/asked.txt)',editability:'persistent'},
    {behavior:'deny',source:'userSettings',rule:'Read(*.tmp)',editability:'persistent'},
    {behavior:'deny',source:'userSettings',rule:'Read(!sample.tmp)',editability:'persistent'},
    {behavior:'deny',source:'userSettings',rule:'Read(!always.tmp)',editability:'persistent'},
    {behavior:'deny',source:'projectSettings',rule:'Read(/launch/always.tmp)',editability:'persistent'},
    {behavior:'deny',source:'localSettings',rule:'Read(/protected/**)',editability:'persistent'},
  ] : [
    {behavior:'allow',source:'flagSettings',rule:'Edit(./launch/**)',editability:'readonly'},
    {behavior:'deny',source:'flagSettings',rule:'Edit(./protected/**)',editability:'readonly'},
    {behavior:'deny',source:'cliArg',rule:'Edit(./cli-protected/**)',editability:'session'},
  ];
  assert.deepEqual(initial.rules.filter(rule => rule.source !== 'toolsNarrowing'), expectedRules);
  if (files) assert.equal(await q.readFile('protected/visible-only-without-policy.txt'),null);
  for (const [i, step] of turns.entries()) {
    if (step.reject) await assert.rejects(q.applyFlagSettings(step.update), step.reject);
    else if (step.update) await q.applyFlagSettings(step.update);
    current = i;
    prompts[i].resolve(`Use the write tool for fixture turn ${i}.`);
    const result = await results[i].promise;
    const label = step.path ?? step.command;
    assert.equal(result?.result, 'PERMISSION_OK', label);
    assert.ok(requests[i].length >= 2, label);
    assert.equal(requests[i][0].tools.some(tool => tool.name === (bashFiles?'bash':'write')), !step.hidden, label);
    if (bashFiles) {
      const result = requests[i][1].messages.flatMap(message => Array.isArray(message.content) ? message.content : [])
        .findLast(block => block.type === 'tool_result');
      assert.ok(result,label);
      const payload = JSON.stringify(result);
      assert.equal(payload.includes('FIXTURE_BASH_VISIBLE'),Boolean(step.visible),label);
      assert.doesNotMatch(payload,/FIXTURE_PROTECTED/);
      if (!step.path) continue;
    }
    const target = join(work, step.path);
    assert.equal(existsSync(target), Boolean(step.write), step.path);
    if (step.write) assert.equal(readFileSync(target,'utf8'), 'PERMISSION_OK');
    if (files && !bashFiles && i === 2) {
      writeFileSync(join(root,'claude','settings.json'),JSON.stringify({permissions:{deny:['Write']}}));
      assert.deepEqual((await q.listPermissionRules()).state,initial);
    }
    if (!files && i === 3) {
      const committed = (await q.listPermissionRules()).state.rules;
      assert.ok(committed.some(rule => rule.behavior === 'deny' && rule.rule === 'Write' && rule.source === 'flagSettings'));
      assert.ok(!committed.some(rule => rule.behavior === 'ask' && rule.rule === 'Write'));
    }
    if (i === 7) assert.deepEqual((await q.listPermissionRules()).state,initial);
  }
  assert.deepEqual(prompted,[files ? 1 : 2]);
  assert.equal(readFileSync(config,'utf8'),fixtureConfig);
  console.log(JSON.stringify({turns:count,prompted,passed:true}));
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
