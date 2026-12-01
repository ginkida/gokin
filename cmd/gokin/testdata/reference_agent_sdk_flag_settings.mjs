import assert from 'node:assert/strict';
import {execFileSync} from 'node:child_process';
import {createServer} from 'node:http';
import {mkdtempSync, mkdirSync, readFileSync, rmSync, writeFileSync} from 'node:fs';
import {tmpdir} from 'node:os';
import {join} from 'node:path';
import {pathToFileURL} from 'node:url';

const prefix = process.env.GOKIN_AGENT_SDK_REFERENCE;
const {query} = await import(pathToFileURL(join(prefix, 'node_modules/@anthropic-ai/claude-agent-sdk/sdk.mjs')).href);
const mode = process.argv[2];
const styles = mode === 'output-styles-reload';
const combined = mode === 'flag-settings-initialize-both';
const deniesOnly = mode === 'flag-settings-initialize-denies';
const initialize = mode.includes('-initialize') && !deniesOnly;
const invalid = mode === 'flag-settings-initialize-invalid';
const report = mode === 'flag-settings-report';
const persistence = mode === 'update-settings-persistence';
const root = mkdtempSync(join(tmpdir(), 'gokin-sdk-flag-settings-'));
const repo = join(root, 'work');
const work = styles ? join(repo, 'nested') : repo;
mkdirSync(work,{recursive:true});
const config = join(root, 'config.yaml');
const fixtureConfig = `api: {active_provider: glm, glm_key: fixture-local-key}
model: {provider: glm, name: glm-5.3-flash, fallback_providers: [], thinking_mode: off, reasoning_effort: high}
engine: {mode: tools}
context: {enable_auto_summary: false}
done_gate: {enabled: false}
memory: {enabled: false}
session_memory: {enabled: false}
hooks: {enabled: false${styles ? `, trusted_workspaces: [${JSON.stringify(work)}]` : ''}}
mcp: {enabled: false}
`;
writeFileSync(config, fixtureConfig, {mode:0o600});
const settings = report ? {model:'sonnet',effortLevel:'xhigh',permissions:{allow:['Read'],deny:['Write']}}
  : {model:'glm-5.3',effortLevel:'max',permissions:{deny:['Write']}};
const userSettings = join(root,'claude','settings.json');
const localSettings = join(work,'.claude','settings.local.json');
const userData = JSON.stringify({
  model:'unused-file-model', env:{FIXTURE_API_TOKEN:'FIXTURE_PRIVATE_ENV'},
  hooks:{PreToolUse:[{matcher:'Read',hooks:[{type:'http',url:'https://example.invalid/?key=FIXTURE_PRIVATE_URL',
    headers:{Authorization:'FIXTURE_PRIVATE_HEADER'}}]}]},
});
if (report) {
  mkdirSync(join(root,'claude'));
  writeFileSync(userSettings,userData);
}
const userPreferences = {
  env:{FIXTURE_API_TOKEN:'FIXTURE_PRIVATE_ENV'},
  modelSettings:{
    'glm-5.3-flash':{unknownField:'FIXTURE_PRIVATE_NESTED'},
    'glm-5.3':{effortLevel:'xhigh'},
  },
};
const localPreferences = {outputStyle:'Explanatory',otherSetting:{enabled:true}};
const plugin = join(root,'plugin');
function writeStyle(directory, file, body) {
  const target = join(directory,'output-styles');
  mkdirSync(target,{recursive:true});
  writeFileSync(join(target,file),body);
}
if (styles) {
  execFileSync('git',['init','-q',repo]);
  writeStyle(join(root,'claude'),'shared.md','---\nname: Shared fixture\n---\nUSER_STYLE_FIXTURE');
  writeStyle(join(repo,'.claude'),'shared.md','---\nname: Shared fixture\n---\nROOT_STYLE_FIXTURE');
  writeStyle(join(work,'.claude'),'shared.md','---\nname: Shared fixture\n---\nNESTED_STYLE_V1');
  writeStyle(join(root,'claude'),'plain.md','USER_PLAIN_FIXTURE');
  writeStyle(join(root,'claude'),'broken.md','---\nname: [broken\n---\nBROKEN_METADATA_FIXTURE');
  writeFileSync(join(repo,'.claude','settings.local.json'),JSON.stringify({outputStyle:'Shared fixture'}));
  mkdirSync(join(plugin,'.claude-plugin'),{recursive:true});
  writeFileSync(join(plugin,'.claude-plugin','plugin.json'),JSON.stringify({name:'style-plugin',version:'1.0.0',description:'Output style test fixture'}));
  writeStyle(plugin,'format.md','---\nname: Sample\nkeep-coding-instructions: true\n---\nPLUGIN_STYLE_FIXTURE');
}
if (persistence) {
  mkdirSync(join(root,'claude'));
  mkdirSync(join(work,'.claude'));
  writeFileSync(userSettings,JSON.stringify(userPreferences),{mode:0o640});
  writeFileSync(localSettings,JSON.stringify(localPreferences));
}
const settingsPath = join(work, 'flag-settings.json');
writeFileSync(settingsPath, JSON.stringify({...settings,model:'glm-5.3-flash'}));
const settingsArgument = deniesOnly ? undefined : mode === 'flag-settings-file' ? './flag-settings.json'
  : mode === 'flag-settings-inline' ? JSON.stringify(settings)
  : invalid ? {...settings,permissions:{deny:'Write'}} : settings;

const requests = [];
const server = createServer((req, res) => {
  let body = '';
  req.on('data', chunk => body += chunk);
  req.on('end', () => {
    const request = JSON.parse(body);
    requests.push(request);
    res.writeHead(200, {'Content-Type':'text/event-stream'});
    function emit(event, data) {
      res.write(`event: ${event}\ndata: ${JSON.stringify(data)}\n\n`);
    }
    emit('message_start', {type:'message_start',message:{id:`settings-${requests.length}`,type:'message',
      role:'assistant',model:request.model,content:[],usage:{input_tokens:8,output_tokens:0}}});
    emit('content_block_start', {type:'content_block_start',index:0,content_block:{type:'text',text:''}});
    emit('content_block_delta', {type:'content_block_delta',index:0,delta:{type:'text_delta',text:'SETTINGS_OK'}});
    emit('content_block_stop', {type:'content_block_stop',index:0});
    emit('message_delta', {type:'message_delta',delta:{stop_reason:'end_turn',stop_sequence:null},usage:{output_tokens:4}});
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
const updates = [
  null,
  {model:'haiku',effortLevel:'low'},
  {effortLevel:'xhigh'},
  {model:'glm-5.3',effortLevel:'invalid'},
  {effortLevel:null},
  {model:null},
];
const prompts = updates.map(gate);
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
const options = {
  cwd:work,pathToClaudeCodeExecutable:process.env.GOKIN_REFERENCE_BINARY,abortController,
  settings:persistence||styles?undefined:settingsArgument,
  settingSources:styles?['user','project','local']:persistence?['user','local']:report?['user']:[],
  allowedTools:['Write'],
  ...(styles ? {plugins:[{type:'local',path:plugin}]} : {}),
  ...(initialize || mode === 'flag-settings-file' ? {settingsDelivery:'initialize'} : {}),
  ...(combined || deniesOnly ? {disallowedTools:['Glob'],disallowedToolsDelivery:'initialize'} : {}),
  ...(mode === 'flag-settings-file' ? {model:'glm-5.3',effort:'low'} : {}),
  env:{...env,HOME:root,XDG_CONFIG_HOME:join(root,'config'),XDG_DATA_HOME:join(root,'data'),CLAUDE_CONFIG_DIR:join(root,'claude')},
  extraArgs:{config,'base-url':`http://127.0.0.1:${server.address().port}`,
    'no-session-persistence':null,'no-self-review':null,tools:'read,write,glob','deferred-schemas=false':null},
  stderr:message => process.stderr.write(message),
};
let q, reading, count = 0;
try {
  q = query({prompt:input(),options});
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
  if (invalid) {
    await assert.rejects(q.initializationResult(), /initialize settings: settings permissions/);
    assert.equal(requests.length, 0);
  } else {
    const init = await q.initializationResult();
    if (initialize) assert.equal(init.settings_applied, true);
    if (combined || deniesOnly) assert.equal(init.disallowed_tools_applied, true);
  }
  if (invalid) {
    assert.equal(count, 0);
  } else if (styles) {
    const builtIn = ['default','Proactive','Concise','Explanatory','Learning'];
    const initial = await q.initializationResult();
    assert.equal(initial.output_style,'Shared fixture');
    assert.deepEqual(initial.available_output_styles,[...builtIn,'style-plugin:Sample','broken','plain','Shared fixture']);
    prompts[0].resolve('Use the initial style.');
    assert.equal((await results[0].promise)?.result,'SETTINGS_OK');
    const first = JSON.stringify(requests[0].system);
    assert.match(first,/NESTED_STYLE_V1/);
    assert.doesNotMatch(first,/ROOT_STYLE_FIXTURE|USER_STYLE_FIXTURE|Code Project Operating Protocol/);
    assert.match(first,/Security & Git/);

    writeStyle(join(work,'.claude'),'shared.md','---\nname: Shared fixture\nkeep-coding-instructions: true\n---\nNESTED_STYLE_V2');
    writeStyle(join(work,'.claude'),'added.md','New style file');
    assert.deepEqual((await q.reloadOutputStyles()).available_output_styles,
      [...builtIn,'style-plugin:Sample','broken','plain','Shared fixture','added']);
    prompts[1].resolve('Use the reloaded style.');
    assert.equal((await results[1].promise)?.result,'SETTINGS_OK');
    assert.match(JSON.stringify(requests[1].system),/NESTED_STYLE_V2/);
    assert.match(JSON.stringify(requests[1].system),/Code Project Operating Protocol/);

    rmSync(join(work,'.claude','output-styles','shared.md'));
    await q.reloadOutputStyles();
    prompts[2].resolve('Use the project root style.');
    assert.equal((await results[2].promise)?.result,'SETTINGS_OK');
    assert.match(JSON.stringify(requests[2].system),/ROOT_STYLE_FIXTURE/);

    await q.updateSettings('localSettings',{outputStyle:'style-plugin:Sample'});
    prompts[3].resolve('Use the selected plugin style.');
    assert.equal((await results[3].promise)?.result,'SETTINGS_OK');
    assert.match(JSON.stringify(requests[3].system),/PLUGIN_STYLE_FIXTURE/);
    await q.updateSettings('localSettings',{outputStyle:'Shared fixture'});
    writeStyle(plugin,'forced.md','---\nname: Forced\nforce-for-plugin: true\n---\nFORCED_PLUGIN_STYLE_FIXTURE');
    await q.reloadOutputStyles();
    assert.equal((await q.reinitialize()).output_style,'Shared fixture');
    prompts[4].resolve('Use the enabled plugin style.');
    assert.equal((await results[4].promise)?.result,'SETTINGS_OK');
    assert.match(JSON.stringify(requests[4].system),/FORCED_PLUGIN_STYLE_FIXTURE/);
    assert.doesNotMatch(JSON.stringify(requests[4].system),/ROOT_STYLE_FIXTURE/);
    prompts[5].resolve();
    await reading;

    const excluded = query({prompt:'Verify selected source exclusion.',options:{...options,settingSources:['user'],plugins:[]}});
    assert.deepEqual((await excluded.initializationResult()).available_output_styles,[...builtIn,'broken','plain','Shared fixture']);
    for await (const message of excluded) {}
    assert.doesNotMatch(JSON.stringify(requests[5].system),/STYLE_FIXTURE/);
  } else if (persistence) {
    assert.equal((await q.initializationResult()).output_style,'Explanatory');
    prompts[0].resolve('Send the initial output style fixture response.');
    assert.equal((await results[0].promise)?.result,'SETTINGS_OK');
    assert.match(JSON.stringify(requests[0].system),/important implementation decisions and tradeoffs/);
    const originalUser = readFileSync(userSettings,'utf8');
    const originalLocal = readFileSync(localSettings,'utf8');
    await assert.rejects(q.updateSettings('localSettings',{outputStyle:'Concise',hooks:{}}),/only a string outputStyle/);
    await assert.rejects(q.updateSettings('localSettings',{outputStyle:null}),/only a string outputStyle/);
    await assert.rejects(q.updateSettings('userSettings',{effortLevel:'auto'}),/unsupported effort level/);
    await q.updateSettings('userSettings',{effortLevel:'max'});
    assert.equal(readFileSync(userSettings,'utf8'),originalUser);
    assert.equal(readFileSync(localSettings,'utf8'),originalLocal);
    await q.updateSettings('userSettings',{effortLevel:'LOW'});
    await q.updateSettings('localSettings',{outputStyle:'Concise'});
    assert.deepEqual(JSON.parse(readFileSync(userSettings,'utf8')),{
      ...userPreferences,modelSettings:{
        ...userPreferences.modelSettings,'glm-5.3-flash':{unknownField:'FIXTURE_PRIVATE_NESTED',effortLevel:'low'},
      },
    });
    assert.deepEqual(JSON.parse(readFileSync(localSettings,'utf8')),{...localPreferences,outputStyle:'Concise'});
    const saved = await q.getSettings();
    assert.equal(saved.effective.outputStyle,'Concise');
    assert.deepEqual(saved.effective.modelSettings['glm-5.3-flash'],{effortLevel:'low'});
    assert.equal(saved.applied.effort,'high');
    assert.doesNotMatch(JSON.stringify(saved),/FIXTURE_PRIVATE/);
    assert.equal((await q.reinitialize()).output_style,'Concise');
    await q.updateSettings('localSettings',{outputStyle:'Fixture custom style'});
    assert.equal((await q.reinitialize()).output_style,'Fixture custom style');
    await q.updateSettings('localSettings',{outputStyle:''});
    assert.equal((await q.reinitialize()).output_style,'default');
    await q.updateSettings('localSettings',{outputStyle:'Concise'});
    await q.setModel('glm-5.3');
    await q.updateSettings('userSettings',{effortLevel:'MEDIUM'});
    assert.equal(JSON.parse(readFileSync(userSettings,'utf8')).modelSettings['glm-5.3'].effortLevel,'medium');
    await q.setModel('glm-5.3-flash');
    prompts[1].resolve('Send the updated output style fixture response.');
    assert.equal((await results[1].promise)?.result,'SETTINGS_OK');
    assert.match(JSON.stringify(requests[1].system),/Keep responses brief/);
    assert.doesNotMatch(JSON.stringify(requests[1].system),/important implementation decisions and tradeoffs/);
    prompts[2].resolve();
    await reading;

    const fresh = query({prompt:'Send the restarted fixture response.',options});
    const frames = [];
    for await (const message of fresh) frames.push(message);
    assert.equal(frames.find(frame => frame.subtype === 'init')?.output_style,'Concise');
    assert.equal(frames.find(frame => frame.type === 'result')?.result,'SETTINGS_OK');
    assert.match(JSON.stringify(requests[2].system),/Keep responses brief/);

    const excludedInput = gate();
    async function* emptyInput() {
      await excludedInput.promise;
    }
    const excluded = query({prompt:emptyInput(),options:{...options,settingSources:[]}});
    try {
      assert.equal((await excluded.initializationResult()).output_style,'default');
      await assert.rejects(excluded.updateSettings('localSettings',{outputStyle:'Learning'}),/excluded by settingSources/);
      await assert.rejects(excluded.updateSettings('userSettings',{effortLevel:'max'}),/excluded by settingSources/);
    } finally {
      excludedInput.resolve();
      excluded.close();
    }
    assert.deepEqual(requests.map(request => request.output_config?.effort),['high','high','low']);
  } else if (report) {
    const startup = await q.getSettings();
    assert.equal(startup.served_settings_state,'ineligible');
    assert.deepEqual(startup.sources.map(source => source.source),['userSettings','flagSettings']);
    assert.deepEqual(startup.sources[1].settings,settings);
    assert.deepEqual(startup.effective.hooks.PreToolUse[0].hooks,[{type:'http'}]);
    assert.equal(startup.effective.model,'sonnet');
    assert.deepEqual(startup.applied,{model:'glm-5.3',effort:'max'});
    assert.doesNotMatch(JSON.stringify(startup),/FIXTURE_PRIVATE|fixture-local-key|unused-file-model/);
    assert.equal(requests.length,0);
    await q.applyFlagSettings({model:'haiku',effortLevel:'medium',permissions:{deny:['Glob']}});
    const selected = await q.getSettings();
    assert.deepEqual(selected.effective.permissions,{allow:['Read'],deny:['Write','Glob']});
    assert.equal(selected.effective.effortLevel,'medium');
    assert.equal(selected.effective.model,'haiku');
    assert.deepEqual(selected.applied,{model:'glm-5.3-flash',effort:'high'});
    assert.equal(selected.gokin.active_model,'glm-5.3');
    assert.equal(selected.gokin.permission_update_pending,true);
    assert.deepEqual(selected.gokin.run_permissions.deny,['write']);
    await assert.rejects(q.applyFlagSettings({model:'deepseek-v4-pro',permissions:{deny:['Read']}}), /active provider/);
    assert.deepEqual(await q.getSettings(),selected);
    prompts[0].resolve('Send the settings test response.');
    assert.equal((await results[0].promise)?.result,'SETTINGS_OK');
    assert.deepEqual(requests.map(request => [request.model,request.output_config?.effort]),[[selected.applied.model,selected.applied.effort]]);
    const running = await q.getSettings();
    assert.equal(running.gokin.active_model,selected.applied.model);
    assert.equal(running.gokin.permission_update_pending,false);
    assert.deepEqual(running.gokin.run_permissions.deny,['write','glob']);
    await q.applyFlagSettings({model:null,effortLevel:null,permissions:null});
    const reset = await q.getSettings();
    assert.deepEqual(reset.effective,startup.effective);
    assert.deepEqual(reset.applied,{model:'glm-5.3-flash',effort:'low'});
    assert.equal(requests.length,1);
    assert.equal(readFileSync(userSettings,'utf8'),userData);
  } else if (mode === 'flag-settings-object') {
    for (const [i, update] of updates.entries()) {
      if (i === 3) await assert.rejects(q.applyFlagSettings(update), /unsupported effort level/);
      else if (update) await q.applyFlagSettings(update);
      prompts[i].resolve(`Send the settings test response for turn ${i}.`);
      assert.equal((await results[i].promise)?.result, 'SETTINGS_OK');
    }
    assert.deepEqual(requests.map(request => request.model), ['glm-5.3', ...Array(5).fill('glm-5.3-flash')]);
    assert.deepEqual(requests.map(request => request.output_config?.effort), ['max','low','max','max','low','low']);
  } else {
    prompts[0].resolve('Send the startup settings test response.');
    assert.equal((await results[0].promise)?.result, 'SETTINGS_OK');
    if (mode === 'flag-settings-file') {
      await q.applyFlagSettings({model:null});
      prompts[1].resolve('Use the default model after the reset.');
      assert.equal((await results[1].promise)?.result, 'SETTINGS_OK');
      assert.deepEqual(requests.map(request => request.model), ['glm-5.3','glm-5.3-flash']);
      assert.deepEqual(requests.map(request => request.output_config?.effort), ['low','low']);
    } else {
      assert.deepEqual(requests.map(request => request.model), [deniesOnly ? 'glm-5.3-flash' : 'glm-5.3']);
      assert.deepEqual(requests.map(request => request.output_config?.effort), [deniesOnly ? 'high' : 'max']);
    }
  }
  for (const request of requests) {
    assert.equal(request.tools.some(tool => tool.name === 'glob'), !(combined || deniesOnly || report));
    assert.ok(request.tools.some(tool => tool.name === 'read'));
    assert.equal(request.tools.some(tool => tool.name === 'write'), deniesOnly || persistence || styles);
  }
  assert.equal(readFileSync(config,'utf8'), fixtureConfig);
  console.log(JSON.stringify({mode,turns:count,passed:true}));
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
