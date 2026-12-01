import assert from 'node:assert/strict';
import {randomUUID} from 'node:crypto';
import {execFileSync} from 'node:child_process';
import {existsSync, mkdtempSync, mkdirSync, readFileSync, realpathSync, renameSync, rmdirSync, rmSync, symlinkSync, unlinkSync, utimesSync, writeFileSync} from 'node:fs';
import {createServer} from 'node:http';
import {tmpdir} from 'node:os';
import {join} from 'node:path';
import {pathToFileURL} from 'node:url';

const sdk = join(process.env.GOKIN_AGENT_SDK_REFERENCE, 'node_modules/@anthropic-ai/claude-agent-sdk/sdk.mjs');
const {query} = await import(pathToFileURL(sdk).href);
const httpHookCase = process.argv[2] === 'hook-http';
const customHookCase = httpHookCase || process.argv[2] === 'hook';
const root = realpathSync(mkdtempSync(join(tmpdir(), 'gokin-sdk-worktree-')));
const repo = join(root, 'repo');
mkdirSync(repo);
const git = (cwd, ...args) => execFileSync('/usr/bin/git', args, {cwd, encoding: 'utf8', env: {
  PATH: '/usr/bin:/bin', HOME: root, GIT_CONFIG_NOSYSTEM: '1', GIT_CONFIG_GLOBAL: '/dev/null',
}}).trim();
git(repo, 'init', '-qb', 'main');
writeFileSync(join(repo, 'tracked.txt'), 'committed version\n');
writeFileSync(join(repo, '.gitignore'), '*.fixture-local\n');
git(repo, 'add', 'tracked.txt', '.gitignore');
git(repo, '-c', 'user.name=Fixture', '-c', 'user.email=fixture@example.invalid', 'commit', '-qm', 'base');
const initialHead = git(repo, 'rev-parse', 'HEAD');
writeFileSync(join(repo, 'local.txt'), 'local commit beyond origin\n');
git(repo, 'add', 'local.txt');
git(repo, '-c', 'user.name=Fixture', '-c', 'user.email=fixture@example.invalid', 'commit', '-qm', 'local commit');
const localHead = git(repo, 'rev-parse', 'HEAD');
const sweepParent = mkdtempSync(join(root, 'gokin-agent-worktree-'));
const expiredCheckout = join(sweepParent, 'workspace');
git(repo, 'worktree', 'add', '--detach', expiredCheckout, initialHead);
const sweepOwner = join(sweepParent, 'worktree-owner');
writeFileSync(sweepOwner, 'gokin-subagent pid=1 run=fixture\n', {mode: 0o600});
writeFileSync(join(sweepParent, 'worktree-base'), initialHead + '\n', {mode: 0o600});
const expiredAt = new Date(Date.now() - 3 * 24 * 60 * 60 * 1000);
utimesSync(sweepOwner, expiredAt, expiredAt);
git(repo, 'update-ref', 'refs/remotes/origin/main', initialHead);
git(repo, 'symbolic-ref', 'refs/remotes/origin/HEAD', 'refs/remotes/origin/main');

mkdirSync(join(repo, 'nested'));
writeFileSync(join(repo, '.worktreeinclude'), 'selected.fixture-local\nvisible.txt\n');
writeFileSync(join(repo, 'selected.fixture-local'), 'selected worktree fixture\n');
writeFileSync(join(repo, 'unselected.fixture-local'), 'unselected worktree fixture\n');
writeFileSync(join(repo, 'visible.txt'), 'ordinary untracked fixture\n');
writeFileSync(join(repo, 'tracked.txt'), 'staged parent version\n');
git(repo, 'add', 'tracked.txt');
const indexPath = join(repo, '.git', 'index');
const sourceIndex = readFileSync(indexPath);
const remote = join(root, 'origin.git');
const reviewSource = join(root, 'review-source');
git(root, 'init', '--bare', remote);
git(root, 'clone', '--quiet', repo, reviewSource);
writeFileSync(join(reviewSource, 'tracked.txt'), 'head from a remote-only commit\n');
git(reviewSource, 'add', 'tracked.txt');
git(reviewSource, '-c', 'user.name=Fixture', '-c', 'user.email=fixture@example.invalid', 'commit', '-qm', 'review');
const reviewHead = git(reviewSource, 'rev-parse', 'HEAD');
git(reviewSource, 'push', remote, 'HEAD:refs/pull/42/head');
git(repo, 'remote', 'add', 'origin', remote);
const config = join(root, 'config.yaml');
writeFileSync(config, `api: {active_provider: glm, glm_key: fixture-local-key}
model: {provider: glm, name: glm-5.3-flash, fallback_providers: []}
engine: {mode: tools}
context: {enable_auto_summary: false}
done_gate: {enabled: false}
memory: {enabled: false}
session_memory: {enabled: false}
session: {enabled: true, auto_load: false}
hooks: {enabled: ${customHookCase}}
mcp: {enabled: false}
permission: {enabled: true, rules: {write: allow}}
`, {mode: 0o600});
const sessionId = randomUUID();
const data = join(root,'data');
const checkout = join(repo, '.claude', 'worktrees', 'launch+sdk');
const requests = [];
const notices = [];
const httpHookInputs = [];
let turn = 0;
const server = createServer((req, res) => {
  let body = '';
  req.on('data', chunk => body += chunk);
  req.on('end', () => {
    const request = JSON.parse(body);
    if (req.url === '/worktree-create' || req.url === '/protected-checkout') {
      httpHookInputs.push(request);
      res.writeHead(200, {'Content-Type': 'application/json'});
      res.end(JSON.stringify({continue: false, hookSpecificOutput: {
        hookEventName: 'WorktreeCreate',
        worktreePath: req.url === '/worktree-create' ? '../custom checkout' : '.',
      }}));
      return;
    }
    requests.push({turn, request});
    const first = requests.filter(row => row.turn === turn).length === 1;
    const call = turn === 0 ? {name: 'write', input: {file_path: 'generated.txt', content: 'child-only worktree write\n'}} :
      {name: 'read', input: {file_path: customHookCase || turn < 3 ? 'generated.txt' : turn === 5 ? 'local.txt' : 'tracked.txt'}};
    const id = `fixture-worktree-${turn}`;
    const emit = (type, fields) => res.write(`event: ${type}\ndata: ${JSON.stringify({type, ...fields})}\n\n`);
    res.writeHead(200, {'Content-Type': 'text/event-stream'});
    emit('message_start', {message: {id, role: 'assistant', type: 'message', model: request.model, content: [], usage: {input_tokens: 8, output_tokens: 0}}});
    if (first) {
      emit('content_block_start', {index: 0, content_block: {type: 'tool_use', id, name: call.name, input: {}}});
      emit('content_block_delta', {index: 0, delta: {type: 'input_json_delta', partial_json: JSON.stringify(call.input)}});
    } else {
      emit('content_block_start', {index: 0, content_block: {type: 'text', text: ''}});
      emit('content_block_delta', {index: 0, delta: {type: 'text_delta', text: 'WORKTREE_SDK_OK'}});
    }
    emit('content_block_stop', {index: 0});
    emit('message_delta', {delta: {stop_reason: first ? 'tool_use' : 'end_turn', stop_sequence: null}, usage: {output_tokens: 4}});
    emit('message_stop', {});
    res.end();
  });
});
await new Promise(resolve => server.listen(0, '127.0.0.1', resolve));
const env = Object.fromEntries(Object.entries(process.env).filter(([key]) =>
  !/(KEY|TOKEN|SECRET|PASSWORD|CREDENTIAL|AUTHORIZATION|CLAUDECODE)/i.test(key)));
const abortController = new AbortController();
const timer = setTimeout(() => abortController.abort(), 55000);
const options = {
  cwd: join(repo, 'nested'), pathToClaudeCodeExecutable: process.env.GOKIN_REFERENCE_BINARY, abortController,
  env: {...env, HOME: root, XDG_CONFIG_HOME: join(root, 'config'), XDG_DATA_HOME: data, CLAUDE_CONFIG_DIR: join(root, 'claude')},
  extraArgs: {config, worktree: 'launch/sdk', 'base-url': `http://127.0.0.1:${server.address().port}`,
    settings: '{"cleanupPeriodDays":1}', 'no-self-review': null, tools: 'read,write', 'deferred-schemas=false': null},
  stderr: message => {
    notices.push(message);
    process.stderr.write(message);
  },
  settingSources: [],
};
let q;
async function run(prompt, selection, expectedCheckout = checkout, expectedID = sessionId) {
  q = query({prompt, options: {...options, ...selection}});
  let init, result;
  try {
    for await (const message of q) {
      if (message.type === 'system' && message.subtype === 'init') init = message;
      if (message.type === 'result') result = message;
    }
    if (expectedCheckout !== null) assert.equal(init?.cwd, expectedCheckout, JSON.stringify(init));
    else assert.ok(init?.cwd.startsWith(join(repo, '.claude', 'worktrees') + '/session-'), JSON.stringify(init));
    assert.equal(result?.result, 'WORKTREE_SDK_OK', JSON.stringify(result));
    if (expectedID !== null) assert.equal(result.session_id, expectedID);
    return init.cwd;
  } finally {
    q.close();
  }
}
async function runCustomHook() {
  const launcher = join(root, 'plain');
  const custom = join(root, 'custom checkout');
  mkdirSync(launcher);
  mkdirSync(custom);
  const command = "cat >> hook-log; printf '\\n' >> hook-log; printf 'banner\\n../custom checkout\\n'";
  const handler = httpHookCase ? {type: 'http', url: `http://127.0.0.1:${server.address().port}/worktree-create`} : {type: 'command', command};
  const settings = JSON.stringify({hooks: {WorktreeCreate: [{matcher: '^never$', hooks: [handler]}]}});
  const extraArgs = {...options.extraArgs, settings};
  await run('Write only to the checkout created by the hook.', {sessionId, cwd: launcher, extraArgs}, custom);
  assert.equal(readFileSync(join(custom, 'generated.txt'), 'utf8'), 'child-only worktree write\n');
  assert.equal(existsSync(join(launcher, 'generated.txt')), false);
  assert.equal(existsSync(join(custom, '.git')), false);
  const hookLog = () => httpHookCase ? httpHookInputs : readFileSync(join(launcher, 'hook-log'), 'utf8').trim().split('\n').map(line => JSON.parse(line));
  const input = hookLog()[0];
  assert.equal(input.name, 'launch/sdk');
  assert.equal(input.cwd, launcher);
  assert.equal(input.session_id, sessionId);
  assert.equal(input.hook_event_name, 'WorktreeCreate');
  turn = 1;
  await run('Read the same custom checkout on explicit resume.', {resume: sessionId, cwd: launcher, extraArgs}, custom);
  assert.equal(hookLog().length, 2);
  assert.match(JSON.stringify(requests.at(-1).request.messages), /child-only worktree write/);
  turn = 2;
  const {worktree: _worktree, ...withoutWorktree} = extraArgs;
  await run('Resume directly within the checkout.', {resume: sessionId, cwd: custom, extraArgs: withoutWorktree}, custom);
  assert.equal(hookLog().length, 2);
  assert.match(JSON.stringify(requests.at(-1).request.messages), /child-only worktree write/);
  turn = 3;
  await run('Follow the saved hook checkout from the original launcher.', {
    resume: sessionId, cwd: launcher, extraArgs: withoutWorktree,
  }, custom);
  assert.equal(hookLog().length, 2);
  assert.match(JSON.stringify(requests.at(-1).request.messages), /child-only worktree write/);
  const beforeRefusal = requests.length;
  const invalidSettings = httpHookCase ? settings.replace('/worktree-create', '/protected-checkout') : settings.replace('../custom checkout', '.');
  await assert.rejects(run('Refuse the launch directory as the checkout.', {
    cwd: launcher, extraArgs: {...extraArgs, settings: invalidSettings},
  }, custom, null));
  await assert.rejects(run('Refuse resume from a different project.', {
    resume: sessionId, cwd: repo, extraArgs: withoutWorktree,
  }, custom, null));
  renameSync(launcher, launcher + '-original');
  mkdirSync(launcher);
  await assert.rejects(run('Refuse resume from a replacement launch directory.', {
    resume: sessionId, cwd: launcher, extraArgs: withoutWorktree,
  }, custom, null));
  rmdirSync(launcher);
  renameSync(launcher + '-original', launcher);
  renameSync(custom, custom + '-original');
  mkdirSync(custom);
  for (const cwd of [launcher, custom]) {
    await assert.rejects(run('Refuse resume into a replacement checkout.', {
      resume: sessionId, cwd, extraArgs: withoutWorktree,
    }, custom, null));
  }
  rmdirSync(custom);
  symlinkSync(join(root, 'absent'), custom);
  await assert.rejects(run('Refuse to treat a dangling symlink as a removed checkout.', {
    resume: sessionId, cwd: launcher, extraArgs: withoutWorktree,
  }, custom, null));
  assert.equal(requests.length, beforeRefusal);
  unlinkSync(custom);
  writeFileSync(join(launcher, 'generated.txt'), 'read from the launch directory\n');
  turn = 4;
  notices.length = 0;
  await run('Continue in the launcher after the custom checkout disappears.', {
    resume: sessionId, cwd: launcher, extraArgs: withoutWorktree,
  }, launcher);
  assert.match(notices.join(''), /worktree .* no longer exists/);
  assert.match(JSON.stringify(requests.at(-1).request.messages), /read from the launch directory/);
  assert.match(JSON.stringify(requests.at(-1).request.messages), /child-only worktree write/);
  mkdirSync(custom);
  turn = 5;
  notices.length = 0;
  await run('Keep using the restored launch directory.', {resume: sessionId, cwd: launcher, extraArgs: withoutWorktree}, launcher);
  assert.doesNotMatch(notices.join(''), /worktree .* no longer exists/);
  assert.equal(hookLog().length, 3);
  console.log(JSON.stringify({customWorktree: true, parentUnchanged: true, explicitResume: true, directResume: true, launchResume: true, removedCheckoutResumed: true, replacementsRefused: true, protectedCheckoutRefused: true, passed: true}));
}

async function runManagedWorktree() {
  await run('Make the SDK worktree fixture write.', {sessionId});
  assert.equal(existsSync(expiredCheckout), false, 'startup should sweep the aged clean subagent checkout');
  assert.equal(git(checkout, 'branch', '--show-current'), 'worktree-launch+sdk');
  assert.equal(readFileSync(join(checkout, 'tracked.txt'), 'utf8'), 'committed version\n');
  assert.equal(readFileSync(join(checkout, 'selected.fixture-local'), 'utf8'), 'selected worktree fixture\n');
  assert.equal(existsSync(join(checkout, 'unselected.fixture-local')), false);
  assert.equal(existsSync(join(checkout, 'visible.txt')), false);
  assert.equal(readFileSync(join(checkout, 'generated.txt'), 'utf8'), 'child-only worktree write\n');
  assert.equal(existsSync(join(repo, 'generated.txt')), false);
  assert.deepEqual(readFileSync(indexPath), sourceIndex);
  turn = 1;
  await run('Read the file from the resumed worktree.', {resume: sessionId});
  const resumed = requests.filter(row => row.turn === 1);
  assert.equal(resumed.length, 2);
  assert.match(JSON.stringify(resumed[0].request.messages), /Make the SDK worktree fixture write/);
  assert.match(JSON.stringify(resumed[1].request.messages), /child-only worktree write/);
  turn = 2;
  const {worktree: _worktree, ...withoutWorktree} = options.extraArgs;
  await run('Resume the same worktree by ID from the source repository.', {resume: sessionId, extraArgs: withoutWorktree});
  assert.match(JSON.stringify(requests.filter(row => row.turn === 2).at(-1).request.messages), /child-only worktree write/);
  const other = join(root, 'other');
  mkdirSync(other);
  git(other, 'init', '-qb', 'unrelated');
  const beforeRefusal = requests.length;
  await assert.rejects(run('Resume from an unrelated repository.', {cwd: other, resume: sessionId, extraArgs: withoutWorktree}));
  assert.equal(requests.length, beforeRefusal);
  turn = 3;
  const automatic = await run('Read the committed file in an unnamed worktree.', {extraArgs: {...options.extraArgs, worktree: null}}, null, null);
  assert.notEqual(automatic, checkout);
  assert.match(git(automatic, 'branch', '--show-current'), /^worktree-session-/);
  const autoRead = requests.filter(row => row.turn === 3);
  assert.equal(autoRead.length, 2);
  assert.match(JSON.stringify(autoRead[1].request.messages), /committed version/);
  turn = 4;
  const reviewCheckout = join(repo, '.claude', 'worktrees', 'pr-42');
  await run('Read the tracked file from the PR head.', {
    extraArgs: {...withoutWorktree, worktree: '#42'},
  }, reviewCheckout, null);
  assert.equal(git(reviewCheckout, 'rev-parse', 'HEAD'), reviewHead);
  assert.equal(git(reviewCheckout, 'branch', '--show-current'), 'worktree-pr-42');
  assert.equal(readFileSync(join(reviewCheckout, 'selected.fixture-local'), 'utf8'), 'selected worktree fixture\n');
  assert.match(JSON.stringify(requests.filter(row => row.turn === 4).at(-1).request.messages), /head from a remote-only commit/);
  assert.deepEqual(readFileSync(indexPath), sourceIndex);
  assert.equal(existsSync(join(repo,'.git','FETCH_HEAD')), false);
  turn = 5;
  const localCheckout = join(repo, '.claude', 'worktrees', 'use-local-head');
  await run('Read the file from the local-only commit.', {
    extraArgs: {...withoutWorktree, worktree: 'use-local-head', settings: '{"worktree":{"baseRef":"head"}}'},
  }, localCheckout, null);
  assert.equal(git(localCheckout, 'rev-parse', 'HEAD'), localHead);
  assert.equal(git(checkout, 'rev-parse', 'HEAD'), initialHead);
  assert.match(JSON.stringify(requests.filter(row => row.turn === 5).at(-1).request.messages), /local commit beyond origin/);
  git(reviewSource, 'push', remote, 'HEAD:refs/heads/main');
  git(root, '--git-dir', remote, 'symbolic-ref', 'HEAD', 'refs/heads/main');
  git(repo, 'fetch', 'origin');
  git(repo, 'remote', 'set-head', 'origin', 'main');
  turn = 6;
  await run('Read the refreshed named worktree.', {
    extraArgs: {...withoutWorktree, worktree: 'use-local-head', 'no-sandbox': null},
  }, localCheckout, null);
  assert.equal(git(localCheckout, 'rev-parse', 'HEAD'), reviewHead);
  assert.match(JSON.stringify(requests.filter(row => row.turn === 6).at(-1).request.messages), /head from a remote-only commit/);
  turn = 7;
  await run('Read the same dirty worktree after origin advances.', {
    extraArgs: {...withoutWorktree, worktree: 'launch/sdk', 'no-sandbox': null},
  }, checkout, null);
  assert.equal(git(checkout, 'rev-parse', 'HEAD'), initialHead);
  assert.equal(readFileSync(join(checkout, 'generated.txt'), 'utf8'), 'child-only worktree write\n');
  git(reviewSource, 'push', '--force', remote, initialHead + ':refs/heads/main');
  git(repo, 'fetch', 'origin');
  turn = 8;
  await run('Read the named worktree after the remote default branch was rewritten.', {
    extraArgs: {...withoutWorktree, worktree: 'use-local-head', 'no-sandbox': null},
  }, localCheckout, null);
  assert.equal(git(localCheckout, 'rev-parse', 'HEAD'), initialHead);
  assert.match(JSON.stringify(requests.filter(row => row.turn === 8).at(-1).request.messages), /committed version/);
  git(repo, 'worktree', 'remove', '--force', checkout);
  mkdirSync(checkout);
  const beforeReplacement = requests.length;
  await assert.rejects(run('Refuse the replacement directory.', {cwd: repo, resume: sessionId, extraArgs: withoutWorktree}));
  assert.equal(requests.length, beforeReplacement);
  rmSync(checkout, {recursive: true});
  const {tools: _tools, ...withoutToolOverride} = withoutWorktree;
  turn = 9;
  await run('Continue from the repository after the worktree was removed.', {cwd: repo, resume: sessionId, extraArgs: withoutToolOverride}, repo);
  assert.match(notices.join(''), /worktree .* no longer exists/);
  assert.match(JSON.stringify(requests.filter(row => row.turn === 9)[0].request.messages), /Make the SDK worktree fixture write/);
  assert.deepEqual(requests.filter(row => row.turn === 9)[0].request.tools.map(tool => tool.name).sort(), ['read', 'write']);
  assert.match(JSON.stringify(requests.filter(row => row.turn === 9).at(-1).request.messages), /staged parent version/);
  notices.length = 0;
  turn = 10;
  await run('Continue using the newly recorded workspace.', {cwd: repo, resume: sessionId, extraArgs: withoutToolOverride}, repo);
  assert.doesNotMatch(notices.join(''), /worktree .* no longer exists/);
  console.log(JSON.stringify({checkout: true, relativeWrite: true, unchangedSourceIndex: true, resumed: true, resumedByID: true, unrelatedResumeDenied: true, automatic: true, reviewHead: true, localHeadSetting: true, worktreeIncludes: true, cleanReuseRefreshed: true, dirtyReusePreserved: true, rewrittenDefaultRefreshed: true, removedWorktreeResumed: true, passed: true}));
}

try {
  if (customHookCase) await runCustomHook();
  else await runManagedWorktree();
} catch (error) {
  console.error(error);
  process.exitCode = 1;
} finally {
  clearTimeout(timer);
  q?.close();
  server.closeAllConnections();
  await new Promise(resolve => server.close(resolve));
  rmSync(root, {recursive: true, force: true});
}
