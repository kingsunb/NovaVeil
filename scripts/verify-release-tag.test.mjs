import assert from 'node:assert/strict';
import { execFileSync, spawnSync } from 'node:child_process';
import { mkdtempSync, rmSync } from 'node:fs';
import { tmpdir } from 'node:os';
import { join } from 'node:path';
import { fileURLToPath } from 'node:url';
import test from 'node:test';

const script = fileURLToPath(new URL('./verify-release-tag.sh', import.meta.url)).replaceAll('\\', '/');
const bash = process.platform === 'win32' ? 'C:/Program Files/Git/bin/bash.exe' : 'bash';

function repository(t) {
  const directory = mkdtempSync(join(tmpdir(), 'novaveil-release-tag-'));
  t.after(() => rmSync(directory, { recursive: true, force: true }));
  const git = (...args) => execFileSync('git', args, {
    cwd: directory,
    encoding: 'utf8',
    windowsHide: true,
    stdio: ['ignore', 'pipe', 'pipe'],
  }).trim();
  git('init', '--quiet');
  git('config', 'user.name', 'Release Tag Test');
  git('config', 'user.email', 'release-tag@example.invalid');
  git('config', 'commit.gpgsign', 'false');
  git('config', 'tag.gpgsign', 'false');
  git('commit', '--quiet', '--allow-empty', '-m', 'first');
  const first = git('rev-parse', 'HEAD');
  git('commit', '--quiet', '--allow-empty', '-m', 'second');
  const second = git('rev-parse', 'HEAD');
  const remote = join(directory, 'origin.git');
  git('init', '--quiet', '--bare', remote);
  git('remote', 'add', 'origin', remote);
  git('push', '--quiet', 'origin', 'HEAD:refs/heads/main');
  const tag = (name, commit, annotated = false) => {
    git('tag', ...(annotated ? ['-a', '-m', 'release'] : []), name, commit);
    git('push', '--quiet', 'origin', `refs/tags/${name}`);
  };
  const verify = (tag, commit, ...options) => {
    const result = spawnSync(bash, [script, tag, commit, ...options], {
      cwd: directory,
      encoding: 'utf8',
      windowsHide: true,
      timeout: 10_000,
    });
    if (result.error) throw result.error;
    return result;
  };
  return { git, tag, verify, first, second, directory, remote };
}

test('新版本允许无标签，同名前缀标签不干扰判断', (t) => {
  const { git, tag, verify, second } = repository(t);
  tag('v1.0.0-rc.1', second);
  const result = verify('v1.0.0', second);
  assert.equal(result.status, 0, result.stderr);
  assert.match(result.stdout, /new release tag/);
  assert.equal(git('tag', '--list', 'v1.0.0'), '');
});

for (const annotated of [false, true]) {
  test(`${annotated ? '附注' : '轻量'}标签只允许同一提交重发`, (t) => {
    const { git, tag, verify, first, second } = repository(t);
    tag('v1.0.0', first, annotated);
    const accepted = verify('v1.0.0', first, '--require-existing');
    assert.equal(accepted.status, 0, accepted.stderr);
    const rejected = verify('v1.0.0', second);
    assert.equal(rejected.status, 1, rejected.stderr);
    assert.match(rejected.stderr, /points to .*expected/);
    assert.equal(git('rev-parse', 'v1.0.0^{commit}'), first);
  });
}

test('上传前重新读取远端，拒绝被移动的标签', (t) => {
  const { git, tag, verify, first, second, remote } = repository(t);
  tag('v1.0.0', first);
  assert.equal(verify('v1.0.0', first).status, 0);
  git('--git-dir', remote, 'update-ref', 'refs/tags/v1.0.0', second);
  const result = verify('v1.0.0', first, '--require-existing');
  assert.equal(result.status, 1, result.stderr);
  assert.equal(git('rev-parse', 'v1.0.0^{commit}'), first);
});

test('既有 Release 缺失标签时拒绝上传', (t) => {
  const { verify, second } = repository(t);
  const result = verify('v1.0.0', second, '--require-existing');
  assert.equal(result.status, 1, result.stderr);
  assert.match(result.stderr, /release tag is missing/);
});

test('远端读取失败不能当作新版本', (t) => {
  const { git, verify, second, directory } = repository(t);
  git('remote', 'set-url', 'origin', join(directory, 'missing.git'));
  const result = verify('v1.0.0', second);
  assert.notEqual(result.status, 0);
  assert.doesNotMatch(result.stdout, /new release tag/);
});
