<script lang="ts">
  import { api } from '../api';
  import { status, node, setup, pollNow } from '../status.svelte';
  import { ENGINE_LABEL, ago, fmtDur, roleLabel } from '../ui';
  import UpdateCard from '../UpdateCard.svelte';
  import Settings from './Settings.svelte';

  let { go, section }: { go: (tab: string) => void; section: 'overview' | 'settings' } = $props();
  const i = $derived(node.info);

  // a dev/stand build logs in with a baked-in token: nothing to log out of
  const baked = !!import.meta.env.VITE_API_TOKEN;

  async function logout() {
    try {
      await api.logout(node.via === 'controller' ? 'controller' : 'agent');
    } finally {
      status.data = null;
      pollNow();
    }
  }

  function reconnect() {
    setup.reconnect = true;
    setup.step = 'agent';
  }
</script>

<nav class="seg system-nav" aria-label="Разделы системы">
  <button type="button" class={{ on: section === 'overview' }} aria-current={section === 'overview' ? 'page' : undefined}
    onclick={() => go('system')}>Обзор</button>
  <button type="button" class={{ on: section === 'settings' }} aria-current={section === 'settings' ? 'page' : undefined}
    onclick={() => go('system/settings')}>Настройки</button>
</nav>

{#if section === 'settings'}
  <Settings />
{:else}
<UpdateCard />
<div class="grid g2">
  <section class="card">
    <div class="card-head">
      <h2>Узел</h2>
      <span class="chip {i?.role === 'router' ? 'acc' : 'deg'}">{roleLabel(i)}</span>
    </div>
    <dl class="kv">
      {#if i}
        {#if i.role === 'router'}
          <dt>модель</dt><dd>{i.model || '—'}</dd>
          <dt>KeeneticOS</dt><dd class="mono">{i.firmware || '—'}</dd>
        {/if}
        <dt>имя</dt><dd class="mono">{i.hostname}</dd>
        <dt>архитектура</dt><dd class="mono">{i.arch} · Linux {i.kernel}</dd>
        <dt>работает</dt><dd>{fmtDur(i.uptime_sec)}</dd>
        <dt>nuxk-core запущен</dt><dd>{ago(i.core_since)}</dd>
      {:else}
        <dt>сведения</dt><dd>агент не сообщил (старая версия nuxk-core)</dd>
      {/if}
    </dl>
    {#if i?.role === 'stand'}
      <p class="banner deg note">
        Это тестовый стенд в Docker на Raspberry Pi. Движки здесь настоящие, но маршрутизации Keenetic нет — списки
        работают только на роутере.
      </p>
    {/if}
  </section>

  <section class="card">
    <div class="card-head">
      <h2>Как открыт интерфейс</h2>
      <span class="chip {node.via === 'controller' ? 'acc' : ''}">{node.via === 'controller' ? 'через контроллер Pi' : 'напрямую с узла'}</span>
    </div>
    <dl class="kv">
      {#if node.via === 'controller' && node.agent}
        <dt>агент</dt><dd class="mono">{node.agent.url}</dd>
        <dt>связь</dt>
        <dd>{#if node.agent.reachable}<span class="chip ok">есть</span>{:else}<span class="chip warn">нет</span>{/if}</dd>
        {#if node.agent.last_error}<dt>ошибка</dt><dd class="err-text">{node.agent.last_error}</dd>{/if}
        <dt>nuxk-controller</dt><dd class="mono">{node.agent.controller_version}</dd>
        <dt>история графиков</dt><dd>1 час на контроллере</dd>
      {:else}
        <dt>история графиков</dt><dd>10 минут, пока открыта вкладка</dd>
      {/if}
      <dt>живые события</dt><dd>{status.live ? 'поток SSE' : 'опрос раз в 5 с'}</dd>
    </dl>
    <div class="row top">
      {#if node.via === 'controller'}<button class="ghost" onclick={reconnect}>Сменить роутер</button>{/if}
      {#if !baked}<button class="ghost" onclick={logout}>Выйти</button>{/if}
    </div>
  </section>
</div>

<section class="card">
  <div class="card-head"><h2>Версии</h2></div>
  <dl class="kv">
    <dt>nuxk-core</dt><dd class="mono">{status.data?.version ?? '—'}{i?.commit ? ` · ${i.commit}` : ''}</dd>
    <dt>nuxk-web</dt><dd class="mono">{__APP_VERSION__}{__LITE__ ? ' · lite' : ''}</dd>
    {#each status.data?.engines ?? [] as e (e.kind)}<dt>{ENGINE_LABEL[e.kind]}</dt><dd class="mono">{e.version || '—'}</dd>{/each}
    <dt>API</dt><dd class="mono">/api/v1 · OpenAPI</dd>
  </dl>
</section>
{/if}

<style>
  .system-nav { margin-bottom: 12px; }
  .system-nav button { min-height: 44px; }
  .note {
    margin-top: 12px;
    display: block;
  }
  .top {
    margin-top: 12px;
  }
</style>
