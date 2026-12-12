<script lang="ts">
  import { onMount } from 'svelte';
  import { api, HttpError } from '../api';
  import Devices from './Devices.svelte';
  import VpnPolicies from './VpnPolicies.svelte';

  type Section = 'lan' | 'vpn';
  let { section, select }: { section: Section; select: (next: Section) => void } = $props();
  let vpnAvailable = $state<boolean>();
  let scopeReadFailed = $state(false);
  const sections = [
    { key: 'lan', label: 'Устройства сети' },
    { key: 'vpn', label: 'Входящие VPN' },
  ] as const;
  const buttonId = (key: Section) => `horizon-device-section-${key}`;
  const panelId = (key: Section) => `horizon-device-panel-${key}`;

  onMount(() => {
    const request = new AbortController();
    let checking = false;
    const refresh = async () => {
      if (checking || document.hidden) return;
      checking = true;
      try {
        const settings = await api.settings(request.signal);
        if (!request.signal.aborted) {
          vpnAvailable = settings.horizon_scope === 'policy' && !settings.routing_unconfirmed;
          scopeReadFailed = false;
        }
      } catch (error) {
        if (request.signal.aborted) return;
        if (error instanceof HttpError && error.status === 404) {
          vpnAvailable = false;
          scopeReadFailed = false;
        } else {
          scopeReadFailed = true;
        }
      } finally {
        checking = false;
      }
    };
    void refresh();
    const timer = window.setInterval(refresh, 6000);
    document.addEventListener('visibilitychange', refresh);
    window.addEventListener('focus', refresh);
    return () => {
      request.abort();
      window.clearInterval(timer);
      document.removeEventListener('visibilitychange', refresh);
      window.removeEventListener('focus', refresh);
    };
  });

  $effect(() => {
    if (vpnAvailable === false && section === 'vpn') select('lan');
  });

  function navigate(event: KeyboardEvent) {
    let next: Section;
    switch (event.key) {
      case 'Home': next = 'lan'; break;
      case 'End': next = 'vpn'; break;
      case 'ArrowLeft':
      case 'ArrowRight': next = section === 'lan' ? 'vpn' : 'lan'; break;
      default: return;
    }
    event.preventDefault();
    select(next);
    document.getElementById(buttonId(next))?.focus();
  }
</script>

{#if vpnAvailable && !scopeReadFailed}
<div class="seg device-tabs" role="tablist" aria-label="Политики Horizon">
  {#each sections as { key, label } (key)}
    <button
      type="button"
      role="tab"
      id={buttonId(key)}
      aria-controls={panelId(key)}
      aria-selected={section === key}
      tabindex={section === key ? 0 : -1}
      class={{ on: section === key }}
      onclick={() => select(key)}
      onkeydown={navigate}
    >{label}</button>
  {/each}
</div>

{#each sections as { key } (key)}
  <div role="tabpanel" hidden={section !== key} id={panelId(key)} aria-labelledby={buttonId(key)} tabindex="0">
    {#if section === key}
      {#if key === 'vpn'}<VpnPolicies onUnavailable={() => (vpnAvailable = false)} />{:else}<Devices />{/if}
    {/if}
  </div>
{/each}
{:else if section === 'lan' || vpnAvailable === false}
  <Devices />
{:else if scopeReadFailed}
  <p class="err-text" role="status">Не удалось проверить режим маршрутизации. Повторяем проверку…</p>
{:else}
  <p class="muted" role="status">Проверяем режим маршрутизации…</p>
{/if}

<style>
  .device-tabs { margin-bottom: 12px; }
  .device-tabs button { min-height: 44px; }
</style>
