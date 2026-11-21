<script lang="ts">
  import { onDestroy, untrack } from 'svelte';
  import { GpConfirm, GpFrame, type Dto, type GpSession } from '@gp-plane/gp-ui/api2';
  import { GpRestore } from './gp-restore';
  import type { Gp2Client } from './gp2-client';

  let { client, session, online, go }: { client: Gp2Client; session: GpSession; online: boolean; go: (tab: string) => void } = $props();
  let section = $state<'backup' | 'milestones'>('backup');
  let error = $state('');
  let message = $state('');
  let busy = $state(false);
  let file = $state<File | null>(null);
  let backup = $state<Dto['Backup'] | null>(null);
  let pending = $state(false);
  let pendingFile = $state<string | null>(null);
  let confirmation = $state<{ title: string; description: string; action: () => void } | null>(null);

  const restore = new GpRestore(untrack(() => client));
  const lifetime = new AbortController();
  onDestroy(() => lifetime.abort());
  const request = { signal: lifetime.signal };
  const ready = $derived(online && session.statusFresh);

  async function execute(action: () => Promise<void>) {
    if (busy) return;
    busy = true;
    error = '';
    message = '';
    try {
      await action();
    } catch (reason) {
      if (!lifetime.signal.aborted) error = reason instanceof Error ? reason.message : String(reason);
    } finally {
      busy = false;
    }
  }

  function select(sectionId: 'backup' | 'milestones') {
    section = sectionId;
    error = '';
    message = '';
  }

  function ask(title: string, description: string, action: () => void) {
    confirmation = { title, description, action };
  }

  function createBackup() {
    const action = () => execute(async () => {
      backup = await client.createBackup({}, request);
      await session.refresh();
      message = 'Копия создана';
    });
    if (session.status?.backup_exists) ask('Заменить копию?', 'Прежняя сохранённая копия будет заменена новой.', action);
    else void action();
  }

  function deleteBackup() {
    ask('Удалить копию?', 'Пользовательские данные Core сохранятся.', () => execute(async () => {
      await client.deleteBackup({}, request);
      backup = null;
      await session.refresh();
      message = 'Копия удалена';
    }));
  }

  function createMilestone() {
    ask('Создать следующую веху?', 'Прежние результаты останутся доступны по выбранной вехе.', () => execute(async () => {
      const created = await client.createMilestone({}, request);
      session.catalogContext = null;
      session.milestone = created.id;
      await session.loadMilestones();
      message = `Текущая веха №${created.id}`;
    }));
  }

  function askRestore(chosen: File | null) {
    if (!ready || !session.canMutate || pending) return;
    if (chosen && chosen.size > 64 * 1024 * 1024) {
      error = 'Файл превышает 64 МиБ';
      return;
    }
    ask('Заменить пользовательские данные?', 'Восстановление заменит пользовательские данные. Пароль и настройки установки сохранятся.', () => {
      pendingFile = chosen?.name ?? null;
      void performRestore(chosen);
    });
  }

  async function performRestore(chosen: File | null, retry = false) {
    await execute(async () => {
      try {
        const receipt = retry ? await restore.retry() : await restore.start(chosen);
        message = ['Восстановлено', ...(receipt.warnings ?? []).map(item => item.message)].join(' · ');
        session.catalogContext = null;
        session.newSearch();
        await Promise.all([session.refresh(), session.loadLists(), session.loadMilestones()]);
      } finally {
        pending = restore.canRetry;
        if (!pending) pendingFile = null;
      }
    });
  }

  async function downloadBackup() {
    await execute(async () => {
      const archive = await client.downloadBackup({}, request);
      await client.save(archive, 'gp-backup.zip');
      message = 'Архив передан браузеру для сохранения';
    });
  }
</script>

<GpFrame>
  <div class="service">
    <header class="section-heading">
      <div>
        <h1>Обслуживание</h1>
        {#if session.status}
          <p class="muted">Core {session.status.core_version} · API {session.status.api_version} · {session.status.storage === 'ready' ? 'хранилище готово' : 'ошибка хранилища'}</p>
        {/if}
      </div>
      <div class="actions">
        <button onclick={() => session.refresh()}>Проверить состояние Core</button>
        <button onclick={() => go('system')}>Обновления GP Plane в «Системе»</button>
      </div>
    </header>
    <nav class="subnav" aria-label="Обслуживание GP Plane">
      <button aria-pressed={section === 'backup'} onclick={() => select('backup')}>Резервная копия</button>
      <button aria-pressed={section === 'milestones'} onclick={() => select('milestones')}>Вехи</button>
    </nav>
    {#if error}<p role="alert" class="notice error feedback">{error}</p>{/if}
    {#if message}<p role="status" class="notice feedback">{message}</p>{/if}
    {#if pending}
      <div class="notice retry">
        <p>Уточните итог предыдущего восстановления{pendingFile ? ` из файла ${pendingFile}` : ' сохранённой копии'}.</p>
        <button disabled={busy || !ready} onclick={() => performRestore(null, true)}>Повторить восстановление</button>
      </div>
    {/if}
    {#if section === 'backup'}
      <div class="pair">
        <section class="panel stack">
          <h2>Сохранённая копия</h2>
          <p>{session.status ? (session.status.backup_exists ? 'Копия есть' : 'Копии нет') : 'Проверяем наличие копии…'}</p>
          {#if backup}<p class="muted">{backup.created_at} · {backup.size_bytes} Б</p>{/if}
          <div class="actions">
            <button class="primary" disabled={busy || pending || !ready || !session.canMutate} onclick={createBackup}>{session.status?.backup_exists ? 'Заменить копию' : 'Создать копию'}</button>
            {#if session.status?.backup_exists}
              <button disabled={busy || !ready || !session.canMutate} onclick={downloadBackup}>Скачать резервную копию</button>
              <button disabled={busy || pending || !ready || !session.canMutate} onclick={() => askRestore(null)}>Восстановить сохранённую копию</button>
              <button class="danger" disabled={busy || pending || !ready || !session.canDeleteBackup} onclick={deleteBackup}>Удалить копию</button>
            {/if}
          </div>
        </section>
        <section class="panel stack">
          <h2>Восстановить из файла</h2>
          <label>Файл резервной копии<input type="file" accept=".zip,application/zip" disabled={busy || pending} onchange={event => file = event.currentTarget.files?.[0] ?? null} /></label>
          <p class="muted">ZIP до 64 МиБ. Сохранённая копия и пароль сохранятся.</p>
          <div class="actions">
            <button disabled={busy || pending || !ready || !session.canMutate || !file} onclick={() => askRestore(file)}>Восстановить из файла</button>
          </div>
        </section>
      </div>
    {:else}
      <div class="pair">
        <section class="panel stack">
          <h2>Вехи результатов</h2>
          {#each session.milestones as row (row.id)}
            <p>№ {row.id}{row.id === session.milestone ? ' · текущая' : ''}</p>
          {/each}
          <div class="actions">
            <button class="primary" disabled={busy || !ready || !session.canCreateMilestone} onclick={createMilestone}>Создать следующую веху</button>
          </div>
        </section>
        <section class="panel stack">
          <h2>Что изменится</h2>
          <p>Прежние результаты останутся доступны по выбранной вехе. Новый поиск запишет результаты в новую веху.</p>
        </section>
      </div>
    {/if}
    {#if confirmation}
      <GpConfirm title={confirmation.title} description={confirmation.description} cancel={() => confirmation = null} confirm={() => {
        const approved = confirmation;
        confirmation = null;
        approved?.action();
      }} />
    {/if}
  </div>
</GpFrame>

<style>
  .service { width: min(100%, 990px); margin-inline: auto; }
  .section-heading p { margin-top: 6px; }
  .feedback, .retry { margin-bottom: 16px; }
  .retry { display: flex; flex-wrap: wrap; gap: 8px; align-items: center; justify-content: space-between; }
  .service button { white-space: normal; }
</style>
