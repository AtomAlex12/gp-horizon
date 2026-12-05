<script lang="ts">
  // Install tasks run in the background. WARPSCOUT leaves the agent running.
  import { api, type Components, type WarpTransportStatus } from './api';
  import { pollNow, status } from './status.svelte';
  import { ago } from './ui';

  let { go }: { go: (tab: string) => void } = $props();
  let c = $state<Components | null>(null);
  let warp = $state<WarpTransportStatus | null>(null);
  const warpEngine = $derived(status.data?.engines.find((engine) => engine.kind === 'usque'));
  let err = $state('');
  let installErr = $state('');
  let busy = $state('');
  let restarting = $state(false);
  let startedHere = $state(false);
  let requestNumber = 0;
  const items = $derived((c?.items ?? []).filter((item) => item.id !== 'scout'));
  const run = $derived(c?.run ?? null);
  const going = $derived(run?.state === 'running');
  const warpRecovery = $derived((c?.items ?? []).filter((item) =>
    item.id === 'scout' &&
    (!item.installed || item.broken || (going && run?.task === item.id)),
  ));

  const runName = $derived(c?.items.find((i) => i.id === run?.task)?.name ?? run?.task ?? '');
  // one reason for all of them (no `nuxk` here, an install going): said once
  const common = $derived.by(() => {
    const why = [...items.filter((i) => !i.installed || i.broken), ...warpRecovery].map((i) => i.cannot ?? '');
    return why.length > 1 && why[0] && why.every((w) => w === why[0]) ? why[0] : '';
  });
  // the last run: while it goes, when it didn't go well, and for a day after
  const showRun = $derived(!!run && (run.state !== 'done' || Date.now() / 1000 - run.at < 86400));

  async function load(isCurrent: () => boolean) {
    const id = requestNumber;
    try {
      const [components, transport] = await Promise.all([api.components(), api.warpTransport().catch(() => null)]);
      if (!isCurrent() || id !== requestNumber || busy) return;
      c = components;
      if (transport) warp = transport;
      err = '';
      restarting = false;
      if (startedHere && c.run?.state !== 'running') {
        startedHere = false;
        pollNow(); // the new engine shows up in the menu and on its page
      }
    } catch (e) {
      if (!isCurrent() || id !== requestNumber || busy) return;
      if (going || startedHere) restarting = true;
      else err = e instanceof Error ? e.message : String(e);
    }
  }
  $effect(() => {
    const delay = going || startedHere ? 2000 : 30_000;
    let current = true;
    let t: ReturnType<typeof setTimeout>;
    const tick = async () => {
      if (!current) return;
      await load(() => current);
      if (current) t = setTimeout(tick, delay);
    };
    queueMicrotask(tick);
    return () => { current = false; clearTimeout(t); };
  });

  async function install(id: string, name: string, what: string, again: boolean) {
    if (busy || going || !confirm(`${again ? 'Переустановить' : 'Установить'} ${name}?\n\n${what}`)) return;
    ++requestNumber;
    busy = id;
    installErr = '';
    try {
      c = await api.installComponent(id);
      startedHere = true;
    } catch (e) {
      installErr = e instanceof Error ? e.message : String(e);
    } finally {
      busy = '';
    }
  }

  const STATE: Record<string, { label: string; chip: string }> = {
    running: { label: 'идёт', chip: 'acc' },
    done: { label: 'готово', chip: 'ok' },
    failed: { label: 'не вышло', chip: 'warn' },
    rolled_back: { label: 'не вышло', chip: 'warn' },
    interrupted: { label: 'прервано', chip: 'warn' },
  };

  // the output shows its last lines: where it got to, or where it broke
  function toEnd(el: HTMLElement, _log: string[]) {
    const end = () => {
      el.scrollTop = el.scrollHeight;
    };
    end();
    return { update: end };
  }
</script>

<section class="card">
  <div class="card-head">
    <h2>Компоненты</h2>
    {#if going}<span class="chip acc">идёт установка</span>{/if}
  </div>
  {#if !c}
    <p class="muted">{err ? `Агент не ответил: ${err}` : 'Загрузка…'}</p>
  {:else}
    {#if common && !going}<p class="hint">{common}</p>{/if}
    <div class="items">
      {#each items as it (it.id)}
        <div class="item">
          <div class="what">
            {#if it.id === 'warp' && (warp?.awg_installed !== undefined || warpRecovery.length)}
              <div class="row">
                <b>WARP</b>
                <span class="spacer"></span>
                <button type="button" class="ghost sm" onclick={() => go('usque')}>Настроить WARP →</button>
              </div>
              <div class="row warp-component">
                <b>USQUE / MASQUE</b>
                <span class="chip {it.installed ? 'ok' : ''}">{it.installed ? 'Установлен' : 'Не установлен'}</span>
                {#if warp?.transport === 'usque' && warpEngine?.running}<span class="chip acc">Активен</span>{/if}
                <span class="spacer"></span>
                {#if warp?.transport === 'usque' && it.version}<span class="mono hint">{it.version}</span>{/if}
              </div>
              {#if warp?.awg_installed !== undefined}
                <div class="row warp-component">
                  <b>{warp.native_interface ? 'WireGuard Keenetic' : 'AmneziaWG · Entware'}</b>
                  {#if warp.native_interface}
                    <span class="chip {warp.profile_configured ? 'ok' : ''}">{warp.profile_configured ? 'Настроен' : 'Без профиля'}</span>
                  {:else}
                    <span class="chip {warp.awg_installed ? 'ok' : ''}">{warp.awg_installed ? 'Установлен' : 'Не установлен'}</span>
                  {/if}
                  {#if warp.native_interface || warp.awg_installed}
                    {#if warp.pending}<span class="chip acc">Переключение</span>
                    {:else if warp.transport === 'amneziawg' && warpEngine?.running}<span class="chip acc">Активен</span>
                    {:else if warp.error && warp.transport === 'usque'}<span class="chip warn">Ошибка переключения</span>
                    {:else if warp.transport === 'usque' && warp.profile_configured}<span class="chip">Резервный</span>
                    {:else if warp.transport === 'amneziawg' && warpEngine}<span class="chip">Остановлен</span>{/if}
                    <span class="spacer"></span><span class="mono hint">{warp.native_interface ?? "awg0"}</span>
                  {/if}
                </div>
              {/if}
              {#each warpRecovery as extra (extra.id)}
                {@const installing = going && run?.task === extra.id}
                <div class="warp-component">
                  <div class="row">
                    <b>WARPSCOUT</b>
                    {#if installing}<span class="chip acc">Устанавливается</span>
                    {:else if extra.broken}<span class="chip warn">Не работает</span>
                    {:else}<span class="chip">Не установлен</span>{/if}
                    <span class="spacer"></span>
                    <button type="button" class="sm" onclick={() => install(extra.id, 'WARPSCOUT', extra.confirm, !!extra.broken)}
                      disabled={!extra.can_install || !!busy || going}>
                      {extra.broken ? 'Переустановить' : 'Установить'} WARPSCOUT
                    </button>
                  </div>
                  {#if busy === extra.id}<p class="hint" role="status">Запускаем установку…</p>{/if}
                  {#if extra.broken}<p class="err-text">{extra.broken}</p>{/if}
                  {#if extra.cannot && extra.cannot !== common && !installing}
                    <p class="hint">{extra.cannot}</p>
                  {/if}
                </div>
              {/each}
            {:else}
            <div class="row">
              <b>{it.name}</b>
              {#if it.installed && it.broken}<span class="chip warn">установлен, но не работает</span>
              {:else if it.installed}<span class="chip ok">установлен{it.version ? ` · ${it.version}` : ''}</span>
              {:else}<span class="chip">не установлен</span>{/if}
            </div>
            <p class="hint">{it.about}</p>
            {/if}
            {#if it.broken}<p class="err-text">{it.broken}. Переустановка создаст его заново.</p>{/if}
            {#if (!it.installed || it.broken) && it.cannot && it.cannot !== common}<p class="hint">{it.cannot}</p>{/if}
          </div>
          {#if !it.installed || it.broken}
            <button
              class="sm"
              onclick={() => install(it.id, it.name, it.confirm, !!it.broken)}
              disabled={!it.can_install || !!busy || going}
            >
              {busy === it.id ? 'Запускаю…' : it.broken ? 'Переустановить' : 'Установить'}
            </button>
          {/if}
        </div>
      {/each}
    </div>

    {#if showRun && run}
      {@const st = STATE[run.state] ?? { label: run.state, chip: '' }}
      <div class="run" class:bad={st.chip === 'warn'}>
        <div class="row">
          <b>Установка: {runName}</b>
          <span class="chip {st.chip}">{st.label}</span>
          <span class="spacer"></span>
          <span class="hint">{ago(run.at)}</span>
        </div>
        {#if going}
          <p class="hint" role="status">{restarting ? (run.task === 'scout' ? 'Ждём ответа агента…' : 'Агент перезапускается — панель вернётся через несколько секунд…') : run.message}</p>
        {:else if st.chip === 'warn'}
          <p class="err-text" role="alert">{run.message || 'Установка прервалась.'}</p>
        {:else if run.message}
          <p class="hint">{run.message}</p>
        {/if}
        {#if run.log.length}
          <details open={st.chip === 'warn'}>
            <summary class="hint">вывод установки</summary>
            <pre class="log mono" use:toEnd={run.log}>{run.log.join('\n')}</pre>
          </details>
        {/if}
      </div>
    {/if}
    {#if err}<p class="err-text">{err}</p>{/if}
    {#if installErr}<p class="err-text" role="alert">{installErr}</p>{/if}
    <p class="hint top">
      Кнопка запускает на роутере то же, что команда <span class="mono">nuxk warp</span>,
      <span class="mono">nuxk vless</span>, <span class="mono">nuxk dns</span> по SSH: файлы этой версии nuxk, сверенные с
      подписью релиза. Что именно изменится на роутере, панель скажет перед установкой.
    </p>
  {/if}
</section>

<style>
  .items {
    display: flex;
    flex-direction: column;
  }
  .item {
    display: flex;
    gap: 12px;
    align-items: center;
    padding: 10px 0;
    border-bottom: 1px solid var(--line);
  }
  .item:last-child {
    border-bottom: 0;
  }
  .what {
    flex: 1;
    min-width: 0;
    display: flex;
    flex-direction: column;
    gap: 2px;
  }
  .warp-component {
    margin-top: 4px;
    padding: 7px 0 1px 12px;
    border-top: 1px solid var(--line);
  }
  .run {
    display: flex;
    flex-direction: column;
    gap: 6px;
    margin-top: 12px;
    padding: 10px 12px;
    border: 1px solid var(--line);
    border-radius: 10px;
  }
  .run.bad {
    border-color: color-mix(in srgb, var(--warn) 45%, transparent);
  }
  .log {
    margin: 6px 0 0;
    max-height: 260px;
    overflow: auto;
    font-size: 12px;
    white-space: pre-wrap;
    overflow-wrap: anywhere;
    color: var(--muted);
  }
  .top {
    margin-top: 12px;
  }
  .muted {
    color: var(--muted);
  }
</style>
