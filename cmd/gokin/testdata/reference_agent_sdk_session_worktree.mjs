import assert from 'node:assert/strict';
import {execFileSync} from 'node:child_process';
import {closeSync, existsSync, ftruncateSync, mkdtempSync, mkdirSync, openSync, readdirSync, readFileSync, realpathSync, rmSync, writeFileSync, writeSync} from 'node:fs';
import {createServer} from 'node:http';
import {tmpdir} from 'node:os';
import {join} from 'node:path';
import {pathToFileURL} from 'node:url';

const sdk = join(process.env.GOKIN_AGENT_SDK_REFERENCE, 'node_modules/@anthropic-ai/claude-agent-sdk/sdk.mjs');
const {query} = await import(pathToFileURL(sdk).href);
const root = realpathSync(mkdtempSync(join(tmpdir(), 'gokin-sdk-session-worktree-')));
const repo = join(root, 'repo');
const checkout = join(repo, '.claude', 'worktrees', 'session-fixture');
const borrowed = join(repo, '.claude', 'worktrees', 'borrowed');
const discardSubmodule = process.argv[2] === 'discard-submodule';
mkdirSync(repo);
const gitAt = (cwd, ...args) => execFileSync('/usr/bin/git', args, {
  cwd, env: {PATH: '/usr/bin:/bin', HOME: root, GIT_CONFIG_NOSYSTEM: '1', GIT_CONFIG_GLOBAL: '/dev/null'},
});
const git = (...args) => gitAt(repo, ...args);
git('init', '-qb', 'main');
writeFileSync(join(repo, 'fixture.txt'), 'committed worktree fixture\n');
const notebook = {nbformat: 4, nbformat_minor: 5, metadata: {}, cells: [
  {id: 'fixture-cell', cell_type: 'markdown', metadata: {}, source: ['original notebook']},
]};
writeFileSync(join(repo, 'fixture.ipynb'), JSON.stringify(notebook));
mkdirSync(join(repo, 'nested'));
writeFileSync(join(repo, 'nested', 'tracked.txt'), 'nested fixture\n');
git('add', 'fixture.txt', 'fixture.ipynb', 'nested/tracked.txt');
git('-c', 'user.name=Fixture', '-c', 'user.email=fixture@example.invalid', 'commit', '-qm', 'base');
if (discardSubmodule) {
  const source = join(root, 'submodule-source');
  mkdirSync(source);
  gitAt(source, 'init', '-qb', 'main');
  gitAt(source, '-c', 'user.name=Fixture', '-c', 'user.email=fixture@example.invalid', 'commit', '--allow-empty', '-qm', 'submodule base');
  git('-c', 'protocol.file.allow=always', 'submodule', 'add', '--', source, 'deps/module');
  git('-c', 'user.name=Fixture', '-c', 'user.email=fixture@example.invalid', 'commit', '-qm', 'add submodule');
}
mkdirSync(join(repo, '.claude', 'worktrees'), {recursive: true});
git('worktree', 'add', '-qb', 'borrowed-fixture', borrowed);
writeFileSync(join(borrowed, 'fixture.txt'), 'borrowed checkout fixture\n');
writeFileSync(join(repo, 'fixture.txt'), 'launch checkout fixture\n');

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
permission: {enabled: true, rules: {enter_worktree: allow, exit_worktree: allow, git_status: allow, notebook_edit: allow, write: allow, edit: allow, bash: allow}}
`, {mode: 0o600});
const ownerResume = process.argv[2] === 'owner-resume';
const resume = process.argv[2] === 'resume' || ownerResume;
const deferred = resume || process.argv[2] === 'deferred';
const removal = process.argv[2] === 'removal';
const discardSwitched = process.argv[2] === 'discard-switched';
const discardLarge = process.argv[2] === 'discard-large';
const discard = process.argv[2] === 'discard' || discardSwitched || discardSubmodule || discardLarge;
const call = (name, input) => deferred ? {name: 'use_tool', input: {name, arguments: input}} : {name, input};
const read = call('read', {file_path: 'fixture.txt'});
const enter = call('enter_worktree', {name: 'session-fixture'});
const edit = call('edit', {file_path: 'fixture.txt', old_string: 'committed worktree fixture', new_string: 'edited inside selected worktree'});
const bash = command => call('bash', {command});
const exit = call('exit_worktree', {action: 'keep'});
const steps = [];
const step = (...calls) => steps.push(calls);
const mixed = step(enter, read);
const launchRead = step(read);
const launchShell = step(bash('cd nested && pwd'));
const launchShellPersisted = step(bash('pwd'));
const created = step(enter);
const enteredShell = step(bash('pwd && git branch --show-current'));
const refusedEdit = step(edit);
const selectedRead = step(read);
step(edit);
step(call('write', {file_path: 'generated.txt', content: 'created inside selected worktree\n'}));
const notebookRead = step(call('read', {file_path: 'fixture.ipynb'}));
const notebookEdit = step(call('notebook_edit', {notebook_path: join(checkout, 'fixture.ipynb'), cell_id: 'fixture-cell', new_source: 'edited notebook in selected worktree'}));
const edited = step(read);
const gitStatus = step(call('git_status', {}));
const shellWrite = step(bash("cd nested && echo 'shell write' > shell.txt && pwd"));
const selectedShell = step(bash('pwd'));
const stagedShellWrite = step(bash('git add -- shell.txt && git diff --cached --name-only'));
const switched = step(call('enter_worktree', {path: borrowed}));
const borrowedRead = step(read);
const borrowedShell = step(bash('pwd'));
const returned = step(exit);
const restoredShell = step(bash('pwd'));
const restoredRead = step(read);
step(call('write', {file_path: 'after-exit.txt', content: 'created in launch checkout\n'}));
step(enter);
const reopenedShell = step(bash('pwd'));
step(exit);
step();
const removalSteps = {};
const dirty = join(repo, '.claude', 'worktrees', 'dirty-fixture');
if (removal) {
  const remove = call('exit_worktree', {action: 'remove', discard_changes: false});
  steps.length = 0;
  step(bash('cd nested && pwd'));
  step(enter);
  removalSteps.clean = step(remove);
  removalSteps.restored = step(bash('pwd'));
  step(call('enter_worktree', {name: 'borrowed'}));
  removalSteps.borrowed = step(remove);
  removalSteps.stillBorrowed = step(read);
  step(exit);
  step(call('enter_worktree', {name: 'dirty-fixture'}));
  step(call('write', {file_path: 'dirty.txt', content: 'preserve this file\n'}));
  removalSteps.dirty = step(remove);
  removalSteps.discard = step(call('exit_worktree', {action: 'remove', discard_changes: true}));
  removalSteps.stillDirty = step(call('read', {file_path: 'dirty.txt'}));
  step(exit);
  step();
}
let confirmations = 0;
let alternateTip;
let submoduleTip;
const discardSteps = {};
const dirtyFile = join(dirty, 'dirty.txt');
const largeSize = 80 * 1024 * 1024;
const largeFiles = 10020;
const largeFile = join(dirty, 'large.bin');
if (discard) {
  steps.length = 0;
  step(call('enter_worktree', {name: 'dirty-fixture'}));
  step(call('write', {file_path: 'dirty.txt', content: 'before approval\n'}));
  const force = call('exit_worktree', {action: 'remove', discard_changes: true});
  discardSteps.denied = step(force);
  discardSteps.afterDenial = step(call('read', {file_path: 'dirty.txt'}));
  discardSteps.stale = step(force);
  discardSteps.afterMutation = step(call('read', {file_path: 'dirty.txt'}));
  discardSteps.approved = step(force);
  discardSteps.restored = step(bash('pwd'));
  step();
}
if (resume) steps.length = 0;
const requests = [];
const server = createServer(async (req, res) => {
  let body = '';
  for await (const chunk of req) body += chunk;
  const request = JSON.parse(body);
  const index = requests.push(request) - 1;
  if (discardSwitched && index === 1) {
    const commit = (...args) => gitAt(dirty, '-c', 'user.name=Fixture', '-c', 'user.email=fixture@example.invalid', 'commit', '--allow-empty', '-qm', ...args);
    commit('creation branch commit');
    gitAt(dirty, 'switch', '-qc', 'retained-fixture', 'main');
    commit('retained branch commit');
    alternateTip = gitAt(dirty, 'rev-parse', 'HEAD').toString();
  }
  if (discardSubmodule && index === 1) {
    gitAt(dirty, '-c', 'protocol.file.allow=always', 'submodule', 'update', '--init');
    const module = join(dirty, 'deps/module');
    gitAt(module, '-c', 'user.name=Fixture', '-c', 'user.email=fixture@example.invalid', 'commit', '--allow-empty', '-qm', 'local submodule commit');
    submoduleTip = gitAt(module, 'rev-parse', 'HEAD').toString();
    writeFileSync(join(module, 'untracked'), 'submodule work\n');
  }
  if (discardLarge && index === 1) {
    const bulk = join(dirty, 'bulk');
    mkdirSync(bulk);
    for (let i = 0; i < largeFiles; i++) writeFileSync(join(bulk, `file-${i}`), 'fixture\n');
    const file = openSync(largeFile, 'wx');
    try { ftruncateSync(file, largeSize); } finally { closeSync(file); }
  }
  const id = 'session-worktree-' + index;
  const calls = steps[index] ?? [];
  const emit = (type, fields) => res.write('event: ' + type + '\ndata: ' + JSON.stringify({type, ...fields}) + '\n\n');
  res.writeHead(200, {'Content-Type': 'text/event-stream'});
  emit('message_start', {message: {id, role: 'assistant', type: 'message', model: request.model, content: [], usage: {input_tokens: 8, output_tokens: 0}}});
  if (calls.length === 0) {
    emit('content_block_start', {index: 0, content_block: {type: 'text', text: ''}});
    emit('content_block_delta', {index: 0, delta: {type: 'text_delta', text: 'SESSION_WORKTREE_OK'}});
    emit('content_block_stop', {index: 0});
  }
  for (const [i, {name, input}] of calls.entries()) {
    emit('content_block_start', {index: i, content_block: {type: 'tool_use', id: id + '-' + i, name, input: {}}});
    emit('content_block_delta', {index: i, delta: {type: 'input_json_delta', partial_json: JSON.stringify(input)}});
    emit('content_block_stop', {index: i});
  }
  emit('message_delta', {delta: {stop_reason: calls.length ? 'tool_use' : 'end_turn', stop_sequence: null}, usage: {output_tokens: 4}});
  emit('message_stop', {});
  res.end();
});
await new Promise(resolve => server.listen(0, '127.0.0.1', resolve));
const abortController = new AbortController();
const timer = setTimeout(() => abortController.abort(), resume || discardLarge ? 80000 : 35000);
const env = Object.fromEntries(Object.entries(process.env).filter(([key]) =>
  !/(KEY|TOKEN|SECRET|PASSWORD|CREDENTIAL|AUTHORIZATION|CLAUDECODE)/i.test(key)));
const options = {
  cwd: repo, pathToClaudeCodeExecutable: process.env.GOKIN_REFERENCE_BINARY, abortController,
  env: {...env, HOME: root, XDG_CONFIG_HOME: join(root, 'config'), XDG_DATA_HOME: join(root, 'data'), CLAUDE_CONFIG_DIR: join(root, 'claude')},
  extraArgs: {config, 'base-url': 'http://127.0.0.1:' + server.address().port,
    'no-self-review': null, ...(resume ? {} : {'no-session-persistence': null}), ['deferred-schemas=' + deferred]: null,
    tools: 'EnterWorktree,ExitWorktree,read,git_status,write,edit,NotebookEdit,bash'},
  settingSources: [],
  ...(discard ? {canUseTool: async (name, input, options) => {
    assert.equal(name, 'ExitWorktree');
    assert.deepEqual(input, {action: 'remove', discard_changes: true});
    assert.match(options.decisionReason, /Permanently discard changes/);
    assert.ok(options.decisionReason.includes(dirty));
    if (discardSwitched) assert.match(options.decisionReason, /Branch "retained-fixture" and its commits will be kept/);
    if (discardSubmodule) assert.match(options.decisionReason, /Submodules contain 1 changed or untracked files.*Git data will be preserved/);
    assert.deepEqual(options.suggestions ?? [], []);
    confirmations++;
    if (confirmations === 1) return {behavior: 'deny', message: 'fixture denied discard'};
    if (confirmations === 2) {
      if (discardLarge) {
        const file = openSync(largeFile, 'r+');
        try { writeSync(file, Buffer.from([1]), 0, 1, largeSize - 1); } finally { closeSync(file); }
      } else {
        writeFileSync(dirtyFile, 'during approval\n');
      }
    }
    return {behavior: 'allow', updatedInput: input};
  }} : {}),
  stderr: message => process.stderr.write(message),
};
async function run(prompt, selection = {}) {
  const conversation = query({prompt, options: {...options, ...selection}});
  let result, init;
  try {
    for await (const message of conversation) {
      if (message.type === 'result') result = message;
      if (message.type === 'system' && message.subtype === 'init') init = message;
    }
    return {result, init};
  } finally {
    conversation.close();
  }
}
const latest = index => {
  const {messages} = requests[index];
  const results = messages.at(-1).content.filter(block => block.type === 'tool_result');
  assert.ok(results.length, JSON.stringify(messages.at(-1)));
  return JSON.stringify(results);
};
async function assertResume() {
  const {tools, ...resumeArgs} = options.extraArgs;
  const resumed = (id, cwd = repo) => ({resume: id, cwd, extraArgs: resumeArgs});
  step(bash('cd nested && pwd'));
  step(enter);
  step(bash('cd nested && pwd'));
  step(call('write', {file_path: 'persisted.txt', content: 'first process worktree fixture\n'}));
  step();
  const first = await run('Fixture starts the worktree and leaves it selected.');
  assert.equal(first.result?.result, 'SESSION_WORKTREE_OK', JSON.stringify(first));
  assert.ok(first.result?.session_id);

  const continuedRead = step(call('read', {file_path: 'persisted.txt'}));
  step();
  const continued = await run('Continue the active worktree from its launch checkout.', {continue: true, extraArgs: resumeArgs});
  assert.equal(continued.result?.session_id, first.result.session_id);
  assert.equal(continued.init?.cwd, checkout, JSON.stringify(continued.init));
  assert.match(latest(continuedRead), /first process worktree fixture/);

  const forkRead = step(read);
  step();
  const fork = await run('Fork the transcript in the launch checkout.', {
    ...resumed(first.result.session_id), forkSession: true,
  });
  assert.equal(fork.init?.cwd, repo, JSON.stringify(fork.init));
  assert.notEqual(fork.result?.session_id, first.result.session_id);
  assert.match(latest(forkRead), /launch checkout fixture/);

  const cwdRestored = step(bash('pwd'));
  const fileRestored = step(call('read', {file_path: 'persisted.txt'}));
  step(call('write', {file_path: 'resumed.txt', content: 'resumed process worktree fixture\n'}));
  step(exit);
  const cwdAfterExit = step(bash('pwd'));
  step();
  const second = await run('Resume from inside the saved worktree.', resumed(first.result.session_id, join(checkout, 'nested')));
  assert.equal(second.result?.result, 'SESSION_WORKTREE_OK', JSON.stringify(second));
  assert.equal(second.init?.cwd, checkout, JSON.stringify(second.init));
  assert.match(latest(fileRestored), /first process worktree fixture/);
  assert.ok(latest(cwdRestored).includes(join(checkout, 'nested')), latest(cwdRestored));
  assert.ok(latest(cwdAfterExit).includes(join(repo, 'nested')), latest(cwdAfterExit));
  assert.equal(readFileSync(join(checkout, 'resumed.txt'), 'utf8'), 'resumed process worktree fixture\n');
  assert.equal(existsSync(join(repo, 'resumed.txt')), false);

  const afterKeep = step(read);
  step();
  const third = await run('Continue after leaving the saved worktree.', {continue: true, extraArgs: resumeArgs});
  assert.equal(third.result?.session_id, first.result.session_id);
  assert.equal(third.init?.cwd, repo, JSON.stringify(third.init));
  assert.match(latest(afterKeep), /launch checkout fixture/);

  step(call('enter_worktree', {name: 'missing-fixture'}));
  step();
  const fourth = await run('Start a worktree that will be removed between processes.');
  assert.equal(fourth.result?.result, 'SESSION_WORKTREE_OK', JSON.stringify(fourth));
  const missing = join(repo, '.claude', 'worktrees', 'missing-fixture');
  git('worktree', 'remove', missing);
  const missingRead = step(read);
  step();
  const fallback = await run('Resume after the worktree was removed.', resumed(fourth.result.session_id));
  assert.equal(fallback.init?.cwd, repo, JSON.stringify(fallback.init));
  assert.match(latest(missingRead), /launch checkout fixture/);

  step(call('enter_worktree', {name: 'replacement-fixture'}));
  step();
  const saved = await run('Start a worktree that will be replaced between processes.');
  assert.equal(saved.result?.result, 'SESSION_WORKTREE_OK', JSON.stringify(saved));
  const replaced = join(repo, '.claude', 'worktrees', 'replacement-fixture');
  git('worktree', 'remove', replaced);
  git('worktree', 'add', '--detach', replaced);
  const rejected = [];
  const before = requests.length;
  let failed = false;
  try {
    const wrong = await run('The replacement must not be opened.', {
      ...resumed(saved.result.session_id), stderr: message => rejected.push(message),
    });
    failed = wrong.result?.is_error === true;
  } catch {
    failed = true;
  }
  assert.equal(failed, true);
  assert.match(rejected.join(''), /could not verify the saved active worktree identity/);
  assert.equal(requests.length, before);
  console.log(JSON.stringify({scenario: 'session-worktree-resume', requests: requests.length, passed: true}));
}

async function assertResumedOwnership() {
  const {tools, ...resumeArgs} = options.extraArgs;
  const resumed = id => ({resume: id, extraArgs: resumeArgs});
  const remove = call('exit_worktree', {action: 'remove'});
  step(enter);
  step();
  const created = await run('Create the clean worktree and keep the session active.');
  assert.equal(created.result?.result, 'SESSION_WORKTREE_OK');

  step(call('enter_worktree', {path: checkout}));
  step();
  const borrowedSession = await run('Borrow the same checkout in an independent session.');
  assert.notEqual(borrowedSession.result?.session_id, created.result.session_id);
  const refusedBorrower = step(remove);
  step(exit);
  step();
  const borrowerResumed = await run('Resume as the borrower and request removal.', resumed(borrowedSession.result.session_id));
  assert.equal(borrowerResumed.result?.result, 'SESSION_WORKTREE_OK');
  assert.match(latest(refusedBorrower), /does not own the worktree/);
  assert.ok(existsSync(checkout));

  const removedClean = step(remove);
  const restoredCwd = step(bash('pwd'));
  step();
  const ownerResumed = await run('Resume as the creator and remove the clean checkout.', resumed(created.result.session_id));
  assert.equal(ownerResumed.init?.cwd, checkout);
  assert.match(latest(removedClean), /removed worktree/);
  assert.ok(latest(restoredCwd).includes(repo));
  assert.equal(existsSync(checkout), false);
  assert.equal(git('branch', '--list', 'worktree-session-fixture').length, 0);

  step(call('enter_worktree', {name: 'dirty-fixture'}));
  step(call('write', {file_path: 'dirty.txt', content: 'resumed ownership fixture\n'}));
  step();
  const dirtyOwner = await run('Create an edited worktree in a persistent session.');
  assert.equal(dirtyOwner.result?.result, 'SESSION_WORKTREE_OK');

  const refusedDirty = step(remove);
  const discarded = step(call('exit_worktree', {action: 'remove', discard_changes: true}));
  step();
  let approvals = 0;
  const removedDirty = await run('Resume as the creator and approve discarding work.', {
    ...resumed(dirtyOwner.result.session_id),
    canUseTool: async (name, input, metadata) => {
      assert.equal(name, 'ExitWorktree');
      assert.equal(input.discard_changes, true);
      assert.ok(metadata.decisionReason.includes(dirty));
      approvals++;
      return {behavior: 'allow', updatedInput: input};
    },
  });
  assert.equal(removedDirty.result?.result, 'SESSION_WORKTREE_OK');
  assert.equal(approvals, 1);
  assert.match(latest(refusedDirty), /worktree changed since creation/);
  assert.match(latest(discarded), /removed worktree/);
  assert.equal(existsSync(dirty), false);
  assert.equal(git('branch', '--list', 'worktree-dirty-fixture').length, 0);
  console.log(JSON.stringify({scenario: 'session-worktree-owner-resume', requests: requests.length, approvals, passed: true}));
}
try {
  if (ownerResume) {
    await assertResumedOwnership();
  } else if (resume) {
    await assertResume();
  } else {
    const {result} = await run('Read from the launch and managed checkouts and keep the worktree.');
    assert.equal(result?.result, 'SESSION_WORKTREE_OK', JSON.stringify(result));
    assert.equal(requests.length, steps.length);
    const declarations = deferred ? ['read', 'tool_search', 'use_tool'] :
      ['read', 'enter_worktree', 'exit_worktree', 'git_status', 'write', 'edit', 'notebook_edit', 'bash'];
    for (const name of declarations) {
      assert.ok(requests[0].tools?.some(tool => tool.name === name), JSON.stringify(requests[0].tools));
    }
    if (!deferred) assert.equal(requests[0].tools.find(tool => tool.name === 'bash')?.input_schema?.properties?.run_in_background, undefined);
    if (removal) {
      assert.match(latest(removalSteps.clean), /removed worktree/);
      assert.ok(latest(removalSteps.restored).includes(join(repo, 'nested')), latest(removalSteps.restored));
      assert.match(latest(removalSteps.borrowed), /does not own the worktree/);
      assert.match(latest(removalSteps.stillBorrowed), /borrowed checkout fixture/);
      assert.match(latest(removalSteps.dirty), /worktree changed since creation/);
      assert.match(latest(removalSteps.discard), /requires an active approval host/);
      assert.match(latest(removalSteps.stillDirty), /preserve this file/);
      assert.equal(existsSync(checkout), false);
      assert.equal(git('branch', '--list', 'worktree-session-fixture').length, 0);
      assert.match(git('branch', '--list', 'borrowed-fixture').toString(), /borrowed-fixture/);
      assert.equal(readFileSync(join(borrowed, 'fixture.txt'), 'utf8'), 'borrowed checkout fixture\n');
      assert.equal(readFileSync(join(dirty, 'dirty.txt'), 'utf8'), 'preserve this file\n');
      console.log(JSON.stringify({scenario: 'session-worktree-removal', requests: requests.length, result: result.result}));
    } else if (discard) {
      assert.equal(confirmations, 3);
      assert.match(latest(discardSteps.denied), /fixture denied discard/);
      assert.match(latest(discardSteps.afterDenial), /before approval/);
      assert.match(latest(discardSteps.stale), /worktree changed after discard approval/);
      assert.match(latest(discardSteps.afterMutation), discardLarge ? /before approval|Unchanged since turn/ : /during approval/);
      if (discardLarge) assert.ok(latest(discardSteps.approved).includes(`Discarded ${largeFiles + 2} files`));
      else assert.match(latest(discardSteps.approved), discardSubmodule ? /Submodule Git data saved/ : /Discarded 1 files/);
      assert.ok(latest(discardSteps.restored).includes(repo), latest(discardSteps.restored));
      assert.equal(existsSync(dirty), false);
      assert.equal(git('branch', '--list', 'worktree-dirty-fixture').length, 0);
      if (discardSwitched) {
        assert.match(latest(discardSteps.approved), /1 additional commits/);
        assert.equal(git('rev-parse', 'refs/heads/retained-fixture').toString(), alternateTip);
      }
      if (discardSubmodule) {
        const recovery = join(repo, '.git', 'gokin-submodule-recovery');
        const records = readdirSync(recovery);
        assert.equal(records.length, 1);
        const archive = join(recovery, records[0]);
        assert.ok(latest(discardSteps.approved).includes(archive));
        const gitdir = '--git-dir=' + join(archive, 'modules/deps/module');
        assert.equal(git(gitdir, '--work-tree=' + repo, 'rev-parse', 'HEAD').toString(), submoduleTip);
        git(gitdir, '--work-tree=' + repo, 'cat-file', '-e', submoduleTip.trim() + '^{commit}');
      }
      console.log(JSON.stringify({scenario: 'session-worktree-' + process.argv[2], confirmations, requests: requests.length, result: result.result}));
    } else {
      assert.match(latest(mixed), /workspace controls must be requested alone/);
      assert.match(latest(launchRead), /launch checkout fixture/);
      assert.ok(latest(launchShell).includes(join(repo, 'nested')), latest(launchShell));
      assert.ok(latest(launchShellPersisted).includes(join(repo, 'nested')), latest(launchShellPersisted));
      assert.ok(latest(created).includes(checkout), latest(created));
      assert.ok(latest(enteredShell).includes(checkout), latest(enteredShell));
      assert.match(latest(enteredShell), /worktree-session-fixture/);
      assert.match(latest(refusedEdit), /read-before-edit/);
      assert.match(latest(selectedRead), /committed worktree fixture/);
      assert.match(latest(notebookRead), /fixture-cell/);
      assert.match(latest(notebookEdit), /edited notebook in selected worktree/);
      assert.match(latest(edited), /edited inside selected worktree/);
      assert.match(latest(gitStatus), /worktree-session-fixture/);
      assert.ok(latest(shellWrite).includes(join(checkout, 'nested')), latest(shellWrite));
      assert.ok(latest(selectedShell).includes(join(checkout, 'nested')), latest(selectedShell));
      assert.match(latest(stagedShellWrite), /nested\/shell\.txt/);
      assert.ok(latest(switched).includes(borrowed), latest(switched));
      assert.match(latest(borrowedRead), /borrowed checkout fixture/);
      assert.ok(latest(borrowedShell).includes(borrowed), latest(borrowedShell));
      assert.match(latest(returned), /kept worktree/);
      assert.ok(latest(restoredShell).includes(join(repo, 'nested')), latest(restoredShell));
      assert.match(latest(restoredRead), /launch checkout fixture/);
      assert.ok(latest(reopenedShell).includes(checkout) && !latest(reopenedShell).includes(join(checkout, 'nested')), latest(reopenedShell));
      assert.equal(readFileSync(join(repo, 'fixture.txt'), 'utf8'), 'launch checkout fixture\n');
      assert.equal(readFileSync(join(checkout, 'fixture.txt'), 'utf8'), 'edited inside selected worktree\n');
      assert.equal(readFileSync(join(checkout, 'generated.txt'), 'utf8'), 'created inside selected worktree\n');
      assert.equal(readFileSync(join(checkout, 'nested', 'shell.txt'), 'utf8'), 'shell write\n');
      assert.equal(existsSync(join(repo, 'nested', 'shell.txt')), false);
      assert.equal(gitAt(checkout, 'diff', '--cached', '--name-only').toString().trim(), 'nested/shell.txt');
      assert.equal(git('diff', '--cached', '--name-only').length, 0);
      assert.equal(readFileSync(join(repo, 'after-exit.txt'), 'utf8'), 'created in launch checkout\n');
      assert.equal(existsSync(join(repo, 'generated.txt')), false);
      assert.equal(existsSync(join(checkout, 'after-exit.txt')), false);
      assert.deepEqual(JSON.parse(readFileSync(join(repo, 'fixture.ipynb'), 'utf8')), notebook);
      const updatedNotebook = JSON.parse(readFileSync(join(checkout, 'fixture.ipynb'), 'utf8'));
      assert.match(updatedNotebook.cells[0].source.toString(), /edited notebook in selected worktree/);
      assert.equal(readFileSync(join(borrowed, 'fixture.txt'), 'utf8'), 'borrowed checkout fixture\n');
      assert.deepEqual(result.files_changed, [
        '.claude/worktrees/session-fixture/fixture.ipynb',
        '.claude/worktrees/session-fixture/fixture.txt',
        '.claude/worktrees/session-fixture/generated.txt',
        '.claude/worktrees/session-fixture/nested/shell.txt',
        'after-exit.txt',
      ]);
      console.log(JSON.stringify({scenario: 'session-worktree', deferred, requests: requests.length, result: result.result}));
    }
  }
} finally {
  clearTimeout(timer);
  await new Promise(resolve => server.close(resolve));
  rmSync(root, {recursive: true, force: true});
}
