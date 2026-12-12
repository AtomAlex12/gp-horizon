import type { VpnPolicyUpdate, VpnPolicyView, VpnServerPolicy } from './api';

type Client = {
  read: (signal: AbortSignal) => Promise<VpnPolicyView>;
  write: (update: VpnPolicyUpdate) => Promise<VpnPolicyView>;
};

export type VpnPolicyState = {
  servers: VpnServerPolicy[] | null;
  global?: boolean;
  readError: string | null;
  writeError: { id: string; message: string } | null;
  saving: string | null;
  saved: string | null;
};

export const initialVpnPolicyState: VpnPolicyState = {
  servers: null,
  readError: null,
  writeError: null,
  saving: null,
  saved: null,
};

const errorText = (error: unknown) => error instanceof Error ? error.message : String(error);

export function createVpnPolicySession(client: Client, changed: (next: VpnPolicyState) => void) {
  let state = initialVpnPolicyState;
  let currentRead: AbortController | null = null;
  let disposed = false;

  function update(patch: Partial<VpnPolicyState>) {
    if (disposed) return;
    state = { ...state, ...patch };
    changed(state);
  }

  async function readSnapshot() {
    if (disposed || currentRead) return;
    const request = new AbortController();
    currentRead = request;
    try {
      const { servers, global } = await client.read(request.signal);
      if (!request.signal.aborted) update({ servers, global, readError: null });
    } catch (error) {
      if (!request.signal.aborted) update({ readError: errorText(error) });
    } finally {
      if (currentRead === request) currentRead = null;
    }
  }

  async function select(id: string, mode: VpnPolicyUpdate['mode']) {
    if (disposed || state.global || state.saving || state.readError) return;
    const server = state.servers?.find((item) => item.id === id);
    if (!server?.writable || server.mode === mode) return;
    await save({ id, interface: server.interface, mode, base_mode: server.mode });
  }

  async function selectDNS(id: string, dnsMode: NonNullable<VpnPolicyUpdate['dns_mode']>) {
    if (disposed || state.global || state.saving || state.readError) return;
    const server = state.servers?.find((item) => item.id === id);
    if (!server?.dns_writable || !server.dns_mode || server.dns_mode === dnsMode || server.mode === 'other') return;
    await save({
      id, interface: server.interface, mode: server.mode, base_mode: server.mode,
      dns_mode: dnsMode, base_dns_mode: server.dns_mode,
    });
  }

  async function save(change: VpnPolicyUpdate) {
    const { id } = change;
    currentRead?.abort();
    currentRead = null;
    update({ saving: id, saved: null, writeError: null });
    try {
      const { servers, global } = await client.write(change);
      update({ servers, global, saved: id });
    } catch (error) {
      update({ writeError: { id, message: errorText(error) } });
      // The write may have conflicted with a change in Keenetic or applied
      // before the response was lost. Read the actual assignment again.
      await readSnapshot();
    } finally {
      update({ saving: null });
    }
  }

  return {
    refresh: async () => {
      if (!state.saving) await readSnapshot();
    },
    select,
    selectDNS,
    dispose: () => {
      disposed = true;
      currentRead?.abort();
    },
  };
}
