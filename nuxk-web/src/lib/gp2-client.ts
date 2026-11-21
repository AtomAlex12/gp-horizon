import type { Dto, GpClient } from '@gp-plane/gp-ui/api2';
import { apiFetch, HttpError } from './api';
import { copyText } from './clipboard';

const prefix = '/ctl/v1/gp2';
type Operation = Exclude<keyof GpClient, 'copy' | 'save' | 'watchCurrentSearch'>;

// Core v2 operations used by the shared UI. Login and updates belong to Horizon.
const operations: Partial<Record<Operation, [method: string, path: string, format?: 'blob' | 'upload']>> = {
  getCoreStatus: ['GET', '/service/status'],
  listStrategies: ['GET', '/data/strategies'],
  getStrategy: ['GET', '/data/strategies/{strategy_id}'],
  downloadStrategy: ['GET', '/data/strategies/{strategy_id}/archive', 'blob'],
  listBundles: ['GET', '/data/bundles'],
  getBundle: ['GET', '/data/bundles/{bundle_id}'],
  downloadBundle: ['GET', '/data/bundles/{bundle_id}/archive', 'blob'],
  listDomainLists: ['GET', '/data/domain-lists'],
  createDomainList: ['POST', '/data/domain-lists'],
  getDomainList: ['GET', '/data/domain-lists/{domain_list_id}'],
  replaceDomainList: ['PUT', '/data/domain-lists/{domain_list_id}'],
  deleteDomainList: ['DELETE', '/data/domain-lists/{domain_list_id}'],
  getDomainListEntries: ['GET', '/data/domain-lists/{domain_list_id}/domains'],
  getSource: ['GET', '/data/sources/{source}'],
  listCategories: ['GET', '/data/sources/{source}/categories'],
  listCategoryDomains: ['GET', '/data/sources/{source}/categories/{category}/domains'],
  checkSourceUpdate: ['GET', '/data/sources/{source}/update'],
  updateSource: ['POST', '/data/sources/{source}/update'],
  createBackup: ['POST', '/backup'],
  deleteBackup: ['DELETE', '/backup'],
  downloadBackup: ['GET', '/backup/file', 'blob'],
  restoreSavedBackup: ['POST', '/backup/restore'],
  restoreBackupFile: ['POST', '/backup/restore-file', 'upload'],
  listRuns: ['GET', '/data/runs'],
  getRun: ['GET', '/data/runs/{run_id}'],
  deleteRunHistory: ['DELETE', '/data/runs/{run_id}'],
  listMilestones: ['GET', '/data/milestones'],
  createMilestone: ['POST', '/data/milestones'],
  blockcheck2Start: ['POST', '/engines/blockcheck2/start'],
  blockcheck2GpStart: ['POST', '/engines/blockcheck2-gp/start'],
  blockcheck2GpResume: ['POST', '/engines/blockcheck2-gp/runs/{run_id}/resume'],
  getCurrentSearch: ['GET', '/search/current'],
  stopCurrentSearch: ['POST', '/search/stop'],
  readRunLog: ['GET', '/data/runs/{run_id}/log'],
};
type Input = { path?: Record<string, unknown>; query?: Record<string, unknown>; body?: unknown };
type Options = { signal?: AbortSignal; headers?: HeadersInit };
export type Gp2Client = GpClient & {
  restoreSavedBackup(input?: Parameters<GpClient['restoreSavedBackup']>[0], options?: Options):
    ReturnType<GpClient['restoreSavedBackup']>;
  restoreBackupFile(input: { body: File }, options?: Options): ReturnType<GpClient['restoreBackupFile']>;
};
type Request = (path: string, init?: RequestInit) => Promise<Response>;

async function assertOk(response: Response) {
  if (response.ok) return;
  const data = await response.json().catch(() => null);
  const APIerror = data?.error;
  throw new HttpError(response.status, APIerror?.code ?? 'error',
    APIerror?.message ?? (typeof APIerror === 'string' ? APIerror : response.statusText || `HTTP ${response.status}`));
}

async function save(blob: Blob, filename: string) {
  const url = URL.createObjectURL(blob);
  const link = document.createElement('a');
  try {
    link.href = url;
    link.download = filename;
    document.body.append(link);
    link.click();
  } finally {
    link.remove();
    setTimeout(() => URL.revokeObjectURL(url), 0);
  }
}

function watchSearch(request: Request, ...args: Parameters<GpClient['watchCurrentSearch']>) {
  const [receive, connected, fallback] = args;
  const controller = new AbortController();
  const { signal } = controller;
  let retry: ReturnType<typeof setTimeout>;
  async function connect() {
    try {
      const response = await request(prefix + '/search/events', { signal, headers: { Accept: 'text/event-stream' } });
      await assertOk(response);
      if (signal.aborted) return;
      if (!response.body) throw new Error('Пустой поток событий Core.');
      const reader = response.body.pipeThrough(new TextDecoderStream()).getReader();
      const cancel = () => reader.cancel().catch(() => {});
      signal.addEventListener('abort', cancel, { once: true });
      let pending = '';
      connected(true);
      try {
        while (!signal.aborted) {
          const { value, done } = await reader.read();
          if (done || signal.aborted) break;
          pending += value;
          const frames = pending.split(/\r?\n\r?\n/);
          pending = frames.pop() ?? '';
          for (const frame of frames) {
            const lines = frame.split(/\r?\n/);
            if (!lines.some(line => line.trim() === 'event: search')) continue;
            const data = lines.filter(line => line.startsWith('data:')).map(line => line.slice(5).trimStart()).join('\n');
            if (data) receive(JSON.parse(data) as Dto['CurrentSearch']);
          }
        }
      } finally {
        signal.removeEventListener('abort', cancel);
        await cancel();
        reader.releaseLock();
      }
    } catch {
      // A lost stream falls back to current status and reconnects.
    }
    if (!signal.aborted) {
      connected(false);
      fallback?.();
      retry = setTimeout(connect, 2000);
    }
  }
  void connect();
  return () => { controller.abort(); clearTimeout(retry); };
}

export function createGp2Client(request: Request = apiFetch): Gp2Client {
  const capabilities = {
    copy: copyText,
    save,
    watchCurrentSearch: (...args: Parameters<GpClient['watchCurrentSearch']>) => watchSearch(request, ...args),
  };
  return new Proxy(capabilities, {
    get(target, key, receiver) {
      if (Reflect.has(target, key)) return Reflect.get(target, key, receiver);
      if (!Object.prototype.hasOwnProperty.call(operations, key)) return undefined;
      const [method, template, format] = operations[key as Operation]!;
      return async (input: Input = {}, options: Options = {}) => {
        const path = template.replace(/\{([^}]+)\}/g, (_, name) => encodeURIComponent(String(input.path?.[name])));
        const query = new URLSearchParams();
        for (const [name, value] of Object.entries(input.query ?? {})) {
          if (value == null) continue;
          for (const item of Array.isArray(value) ? value : [value]) query.append(name, String(item));
        }
        const suffix = query.toString();
        const headers = new Headers(options.headers);
        let body: BodyInit | undefined;
        if (format === 'upload') {
          headers.set('Content-Type', 'application/octet-stream');
          body = input.body as File;
        } else if (input.body !== undefined) {
          headers.set('Content-Type', 'application/json');
          body = JSON.stringify(input.body);
        }
        const response = await request(prefix + path + (suffix ? `?${suffix}` : ''), { method, headers, body, signal: options.signal });
        await assertOk(response);
        if (response.status === 204) return;
        return format === 'blob' ? response.blob() : response.json();
      };
    },
  }) as unknown as Gp2Client;
}
