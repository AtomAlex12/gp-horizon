import type { Dto } from '@gp-plane/gp-ui/api2';
import type { Gp2Client } from './gp2-client';
import { HttpError } from './api';

type Attempt = { key: string | null; file: File | null };

function newRestoreKey() {
  // getRandomValues is also available when Horizon runs over a local HTTP connection.
  if (typeof crypto.randomUUID === 'function') return crypto.randomUUID();
  const bytes = crypto.getRandomValues(new Uint8Array(16));
  bytes[6] = (bytes[6] & 15) | 64;
  bytes[8] = (bytes[8] & 63) | 128;
  const hex = Array.from(bytes, byte => byte.toString(16).padStart(2, '0')).join('');
  return [hex.slice(0, 8), hex.slice(8, 12), hex.slice(12, 16), hex.slice(16, 20), hex.slice(20)].join('-');
}

function supportsRetry(status: Dto['CoreStatus']) {
  return 'backup_restore_idempotency' in status && status.backup_restore_idempotency === true;
}

export class GpRestore {
  private pending: Attempt | null = null;
  private submitting = false;

  constructor(
    private readonly client: Pick<Gp2Client, 'getCoreStatus' | 'restoreSavedBackup' | 'restoreBackupFile'>,
    private readonly newKey = newRestoreKey,
  ) {}

  get canRetry() {
    return this.pending !== null;
  }

  async start(file: File | null) {
    if (this.pending) throw new Error('Сначала уточните результат предыдущего восстановления.');
    return this.perform(file);
  }

  async retry() {
    const attempt = this.pending;
    if (!attempt?.key) throw new Error('Нет незавершённого восстановления.');
    return this.perform(attempt.file, attempt);
  }

  private async perform(file: File | null, retry?: Attempt) {
    if (this.submitting) throw new Error('Восстановление уже выполняется.');
    this.submitting = true;
    try {
      const status = await this.client.getCoreStatus();
      if (retry && !supportsRetry(status)) {
        throw new Error('Core не подтвердил поддержку безопасного повтора. Запрос не отправлен.');
      }
      const attempt = retry ?? { key: supportsRetry(status) ? this.newKey() : null, file };
      const options = attempt.key ? { headers: { 'Idempotency-Key': attempt.key } } : undefined;
      try {
        const receipt = attempt.file
          ? await this.client.restoreBackupFile({ body: attempt.file }, options)
          : await this.client.restoreSavedBackup({}, options);
        this.pending = null;
        return receipt;
      } catch (reason) {
        const uncertain = !(reason instanceof HttpError) || reason.status >= 500 || reason.status === 408;
        if (uncertain && attempt.key) this.pending = attempt;
        else if (!retry || !(reason instanceof HttpError) || !['busy', 'gp_busy'].includes(reason.code)) this.pending = null;
        if (uncertain) throw new Error('Итог восстановления неизвестен. ' + (reason instanceof Error ? reason.message : String(reason)));
        throw reason;
      }
    } finally {
      this.submitting = false;
    }
  }
}
