import test from 'node:test';
import assert from 'node:assert/strict';
import { readFileSync } from 'node:fs';
import ts from 'typescript';

const source = readFileSync(new URL('../src/lib/vpn-policy.ts', import.meta.url), 'utf8');
const js = ts.transpileModule(source, { compilerOptions: { target: ts.ScriptTarget.ES2022, module: ts.ModuleKind.ESNext } }).outputText;
const { createVpnPolicySession } = await import('data:text/javascript;base64,' + Buffer.from(js).toString('base64'));

const fixture = (mode = 'direct', writable = true) => ({
  servers: [
    { id: 'ikev2', name: 'IKEv2/IPsec', interface: 'Bridge7', mode, writable },
    { id: 'l2tp', name: 'L2TP/IPsec', interface: 'Bridge7', mode, writable },
  ],
});

test('uses the last confirmed mode for writes and adopts all returned assignments', async () => {
  let state;
  const updates = [];
  const session = createVpnPolicySession({
    read: async () => fixture(),
    write: async (change) => {
      updates.push(change);
      assert.equal(state.saving, 'ikev2');
      assert.equal(state.servers[0].mode, 'direct');
      return fixture('horizon');
    },
  }, (next) => { state = next; });

  await session.refresh();
  await session.select('ikev2', 'horizon');
  assert.deepEqual(updates, [{ id: 'ikev2', interface: 'Bridge7', mode: 'horizon', base_mode: 'direct' }]);
  assert.deepEqual(state.servers, fixture('horizon').servers);
  assert.equal(state.saved, 'ikev2');
  assert.equal(state.saving, null);
});

test('ignores a refresh that started before the route changed', async () => {
  let state;
  let readCount = 0;
  let releaseRead;
  let aborted = false;
  const session = createVpnPolicySession({
    read: (signal) => {
      if (++readCount === 1) return Promise.resolve(fixture());
      signal.addEventListener('abort', () => { aborted = true; });
      return new Promise((resolve) => { releaseRead = resolve; });
    },
    write: async () => fixture('horizon'),
  }, (next) => { state = next; });

  await session.refresh();
  const pending = session.refresh();
  await session.select('ikev2', 'horizon');
  releaseRead(fixture());
  await pending;
  assert.equal(aborted, true);
  assert.equal(state.servers[0].mode, 'horizon');
});

test('blocks changes until a stale read is refreshed and keeps read-only assignments safe', async () => {
  let state;
  let readCount = 0;
  let writes = 0;
  const session = createVpnPolicySession({
    read: async () => {
      if (++readCount === 2) throw new Error('Нет связи');
      return readCount === 1 ? fixture() : fixture('other', false);
    },
    write: async () => { writes++; return fixture('horizon'); },
  }, (next) => { state = next; });

  await session.refresh();
  await session.refresh();
  assert.equal(state.readError, 'Нет связи');
  assert.equal(state.servers[0].mode, 'direct');
  await session.select('ikev2', 'horizon');
  await session.refresh();
  await session.select('ikev2', 'horizon');
  assert.equal(writes, 0);
  assert.equal(state.readError, null);
  assert.equal(state.servers[0].mode, 'other');
});

test('refreshes after a conflict and leaves the write error visible', async () => {
  let state;
  let readCount = 0;
  const session = createVpnPolicySession({
    read: async () => (++readCount === 1 ? fixture() : fixture('horizon')),
    write: async () => { throw new Error('Политика уже изменена в Keenetic'); },
  }, (next) => { state = next; });

  await session.refresh();
  await session.select('ikev2', 'horizon');
  assert.equal(state.servers[0].mode, 'horizon');
  assert.deepEqual(state.writeError, { id: 'ikev2', message: 'Политика уже изменена в Keenetic' });
  assert.equal(state.saving, null);
});

test('writes the DNS choice against the confirmed route and DNS mode', async () => {
  const server = {
    id: 'openconnect', name: 'OpenConnect', interface: 'Bridge7', mode: 'direct', writable: true,
    dns_mode: 'route', dns_writable: true, dns_resolver: 'system',
  };
  let state;
  const updates = [];
  const session = createVpnPolicySession({
    read: async () => ({ servers: [server, ...fixture().servers] }),
    write: async (change) => {
      updates.push(change);
      return { servers: [{ ...server, dns_mode: 'client', dns_resolver: 'client' }] };
    },
  }, (next) => { state = next; });

  await session.refresh();
  await session.selectDNS('ikev2', 'client');
  await session.selectDNS('openconnect', 'route');
  await session.selectDNS('openconnect', 'client');
  assert.deepEqual(updates, [{
    id: 'openconnect', interface: 'Bridge7', mode: 'direct', base_mode: 'direct',
    dns_mode: 'client', base_dns_mode: 'route',
  }]);
  assert.equal(state.servers[0].dns_resolver, 'client');
  assert.equal(state.saved, 'openconnect');
});

test('aborts refresh on unmount and discards results from late responses', async () => {
  const updates = [];
  let releaseRead;
  let readSignal;
  const session = createVpnPolicySession({
    read: (signal) => {
      readSignal = signal;
      return new Promise((resolve) => { releaseRead = resolve; });
    },
    write: async () => fixture('horizon'),
  }, (next) => updates.push(next));

  const pending = session.refresh();
  session.dispose();
  releaseRead(fixture());
  await pending;
  assert.equal(readSignal.aborted, true);
  assert.deepEqual(updates, []);
});
