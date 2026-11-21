import assert from 'node:assert/strict';
import { after, test } from 'node:test';
import { createServer } from 'vite';

const vite = await createServer({ configFile: false, optimizeDeps: { noDiscovery: true }, server: { middlewareMode: true, ws: false }, appType: 'custom' });
after(() => vite.close());

for (const file of [null, new File(['backup'], 'history.zip')]) {
  test(`retries an uncertain ${file ? 'uploaded' : 'saved'} restore with the original key and bytes`, async () => {
    const { createGp2Client } = await vite.ssrLoadModule('/src/lib/gp2-client.ts');
    const { GpRestore } = await vite.ssrLoadModule('/src/lib/gp-restore.ts');
    const submitted = [];
    let capable = true;
    const client = createGp2Client(async (url, init) => {
      if (url === '/ctl/v1/gp2/service/status') return Response.json({ backup_restore_idempotency: capable });
      submitted.push({
        url, method: init.method, key: new Headers(init.headers).get('Idempotency-Key'),
        body: init.body, type: new Headers(init.headers).get('Content-Type'),
      });
      if (submitted.length === 1) return Response.json({ error: { code: 'gp_unavailable', message: 'Core restarting' } }, { status: 503 });
      return Response.json({ restored: true, warnings: [] });
    });
    const restore = new GpRestore(client, () => '00000000-0000-4000-8000-000000000001');
    await assert.rejects(restore.start(file), /Core restarting/);
    assert.equal(restore.canRetry, true);
    assert.equal(submitted.length, 1);

    capable = false;
    await assert.rejects(restore.retry(), /поддержку безопасного повтора/);
    assert.equal(submitted.length, 1);
    assert.equal(restore.canRetry, true);

    capable = true;
    assert.deepEqual(await restore.retry(), { restored: true, warnings: [] });
    assert.equal(restore.canRetry, false);
    const request = {
      url: file ? '/ctl/v1/gp2/backup/restore-file' : '/ctl/v1/gp2/backup/restore',
      method: 'POST', key: '00000000-0000-4000-8000-000000000001',
      body: file ?? undefined, type: file ? 'application/octet-stream' : null,
    };
    assert.deepEqual(submitted, [request, request]);
  });
}

test('encodes catalog filters and keeps exported archive bytes intact', async () => {
  const { createGp2Client } = await vite.ssrLoadModule('/src/lib/gp2-client.ts');
  const seen = [];
  const client = createGp2Client(async (url, init) => {
    seen.push([url, init.method]);
    return url.includes('/archive') ? new Response(new Uint8Array([80, 75, 0, 255])) : Response.json({ items: [] });
  });
  await client.listStrategies({ query: { domains: ['b.example', 'a.example'], limit: 5 } });
  const archive = await client.downloadStrategy({ path: { strategy_id: 'id /1' } });
  assert.deepEqual(seen, [
    ['/ctl/v1/gp2/data/strategies?domains=b.example&domains=a.example&limit=5', 'GET'],
    ['/ctl/v1/gp2/data/strategies/id%20%2F1/archive', 'GET'],
  ]);
  assert.deepEqual(new Uint8Array(await archive.arrayBuffer()), new Uint8Array([80, 75, 0, 255]));
});

test('consumes split search events and cancels the stream on workspace exit', { timeout: 2000 }, async () => {
  const { createGp2Client } = await vite.ssrLoadModule('/src/lib/gp2-client.ts');
  const received = Promise.withResolvers();
  const cancelled = Promise.withResolvers();
  let signal;
  const encoder = new TextEncoder();
  const client = createGp2Client(async (url, init) => {
    assert.equal(url, '/ctl/v1/gp2/search/events');
    assert.equal(new Headers(init.headers).get('Accept'), 'text/event-stream');
    signal = init.signal;
    const body = new ReadableStream({
      start(stream) {
        stream.enqueue(encoder.encode(': heartbeat\r\n\r\neven'));
        stream.enqueue(encoder.encode('t: search\r\ndata: {"active":false,\r\n'));
        stream.enqueue(encoder.encode('data: "run":null}\r\n\r\n'));
      },
      cancel: cancelled.resolve,
    });
    return new Response(body);
  });
  const disconnect = client.watchCurrentSearch(received.resolve, () => {});
  try {
    assert.deepEqual(await received.promise, { active: false, run: null });
  } finally {
    disconnect();
  }
  await cancelled.promise;
  assert.equal(signal.aborted, true);
});
