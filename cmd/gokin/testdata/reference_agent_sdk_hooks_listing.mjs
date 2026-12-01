import assert from 'node:assert/strict';
import {createServer} from 'node:http';
import {existsSync, mkdtempSync, mkdirSync, readFileSync, rmSync, writeFileSync} from 'node:fs';
import {tmpdir} from 'node:os';
import {join} from 'node:path';
import {pathToFileURL} from 'node:url';

const prefix = process.env.GOKIN_AGENT_SDK_REFERENCE;
const {query} = await import(pathToFileURL(join(prefix,'node_modules/@anthropic-ai/claude-agent-sdk/sdk.mjs')).href);
const root = mkdtempSync(join(tmpdir(),'gokin-sdk-hooks-listing-'));
const work = join(root,'work');
const user = join(root,'claude');
mkdirSync(work);
mkdirSync(user);
const config = join(root,'config.yaml');
const fixtureConfig = `api: {active_provider: glm, glm_key: fixture-local-key}
model: {provider: glm, name: glm-5.3-flash, fallback_providers: []}
engine: {mode: tools}
hooks: {enabled: true}
mcp: {enabled: false}
`;
writeFileSync(config,fixtureConfig,{mode:0o600});
const command = 'printf fixture\nsecond\u001brow';
const launchCommand = 'touch hook-executed';
const userSettings = join(user,'settings.json');
const userData = JSON.stringify({hooks:{PreToolUse:[
  {matcher:'Write',hooks:[{type:'command',command,timeout:12,async:true}]},
  {matcher:'Read',hooks:[{type:'http',url:'https://example.invalid/path?token=FIXTURE_QUERY',
    headers:{Authorization:'FIXTURE_SECRET'}}]},
  {hooks:[{type:'command',command:'printf wildcard'}]},
]}});
writeFileSync(userSettings,userData);

let requests = 0;
const server = createServer((req,res) => { requests++; res.writeHead(500).end('{}'); });
await new Promise(resolve => server.listen(0,'127.0.0.1',resolve));
const env = Object.fromEntries(Object.entries(process.env).filter(([key]) =>
  !/(KEY|TOKEN|SECRET|PASSWORD|CREDENTIAL|AUTHORIZATION|CLAUDECODE)/i.test(key)));
async function session(bare) {
  let end;
  async function* input() { await new Promise(resolve => end = resolve); }
  const abortController = new AbortController();
  const timer = setTimeout(() => abortController.abort(),20000);
  const q = query({prompt:input(),options:{
    cwd:work,pathToClaudeCodeExecutable:process.env.GOKIN_REFERENCE_BINARY,abortController,
    settingSources:['user'],settings:{hooks:{PreToolUse:[
      {matcher:'Edit|Write',hooks:[{type:'command',command:launchCommand}]},
      {matcher:'Write',hooks:[{type:'command',command:'printf shared'}]},
    ]}},
    ...(!bare ? {hooks:{PostToolUse:[{matcher:'Read',hooks:[async () => ({})]}]}} : {}),
    env:{...env,HOME:root,XDG_CONFIG_HOME:join(root,'config'),XDG_DATA_HOME:join(root,'data'),CLAUDE_CONFIG_DIR:user},
    extraArgs:{config,'base-url':`http://127.0.0.1:${server.address().port}`,
      'no-session-persistence':null,...(bare ? {bare:null} : {})},
    stderr:msg => process.stderr.write(msg),
  }});
  const reader = (async () => { for await (const _ of q) {} })();
  reader.catch(() => {});
  try {
    await q.initializationResult();
    const listing = await q.getHooksListing();
    assert.deepEqual(listing.policy,{disabledByPolicy:false,managedOnly:false,pluginOnly:false,allDisabled:false,policyHookCount:0});
    assert.ok(listing.eventCatalog.some(event => event.name === 'PreToolUse' && event.supportsMatcher));
    if (bare) {
      assert.ok(listing.bareMode.exitHint.includes('--bare'));
      assert.deepEqual(listing.hooks.map(row => [row.commandText,row.disabled]),[[launchCommand,true],['printf shared',true]]);
      return;
    }
    assert.equal(listing.bareMode,undefined);
    assert.deepEqual(listing.events.map(event => [event.name,event.hookCount]),[['PreToolUse',5]]);
    assert.deepEqual(listing.hooks.map(row => row.matcher),['','Read','Write','Write','Edit|Write']);
    assert.deepEqual(listing.hooks.map(row => row.source),['userSettings','userSettings','userSettings','flagSettings','flagSettings']);
    const write = listing.hooks.find(row => row.matcher === 'Write');
    assert.equal(write.commandText,'printf fixture\nsecond\\u001brow');
    assert.equal(write.displayText,'printf fixture␤second\\u001brow');
    assert.equal(write.timeout,12);
    assert.equal(write.runsInBackground,true);
    const http = listing.hooks.find(row => row.type === 'http');
    assert.equal(http.commandText,'');
    assert.equal(http.contentLabel,'URL');
    assert.doesNotMatch(JSON.stringify(listing),/FIXTURE_QUERY|FIXTURE_SECRET/);

    await q.applyFlagSettings({hooks:{SessionStart:[{matcher:'startup',hooks:[{type:'command',command:'touch sdk-hook-executed'}]}]}});
    const updated = await q.getHooksListing();
    assert.deepEqual(updated.events.map(event => event.name),['PreToolUse','SessionStart']);
    assert.equal(updated.hooks.at(-1).commandText,'touch sdk-hook-executed');
    await q.applyFlagSettings({hooks:null});
    assert.deepEqual(await q.getHooksListing(),listing);
  } finally {
    end?.();
    clearTimeout(timer);
    q.close();
    await reader.catch(() => {});
  }
}
try {
  await session(false);
  await session(true);
  assert.equal(requests,0);
  assert.equal(existsSync(join(work,'hook-executed')),false);
  assert.equal(existsSync(join(work,'sdk-hook-executed')),false);
  assert.equal(readFileSync(config,'utf8'),fixtureConfig);
  assert.equal(readFileSync(userSettings,'utf8'),userData);
  console.log(JSON.stringify({sessions:2,requests,passed:true}));
} catch(error) {
  console.error(error);
  process.exitCode = 1;
} finally {
  server.closeAllConnections();
  await new Promise(resolve => server.close(resolve));
  rmSync(root,{recursive:true,force:true});
}
