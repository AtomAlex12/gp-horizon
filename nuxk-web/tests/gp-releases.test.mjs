import assert from 'node:assert/strict';
import { readFileSync } from 'node:fs';
import test from 'node:test';
import ts from 'typescript';

const source = readFileSync(new URL('../src/lib/gp-releases.ts', import.meta.url), 'utf8');
const js = ts.transpileModule(source, { compilerOptions: { target: ts.ScriptTarget.ES2020, module: ts.ModuleKind.ESNext } }).outputText;
const { gpReleaseTarget, isGPUpdate } = await import('data:text/javascript;base64,' + Buffer.from(js).toString('base64'));

const stable = { tag: 'v0.5.0-alpha.5', version: '0.5.0', channel: 'stable', prerelease: false };
const a9 = { tag: 'v0.5.1-alpha.9', version: '0.5.1', channel: 'alpha', prerelease: true };
const a10 = { ...a9, tag: 'v0.5.1-alpha.10' };
const preview = { ...a9, tag: 'v0.5.2', version: '0.5.2', channel: 'prerelease' };

test('selects a target only in the explicit channel', () => {
  assert.equal(gpReleaseTarget([a9, preview], 'stable'), undefined);
  assert.deepEqual(gpReleaseTarget([a9, preview, stable], 'stable'), stable);
  assert.deepEqual(gpReleaseTarget([stable, preview, a9], 'alpha'), a9);
  assert.equal(gpReleaseTarget([{ tag: 'v99.0.0', prerelease: false }], 'stable'), undefined);
});

test('uses product version, then publication and release ID to select the latest build', () => {
  const first = { ...a9, published_at: '2026-11-21T09:01:00Z', release_id: 34 };
  const lowestId = { ...a9, published_at: '2026-11-21T10:01:00+01:00', release_id: 32 };
  const second = { ...a10, published_at: '2026-11-21T09:01:00Z', release_id: 35 };
  const old = { ...a10, version: '0.5.0', published_at: '2026-11-22T09:01:00Z', release_id: 36 };
  assert.deepEqual(gpReleaseTarget([lowestId, second, old, first], 'alpha'), second);
  assert.deepEqual(gpReleaseTarget([a10, a9], 'alpha'), a10);
  assert.deepEqual(gpReleaseTarget([a9, a10], 'alpha'), a10);
});

test('offers historical stable over earlier builds of the same product version', () => {
  const prior = { ...stable, tag: 'v0.5.0-alpha.4' };
  assert.equal(isGPUpdate(stable, prior.tag, [stable, prior]), true);
  assert.equal(isGPUpdate(stable, prior.tag, [stable]), true);
  assert.equal(isGPUpdate(stable, stable.tag, [stable, prior]), false);
  assert.equal(isGPUpdate(prior, stable.tag, [stable, prior]), false);
  const oldAlpha = { ...prior, tag: 'v0.5.0-alpha.3', channel: 'alpha', prerelease: true };
  assert.equal(isGPUpdate(oldAlpha, stable.tag, [stable, oldAlpha]), false);
  assert.equal(isGPUpdate(a10, a9.tag, [a9, a10]), true);
  assert.equal(isGPUpdate(stable, 'v0.5.1', [stable]), false);
});

test('recognizes the two pinned GP-01 commits without guessing other refs', () => {
  const prior = { ...stable, tag: 'v0.5.0-alpha.4' };
  const a4Commit = '8748e6c39248ddda5ee8ce7f32d3b5049f2432b8';
  const a5Commit = '0f05cf164d6ab9bcb25b330ccb56ae9988732f2f';
  assert.equal(isGPUpdate(stable, a4Commit, [stable, prior]), true);
  assert.equal(isGPUpdate(stable, a5Commit, [stable, prior]), false);
  assert.equal(isGPUpdate(a10, a5Commit, [stable, prior, a10]), true);
  assert.equal(isGPUpdate(stable, 'f'.repeat(40), [stable, prior]), false);
});
