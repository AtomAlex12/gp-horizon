<script lang="ts">
  import { onMount } from 'svelte';
  import { plugins, PHASE_LABEL, type PluginInfo, type PluginOp, type Release } from './gp';
  import { gpInstalledTag, gpReleaseTarget, isGPUpdate, type GPChannel } from './gp-releases';

  let current = $state<PluginInfo>();
  let hostError = $state('');
  let releases = $state<Release[]>([]);
  let channel = $state<GPChannel>('stable');
  let checking = $state(false);
  let operation = $state<PluginOp>();
  let catalogError = $state('');
  let operationError = $state('');
  let logOpen = $state<'run' | 'install'>();
  let logText = $state('');
  let stateRequest = 0;
  let logRequest = 0;
  let refreshing = false;
  const installed = $derived(gpInstalledTag(current?.version ?? ''));
  const currentRelease = $derived(releases.find((release) => release.tag === installed));
  const target = $derived(gpReleaseTarget(releases, channel));
  const installing = $derived(operation === 'install' || current?.phase === 'installing');
  const busy = $derived(!!operation || installing);
  const canInstall = $derived(!!current && !!target && (current.phase === 'absent' || isGPUpdate(target, installed, releases)));

  const STAGE_LABEL = { stable: 'стабильная', alpha: 'альфа', prerelease: 'предварительная' };

  async function loadPlugin() {
    const request = ++stateRequest;
    try {
      const state = await plugins.list();
      if (request !== stateRequest) return;
      current = state.host ? state.plugins.find((p) => p.name === 'gp') : undefined;
      hostError = state.host ? (current ? '' : 'Эта сборка контроллера не поддерживает GP Plane.') : (state.reason || 'GP Plane недоступен на контроллере.');
    } catch (e) {
      if (request !== stateRequest) return;
      hostError = e instanceof Error ? e.message : String(e);
    }
  }

  async function check() {
    if (checking || busy) return;
    checking = true;
    releases = [];
    catalogError = '';
    try {
      await loadPlugin();
      if (current && !hostError) releases = await plugins.releases('gp');
    } catch (e) {
      catalogError = e instanceof Error ? e.message : String(e);
    } finally {
      checking = false;
    }
  }

  async function refresh() {
    if (refreshing) return;
    refreshing = true;
    try {
      if (!operation && !checking) await loadPlugin();
      if (logOpen) await loadLog(logOpen);
    } finally {
      refreshing = false;
    }
  }

  onMount(() => {
    void check();
    const timer = setInterval(refresh, 3000);
    return () => clearInterval(timer);
  });

  async function act(op: PluginOp, tag?: string) {
    if (!current || checking || busy || hostError) return;
    operation = op;
    operationError = '';
    try {
      await plugins.op('gp', op, tag);
      await loadPlugin();
    } catch (e) {
      operationError = e instanceof Error ? e.message : String(e);
    } finally {
      operation = undefined;
      if (op === 'install' || op === 'rollback') {
        if (logOpen !== 'install') toggleLog('install');
        else void loadLog('install');
      }
    }
  }

  async function loadLog(which: 'run' | 'install') {
    const request = ++logRequest;
    try {
      const result = await plugins.log('gp', which);
      if (request === logRequest) logText = result.log || '(пусто)';
    } catch (e) {
      if (request === logRequest) logText = e instanceof Error ? e.message : String(e);
    }
  }

  function toggleLog(which: 'run' | 'install') {
    logOpen = logOpen === which ? undefined : which;
    logText = '';
    if (logOpen) void loadLog(logOpen);
    else ++logRequest;
  }
</script>

<section class="card" aria-labelledby="gp-update-heading">
  <div class="card-head">
    <h2 id="gp-update-heading">Обновления GP Plane (ядро)</h2>
    {#if current}
      <span class="chip {installing ? 'acc' : current.phase === 'running' ? 'ok' : current.phase === 'failed' ? 'warn' : ''}">
        {installing ? PHASE_LABEL.installing : PHASE_LABEL[current.phase]}
      </span>
    {/if}
    <span class="spacer"></span>
    <button class="ghost sm" onclick={check} disabled={checking || busy}>{checking ? 'Проверяю…' : 'Проверить'}</button>
  </div>

  <fieldset class="channels" disabled={busy || !!hostError}>
    <legend>Канал обновлений</legend>
    <div class="row choices">
      <label><input type="radio" name="gp-channel" value="stable" bind:group={channel} /> Стабильные</label>
      <label><input type="radio" name="gp-channel" value="alpha" bind:group={channel} /> Альфа</label>
    </div>
  </fieldset>

  <div aria-live="polite">
    <dl class="kv">
      <dt>установлено</dt>
      <dd>
        {#if current?.phase === 'absent'}не установлено
        {:else if currentRelease?.version && currentRelease.channel}
          <span class="mono">{currentRelease.version}</span> · {STAGE_LABEL[currentRelease.channel]}
        {:else}<span class="mono">{installed || '—'}</span>{/if}
      </dd>
      <dt>в выбранном канале</dt>
      <dd>
        {#if checking}Проверка…
        {:else if hostError || catalogError}—
        {:else if target}<span class="mono">{target.version}</span> · {STAGE_LABEL[target.channel]}
        {:else}В выбранном канале нет доступных выпусков{/if}
      </dd>
    </dl>

    {#if hostError}<p class="err-text">{hostError}</p>{/if}
    {#if catalogError}<p class="err-text">Каталог GP Plane недоступен. Повторите проверку. {catalogError}</p>{/if}
    {#if operationError}<p class="err-text">{operationError}</p>{/if}
    {#if current}
      {#if current.notice}<p class="banner deg notice">{current.notice}</p>{/if}
      {#if current.rollback_blocked}<p class="banner warn notice">{current.rollback_blocked}</p>{/if}
      {#if current.phase !== 'running' && current.last_error}
        <p class="err-text">{current.last_error}</p>
      {:else if current.phase === 'failed' && !current.notice}
        <p class="err-text">GP Plane не запустился. Подробности в журнале работы.</p>
      {/if}
    {/if}
    {#if target && current && installed && !canInstall}
      <p class="hint">{target.tag === installed ? 'Этот выпуск уже установлен.' : 'Выбранный выпуск не новее установленного.'}</p>
    {/if}
  </div>

  {#if current}
    <div class="row actions">
      {#if target && canInstall && !checking && !hostError && !catalogError}
        <button onclick={() => act('install', target.tag)} disabled={busy}>
          {current.phase === 'absent' ? 'Установить' : 'Обновить до'} {target.version}
        </button>
      {/if}
      {#if current.phase !== 'absent' && current.phase !== 'installing'}
        {#if current.enabled}
          <button class="ghost" onclick={() => act('restart')} disabled={busy || checking || !!hostError}>Перезапустить</button>
          <button class="ghost" onclick={() => act('disable')} disabled={busy || checking || !!hostError}>Выключить</button>
        {:else}
          <button class="ghost" onclick={() => act('enable')} disabled={busy || checking || !!hostError}>Включить</button>
        {/if}
        {#if current.previous}
          <button class="ghost" onclick={() => act('rollback')} disabled={busy || checking || !!hostError || !!current.rollback_blocked}>
            Вернуть {current.previous}
          </button>
        {/if}
      {/if}
    </div>

    <div class="row logs">
      <button class="ghost sm" aria-expanded={logOpen === 'run'} aria-controls="gp-plane-log" onclick={() => toggleLog('run')}>Журнал работы</button>
      <button class="ghost sm" aria-expanded={logOpen === 'install'} aria-controls="gp-plane-log" onclick={() => toggleLog('install')}>Журнал установки</button>
    </div>
    <div id="gp-plane-log">
      {#if logOpen}<pre class="log">{logText || 'Загрузка…'}</pre>{/if}
    </div>
  {/if}
</section>

<style>
  .channels {
    border: 0;
    margin: 0 0 12px;
    padding: 0;
  }
  .channels legend {
    margin-bottom: 4px;
    padding: 0;
    font-size: 13px;
    color: var(--muted);
  }
  .choices label {
    display: inline-flex;
    align-items: center;
    gap: 6px;
    min-height: 24px;
    padding-right: 8px;
    cursor: pointer;
  }
  .actions, .logs {
    margin-top: 12px;
  }
  .notice {
    margin-top: 12px;
  }
  .logs button[aria-expanded='true'] {
    background: var(--accent-soft);
    color: var(--accent);
  }
  .log {
    margin: 8px 0 0;
    max-height: 320px;
    overflow: auto;
    background: var(--surface-2);
    border-radius: 8px;
    padding: 10px;
    font-family: var(--font-mono);
    font-size: 11.5px;
    white-space: pre-wrap;
    overflow-wrap: anywhere;
  }
</style>
