<script lang="ts">
  import { onMount } from 'svelte';
  import { api, HttpError } from '../api';
  import { createVpnPolicySession, initialVpnPolicyState } from '../vpn-policy';

  let { onUnavailable }: { onUnavailable: () => void } = $props();
  const modes = [
    { id: 'horizon', label: 'Через Horizon' },
    { id: 'direct', label: 'Напрямую' },
  ] as const;
  const modeName = { horizon: 'Через Horizon', direct: 'Напрямую', other: 'Другая политика' };
  const clientDnsLabel = 'Собственный DNS клиента на порту 53';
  const dnsResolverName = {
    horizon: 'Через DNS Horizon',
    system: 'Через роутер, DNS роутера',
    client: 'По настройкам устройства',
  };
  let view = $state.raw(initialVpnPolicyState);
  const failedServer = $derived(view.servers?.find((server) => server.id === view.writeError?.id));
  const session = createVpnPolicySession({
    read: async (signal) => {
      try {
        return await api.vpnPolicy(signal);
      } catch (error) {
        if (error instanceof HttpError && error.status === 404) {
          throw new Error('В этой версии агента роутера управление входящими VPN недоступно.');
        }
        throw error;
      }
    },
    write: api.setVpnPolicy,
  }, (next) => {
    view = next;
    if (next.global) onUnavailable();
  });

  onMount(() => {
    const refresh = () => {
      if (!document.hidden) void session.refresh();
    };
    void session.refresh();
    const timer = window.setInterval(refresh, 6000);
    document.addEventListener('visibilitychange', refresh);
    window.addEventListener('focus', refresh);
    return () => {
      window.clearInterval(timer);
      document.removeEventListener('visibilitychange', refresh);
      window.removeEventListener('focus', refresh);
      session.dispose();
    };
  });
</script>

{#if !view.global}
<section class={['vpn-policy', { card: !view.servers?.length }]} aria-label="Маршрут входящих VPN">
  {#if view.readError}
    <div class="vpn-error">
      <p class="err-text" role="alert">
        {view.servers ? 'Показаны последние подтверждённые назначения. ' : ''}{view.readError}
      </p>
      <button type="button" class="ghost" onclick={session.refresh}>Обновить</button>
    </div>
  {/if}
  {#if view.writeError && !failedServer}
    <p class="err-text" role="alert">Не удалось сохранить настройки. {view.writeError.message}</p>
  {/if}

  {#if view.servers?.length}
    <p class="muted vpn-intro">
      Настройки действуют для всех клиентов VPN-сервера.
      <span id="vpn-client-dns-hint">DoH и DoT уже разрешены.</span>
    </p>
    <div class="vpn-table-panel">
      <!-- svelte-ignore a11y_no_redundant_roles (Preserve table semantics when cells stack on narrow screens.) -->
      <table class="vpn-table" role="table" aria-label="Маршруты входящих VPN">
        <!-- svelte-ignore a11y_no_redundant_roles (Preserve table semantics in the stacked layout.) -->
        <thead role="rowgroup">
          <!-- svelte-ignore a11y_no_redundant_roles (Preserve table semantics in the stacked layout.) -->
          <tr role="row">
            <th role="columnheader" scope="col">VPN-сервер</th>
            <th role="columnheader" scope="col" id="vpn-route-heading">Выход в интернет</th>
            <th role="columnheader" scope="col">DNS</th>
            <th role="columnheader" scope="col" id="vpn-client-dns-heading">{clientDnsLabel}</th>
          </tr>
        </thead>
        <!-- svelte-ignore a11y_no_redundant_roles (Preserve table semantics in the stacked layout.) -->
        <tbody role="rowgroup">
          {#each view.servers as server (server.id)}
            {@const shared = server.interface
              ? view.servers.filter((item) => item.id !== server.id && item.interface === server.interface)
              : []}
            {@const saving = view.saving === server.id}
            {@const locked = view.saving !== null || view.readError !== null}
            {@const nameId = `vpn-name-${server.id}`}
            <!-- svelte-ignore a11y_no_redundant_roles (Preserve table semantics in the stacked layout.) -->
            <tr role="row">
              <th role="rowheader" scope="row">
                <span class="vpn-name" id={nameId}>{server.name}</span>
                {#if shared.length}
                  <p class="muted vpn-note">Общий маршрут с {shared.map((item) => item.name).join(', ')}</p>
                {/if}
                {#if server.reason && server.reason !== server.dns_error}
                  <p class="muted vpn-note">{server.reason}</p>
                {/if}
                <span class="vpn-status muted" role="status">
                  {#if saving}
                    <span class="vpn-spinner" aria-hidden="true"></span> Сохранение…
                  {:else if view.saved === server.id}
                    Настройки сохранены
                  {/if}
                </span>
                {#if view.writeError?.id === server.id}
                  <p class="err-text vpn-note" role="alert">Не удалось сохранить настройки. {view.writeError.message}</p>
                {/if}
              </th>
              <td role="cell">
                <span class="vpn-mobile-label" aria-hidden="true">Выход в интернет</span>
                {#if server.writable}
                  <select
                    class={['vpn-route', { horizon: server.mode === 'horizon' }]}
                    aria-labelledby={`vpn-route-heading ${nameId}`}
                    aria-disabled={locked}
                    aria-busy={saving}
                    value={server.mode}
                    onchange={(event) => {
                      const selected = event.currentTarget.value;
                      // Keep the confirmed choice visible until the router answers.
                      event.currentTarget.value = server.mode;
                      if (!locked && (selected === 'horizon' || selected === 'direct')) {
                        void session.select(server.id, selected);
                      }
                    }}
                  >
                    {#if server.mode === 'other'}
                      <option value="other" disabled>{modeName.other}</option>
                    {/if}
                    {#each modes as mode (mode.id)}
                      <option value={mode.id}>{mode.label}</option>
                    {/each}
                  </select>
                {:else}
                  <span>{modeName[server.mode]}</span>
                {/if}
              </td>
              <td class="vpn-resolution" role="cell">
                <span class="vpn-mobile-label" aria-hidden="true">DNS</span>
                <span aria-live="polite" aria-atomic="true">
                  {#if server.dns_error}
                    <span class="muted">{server.dns_error}</span>
                  {:else if server.dns_resolver}
                    {dnsResolverName[server.dns_resolver]}
                  {:else}
                    <span class="muted">—</span>
                  {/if}
                </span>
              </td>
              <td role="cell">
                {#if server.dns_mode}
                  <label class="vpn-dns-choice">
                    <input
                      type="checkbox"
                      aria-labelledby={`vpn-client-dns-heading ${nameId}`}
                      aria-describedby="vpn-client-dns-hint"
                      checked={server.dns_mode === 'client'}
                      disabled={!server.dns_writable || server.mode === 'other'}
                      aria-disabled={locked}
                      onchange={(event) => {
                        const selected = event.currentTarget.checked ? 'client' : 'route';
                        event.currentTarget.checked = server.dns_mode === 'client';
                        if (!locked) void session.selectDNS(server.id, selected);
                      }}
                    >
                    <span class="vpn-mobile-label" aria-hidden="true">{clientDnsLabel}</span>
                  </label>
                {:else}
                  <span class="vpn-mobile-label" aria-hidden="true">{clientDnsLabel}</span>
                  <span class="muted">Недоступно</span>
                {/if}
              </td>
            </tr>
          {/each}
        </tbody>
      </table>
    </div>
  {:else if view.servers}
    <p class="muted vpn-empty">
      Настроенные VPN-серверы появятся здесь после настройки в Keenetic.
      Поддерживаются WireGuard, OpenVPN, IKEv2/IPsec, IKEv1/IPsec XAuth, L2TP/IPsec, PPTP и OpenConnect.
    </p>
  {:else if !view.readError}
    <p class="muted vpn-empty" role="status">Загружаем VPN-серверы…</p>
  {/if}
</section>
{/if}

<style>
  .vpn-policy { container-type: inline-size; }
  .vpn-intro { margin: 0 0 12px; }
  .vpn-table-panel {
    background: var(--surface);
    border: 1px solid var(--line);
    border-radius: 10px;
    box-shadow: var(--shadow);
  }
  .vpn-table { width: 100%; border-collapse: collapse; text-align: left; }
  .vpn-table th, .vpn-table td { padding: 8px 12px; border-bottom: 0; overflow-wrap: anywhere; }
  .vpn-table th {
    color: inherit;
    font-size: inherit;
    text-transform: none;
    letter-spacing: normal;
    white-space: normal;
  }
  .vpn-table thead th { padding-block: 10px; background: var(--surface-2); color: var(--ink-2); font-size: 12px; font-weight: 600; }
  .vpn-table thead th:first-child { border-start-start-radius: 9px; }
  .vpn-table thead th:last-child { border-start-end-radius: 9px; }
  .vpn-table th:last-child, .vpn-table td:last-child { text-align: center; }
  .vpn-table tbody tr { border-top: 1px solid var(--line); }
  .vpn-table tbody th { font-weight: 400; }
  .vpn-name { display: block; font-weight: 650; }
  .vpn-note { margin: 3px 0 0; font-size: 12px; }
  .vpn-resolution { width: 32%; }
  .vpn-route { max-width: 100%; min-height: 36px; background: var(--surface); }
  .vpn-route.horizon { background: var(--accent-soft); }
  .vpn-route option { background: var(--surface); }
  .vpn-route[aria-disabled='true'] { opacity: 0.65; }
  .vpn-dns-choice {
    display: inline-flex;
    align-items: center;
    justify-content: center;
    gap: 8px;
    min-width: 44px;
    min-height: 44px;
  }
  .vpn-dns-choice input { margin: 0; width: 16px; height: 16px; accent-color: var(--accent); }
  .vpn-dns-choice input[aria-disabled='true'] { opacity: 0.65; }
  .vpn-mobile-label { display: none; }
  .vpn-status { display: inline-flex; align-items: center; gap: 6px; font-size: 12px; }
  .vpn-status:empty { display: block; }
  .vpn-spinner {
    width: 14px;
    height: 14px;
    border: 2px solid var(--line);
    border-top-color: var(--accent);
    border-radius: 50%;
    animation: vpn-spin 0.8s linear infinite;
  }
  .vpn-error { display: flex; flex-wrap: wrap; align-items: center; gap: 8px; margin-bottom: 12px; }
  .vpn-error p, .vpn-empty { margin: 0; }
  .vpn-error button { min-height: 44px; }
  @keyframes vpn-spin { to { transform: rotate(360deg); } }
  @media (prefers-reduced-motion: reduce) { .vpn-spinner { animation: none; } }
  @media (pointer: coarse) {
    .vpn-route { min-height: 44px; font-size: 16px; }
  }
  @container (max-width: 520px) {
    .vpn-table thead { position: absolute; width: 1px; height: 1px; overflow: hidden; clip-path: inset(50%); }
    .vpn-table, .vpn-table tbody, .vpn-table tr, .vpn-table th, .vpn-table td { display: block; }
    .vpn-table tbody tr { padding: 12px; }
    .vpn-table tbody tr:first-child { border-top: 0; }
    .vpn-table th, .vpn-table td { padding: 4px 0; }
    .vpn-table td:last-child { text-align: left; }
    .vpn-resolution { width: auto; }
    .vpn-mobile-label { display: block; color: var(--ink-2); font-size: 12px; }
    .vpn-route { margin-top: 4px; }
    .vpn-dns-choice .vpn-mobile-label { color: var(--ink); font-size: inherit; }
  }
</style>
