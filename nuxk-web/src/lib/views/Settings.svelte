<script lang="ts">
  import { onMount } from 'svelte';
  import { api, HttpError, type HorizonScope, type SystemSettings } from '../api';
  import { status } from '../status.svelte';
  import { planeOf } from '../ui';

  let settings = $state<SystemSettings>();
  let info = $state<number | undefined>();
  let probe = $state<number | undefined>();
  let reconcile = $state<number | undefined>();
  let saving = $state(false);
  let error = $state('');
  let saved = $state(false);
  let loading = $state(true);
  let routingScope = $state<HorizonScope>();
  let routingSaving = $state(false);
  let routingError = $state('');
  let routingSaved = $state(false);
  const plane = $derived(planeOf(status.data));
  const changed = $derived(
    !!settings && (info !== settings.polling.info_every_sec || probe !== settings.polling.probe_every_sec ||
      reconcile !== settings.plane_every_sec),
  );
  const atDefaults = $derived(!!settings && info === settings.defaults.info_every_sec &&
    probe === settings.defaults.probe_every_sec && reconcile === settings.plane_every_default_sec);
  const maxSeconds = 9223372036;
  const canApplyScope = $derived(!!settings && !!routingScope &&
    (!settings.horizon_scope_configured || routingScope !== settings.horizon_scope || !!settings.routing_warning));

  function show(next: SystemSettings) {
    settings = next;
    info = next.polling.info_every_sec;
    probe = next.polling.probe_every_sec;
    reconcile = next.plane_every_sec;
  }

  function errorText(err: unknown, fallback: string) {
    if (err instanceof HttpError && err.status === 404) {
      return 'На подключённом узле управление настройками ещё недоступно.';
    }
    return err instanceof HttpError ? err.message : fallback;
  }

  let loadController: AbortController | undefined;

  async function load() {
    loadController?.abort();
    const controller = new AbortController();
    loadController = controller;
    loading = true;
    error = '';
    try {
      show(await api.settings(controller.signal));
      routingScope = settings?.horizon_scope;
    } catch (err) {
      if (!controller.signal.aborted) error = errorText(err, 'Не удалось получить настройки.');
    } finally {
      if (!controller.signal.aborted) loading = false;
    }
  }

  onMount(() => {
    void load();
    return () => loadController?.abort();
  });

  function useDefaults() {
    if (!settings) return;
    info = settings.defaults.info_every_sec;
    probe = settings.defaults.probe_every_sec;
    reconcile = settings.plane_every_default_sec;
    saved = false;
    error = '';
  }

  async function save(event: SubmitEvent) {
    event.preventDefault();
    if (saving || routingSaving || info === undefined || probe === undefined || !changed ||
      (settings?.plane_every_sec !== undefined && reconcile === undefined)) return;
    saving = true;
    error = '';
    saved = false;
    try {
      show(await api.savePolling({ info_every_sec: info, probe_every_sec: probe, plane_every_sec: reconcile }));
      saved = true;
    } catch (err) {
      error = errorText(err, 'Не удалось сохранить настройки.');
    } finally {
      saving = false;
    }
  }

  function onEdit() {
    saved = false;
    error = '';
  }

  async function saveRouting(event: SubmitEvent) {
    event.preventDefault();
    if (routingSaving || saving || !routingScope || !canApplyScope) return;
    routingSaving = true;
    routingError = '';
    routingSaved = false;
    try {
      settings = await api.saveHorizonScope(routingScope);
      routingScope = settings.horizon_scope;
      routingSaved = true;
    } catch (err) {
      routingError = errorText(err, 'Не удалось переключить режим маршрутизации.');
      try {
        settings = await api.settings();
      } catch {
        // Keep the last confirmed settings when the router cannot be reached.
      }
    } finally {
      routingSaving = false;
    }
  }

  function onRoutingEdit() {
    routingSaved = false;
    routingError = '';
  }
</script>

<div class="settings-grid">
  <section class="card">
    <div class="card-head"><h2>Проверки и синхронизация</h2></div>
    {#if loading}
      <p class="hint" role="status">Загружаем настройки…</p>
    {:else if settings}
      <form onsubmit={save}>
        <fieldset disabled={saving || routingSaving}>
          <div class="setting-row">
            <div>
              <label for="info-every">Опрос состояния</label>
              <p id="info-every-hint" class="hint">Как часто Horizon обновляет статус движков.</p>
            </div>
            <div class="seconds">
              <input id="info-every" type="number" min="1" max={maxSeconds} step="1" required
                bind:value={info} oninput={onEdit} aria-describedby="info-every-hint info-seconds" />
              <span class="muted" id="info-seconds">с</span>
            </div>
          </div>
          <div class="setting-row">
            <div>
              <label for="probe-every">Активная проверка</label>
              <p id="probe-every-hint" class="hint">Как часто Horizon проверяет соединения тестовыми запросами.</p>
            </div>
            <div class="seconds">
              <input id="probe-every" type="number" min="1" max={maxSeconds} step="1" required
                bind:value={probe} oninput={onEdit} aria-describedby="probe-every-hint probe-seconds" />
              <span class="muted" id="probe-seconds">с</span>
            </div>
          </div>
          {#if settings.plane_every_sec !== undefined}
            <div class="setting-row">
              <div>
                <label for="plane-every">Сверка списков с Keenetic</label>
                <p id="plane-every-hint" class="hint">Как часто Horizon проверяет списки и доменные маршруты. Изменения из Horizon отправляются сразу.</p>
              </div>
              <div class="seconds">
                <input id="plane-every" type="number" min="1" max={maxSeconds} step="1" required
                  bind:value={reconcile} oninput={onEdit} aria-describedby="plane-every-hint plane-seconds" />
                <span class="muted" id="plane-seconds">с</span>
              </div>
            </div>
          {/if}
        </fieldset>
        <div class="actions">
          <button type="submit" disabled={!changed || saving || routingSaving}>{saving ? 'Сохранение…' : 'Сохранить'}</button>
          <button type="button" class="ghost" onclick={useDefaults} disabled={saving || routingSaving || atDefaults}>
            Значения по умолчанию
          </button>
          <span class="hint save-result" role="status">{saved ? 'Настройки сохранены' : ''}</span>
        </div>
        {#if error}<p class="err-text" role="alert">{error}</p>{/if}
      </form>
    {:else}
      <p class="err-text" role="alert">{error}</p>
      <button class="ghost" onclick={load}>Повторить</button>
    {/if}
  </section>

  <section class="card">
    <div class="card-head"><h2>Маршрутизация</h2></div>
    {#if settings?.horizon_scope}
      <form class="scope-form" onsubmit={saveRouting} aria-busy={routingSaving}>
        <fieldset disabled={routingSaving || saving}>
          <legend>Режим</legend>
          <label class="route-choice">
            <input type="radio" name="horizon-scope" value="global" bind:group={routingScope} onchange={onRoutingEdit} />
            <span>
              <strong>Весь трафик</strong>
              <small class="muted">Общие правила для устройств сети и клиентов входящих VPN. Домены из списков идут через настроенные туннели.</small>
            </span>
          </label>
          <label class="route-choice">
            <input type="radio" name="horizon-scope" value="policy" bind:group={routingScope} onchange={onRoutingEdit} />
            <span>
              <strong>По политикам</strong>
              <small class="muted">Для каждого устройства и VPN-сервера можно выбрать Horizon или прямой выход.</small>
            </span>
          </label>
        </fieldset>
        <div class="actions">
          <button type="submit" disabled={saving || routingSaving || !canApplyScope}>
            {routingSaving ? 'Применяем…' : 'Применить режим'}
          </button>
          <span class="hint save-result" role="status">{routingSaved ? 'Режим применён' : ''}</span>
        </div>
        {#if routingError || settings.routing_warning}
          <p class="err-text" role="alert">{routingError || settings.routing_warning}</p>
        {/if}
        {#if routingScope !== settings.horizon_scope && !settings.routing_unconfirmed}
          <p class="hint">На роутере действует «{settings.horizon_scope === 'global' ? 'Весь трафик' : 'По политикам'}».</p>
        {/if}
      </form>
    {:else if settings?.routing_warning}
      <p class="err-text" role="alert">{settings.routing_warning}</p>
    {/if}
    <dl class="kv">
      <dt>Правила</dt><dd>{plane ? (plane.apply ? 'Применяются' : 'Режим плана') : 'Выключены'}</dd>
      {#if plane}
        {#if settings}
          <dt>IPv6 к доменам в списках туннелей</dt><dd>{settings.ipv6_deny ? 'Блокируется' : 'Разрешён'}</dd>
        {/if}
        <dt>Интерфейс WARP</dt><dd class="mono">{plane.ifaces?.warp || '—'}</dd>
        <dt>Интерфейс VLESS</dt><dd class="mono">{plane.ifaces?.vless || '—'}</dd>
      {/if}
    </dl>
  </section>
</div>

<style>
  .settings-grid {
    display: grid;
    grid-template-columns: minmax(0, 1fr);
    gap: 16px;
  }

  fieldset {
    padding: 0;
    margin: 0;
    border: 0;
    min-inline-size: 0;
  }

  .setting-row {
    display: flex;
    align-items: center;
    justify-content: space-between;
    gap: 20px;
    padding: 14px 0;
    border-bottom: 1px solid var(--line);
  }

  .setting-row label {
    font-weight: 600;
  }

  .setting-row .hint {
    margin: 4px 0 0;
  }

  .seconds {
    display: flex;
    gap: 8px;
    align-items: center;
  }

  .seconds input {
    width: 108px;
    min-height: 44px;
    box-sizing: border-box;
    padding: 8px 10px;
    font: inherit;
    color: var(--ink);
    background: var(--surface-2);
    border: 1px solid var(--line);
    border-radius: 8px;
  }

  .scope-form {
    padding-bottom: 16px;
    margin-bottom: 16px;
    border-bottom: 1px solid var(--line);
  }

  legend { margin-bottom: 8px; font-weight: 600; }

  .route-choice {
    display: flex;
    align-items: flex-start;
    gap: 10px;
    min-height: 44px;
    padding: 10px 0;
  }

  .route-choice input { margin-top: 3px; }
  .route-choice small { display: block; margin-top: 4px; line-height: 1.4; }

  .seconds input:focus-visible {
    outline: 2px solid var(--accent);
    outline-offset: 2px;
  }

  .actions {
    display: flex;
    flex-wrap: wrap;
    align-items: center;
    gap: 8px 12px;
    margin-top: 16px;
  }

  button {
    min-height: 44px;
  }

  .save-result:not(:empty) {
    color: var(--accent);
  }

  @media (max-width: 400px) {
    .setting-row { align-items: start; flex-direction: column; gap: 8px; }
  }
</style>

