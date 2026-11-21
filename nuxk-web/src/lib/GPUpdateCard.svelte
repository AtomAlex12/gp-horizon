<script lang="ts">
  import { onMount } from 'svelte';
  import { plugins, type PluginInfo, type Release } from './gp';
  import { gpInstalledTag, gpReleaseTarget, isGPUpdate, type GPChannel } from './gp-releases';

  let {
    plugin,
    locked = false,
    install,
  }: {
    plugin?: PluginInfo;
    locked?: boolean;
    install?: (tag: string) => Promise<void>;
  } = $props();

  let standalone = $state<PluginInfo>();
  let hostError = $state('');
  let releases = $state<Release[]>([]);
  let channel = $state<GPChannel>('stable');
  let checking = $state(false);
  let installing = $state(false);
  let catalogError = $state('');
  let installError = $state('');
  const current = $derived(plugin ?? standalone);
  const installed = $derived(gpInstalledTag(current?.version ?? ''));
  const currentRelease = $derived(releases.find((release) => release.tag === installed));
  const target = $derived(gpReleaseTarget(releases, channel));
  const busy = $derived(installing || current?.phase === 'installing' || locked);
  const canInstall = $derived(!!current && !!target && (current.phase === 'absent' || isGPUpdate(target, installed, releases)));

  const STAGE_LABEL = { stable: 'стабильная', alpha: 'альфа', prerelease: 'предварительная' };

  async function loadPlugin() {
    try {
      const state = await plugins.list();
      standalone = state.plugins.find((p) => p.name === 'gp');
      hostError = state.host ? (standalone ? '' : 'GP Plane отсутствует в каталоге плагинов.') : (state.reason || 'Хост плагинов недоступен.');
    } catch (e) {
      standalone = undefined;
      hostError = e instanceof Error ? e.message : String(e);
    }
  }

  async function check() {
    if (checking) return;
    checking = true;
    releases = [];
    catalogError = '';
    try {
      if (!install) await loadPlugin();
      if (current) releases = await plugins.releases('gp');
    } catch (e) {
      catalogError = e instanceof Error ? e.message : String(e);
    } finally {
      checking = false;
    }
  }

  function refresh() {
    if (!install && !checking && !installing) void loadPlugin();
  }

  onMount(() => {
    void check();
    if (install) return;
    const timer = setInterval(refresh, 3000);
    return () => clearInterval(timer);
  });

  async function start() {
    if (!target || !canInstall || checking || busy || hostError || catalogError) return;
    const tag = target.tag;
    installing = true;
    installError = '';
    try {
      if (install) await install(tag);
      else {
        await plugins.op('gp', 'install', tag);
        await loadPlugin();
      }
    } catch (e) {
      installError = e instanceof Error ? e.message : String(e);
    } finally {
      installing = false;
    }
  }
</script>

<section class="card" aria-labelledby="gp-update-heading">
  <div class="card-head">
    <h2 id="gp-update-heading">Обновления GP Plane (ядро)</h2>
    {#if installing || current?.phase === 'installing'}<span class="chip acc">устанавливается</span>{/if}
    <span class="spacer"></span>
    <button class="ghost sm" onclick={check} disabled={checking || busy}>{checking ? 'Проверяю…' : 'Проверить'}</button>
  </div>

  <fieldset class="channels" disabled={busy}>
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
    {#if installError}<p class="err-text">{installError}</p>{/if}
    {#if !install && !busy && current}
      {#if current.notice}<p class="banner deg notice">{current.notice}</p>{/if}
      {#if current.phase !== 'running' && current.last_error}
        <p class="err-text">{current.last_error}</p>
      {:else if current.phase === 'failed' && !current.notice}
        <p class="err-text">GP Plane не запустился. Подробности в журнале работы на странице «Плагины».</p>
      {/if}
    {/if}
    {#if target && current && installed && !canInstall}
      <p class="hint">{target.tag === installed ? 'Этот выпуск уже установлен.' : 'Выбранный выпуск не новее установленного.'}</p>
    {/if}
  </div>

  {#if target && canInstall && !checking && !hostError && !catalogError}
    <div class="row actions">
      <button onclick={start} disabled={busy}>
        {current?.phase === 'absent' ? 'Установить' : 'Обновить до'} {target.version}
      </button>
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
  .actions {
    margin-top: 12px;
  }
  .notice {
    margin-top: 12px;
  }
</style>
