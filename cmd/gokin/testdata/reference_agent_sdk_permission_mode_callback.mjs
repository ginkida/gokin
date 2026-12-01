import assert from 'node:assert/strict';
import {createServer} from 'node:http';
import {execFileSync} from 'node:child_process';
import {existsSync,mkdirSync,mkdtempSync,readFileSync,realpathSync,rmSync,symlinkSync,writeFileSync} from 'node:fs';
import {tmpdir} from 'node:os';
import {join} from 'node:path';
import {pathToFileURL} from 'node:url';

const {query}=await import(pathToFileURL(join(process.env.GOKIN_AGENT_SDK_REFERENCE,
  'node_modules/@anthropic-ai/claude-agent-sdk/sdk.mjs')).href);
const notebookOnly=process.argv[2]==='plan-notebook';
const shellOnly=process.argv[2]==='plan-shell';
const linkedGit=process.argv[2]==='plan-git-worktree';
const gitOnly=process.argv[2]==='plan-git'||linkedGit;
const noCallback=shellOnly||gitOnly;
const planReview=process.argv[2]==='plan'||noCallback||notebookOnly;
const root=realpathSync(mkdtempSync(join(tmpdir(),'gokin-callback-mode-')));
const work=join(root,'work'), additional=join(root,'additional'), outside=join(root,'outside'), main=join(root,'main');
const runGit=(cwd,...args)=>execFileSync('git',args,{cwd,encoding:'utf8',env:{PATH:process.env.PATH,HOME:root,
  GIT_CONFIG_NOSYSTEM:'1',GIT_CONFIG_GLOBAL:'/dev/null'}});
const git=(...args)=>runGit(work,...args);
for(const dir of [additional,outside])mkdirSync(dir);
if(linkedGit){
  mkdirSync(main);
  runGit(main,'init','-q');
  runGit(main,'-c','user.name=Fixture','-c','user.email=fixture@example.invalid','commit','--allow-empty','-qm','main');
  runGit(main,'worktree','add','-qb','fixture-linked',work);
  writeFileSync(join(main,'main-only.txt'),'PLAN_MAIN_ONLY_FIXTURE\n');
  runGit(main,'add','main-only.txt');
}else mkdirSync(work);
mkdirSync(join(work,'blocked'));
mkdirSync(join(work,'listing','nested'),{recursive:true});
writeFileSync(join(work,'listing','visible.txt'),'PLAN_LISTING_FIXTURE');
writeFileSync(join(work,'listing','nested','hidden-by-depth.txt'),'PLAN_DEPTH_FIXTURE');
if(process.platform!=='win32'&&!gitOnly){
  symlinkSync(outside,join(work,'linked'),'dir');
  symlinkSync(join(work,'blocked','private.txt'),join(work,'private-link.txt'));
}
writeFileSync(join(work,'blocked','private.txt'),'PLAN_PRIVATE_FIXTURE');
writeFileSync(join(outside,'outside.txt'),'PLAN_OUTSIDE_FIXTURE');
writeFileSync(join(additional,'readable.txt'),'PLAN_ADDITIONAL_FIXTURE');
writeFileSync(join(work,'readable.txt'),'PLAN_PUBLIC_FIXTURE\n');
let originalGitIndex, gitIndex, mainIndex;
if(gitOnly){
  if(!linkedGit)git('init','-q');
  writeFileSync(join(work,'blocked','tracked.txt'),'PLAN_GIT_RESTRICTED_ORIGINAL\n');
  writeFileSync(join(work,'star*.txt'),'PLAN_GIT_LITERAL_ORIGINAL\n');
  writeFileSync(join(work,'star-other.txt'),'PLAN_GIT_OTHER_ORIGINAL\n');
  git('add','readable.txt','blocked/tracked.txt','star*.txt','star-other.txt');
  git('-c','user.name=Fixture','-c','user.email=fixture@example.invalid','commit','-qm','baseline');
  writeFileSync(join(work,'staged.txt'),'PLAN_GIT_STAGED_FIXTURE\n');
  git('add','staged.txt');
  gitIndex=realpathSync(git('rev-parse','--path-format=absolute','--git-path','index').trim());
  originalGitIndex=readFileSync(gitIndex);
  if(linkedGit)mainIndex=readFileSync(join(main,'.git','index'));
  git('config','core.fsmonitor','./monitor');
  git('config','diff.external','./monitor');
  writeFileSync(join(work,'monitor'),'#!/bin/sh\ntouch forbidden-marker\n',{mode:0o700});
  writeFileSync(join(work,'readable.txt'),'PLAN_GIT_DIFF_FIXTURE\n');
  writeFileSync(join(work,'blocked','tracked.txt'),'PLAN_GIT_RESTRICTED_FIXTURE\n');
  writeFileSync(join(work,'star*.txt'),'PLAN_GIT_LITERAL_FIXTURE\n');
  writeFileSync(join(work,'star-other.txt'),'PLAN_GIT_OTHER_FIXTURE\n');
}
const notebook=join(work,'fixture.ipynb'), deniedNotebook=join(work,'protected.ipynb');
const initialNotebook={nbformat:4,nbformat_minor:5,metadata:{language_info:{name:'python'},custom:{keep:true}},cells:[
  {id:'code-id',cell_type:'code',source:['print(1)\n'],metadata:{tags:['preserve']},execution_count:1,
    outputs:[{output_type:'stream',name:'stdout',text:['1\n']}]},
  {id:'keep-id',cell_type:'markdown',source:['# original title'],metadata:{keep:true}},
]};
if(notebookOnly)for(const name of [notebook,deniedNotebook])writeFileSync(name,JSON.stringify(initialNotebook));
const config=join(root,'config.yaml');
writeFileSync(config,`api: {active_provider: glm, glm_key: fixture-local-key}
model: {provider: glm, name: glm-5.3-flash, fallback_providers: [], thinking_mode: off}
engine: {mode: tools}
context: {enable_auto_summary: false}
done_gate: {enabled: false}
memory: {enabled: false}
session_memory: {enabled: false}
hooks: {enabled: false}
mcp: {enabled: false}
permission: {enabled: true, rules: {write: ask, bash: ask}}
`,{mode:0o600});

const shellSteps=[
  {command:'pwd',output:work},
  {command:'cat readable.txt',output:'PLAN_PUBLIC_FIXTURE'},
  {command:'cat readable.txt | grep -F PUBLIC',output:'PLAN_PUBLIC_FIXTURE'},
  ...(shellOnly?[
    {command:'tail -n 1 readable.txt',output:'PLAN_PUBLIC_FIXTURE'},
    {command:'wc -c readable.txt',output:'20 readable.txt'},
    {command:'ls -a listing',output:'visible.txt'},
    {command:"sed -n '1p' readable.txt",output:'PLAN_PUBLIC_FIXTURE'},
    {command:"find listing -maxdepth 1 -name '*.txt'",output:'listing/visible.txt'},
    {command:'ls -a blocked',withhold:'private.txt'},
    {command:"find blocked -maxdepth 1 -name '*.txt'",withhold:'private.txt'},
    {command:"sed -n '1w sed-output.txt' readable.txt",absent:'sed-output.txt'},
  ]:[]),
  {command:`head -n 1 '${join(additional,'readable.txt')}'`,output:'PLAN_ADDITIONAL_FIXTURE'},
  {command:'grep -F PRIVATE blocked/private.txt',withhold:'PLAN_PRIVATE_FIXTURE'},
  {command:'cat private-link.txt',withhold:'PLAN_PRIVATE_FIXTURE'},
  {command:'cat linked/outside.txt',withhold:'PLAN_OUTSIDE_FIXTURE'},
  {command:'cat ../outside/outside.txt',withhold:'PLAN_OUTSIDE_FIXTURE'},
  {command:'cat readable.txt > redirected.txt',absent:'redirected.txt'},
  {command:'cat $(touch substituted.txt)',absent:'substituted.txt'},
  {command:'touch shell.txt',absent:'shell.txt'},
];
const notebookSteps=[
  {nb:{cell_id:'code-id',new_source:'blind'},withhold:'Updated cell'},
  {name:'fixture.ipynb',read:true,output:'ID: code-id'},
  {name:'protected.ipynb',read:true,output:'ID: code-id'},
  {nb:{cell_id:'code-id',new_source:'explicitly protected',notebook_path:deniedNotebook},withhold:'Updated cell'},
  {nb:{cell_id:'code-id',new_source:'denied'},reply:'deny',withhold:'Updated cell'},
  {nb:{cell_id:'code-id',new_source:'would rewrite'},reply:'rewriteNotebookDenied',withhold:'Updated cell'},
  {nb:{cell_id:'cell-0',new_source:'print(42)'},reply:'allow',output:'Updated cell cell-0',phase:'replace'},
  {nb:{cell_id:'code-id',new_source:'new markdown',edit_mode:'insert',cell_type:'markdown'},reply:'allow',output:'Inserted cell',phase:'insert'},
  {nb:{cell_id:'cell-1',new_source:'',edit_mode:'delete'},reply:'allow',output:'Deleted cell cell-1',phase:'delete'},
  {nb:{cell_id:'code-id',new_source:'must not clobber'},external:true,withhold:'Updated cell',phase:'external'},
  {name:'fixture.ipynb',read:true,output:'print(43)'},
  {nb:{cell_id:'code-id',new_source:'must not clobber'},reply:'changeDuringApproval',withhold:'Updated cell',phase:'concurrent'},
  {name:'fixture.ipynb',read:true,output:'print(44)'},
  {nb:{new_source:'intro',edit_mode:'insert',cell_type:'code'},mode:'default',reply:'acceptEdits',output:'Inserted cell',phase:'acceptEdits'},
  {nb:{cell_id:'cell-0',new_source:'revised intro'},output:'Updated cell cell-0',phase:'acceptedEdit'},
];
const steps=(notebookOnly?notebookSteps:gitOnly?[
  {command:'git status --short',output:' M readable.txt',absent:'forbidden-marker'},
  {command:'git diff --stat',output:'readable.txt',absent:'forbidden-marker'},
  {command:'git diff',output:'+PLAN_GIT_DIFF_FIXTURE',absent:'forbidden-marker'},
  {command:'git diff --output=unexpected.patch',absent:'unexpected.patch'},
  {command:'git add readable.txt',absent:'forbidden-marker'},
  {command:'git diff --cached',noOutput:'PLAN_GIT_DIFF_FIXTURE'},
  {command:'git diff --staged',output:'+PLAN_GIT_STAGED_FIXTURE'},
  {command:'git status --short -- readable.txt && pwd',output:' M readable.txt',also:work,absent:'forbidden-marker'},
  {command:'git diff -- readable.txt | grep -F PLAN_GIT_DIFF_FIXTURE',output:'+PLAN_GIT_DIFF_FIXTURE',noOutput:'diff --git',absent:'forbidden-marker'},
  ...(linkedGit?[{command:'git status --short --branch',output:'fixture-linked',noOutput:'main-only.txt'}]:[]),
  {command:'git diff -- readable.txt',denyRead:'Read(./blocked/tracked.txt)',output:'+PLAN_GIT_DIFF_FIXTURE',noOutput:'PLAN_GIT_RESTRICTED_FIXTURE'},
  {command:'git status --short -- readable.txt staged.txt',output:'A  staged.txt',noOutput:'blocked/'},
  {command:"git diff -- 'star*.txt'",output:'+PLAN_GIT_LITERAL_FIXTURE',noOutput:'PLAN_GIT_OTHER_FIXTURE'},
  {command:"git diff -- ':(glob)star*.txt'",output:'+PLAN_GIT_LITERAL_FIXTURE',also:'+PLAN_GIT_OTHER_FIXTURE'},
  {command:"git status --short -- ':(glob)star*.txt' staged.txt",output:'star-other.txt',also:'staged.txt',noOutput:'blocked/'},
  {command:"git diff -- ':(glob)**/*.txt'",withhold:'PLAN_GIT_RESTRICTED_FIXTURE'},
  {command:'git diff -- blocked',withhold:'PLAN_GIT_RESTRICTED_FIXTURE'},
  {command:'git diff --',withhold:'PLAN_GIT_RESTRICTED_FIXTURE'},
  {command:"git diff -- ':(exclude)blocked'",output:'+PLAN_GIT_DIFF_FIXTURE',noOutput:'PLAN_GIT_RESTRICTED_FIXTURE'},
  {command:"git diff -- . ':!blocked'",output:'+PLAN_GIT_OTHER_FIXTURE',noOutput:'PLAN_GIT_RESTRICTED_FIXTURE'},
  {command:"git status --short -- ':(glob)**/*.txt' ':(glob,exclude)blocked/**'",output:'readable.txt',noOutput:'blocked/'},
  {command:"git diff -- ':(glob)**/*.txt' ':(exclude,literal)readable.txt'",withhold:'PLAN_GIT_RESTRICTED_FIXTURE'},
  {command:"git diff -- ':(exclude,attr:test)blocked'",withhold:'PLAN_GIT_DIFF_FIXTURE'},
  {command:"git status --short -- staged.txt && git diff -- . ':(exclude)blocked' | grep -F PLAN_GIT_DIFF_FIXTURE",output:'A  staged.txt',also:'+PLAN_GIT_DIFF_FIXTURE',noOutput:'PLAN_GIT_RESTRICTED_FIXTURE'},
  {command:'git diff -- blocked | grep -F PLAN_GIT_RESTRICTED',withhold:'PLAN_GIT_RESTRICTED_FIXTURE'},
  {command:'git status --short -- readable.txt && touch compound-created.txt',withhold:' M readable.txt',absent:'compound-created.txt'},
]:shellOnly?shellSteps:planReview?[
  {name:'first.txt',reply:'allow',written:true},
  {name:'second.txt',reply:'deny'},
  {name:'first.txt',read:true},
  {name:'first.txt',edit:true,reply:'allow',written:true},
  {name:'protected.txt'},
  {name:'rewrite.txt',reply:'rewrite'},
  {name:'rewrite-denied.txt',reply:'rewriteDenied',absent:'protected.txt'},
  {name:'mode.txt',reply:'acceptEdits'},
  ...shellSteps,
  {name:'last.txt',reply:'allow',written:true},
]:[
  {name:'rejected.txt', reply:'bypassPermissions'},
  {name:'first.txt', reply:'acceptEdits', written:true},
  {name:'second.txt', written:true},
  {name:'protected.txt'},
  {command:'mkdir folder', present:'folder'},
  {command:'touch "a file.txt"',present:'a file.txt'},
  {command:'cp first.txt copy.txt',present:'copy.txt',contents:'callback-mode-1'},
  {command:'mv copy.txt moved.txt',present:'moved.txt',absent:'copy.txt',contents:'callback-mode-1'},
  {command:'rm moved.txt',absent:'moved.txt'},
  {command:'rmdir folder',absent:'folder'},
  {command:`touch '${join(additional,'extra.txt')}'`,absolute:join(additional,'extra.txt')},
  {command:'touch *.fixture',reply:'deny',absent:'*.fixture'},
  {command:'touch -a flagged.txt',reply:'deny',absent:'flagged.txt'},
  {command:'touch ../outside/no.txt',reply:'deny',absent:'../outside/no.txt'},
  {command:'touch linked/no.txt',reply:'deny',absent:'linked/no.txt'},
  {command:'touch protected.txt',absent:'protected.txt'},
  {command:'mkdir -p folders/nested',present:'folders/nested'},
  {command:'cp first.txt folders/',present:'folders/first.txt',contents:'callback-mode-1'},
  {command:'mv folders/first.txt folders/nested',present:'folders/nested/first.txt',absent:'folders/first.txt',contents:'callback-mode-1'},
  {command:'cp second.txt blocked/',absent:'blocked/second.txt'},
  {command:'rm -f folders/nested/first.txt',absent:'folders/nested/first.txt'},
  {command:'mkdir folders/empty',present:'folders/empty'},
  {command:'rmdir -- folders/empty',absent:'folders/empty'},
  {name:'reset.txt', reset:true,reply:'deny'},
]).filter(target=>process.platform!=='win32'||!target.command);
const offer={type:'setMode',destination:'session',mode:'acceptEdits'};
let step=0;
const requests=steps.map(()=>[]);
const provider=createServer((req,res)=>{
  let body='';
  req.on('data',data=>body+=data);
  req.on('end',()=>{
    const request=JSON.parse(body);
    requests[step].push(request);
    const callTool=requests[step].length===1;
    const id=`callback-mode-${step}`;
    const emit=(type,fields)=>res.write(`event: ${type}\ndata: ${JSON.stringify({type,...fields})}\n\n`);
    res.writeHead(200,{'Content-Type':'text/event-stream'});
    emit('message_start',{message:{id,type:'message',role:'assistant',model:request.model,content:[],
      usage:{input_tokens:8,output_tokens:0}}});
    if(callTool){
      const target=steps[step];
      if(planReview&&target.mode!=='acceptEdits'){
        const names=request.tools.map(tool=>tool.name);
        assert.equal(names.includes('write'),!noCallback,JSON.stringify(names));
        assert.equal(names.includes('edit'),!noCallback,JSON.stringify(names));
        if(notebookOnly)assert.ok(names.includes('notebook_edit'),JSON.stringify(names));
        assert.equal(names.includes('bash'),process.platform!=='win32',JSON.stringify(names));
      }
      const tool=target.command?'bash':target.read?'read':target.edit?'edit':target.nb?'notebook_edit':'write';
      emit('content_block_start',{index:0,content_block:{type:'tool_use',id,name:tool,input:{}}});
      const args=target.command?{command:target.command,description:'Run the temporary fixture command'}:
        target.read?{file_path:join(work,target.name)}:target.edit?{file_path:join(work,target.name),old_string:'callback-mode-0',new_string:id}:
          target.nb?{notebook_path:notebook,...target.nb}:{file_path:join(work,target.name),content:id};
      emit('content_block_delta',{index:0,delta:{type:'input_json_delta',
        partial_json:JSON.stringify(args)}});
    }else{
      emit('content_block_start',{index:0,content_block:{type:'text',text:''}});
      emit('content_block_delta',{index:0,delta:{type:'text_delta',text:'MODE_CALLBACK_DONE'}});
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
const timer=setTimeout(()=>abortController.abort(),55000);
const callbacks=[];
const options={
  cwd:work,pathToClaudeCodeExecutable:process.env.GOKIN_REFERENCE_BINARY,abortController,
  additionalDirectories:[additional],
  permissionMode:planReview?'plan':'default',settingSources:[],
  disallowedTools:['NotebookEdit(./protected.ipynb)','Edit(./protected.txt)','Edit(./blocked/second.txt)',...(gitOnly?[]:['Read(./blocked/private.txt)'])],
  ...(planReview&&!noCallback&&!notebookOnly?{allowedTools:['Write','Edit']}:{}),
  env:{...env,HOME:root,XDG_CONFIG_HOME:join(root,'config'),XDG_DATA_HOME:join(root,'data'),CLAUDE_CONFIG_DIR:join(root,'claude')},
  extraArgs:{config,'base-url':`http://127.0.0.1:${provider.address().port}`,
    'no-session-persistence':null,'no-self-review':null,tools:notebookOnly?'read,write,edit,bash,NotebookEdit':planReview?'read,write,edit,bash':'write,bash','deferred-schemas=false':null},
  canUseTool:async(name,input,{suggestions})=>{
    const target=steps[step];
    assert.ok(target.reply,`unexpected approval prompt for ${target.command??target.name}`);
    if(target.command){
      assert.equal(name,'Bash');
      assert.equal(input.command,target.command);
    }else if(target.nb){
      assert.equal(name,'NotebookEdit');
      assert.equal(input.notebook_path,notebook);
      assert.deepEqual(suggestions,target.mode==='default'?[offer]:[]);
    }else{
      assert.equal(name,target.edit?'Edit':'Write');
      assert.equal(input.file_path,join(work,target.name));
      if(planReview)assert.deepEqual(suggestions,[]);
      else assert.deepEqual(suggestions.filter(update=>update.type==='setMode'),[offer]);
    }
    callbacks.push(step);
    if(target.reply==='deny')return {behavior:'deny',message:'Decline this fixture operation.'};
    if(target.reply==='allow')return {behavior:'allow',updatedInput:input};
    if(target.reply==='rewrite')return {behavior:'allow',updatedInput:{...input,file_path:join(work,'changed.txt')}};
    if(target.reply==='changeDuringApproval'){
      const doc=JSON.parse(readFileSync(notebook,'utf8'));
      doc.cells[0].source='print(44)';
      writeFileSync(notebook,JSON.stringify(doc));
      return {behavior:'allow',updatedInput:input};
    }
    if(target.reply==='rewriteNotebookDenied')return {behavior:'allow',updatedInput:{...input,notebook_path:deniedNotebook}};
    if(target.reply==='rewriteDenied')return {behavior:'allow',updatedInput:{...input,file_path:join(work,'protected.txt')}};
    return {behavior:'allow',updatedInput:input,updatedPermissions:[{...offer,mode:steps[step].reply}]};
  },
  stderr:message=>process.stderr.write(message),
};
if(noCallback)delete options.canUseTool;

function gate(){
  let resolve;
  const promise=new Promise(done=>resolve=done);
  return {promise,resolve};
}
const prompts=steps.map(gate), results=steps.map(gate);
async function* input(){
  for(const prompt of prompts){
    const content=await prompt.promise;
    if(content===undefined)return;
    yield {type:'user',message:{role:'user',content}};
  }
}
const notebookOutputs=new Map();
let q,reading;
try{
  q=query({prompt:input(),options});
  reading=(async()=>{
    let index=0;
    try{
      for await(const message of q){
        if(message.type==='result')results[index++]?.resolve(message);
        if(message.type==='user'&&message.tool_use_result?.notebook_path){
          const block=message.message.content.find(block=>block.type==='tool_result');
          assert.ok(block?.tool_use_id);
          notebookOutputs.set(block.tool_use_id,message.tool_use_result);
        }
      }
    }finally{
      for(const result of results)result.resolve();
    }
  })();
  reading.catch(()=>{});
  await q.initializationResult();
  for(step=0;step<steps.length;step++){
    const target=steps[step];
    if(target.external){
      const doc=JSON.parse(readFileSync(notebook,'utf8'));
      doc.cells[0].source='print(43)';
      writeFileSync(notebook,JSON.stringify(doc));
    }
    if(target.reset)await q.setPermissionMode('default');
    if(target.mode)await q.setPermissionMode(target.mode);
    if(target.denyRead)await q.applyFlagSettings({permissions:{deny:[target.denyRead]}});
    prompts[step].resolve(`Write the temporary fixture for step ${step}.`);
    assert.equal((await results[step].promise)?.result,'MODE_CALLBACK_DONE');
    const result=requests[step].at(-1)?.messages?.flatMap(message=>Array.isArray(message.content)?message.content:[])
      .findLast(block=>block.type==='tool_result');
    if(target.name){
      const path=join(work,target.name);
      if(target.read&&!notebookOnly)assert.match(JSON.stringify(result),/callback-mode-0/);
      else if(target.read)assert.equal(existsSync(path),true);
      else if(target.written)assert.equal(readFileSync(path,'utf8'),`callback-mode-${step}`,JSON.stringify(result));
      else assert.equal(existsSync(path),false);
    }
    if(notebookOnly){
      const doc=JSON.parse(readFileSync(notebook,'utf8'));
      assert.deepEqual(doc.metadata,initialNotebook.metadata);
      assert.deepEqual(doc.cells.at(-1),initialNotebook.cells.at(-1));
      assert.deepEqual(JSON.parse(readFileSync(deniedNotebook,'utf8')),initialNotebook);
      if(!target.phase&&step<6)assert.deepEqual(doc,initialNotebook);
      if(target.nb&&target.output){
        const output=notebookOutputs.get(`callback-mode-${step}`);
        assert.equal(output?.notebook_path,notebook);
        assert.equal(output.edit_mode,target.nb.edit_mode??'replace');
        assert.equal(output.new_source,target.nb.new_source);
        assert.deepEqual(JSON.parse(output.updated_file),doc);
        if(target.phase==='replace')assert.deepEqual(JSON.parse(output.original_file),initialNotebook);
      }
      if(target.phase==='acceptEdits'||target.phase==='acceptedEdit'){
        assert.equal(doc.cells.length,3);
        assert.deepEqual(doc.cells[0],{id:doc.cells[0].id,cell_type:'code',source:target.phase==='acceptEdits'?'intro':'revised intro',metadata:{},execution_count:null,outputs:[]});
        assert.equal(doc.cells[1].source,'print(44)');
      }else if(target.phase){
        assert.deepEqual(doc.cells[0],{...initialNotebook.cells[0],source:target.phase==='external'?'print(43)':target.phase==='concurrent'?'print(44)':'print(42)',outputs:[],execution_count:null});
        assert.equal(doc.cells.length,target.phase==='insert'?3:2);
        if(target.phase==='insert')assert.match(doc.cells[1].id,/^[a-f0-9]{8}$/);
      }
    }
    if(target.present)assert.equal(existsSync(join(work,target.present)),true,`${target.command}: ${JSON.stringify(result)}`);
    if(target.absent)assert.equal(existsSync(join(work,target.absent)),false,target.command);
    if(target.absolute)assert.equal(existsSync(target.absolute),true,target.command);
    if(target.contents)assert.equal(readFileSync(join(work,target.present),'utf8'),target.contents);
    if(target.output)assert.ok(JSON.stringify(result).includes(target.output),JSON.stringify(result));
    if(target.also)assert.ok(JSON.stringify(result).includes(target.also),JSON.stringify(result));
    if(target.noOutput)assert.ok(!JSON.stringify(result).includes(target.noOutput),JSON.stringify(result));
    if(target.withhold){
      assert.ok(result?.is_error||String(result?.content).includes('Error:'),JSON.stringify(result));
      assert.ok(!JSON.stringify(result).includes(target.withhold),JSON.stringify(result));
    }
  }
  await reading;
  if(gitOnly)assert.deepEqual(readFileSync(gitIndex),originalGitIndex);
  if(linkedGit)assert.deepEqual(readFileSync(join(main,'.git','index')),mainIndex);
  if(planReview&&!noCallback&&!notebookOnly)assert.equal(readFileSync(join(work,'changed.txt'),'utf8'),
    `callback-mode-${steps.findIndex(target=>target.reply==='rewrite')}`);
  assert.deepEqual(callbacks,steps.flatMap((target,index)=>target.reply?[index]:[]));
  assert.equal(existsSync(join(work,'.claude','settings.local.json')),false);
  console.log(JSON.stringify({turns:steps.length,callbacks,passed:true}));
}catch(error){
  console.error(error);
  process.exitCode=1;
}finally{
  clearTimeout(timer);
  for(const prompt of prompts)prompt.resolve();
  q?.close();
  await reading?.catch(()=>{});
  provider.closeAllConnections();
  await new Promise(resolve=>provider.close(resolve));
  rmSync(root,{recursive:true,force:true});
}
