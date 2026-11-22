<script lang="ts">
  import type { Snippet } from 'svelte';
  import GpWorkspace from '../GpWorkspace.svelte';
  import Gp2Workspace from '../Gp2Workspace.svelte';
  import { node } from '../status.svelte';
  import { plugins, PHASE_LABEL, type PluginInfo, type PluginsState } from '../gp';
  import { createGp2Client } from '../gp2-client';
  import { HttpError } from '../api';

  let { children, go, active, visible }: {
    children: Snippet; active: string; visible: boolean; go: (tab: string) => void;
  } = $props();
  const client = createGp2Client();
  let st = $state<PluginsState | null>(null);
  let currentAPI = $state<'1' | '2'>();
  let version = $state('');
  let online = $state(false);
  let checked = $state(false);
  let error = $state('');
  const gpInfo = $derived<PluginInfo | undefined>(st?.plugins.find(item => item.name === 'gp'));

  $effect(() => {
    if (!visible || node.via !== 'controller') return;
    const lifetime = new AbortController();
    let loading = false;
    async function load() {
      if (loading) return;
      loading = true;
      try {
        const state = await plugins.list();
        if (lifetime.signal.aborted) return;
        st = state;
        const info = state.plugins.find(item => item.name === 'gp');
        if (!(info?.phase === 'running' || info?.runtime_running)) {
          online = false;
          error = '';
          return;
        }
        try {
          const status = await client.getCoreStatus({}, { signal: lifetime.signal });
          if (lifetime.signal.aborted) return;
          if (status.api_version !== '2') throw new Error('Core вернул неизвестную версию API.');
          currentAPI = '2';
          version = status.core_version;
          online = true;
        } catch (reason) {
          if (lifetime.signal.aborted) return;
          if (!(reason instanceof HttpError) || reason.code !== 'gp_api_version') throw reason;
          currentAPI = '1';
          online = true;
        }
        error = '';
      } catch (reason) {
        if (lifetime.signal.aborted) return;
        online = false;
        error = reason instanceof Error ? reason.message : String(reason);
      } finally {
        loading = false;
        if (!lifetime.signal.aborted) checked = true;
      }
    }
    void load();
    const timer = setInterval(load, 5000);
    return () => {
      clearInterval(timer);
      lifetime.abort();
    };
  });
</script>

{#snippet openSystem()}
  <button class="ghost" onclick={() => go('system')}>Открыть «Систему»</button>
{/snippet}

<GpWorkspace {active} {go} api={currentAPI} {online} {version} checking={!checked && node.via === 'controller'}>
  {#if node.via !== 'controller'}
    <section class="card empty">
      <h2>Работает в контроллере на Pi</h2>
      <p>Подбор стратегий выполняется на Raspberry Pi. Откройте панель контроллера.</p>
    </section>
  {:else if currentAPI === '2'}
    {#if !online && visible}
      <div class="banner warn row">
        <span role="status">{error || (gpInfo ? `GP Plane: ${PHASE_LABEL[gpInfo.phase]}.` : 'Нет связи с ядром GP Plane.')}</span>
        {@render openSystem()}
      </div>
    {/if}
    <Gp2Workspace {active} {visible} connected={online} {go} />
  {:else if currentAPI === '1' && online}
    {@render children()}
  {:else if !st}
    <p class="muted">{error || 'Проверяем подключение…'}</p>
    {#if error}{@render openSystem()}{/if}
  {:else if !st.host}
    <section class="card empty">
      <h2>GP Plane недоступен</h2>
      <p>{st.reason ?? 'Контроллер запущен без хоста плагинов.'}</p>
      {@render openSystem()}
    </section>
  {:else if gpInfo?.phase === 'running' || gpInfo?.runtime_running}
    <p class="hint">{error || 'Проверяем версию API…'}</p>
    {#if error}{@render openSystem()}{/if}
  {:else}
    <section class="card empty">
      <h2>GP Plane недоступен</h2>
      <p>
        {#if !gpInfo}
          Эта сборка контроллера не поддерживает GP Plane.
        {:else if gpInfo.phase === 'absent'}
          GP Plane ещё не установлен.
        {:else}
          GP Plane: {PHASE_LABEL[gpInfo.phase]}.{gpInfo.last_error ? ` ${gpInfo.last_error}` : ''}
        {/if}
      </p>
      {@render openSystem()}
    </section>
  {/if}
</GpWorkspace>

<style>
  h2 { font-size: 15px; color: var(--ink); margin-bottom: 8px; }
  .empty p { max-width: 560px; margin: 0 auto 12px; }
  .banner { margin: 0 0 16px; }
</style>
