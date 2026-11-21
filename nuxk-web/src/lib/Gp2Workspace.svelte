<script lang="ts">
  import { untrack } from 'svelte';
  import { GpBundles, GpCurrentSearch, GpDomainLists, GpFrame, GpHistory, GpSearch, GpSession, GpStrategies } from '@gp-plane/gp-ui/api2';
  import { createGp2Client } from './gp2-client';
  import GpService from './GpService.svelte';
  import { runDraft } from './gpdraft.svelte';

  let { active, visible, connected, go }: {
    active: string; visible: boolean; connected: boolean; go: (tab: string) => void;
  } = $props();
  const client = createGp2Client();
  const session = new GpSession(client);
  let catalog = $state<'strategies' | 'bundles'>('strategies');
  const showRun = $derived(Boolean(session.current.active || session.terminal || session.knownRun));

  $effect(() => {
    if (!visible) return;
    session.start();
    const timer = setInterval(() => session.refresh(), 5000);
    return () => {
      clearInterval(timer);
      session.dispose();
      session.pending = '';
    };
  });

  $effect(() => {
    if (active !== 'runs' || !runDraft.v) return;
    const domains = [...runDraft.v.domains];
    untrack(() => {
      session.form = { engine: 'blockcheck2-gp', parameters: {}, domains };
      session.formVersion++;
      runDraft.v = null;
    });
  });
</script>

{#if visible && session.status?.busy}
  <p class="banner warn" role="status">Ядро занято{session.status.operation === 'search' ? ' · идёт поиск' : ''}. Чтение и навигация доступны.</p>
{/if}
{#if visible && (session.statusError || session.currentError || session.error)}
  <div class="banner warn connection" role="alert">
    {#if session.statusError}<div>Статус ядра · {session.statusError}</div>{/if}
    {#if session.currentError}<div>Текущий поиск · {session.currentError}</div>{/if}
    {#if session.error}<div>{session.error}</div>{/if}
    <button class="ghost" onclick={() => { session.error = ''; void session.refresh(); void session.loadLists(); void session.loadMilestones(); }}>Повторить чтение</button>
  </div>
{/if}

<div hidden={active !== 'gpservice'}>
  <GpService {client} {session} online={connected} {go} />
</div>

{#if active === 'runs'}
  {#if showRun}
    <GpCurrentSearch {client} {session} />
  {:else}
    <GpSearch {client} {session} />
  {/if}
{:else if active === 'strategies'}
  <GpFrame>
    <div class="subnav" aria-label="Виды результатов">
      <button aria-pressed={catalog === 'strategies'} onclick={() => catalog = 'strategies'}>Стратегии</button>
      <button aria-pressed={catalog === 'bundles'} onclick={() => catalog = 'bundles'}>Комплекты</button>
    </div>
  </GpFrame>
  {#if catalog === 'strategies'}
    <GpStrategies {client} {session} />
  {:else}
    <GpBundles {client} {session} />
  {/if}
{:else if active === 'results'}
  <GpHistory {client} {session} onNew={() => go('runs')} onCurrent={() => go('runs')} onCatalog={context => {
    session.catalogContext = context;
    catalog = 'strategies';
    go('strategies');
  }} />
{:else if active === 'gpdata'}
  <GpDomainLists {client} {session} onSearch={() => go('runs')} />
{/if}

<style>
  .banner { margin: 0 0 16px; }
  .connection button { margin-top: 8px; }
</style>
