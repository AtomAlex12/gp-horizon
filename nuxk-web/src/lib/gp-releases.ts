import type { Release } from './gp';

export type GPChannel = 'stable' | 'alpha';
type GPRelease = Release & { version: string; channel: GPChannel };

// Core versions follow a restricted PEP 440 form. The optional -alpha.N
// suffix belongs to the Git ref and distinguishes builds of a product version.
const productPattern = /^(\d+)\.(\d+)\.(\d+)(?:(a|b|rc)(\d+))?(?:\.post(\d+))?$/;
const stageOrder: Record<string, number> = { a: 0, b: 1, rc: 2 };
const channelOrder = { alpha: 0, prerelease: 1, stable: 2 };
// Also accepted by nuxk-controller/plugins/gp/install.sh.
const pinnedTags = new Map([
  ['8748e6c39248ddda5ee8ce7f32d3b5049f2432b8', 'v0.5.0-alpha.4'],
  ['0f05cf164d6ab9bcb25b330ccb56ae9988732f2f', 'v0.5.0-alpha.5'],
]);

export function gpInstalledTag(ref: string): string {
  return pinnedTags.get(ref) ?? ref;
}

function productOrder(version: string): number[] {
  const match = productPattern.exec(version);
  if (!match) return [];
  const [, major, minor, patch, stage, serial, post] = match;
  return [Number(major), Number(minor), Number(patch), stageOrder[stage] ?? 3, Number(serial ?? 0), Number(post ?? -1)];
}

function compareVersions(a: string, b: string): number {
  const left = productOrder(a);
  const right = productOrder(b);
  for (let i = 0; i < left.length; i++) {
    if (left[i] !== right[i]) return left[i] - right[i];
  }
  return 0;
}

function alphaBuild(tag: string): number {
  return Number(/-alpha\.(\d+)$/.exec(tag)?.[1] ?? -1);
}

function compareBuilds(a: Release, b: Release): number {
  const published = (release: Release) => Date.parse(release.published_at ?? '') || 0;
  return published(a) - published(b)
    || (a.release_id ?? 0) - (b.release_id ?? 0)
    || alphaBuild(a.tag) - alphaBuild(b.tag)
    || a.tag.localeCompare(b.tag);
}

export function gpReleaseTarget(list: Release[], channel: GPChannel): GPRelease | undefined {
  let target: GPRelease | undefined;
  for (const release of list) {
    if (release.channel !== channel || !release.version || !productPattern.test(release.version)
      || release.prerelease !== (channel === 'alpha')) continue;
    const candidate = { ...release, version: release.version, channel };
    if (!target || (compareVersions(candidate.version, target.version) || compareBuilds(candidate, target)) > 0) {
      target = candidate;
    }
  }
  return target;
}

export function isGPUpdate(target: GPRelease, installedRef: string, catalog: Release[]): boolean {
  const installed = gpInstalledTag(installedRef);
  if (target.tag === installed) return false;
  const current = catalog.find((release) => release.tag === installed);
  const version = current?.version ?? installed.replace(/^v/, '').replace(/-alpha\.\d+$/, '');
  if (!productPattern.test(version)) return false;
  const versionDiff = compareVersions(target.version, version);
  if (versionDiff) return versionDiff > 0;
  if (current?.channel) {
    return (channelOrder[target.channel] - channelOrder[current.channel] || compareBuilds(target, current)) > 0;
  }
  if (alphaBuild(installed) < 0) return false;
  return (target.channel === 'stable' && alphaBuild(target.tag) < 0) || alphaBuild(target.tag) > alphaBuild(installed);
}
