import assert from 'node:assert/strict';
import { mkdirSync, mkdtempSync, realpathSync, rmSync, symlinkSync, writeFileSync } from 'node:fs';
import { tmpdir } from 'node:os';
import { join } from 'node:path';
import { pathToFileURL } from 'node:url';

const { query } = await import(pathToFileURL(join(
  process.env.GOKIN_AGENT_SDK_REFERENCE, 'node_modules/@anthropic-ai/claude-agent-sdk/sdk.mjs',
)).href);
const root = realpathSync(mkdtempSync(join(tmpdir(), 'gokin-sdk-read-')));
const cwd = join(root, 'work');
const additional = join(root, 'additional');
const config = join(root, 'fixture.yml');
mkdirSync(cwd);
mkdirSync(additional);
writeFileSync(join(cwd, 'text.txt'), 'résumé\n');
writeFileSync(join(cwd, 'binary.dat'), Buffer.from([0, 255, 128, 2]));
writeFileSync(join(cwd, 'long.txt'), Buffer.alloc((10 << 20) + 1, 97));
writeFileSync(join(cwd, 'denied.txt'), 'blocked');
writeFileSync(join(cwd, '.env'), 'FIXTURE_VALUE=synthetic');
writeFileSync(join(additional, 'granted.txt'), 'additional directory');
writeFileSync(join(root, 'outside.txt'), 'outside scope');
symlinkSync('text.txt', join(cwd, 'alias.txt'), 'file');
symlinkSync('denied.txt', join(cwd, 'denied-alias.txt'), 'file');
symlinkSync(join(root, 'outside.txt'), join(cwd, 'external.txt'), 'file');
symlinkSync(join(cwd, 'text.txt'), join(root, 'outside-alias.txt'), 'file');

const env = Object.fromEntries(Object.entries(process.env).filter(
  ([key]) => !/(KEY|TOKEN|SECRET|PASSWORD|CREDENTIAL|AUTHORIZATION|CLAUDECODE)/i.test(key),
));
let permissionCalls = 0;

async function withSession(readPolicy, callback) {
  writeFileSync(config, [
    'api: {active_provider: glm, glm_key: fixture-local-key}',
    'model: {provider: glm, name: glm-5.3-flash, fallback_providers: []}',
    'mcp: {enabled: false}',
    'hooks: {enabled: false}',
    `permission: {enabled: true, rules: {read: ${readPolicy}}}`,
    '',
  ].join('\n'), { mode: 0o600 });
  let releaseInput;
  const keepInputOpen = new Promise(resolve => { releaseInput = resolve; });
  const q = query({
    prompt: (async function* () { await keepInputOpen; })(),
    options: {
      cwd,
      additionalDirectories: [additional],
      pathToClaudeCodeExecutable: process.env.GOKIN_REFERENCE_BINARY,
      env: {
        ...env,
        HOME: root,
        XDG_CONFIG_HOME: join(root, 'config'),
        XDG_DATA_HOME: join(root, 'data'),
        CLAUDE_CONFIG_DIR: join(root, 'claude'),
      },
      disallowedTools: ['Read(./denied.txt)'],
      allowedTools: readPolicy === 'ask' ? ['Read'] : [],
      canUseTool: async () => { permissionCalls++; throw new Error('Unexpected permission callback'); },
      extraArgs: {
        config,
        'base-url': 'http://127.0.0.1:1',
        bare: null,
        'no-session-persistence': null,
      },
      stderr: text => process.stderr.write(text),
    },
  });
  try {
    await q.initializationResult();
    await callback(q);
  } finally {
    releaseInput();
    q.close();
  }
}

try {
  await withSession('allow', async q => {
    const text = { contents: 'résumé\n', absPath: join(cwd, 'text.txt'), lossy: false, requested_path: 'text.txt' };
    assert.deepEqual(await q.readFile('text.txt'), text);
    assert.deepEqual(await q.readFile('text.txt', { maxBytes: 0 }), text);
    assert.deepEqual(await q.readFile('alias.txt', { encoding: 'utf-8' }), {
      ...text, absPath: join(cwd, 'alias.txt'), requested_path: 'alias.txt',
    });
    assert.deepEqual(await q.readFile('text.txt', { maxBytes: 2 }), {
      ...text, contents: 'r�', truncated: true, lossy: true,
    });
    assert.deepEqual(await q.readFile('binary.dat', { encoding: 'base64', maxBytes: 3 }), {
      contents: 'AP+A', absPath: join(cwd, 'binary.dat'), encoding: 'base64', truncated: true, requested_path: 'binary.dat',
    });
    assert.equal((await q.readFile('long.txt')).contents.length, 1 << 20);
    const capped = await q.readFile('long.txt', { maxBytes: 30 << 20 });
    assert.equal(capped.contents.length, 10 << 20);
    assert.equal(capped.truncated, true);
    assert.equal((await q.readFile(join(additional, 'granted.txt'))).contents, 'additional directory');
    for (const path of ['missing.txt', '..', '.env', 'external.txt', 'denied.txt', 'denied-alias.txt',
      join(root, 'outside.txt'), join(root, 'outside-alias.txt')]) {
      assert.equal(await q.readFile(path), null, path);
    }
  });
  await withSession('ask', async q => assert.equal(await q.readFile('text.txt'), null));
  await withSession('deny', async q => assert.equal(await q.readFile('text.txt'), null));
  assert.equal(permissionCalls, 0);
  console.log(JSON.stringify({ mode: 'read-file', permissionCalls, passed: true }));
} finally {
  rmSync(root, { recursive: true, force: true });
}
