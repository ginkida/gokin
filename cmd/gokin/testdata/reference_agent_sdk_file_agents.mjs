import assert from 'node:assert/strict';
import { execFileSync } from 'node:child_process';
import { existsSync, mkdirSync, mkdtempSync, readFileSync, realpathSync, rmSync, symlinkSync, unlinkSync, writeFileSync } from 'node:fs';
import { createServer } from 'node:http';
import { tmpdir } from 'node:os';
import { dirname, join } from 'node:path';
import { pathToFileURL } from 'node:url';

const { query } = await import(pathToFileURL(join(
  process.env.GOKIN_AGENT_SDK_REFERENCE, 'node_modules/@anthropic-ai/claude-agent-sdk/sdk.mjs',
)).href);
const root = realpathSync(mkdtempSync(join(tmpdir(), 'gokin-sdk-file-agents-')));
const repo = join(root, 'repo');
const work = join(repo, 'module');
const additional = join(root, 'additional');
const user = join(root, 'claude');
const config = join(root, 'fixture.yml');
const temp = join(root, 'real-temp');
const tempAlias = join(root, 'alias-temp');
mkdirSync(temp);
symlinkSync(temp, tempAlias, 'dir');
const env = Object.fromEntries(Object.entries(process.env).filter(
  ([key]) => !/(KEY|TOKEN|SECRET|PASSWORD|CREDENTIAL|AUTHORIZATION|CLAUDECODE|^GIT_)/i.test(key),
));
const isolated = { ...env, HOME: root, XDG_CONFIG_HOME: join(root, 'config'), XDG_DATA_HOME: join(root, 'data'), CLAUDE_CONFIG_DIR: user, TMPDIR: tempAlias };
const write = (file, content) => {
  mkdirSync(dirname(file), { recursive: true });
  writeFileSync(file, content, { mode: 0o600 });
};
const definition = (name, description, body, fields = '') =>
  `---\nname: ${name}\ndescription: ${description}\n${fields}---\n${body}\n`;
const mode = process.argv[2] ?? 'file-agents';
const fileAgents = mode === 'file-agents';
const dirtyWorktree = mode === 'worktree-agent-dirty';
const httpHookWorktree = mode === 'worktree-agent-hook-http';
const invalidSDKWorktree = mode === 'worktree-agent-hook-sdk-invalid';
const sdkHookWorktree = invalidSDKWorktree || mode === 'worktree-agent-hook-sdk';
const hookWorktree = httpHookWorktree || sdkHookWorktree || mode === 'worktree-agent-hook';
const hookCheckout = join(root, 'hook checkout');
const hookInput = join(root, 'worktree-hook.json');
const explicitWorktree = mode === 'worktree-agent' || mode === 'worktree-task' || dirtyWorktree || hookWorktree;
const invalidAgents = mode === 'inline-agents-invalid';
const selected = 'fixture-reader';
const expectedDescription = fileAgents || explicitWorktree ? 'Reads the selected fixture' : 'Launch-configured reader';
const expectedBody = fileAgents || explicitWorktree ? 'SELECTED_AGENT_PROMPT' : 'LAUNCH_CONFIGURED_AGENT';
const launchAgents = {
  [selected]: {
    description: expectedDescription, prompt: expectedBody,
    tools: ['Read', 'Write', 'Bash'], disallowedTools: ['Write', 'Bash'],
    model: 'haiku', effort: 'xhigh', maxTurns: 2,
  },
  'launch-only': { description: 'Launch-only agent', prompt: '', tools: [] },
};
const launchAgentsFile = join(root, 'agents.json');
write(launchAgentsFile, JSON.stringify(launchAgents));
const cliAgentSource = mode === 'inline-agents-flag' ? JSON.stringify(launchAgents)
  : mode === 'inline-agents-path' ? launchAgentsFile
  : mode === 'inline-agents-precedence' ? JSON.stringify({
    [selected]: { description: 'Shadowed CLI description', prompt: 'CLI_SHADOWED_PROMPT' },
    'cli-only': { description: 'CLI-only agent', prompt: '' },
  }) : undefined;
const agentsOption = ['inline-agents-sdk', 'inline-agents-precedence'].includes(mode) ? launchAgents : invalidAgents
  ? { ...launchAgents, 'invalid-fixture': { description: 'Unsupported config', prompt: '', memory: 'user' } }
  : undefined;
const selectedFile = join(work, '.claude', 'agents', 'nested', 'different-name.md');
const userFile = join(user, 'agents', 'nested', 'file.md');
const additionalFile = join(additional, '.claude', 'agents', 'extra.md');
write(config, [
  'api: {active_provider: glm, glm_key: fixture-local-key}',
  'model: {provider: glm, name: glm-5.3, fallback_providers: []}',
  'engine: {mode: tools}',
  'context: {enable_auto_summary: false}',
  'done_gate: {enabled: false}',
  'memory: {enabled: false}',
  'session_memory: {enabled: false}',
  'mcp: {enabled: false}',
  `hooks: {enabled: ${hookWorktree}}`,
].join('\n'));
write(join(work, 'sample.txt'), 'FILE_AGENT_READ_MARKER');
if (fileAgents) write(join(work, '.claude', 'rules', 'child.md'), '---\npaths: ["sample.txt"]\n---\nSCOPED_CHILD_RULE\n');
write(join(user, 'agents', 'reader.md'), definition(selected, 'User shadowed definition', 'USER_SHADOWED_PROMPT'));
write(userFile, definition('fixture-user', 'User catalog entry', 'User instructions'));
write(join(repo, '.claude', 'agents', 'reader.md'), definition(selected, 'Root shadowed definition', 'ROOT_SHADOWED_PROMPT'));
write(join(repo, '.claude', 'agents', 'root.md'), definition('fixture-repo', 'Repo catalog entry', 'Repo instructions'));
write(selectedFile,
  definition(selected, 'Reads the selected fixture', 'SELECTED_AGENT_PROMPT',
    (dirtyWorktree ? 'tools: Read, Write\nmaxTurns: 3\n' : 'tools: Read, Write, Bash\ndisallowedTools: [Write, Bash(git push *)]\nmaxTurns: 2\n') +
    'model: haiku\neffort: xhigh\n' +
    (mode.startsWith('worktree-agent') ? 'isolation: worktree\n' : '')));
write(join(work, '.claude', 'agents', 'ignore.md'), '# Documentation, not a definition');
write(join(work, '.claude', 'agents', 'unsafe.md'),
  definition('fixture-unsafe', 'Unsupported restriction', 'Unsafe fallback', 'tools: [Bash(echo fixture)]\n'));
write(additionalFile, definition('fixture-additional', 'Additional catalog entry', 'Additional instructions'));
write(join(root, '.claude', 'agents', 'outside.md'), definition('fixture-outside', 'Outside the repo', 'Outside instructions'));
symlinkSync(join(root, '.claude', 'agents', 'outside.md'), join(work, '.claude', 'agents', 'link.md'));
execFileSync('git', ['init', '-q'], { cwd: repo, env: isolated });
if (explicitWorktree) {
  execFileSync('git', ['add', '--', 'module/sample.txt'], { cwd: repo, env: isolated });
  execFileSync('git', ['-c', 'user.name=Fixture', '-c', 'user.email=fixture@example.invalid', 'commit', '-qm', 'fixture'],
    { cwd: repo, env: isolated });
}

const serverErrors = [];
const requests = [];
let worktreePath;
const server = createServer(async (req, res) => {
  try {
    let body = '';
    for await (const chunk of req) body += chunk;
    const request = JSON.parse(body);
    if (httpHookWorktree && req.url === '/create-agent-worktree') {
      write(hookInput, body);
      write(join(hookCheckout, 'sample.txt'), readFileSync(join(work, 'sample.txt')));
      res.writeHead(200, {'Content-Type': 'application/json'});
      res.end(JSON.stringify({hookSpecificOutput: {hookEventName: 'WorktreeCreate', worktreePath: hookCheckout}}));
      return;
    }
    assert.equal(req.headers['x-api-key'], 'fixture-local-key');
    requests.push(request);
    const index = requests.length;
    let content;
    switch (index) {
      case 1: {
        const task = request.tools.find(tool => tool.name === 'task');
        assert.ok(task, JSON.stringify(request.tools.map(tool => tool.name)));
        assert.ok(task.input_schema.properties.subagent_type.enum.includes(selected));
        assert.ok(task.description.includes(`fixture-reader: ${expectedDescription}`));
        content = { type: 'tool_use', id: 'task-file-agent', name: 'task',
          input: { subagent_type: selected, description: 'Read fixture file', prompt: 'Read sample.txt and report its content',
            ...(mode === 'worktree-task' ? { isolation: 'worktree' } : {}) } };
        break;
      }
      case 2: {
        if (invalidSDKWorktree) {
          assert.doesNotMatch(JSON.stringify(request.system), /SELECTED_AGENT_PROMPT/);
          assert.match(JSON.stringify(request.messages), /WorktreeCreate hook must return hookSpecificOutput/);
          content = {type: 'text', text: 'FILE_AGENT_REFERENCE_OK'};
          break;
        }
        assert.doesNotMatch(JSON.stringify(request), /SCOPED_CHILD_RULE/);
        const toolResults = request.messages.flatMap(message => Array.isArray(message.content) ? message.content : [])
          .filter(block => block.type === 'tool_result');
        assert.ok(JSON.stringify(request.system).includes(expectedBody),
          JSON.stringify({ model: request.model, tools: request.tools.map(tool => tool.name), toolResults }));
        assert.doesNotMatch(JSON.stringify(request.system), /SHADOWED_PROMPT/);
        assert.deepEqual(request.tools.map(tool => tool.name).sort(), dirtyWorktree ? ['read', 'write'] : ['read']);
        assert.equal(request.model, 'glm-5.3-flash');
        assert.equal(request.output_config.effort, 'max');
        const system = typeof request.system === 'string' ? request.system : request.system.map(block => block.text).join('\n');
        const childDir = system.match(/^Working directory: (.+)$/m)?.[1];
        assert.ok(childDir && childDir !== work, 'read-only agent must run in an isolated workspace');
        assert.equal(childDir, realpathSync(childDir));
        if (explicitWorktree) {
          worktreePath = childDir;
          const worktrees = execFileSync('git', ['worktree', 'list', '--porcelain'], { cwd: repo, env: isolated, encoding: 'utf8' });
          const entry = worktrees.split('\n\n').find(row => row.startsWith(`worktree ${childDir}\n`));
          if (hookWorktree) {
            assert.equal(childDir, hookCheckout);
            assert.equal(entry, undefined);
            const input = JSON.parse(readFileSync(hookInput, 'utf8'));
            assert.equal(input.hook_event_name, 'WorktreeCreate');
            assert.equal(input.cwd, work);
            assert.match(input.name, /^agent-/);
          } else {
            assert.match(entry ?? '', /^locked gokin-subagent /m);
          }
        }
        content = { type: 'tool_use', id: 'subagent-read', name: 'read',
          input: { file_path: explicitWorktree && !hookWorktree ? 'module/sample.txt' : 'sample.txt' } };
        break;
      }
      case 3:
        assert.match(JSON.stringify(request.messages), /FILE_AGENT_READ_MARKER/);
        if (fileAgents) assert.match(JSON.stringify(request.messages), /SCOPED_CHILD_RULE/);
        content = dirtyWorktree
          ? { type: 'tool_use', id: 'subagent-write', name: 'write', input: { file_path: 'child.txt', content: 'retained' } }
          : { type: 'text', text: 'CHILD_FILE_READ_COMPLETE' };
        break;
      case 4:
        if (dirtyWorktree) {
          assert.equal(readFileSync(join(worktreePath, 'child.txt'), 'utf8'), 'retained');
          content = { type: 'text', text: 'CHILD_FILE_READ_COMPLETE' };
          break;
        }
        assert.match(JSON.stringify(request.messages), /CHILD_FILE_READ_COMPLETE/);
        if (hookWorktree) {
          assert.ok(existsSync(hookCheckout));
          assert.ok(JSON.stringify(request.messages).includes(hookCheckout));
        } else if (explicitWorktree) assert.ok(worktreePath && !existsSync(worktreePath), 'clean Git worktree should be removed');
        content = { type: 'text', text: 'FILE_AGENT_REFERENCE_OK' };
        break;
      case 5: {
        if (dirtyWorktree) {
          assert.match(JSON.stringify(request.messages), /CHILD_FILE_READ_COMPLETE/);
          assert.ok(JSON.stringify(request.messages).includes(worktreePath), 'parent should receive the retained path');
          assert.ok(!existsSync(join(repo, 'child.txt')));
          assert.equal(readFileSync(join(worktreePath, 'child.txt'), 'utf8'), 'retained');
          const worktrees = execFileSync('git', ['worktree', 'list', '--porcelain'], { cwd: repo, env: isolated, encoding: 'utf8' });
          const entry = worktrees.split('\n\n').find(row => row.startsWith(`worktree ${worktreePath}\n`));
          assert.ok(entry, 'the retained worktree should remain registered');
          assert.doesNotMatch(entry, /^locked/m);
          content = { type: 'text', text: 'FILE_AGENT_REFERENCE_OK' };
          break;
        }
        const task = request.tools.find(tool => tool.name === 'task');
        const names = task.input_schema.properties.subagent_type.enum;
        assert.deepEqual(names.filter(name => name.startsWith('fixture-')).sort(),
          ['fixture-additional', 'fixture-new-user', 'fixture-reader', 'fixture-repo']);
        assert.match(task.description, /fixture-reader: Updated text-only agent/);
        assert.match(task.description, /fixture-additional: Additional catalog entry/);
        assert.doesNotMatch(task.description, /Reads the selected fixture|Updated additional entry/);
        content = { type: 'tool_use', id: 'task-updated-agent', name: 'task',
          input: { subagent_type: selected, description: 'Run updated agent', prompt: 'Report that the new prompt was used' } };
        break;
      }
      case 6:
        assert.match(JSON.stringify(request.system), /UPDATED_AGENT_PROMPT/);
        assert.doesNotMatch(JSON.stringify(request.system), /SELECTED_AGENT_PROMPT/);
        assert.deepEqual(request.tools ?? [], []);
        assert.equal(request.model, 'glm-5.3');
        content = { type: 'text', text: 'UPDATED_CHILD_COMPLETE' };
        break;
      case 7:
        assert.match(JSON.stringify(request.messages), /UPDATED_CHILD_COMPLETE/);
        content = { type: 'text', text: 'RELOADED_FILE_AGENT_OK' };
        break;
      default:
        throw new Error(`Unexpected provider round ${index}`);
    }
    res.writeHead(200, { 'Content-Type': 'text/event-stream' });
    const emit = (event, data) => res.write(`event: ${event}\ndata: ${JSON.stringify(data)}\n\n`);
    emit('message_start', { type: 'message_start', message: { id: `fixture-${index}`, role: 'assistant', model: request.model, type: 'message', content: [], usage: { input_tokens: 15, output_tokens: 0 } } });
    if (content.type === 'tool_use') {
      emit('content_block_start', { type: 'content_block_start', index: 0, content_block: { ...content, input: {} } });
      emit('content_block_delta', { type: 'content_block_delta', index: 0, delta: { type: 'input_json_delta', partial_json: JSON.stringify(content.input) } });
    } else {
      emit('content_block_start', { type: 'content_block_start', index: 0, content_block: { type: 'text', text: '' } });
      emit('content_block_delta', { type: 'content_block_delta', index: 0, delta: { type: 'text_delta', text: content.text } });
    }
    emit('content_block_stop', { type: 'content_block_stop', index: 0 });
    emit('message_delta', { type: 'message_delta', delta: { stop_reason: content.type === 'tool_use' ? 'tool_use' : 'end_turn' }, usage: { output_tokens: 7 } });
    emit('message_stop', { type: 'message_stop' });
    res.end();
  } catch (error) {
    serverErrors.push(error);
    res.writeHead(400, { 'Content-Type': 'application/json' });
    res.end(JSON.stringify({ error: { message: String(error) } }));
  }
});

let sdkHookCalls = 0;
const sdkWorktreeCallback = async (input, toolUseID, options) => {
  sdkHookCalls++;
  assert.equal(toolUseID, 'task-file-agent');
  assert.equal(input.hook_event_name, 'WorktreeCreate');
  assert.equal(input.cwd, work);
  assert.match(input.name, /^agent-/);
  assert.ok(input.session_id);
  assert.ok(input.transcript_path.endsWith(input.session_id + '.json'));
  assert.equal(options.signal.aborted, false);
  if (invalidSDKWorktree) return {hookSpecificOutput: {hookEventName: 'WorktreeRemove', worktreePath: hookCheckout}};
  write(hookInput, JSON.stringify(input));
  write(join(hookCheckout, 'sample.txt'), readFileSync(join(work, 'sample.txt')));
  return {
    continue: false, systemMessage: 'DISCARDED_WORKTREE_MESSAGE',
    hookSpecificOutput: {hookEventName: 'WorktreeCreate', worktreePath: hookCheckout},
  };
};
const launch = (prompt, extra = {}, agents) => query({
  prompt,
  options: {
    cwd: work, pathToClaudeCodeExecutable: process.env.GOKIN_REFERENCE_BINARY, env: isolated,
    ...(sdkHookWorktree ? {hooks: {WorktreeCreate: [{matcher: '^never$', hooks: [sdkWorktreeCallback]}]}} : {}),
    allowedTools: dirtyWorktree ? ['Task', 'Read', 'Write'] : ['Task', 'Read'], ...(agents ? { agents } : {}),
    extraArgs: {
      config, 'base-url': `http://127.0.0.1:${server.address().port}`,
      'add-dir': additional, 'no-session-persistence': null, 'no-self-review': null,
      'deferred-schemas=false': null, tools: 'task,read,write,bash', ...extra,
    },
    stderr: message => process.stderr.write(message),
  },
});
let q;
const timer = setTimeout(() => q?.close(), 30_000);
try {
  await new Promise((resolve, reject) => server.listen(0, '127.0.0.1', resolve).once('error', reject));
  const extraArgs = cliAgentSource ? { agents: cliAgentSource } : {};
  if (hookWorktree && !sdkHookWorktree) {
    const handler = httpHookWorktree
      ? {type: 'http', url: `http://127.0.0.1:${server.address().port}/create-agent-worktree`}
      : {type: 'command', command: `cat > '${hookInput}' && mkdir '${hookCheckout}' && cp sample.txt '${hookCheckout}' && printf '%s\\n' '${hookCheckout}'`};
    extraArgs.settings = JSON.stringify({hooks: {WorktreeCreate: [{hooks: [handler]}]}});
  }
  if (invalidAgents) {
    q = launch('This prompt must not reach the provider.', extraArgs, agentsOption);
    await assert.rejects(async () => {
      for await (const message of q) if (message.type === 'result' && !message.is_error) throw new Error('unexpected successful result');
    }, /initialize\.agents.*memory/);
    assert.equal(requests.length, 0);
    console.log(JSON.stringify({ mode, requests: 0, passed: true }));
  } else {
    await checkAgentSession(extraArgs);
  }
} catch (error) {
  for (const serverError of serverErrors) console.error(serverError);
  console.error(String(error));
  process.exitCode = 1;
} finally {
  clearTimeout(timer);
  q?.close();
  server.closeAllConnections();
  await new Promise(resolve => server.close(resolve));
  rmSync(root, { recursive: true, force: true, maxRetries: 5 });
}

async function checkAgentSession(extraArgs) {
  const firstResult = Promise.withResolvers();
  async function* prompts() {
    yield { type: 'user', message: { role: 'user', content: 'Delegate the fixture read to fixture-reader.' } };
    await firstResult.promise;
    if (!fileAgents) return;
    write(selectedFile, definition(selected, 'Updated text-only agent', 'UPDATED_AGENT_PROMPT',
      'tools: []\nmodel: inherit\nmaxTurns: 1\n'));
    unlinkSync(userFile);
    write(join(user, 'agents', 'new.md'), definition('fixture-new-user', 'New user entry', 'User instructions'));
    write(additionalFile, definition('fixture-updated-additional', 'Updated additional entry', 'Additional instructions'));
    await new Promise(resolve => setTimeout(resolve, 1250));
    yield { type: 'user', message: { role: 'user', content: 'Delegate to fixture-reader again.' } };
  }
  q = launch(prompts(), extraArgs, agentsOption);
  const catalog = new Map((await q.supportedAgents()).map(agent => [agent.name, agent]));
  for (const name of [selected, 'fixture-user', 'fixture-repo', 'fixture-additional']) assert.ok(catalog.has(name), name);
  for (const name of ['fixture-outside', 'fixture-unsafe', 'different-name', 'ignore']) assert.ok(!catalog.has(name), name);
  assert.equal(catalog.get(selected).description, expectedDescription);
  assert.equal(catalog.has('launch-only'), !fileAgents && !explicitWorktree);
  assert.equal(catalog.has('cli-only'), mode === 'inline-agents-precedence');
  assert.equal(catalog.get(selected).model, 'haiku');
  const results = [];
  for await (const message of q) {
    if (message.type === 'system' && message.subtype === 'init') {
      assert.ok(message.agents.includes(selected));
      assert.equal(message.agents.includes('launch-only'), !fileAgents && !explicitWorktree);
    }
    if (message.type === 'result') {
      results.push(message);
      firstResult.resolve();
    }
  }
  assert.deepEqual(results.map(result => result.result), fileAgents
    ? ['FILE_AGENT_REFERENCE_OK', 'RELOADED_FILE_AGENT_OK'] : ['FILE_AGENT_REFERENCE_OK']);
  assert.equal(new Set(results.map(result => result.session_id)).size, 1);
  const expectedRequests = invalidSDKWorktree ? 2 : fileAgents ? 7 : dirtyWorktree ? 5 : 4;
  if (sdkHookWorktree) {
    assert.equal(sdkHookCalls, 1);
    assert.doesNotMatch(JSON.stringify(requests), /DISCARDED_WORKTREE_MESSAGE/);
  }
  if (invalidSDKWorktree) assert.equal(existsSync(hookCheckout), false);
  assert.equal(requests.length, expectedRequests);
  q.close();

  const keepInputOpen = Promise.withResolvers();
  q = launch((async function* () { await keepInputOpen.promise; })(), fileAgents ? { bare: null, tools: '' } : {});
  try {
    const names = (await q.supportedAgents()).map(agent => agent.name);
    if (fileAgents) {
      assert.ok(!names.some(name => name.startsWith('fixture-')));
    } else {
      assert.ok(!names.includes('launch-only'));
      assert.equal((await q.supportedAgents()).find(agent => agent.name === selected).description, 'Reads the selected fixture');
    }
  } finally {
    keepInputOpen.resolve();
  }
  assert.equal(requests.length, expectedRequests);
  console.log(JSON.stringify({ mode, requests: requests.length, passed: true }));
}
