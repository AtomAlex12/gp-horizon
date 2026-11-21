// The pinned UI archive exports TypeScript source as its types entry and
// archive.ts is not strict-compatible. Keep Horizon's strict check at the
// public component boundary. Vite still uses the released JS/Svelte sources.
import type { Component, Snippet } from 'svelte';
import type { GpClient } from '../../node_modules/@gp-plane/gp-ui/src/api2/client';
import { GpSession } from '../../node_modules/@gp-plane/gp-ui/src/api2/session.svelte';

export type { Dto, GpClient } from '../../node_modules/@gp-plane/gp-ui/src/api2/client';
export { GpSession };

type View = { client: GpClient; session: GpSession };
export const GpSearch: Component<View & { initialDomains?: string[] }>;
export const GpCurrentSearch: Component<View & { onNew?: () => void }>;
export const GpHistory: Component<View & {
  onNew?: () => void;
  onCurrent?: () => void;
  onCatalog?: (context: { milestone_id: number; domains: string[] }) => void;
}>;
export const GpDomainLists: Component<View & { onSearch?: (domains: string[]) => void }>;
export const GpStrategies: Component<View>;
export const GpBundles: Component<View>;
export const GpFrame: Component<{ children: Snippet }>;
export const GpConfirm: Component<{ title: string; description: string; confirm: () => void; cancel: () => void }>;
