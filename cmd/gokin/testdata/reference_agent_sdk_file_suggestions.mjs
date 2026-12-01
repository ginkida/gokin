import assert from 'node:assert/strict';
import { execFileSync } from 'node:child_process';
import { mkdirSync, mkdtempSync, realpathSync, rmSync, symlinkSync, unlinkSync, writeFileSync } from 'node:fs';
import { tmpdir } from 'node:os';
import { dirname, join } from 'node:path';
import { pathToFileURL } from 'node:url';

const { query } = await import(pathToFileURL(join(
  process.env.GOKIN_AGENT_SDK_REFERENCE, 'node_modules/@anthropic-ai/claude-agent-sdk/sdk.mjs',
)).href);
const root = realpathSync(mkdtempSync(join(tmpdir(), 'gokin-sdk-files-')));
const work = join(root, 'work');
const plain = join(root, 'plain');
const config = join(root, 'fixture.yml');
const env = Object.fromEntries(Object.entries(process.env).filter(
  ([key]) => !/(KEY|TOKEN|SECRET|PASSWORD|CREDENTIAL|AUTHORIZATION|CLAUDECODE|^GIT_)/i.test(key),
));
const isolated = { ...env, HOME: root, XDG_CONFIG_HOME: join(root, 'config'), XDG_DATA_HOME: join(root, 'data'), CLAUDE_CONFIG_DIR: join(root, 'claude') };
const write = (file, content = 'fixture') => {
  mkdirSync(dirname(file), { recursive: true });
  writeFileSync(file, content, { mode: 0o600 });
};
write(config, [
  'api: {active_provider: glm, glm_key: fixture-local-key}',
  'model: {provider: glm, name: glm-5.3-flash, fallback_providers: []}',
  'mcp: {enabled: false}',
  'hooks: {enabled: false}',
].join('\n'));
write(join(work, '.gitignore'), '*.tmp\ncache/\n');
for (const name of ['README.md', '.env', 'src/main.go', 'src/main_test.go', 'src/deep/drop.ts',
  'src/界面配置.go', 'docs/Main Guide.md', 'docs/private.txt', 'ignored.tmp', 'tracked.tmp', 'cache/hidden.txt']) {
  write(join(work, name));
}
for (let i = 0; i < 22; i++) write(join(work, 'list', `row-${i}.txt`));
write(join(plain, 'nested', 'fallback.txt'));
symlinkSync(plain, join(work, 'escape'), 'dir');
execFileSync('git', ['init', '-q'], { cwd: work, env: isolated });
execFileSync('git', ['add', '-f', 'tracked.tmp'], { cwd: work, env: isolated });

async function withSession(cwd, check) {
  const keepInputOpen = Promise.withResolvers();
  const q = query({
    prompt: (async function* () { await keepInputOpen.promise; })(),
    options: {
      cwd, pathToClaudeCodeExecutable: process.env.GOKIN_REFERENCE_BINARY,
      env: isolated, disallowedTools: ['Read(./docs/private.txt)'],
      extraArgs: { config, 'base-url': 'http://127.0.0.1:1', 'no-session-persistence': null },
      stderr: message => process.stderr.write(message),
    },
  });
  const timer = setTimeout(() => q.close(), 25_000);
  try {
    await q.initializationResult();
    await check(q, async query => {
      const result = (await q.request({ subtype: 'file_suggestions', query })).response;
      assert.equal(result.cwd, cwd);
      return result.suggestions.map(item => item.path);
    });
  } finally {
    clearTimeout(timer);
    keepInputOpen.resolve();
    q.close();
  }
}

try {
  await withSession(work, async (q, suggest) => {
    assert.ok((await suggest('')).includes('src/'));
    assert.deepEqual(await suggest('README'), ['README.md']);
    assert.equal((await suggest('main.g'))[0], 'src/main.go');
    assert.ok((await suggest('mn.go')).includes('src/main.go'));
    assert.deepEqual(await suggest('Main G'), ['docs/Main Guide.md']);
    assert.deepEqual(await suggest('界配'), ['src/界面配置.go']);
    assert.ok((await suggest('src/')).includes('src/deep/drop.ts'));
    assert.deepEqual(await suggest('tracked'), ['tracked.tmp']);
    assert.equal((await suggest('row-')).length, 15);
    for (const query of ['ignored', 'hidden.txt', 'private.txt', '.env', 'escape', '@ma', '../', join(work, 'src')]) {
      assert.deepEqual(await suggest(query), [], query);
    }
    await assert.rejects(q.request({ subtype: 'file_suggestions', query: 12 }), /query string/);
    unlinkSync(join(work, 'src/main.go'));
    assert.ok(!(await suggest('main.g')).includes('src/main.go'));
    symlinkSync(join(plain, 'nested/fallback.txt'), join(work, 'src/main.go'), 'file');
    assert.ok(!(await suggest('main.g')).includes('src/main.go'));
    write(join(work, '.gitignore'), '*.tmp\ncache/\ndocs/Main Guide.md\n');
    assert.deepEqual(await suggest('Main G'), []);
    execFileSync('git', ['add', '-f', 'ignored.tmp'], { cwd: work, env: isolated });
    assert.deepEqual(await suggest('ignored'), ['ignored.tmp']);
    write(join(work, 'root-added.txt'));
    assert.deepEqual(await suggest('root-added'), ['root-added.txt']);
    write(join(work, 'src/deep/nested-added.txt'));
    const deadline = Date.now() + 2500;
    let nested = await suggest('nested-added');
    while (nested.length === 0 && Date.now() < deadline) {
      await new Promise(resolve => setTimeout(resolve, 100));
      nested = await suggest('nested-added');
    }
    assert.deepEqual(nested, ['src/deep/nested-added.txt']);
  });
  await withSession(plain, async (_q, suggest) => {
    assert.deepEqual(await suggest('fallback'), ['nested/fallback.txt']);
  });
  console.log(JSON.stringify({ mode: 'file-suggestions', repositoryAndPlainDirectory: true, passed: true }));
} finally {
  rmSync(root, { recursive: true, force: true });
}
