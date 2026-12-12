<script lang="ts">
  import { onMount, tick } from 'svelte';
  import { api, HttpError, type HorizonDevicePolicy } from '../api';

  type Drag =
    | { id: string; kind: 'mouse' | 'keyboard' }
    | { id: string; kind: 'touch'; pointerId: number; x: number; y: number; target: boolean | null };

  const groupNames = { through: 'Horizon', bypass: 'Напрямую' };

  let saved = $state<HorizonDevicePolicy | null>(null);
  let excluded = $state<string[]>([]);
  let saving = $state(false);
  let drag = $state<Drag | null>(null);
  let scrollFrame = 0;
  let message = $state<{ error: boolean; text: string } | null>(null);
  let refreshing = false;

  const excludedIds = $derived(new Set(excluded));
  const devices = $derived.by(() => {
    const listed = (saved?.devices ?? []).map((device) => ({ ...device, listed: true }));
    const ids = new Set(listed.map((device) => device.id));
    const missing = (saved?.excluded ?? [])
      .filter((id) => !ids.has(id))
      .map((id) => ({ id, name: id, ipv4: undefined, listed: false }));
    return [...listed, ...missing];
  });
  const groups = $derived([
    { title: groupNames.through, processed: true, devices: devices.filter((device) => isProcessed(device.id)) },
    { title: groupNames.bypass, processed: false, devices: devices.filter((device) => !isProcessed(device.id)) },
  ]);
  const touchDevice = $derived(drag?.kind === 'touch' ? devices.find((device) => device.id === drag?.id) : undefined);

  function show(data: HorizonDevicePolicy) {
    saved = data;
    excluded = [...data.excluded];
  }

  async function load(signal?: AbortSignal) {
    message = null;
    try {
      show(await api.devicePolicy(signal));
    } catch (error) {
      if (signal?.aborted) return;
      const text = error instanceof HttpError && error.status === 404
        ? 'Агент роутера не поддерживает общую политику устройств Horizon.'
        : error instanceof Error ? error.message : String(error);
      message = { error: true, text };
    }
  }

  onMount(() => {
    const controller = new AbortController();
    const refresh = () => {
      if (!document.hidden) void refreshPolicy(controller.signal);
    };
    void load(controller.signal);
    const timer = window.setInterval(refresh, 6000);
    document.addEventListener('visibilitychange', refresh);
    return () => {
      window.clearInterval(timer);
      document.removeEventListener('visibilitychange', refresh);
      controller.abort();
      cancelDrag();
    };
  });

  async function refreshPolicy(signal: AbortSignal) {
    const previous = saved;
    if (!previous || saving || refreshing) return;
    refreshing = true;
    try {
      const data = await api.devicePolicy(signal);
      if (signal.aborted || saved !== previous || saving) return;
      if (!!data.global !== !!previous.global) {
        cancelDrag();
        show(data);
        message = null;
        return;
      }
      if (drag || message?.error) return;
      const changed = data.excluded.length !== previous.excluded.length
        || data.excluded.some((id) => !previous.excluded.includes(id));
      show(data);
      if (changed) message = { error: false, text: 'Назначения устройств обновлены.' };
    } catch (error) {
      if (!signal.aborted && saved === previous && !saving && !drag && !message?.error) {
        // Keep the last confirmed assignment and retry at the next refresh.
        saved = { ...previous, warning: error instanceof Error ? error.message : String(error) };
      }
    } finally {
      refreshing = false;
    }
  }

  function isProcessed(id: string) {
    return !excludedIds.has(id);
  }

  function cancelDrag() {
    drag = null;
    cancelAnimationFrame(scrollFrame);
    scrollFrame = 0;
  }

  function move(id: string, processed: boolean, restoreFocus = false) {
    if (saving || isProcessed(id) === processed) return;
    excluded = processed ? excluded.filter((item) => item !== id) : [...excluded, id];
    void save();
    if (restoreFocus) {
      void tick().then(() => document.getElementById(`horizon-device-card-${id}`)?.focus());
    }
  }

  function startDrag(event: DragEvent, id: string) {
    if (saving || drag?.kind === 'touch' || !event.dataTransfer) {
      event.preventDefault();
      return;
    }
    event.dataTransfer.setData('application/x-horizon-device', 'move');
    event.dataTransfer.effectAllowed = 'move';
    drag = { id, kind: 'mouse' };
  }

  function allowDrop(event: DragEvent, processed: boolean) {
    if (drag?.kind !== 'mouse' || saving || isProcessed(drag.id) === processed) return;
    event.preventDefault();
    if (event.dataTransfer) event.dataTransfer.dropEffect = 'move';
  }

  function drop(event: DragEvent, processed: boolean) {
    if (drag?.kind !== 'mouse') return;
    event.preventDefault();
    const { id } = drag;
    cancelDrag();
    move(id, processed);
  }

  function keyboardDrag(id: string) {
    if (saving) return;
    if (drag?.kind === 'keyboard' && drag.id === id) {
      cancelDrag();
      move(id, !isProcessed(id), true);
    } else {
      cancelDrag();
      drag = { id, kind: 'keyboard' };
    }
  }

  function handleKey(event: KeyboardEvent, id: string) {
    if (event.key === 'Escape' && drag?.kind === 'keyboard') {
      event.preventDefault();
      cancelDrag();
      return;
    }
    if (event.key !== ' ' && event.key !== 'Enter') return;
    event.preventDefault();
    if (!event.repeat) keyboardDrag(id);
  }

  function groupAt(x: number, y: number) {
    const group = document.elementFromPoint(x, y)?.closest<HTMLElement>('[data-horizon-group]');
    return group ? group.dataset.horizonGroup === 'through' : null;
  }

  function touchStart(event: PointerEvent, id: string) {
    if (event.pointerType === 'mouse' || !event.isPrimary || saving || drag?.kind === 'touch') return;
    if (!(event.target instanceof Element) || !event.target.closest('.drag-grip')) return;
    if (!(event.currentTarget instanceof HTMLButtonElement)) return;
    event.preventDefault();
    event.currentTarget.setPointerCapture(event.pointerId);
    drag = { id, kind: 'touch', pointerId: event.pointerId, x: event.clientX, y: event.clientY, target: null };
  }

  function scrollForTouch() {
    scrollFrame = 0;
    if (drag?.kind !== 'touch') return;
    const edge = 56;
    const delta = drag.y < edge ? -10 : drag.y > window.innerHeight - edge ? 10 : 0;
    if (!delta) return;
    const before = window.scrollY;
    window.scrollBy(0, delta);
    drag.target = groupAt(drag.x, drag.y);
    if (window.scrollY !== before) scrollFrame = requestAnimationFrame(scrollForTouch);
  }

  function touchMove(event: PointerEvent) {
    if (drag?.kind !== 'touch' || drag.pointerId !== event.pointerId) return;
    drag.x = event.clientX;
    drag.y = event.clientY;
    drag.target = groupAt(drag.x, drag.y);
    if (!scrollFrame) scrollFrame = requestAnimationFrame(scrollForTouch);
  }

  function touchEnd(event: PointerEvent) {
    if (drag?.kind !== 'touch' || drag.pointerId !== event.pointerId) return;
    const { id } = drag;
    const target = groupAt(event.clientX, event.clientY);
    cancelDrag();
    if (target !== null) move(id, target);
  }

  function touchCancel(event: PointerEvent) {
    if (drag?.kind === 'touch' && drag.pointerId === event.pointerId) cancelDrag();
  }

  function isDropTarget(processed: boolean) {
    return drag !== null && isProcessed(drag.id) !== processed
      && (drag.kind !== 'touch' || drag.target === processed);
  }

  async function save() {
    if (!saved || saved.global || saving) return;
    cancelDrag();
    saving = true;
    message = null;
    try {
      const result = await api.setDevicePolicy(excluded, saved.excluded);
      show(result);
      if (!result.warning && !result.legacy) {
        message = { error: false, text: 'Политика Horizon сохранена.' };
      }
    } catch (error) {
      const detail = error instanceof Error ? error.message : String(error);
      if (error instanceof HttpError && (error.code === 'device_policy_changed' || error.code === 'global_routing')) {
        await load();
        if (!message && !saved?.global) message = { error: false, text: detail };
      } else {
        message = { error: true, text: `Не удалось сохранить. Повторите кнопкой «Сохранить». ${detail}` };
      }
    } finally {
      saving = false;
    }
  }
</script>

{#if saved?.global}
  <section class="card">
    <div class="card-head"><h2>Весь трафик</h2></div>
    <p class="muted">Чтобы распределять устройства между Horizon и прямым выходом, включите «По политикам» в <a href="#system/settings">настройках маршрутизации</a>.</p>
    {#if saved.warning}<p class="err-text result" role="alert">{saved.warning}</p>{/if}
  </section>
{:else}
<section class="card">
  <div class="card-head policy-header">
    <h2>Политика устройств</h2>
    <div class="save-controls">
      <span class="muted save-status" role="status">
        {#if saving}
          <span class="save-spinner" aria-hidden="true"></span>
          <span class="visually-hidden">Сохранение…</span>
        {:else}
          {message?.error ? '' : message?.text}
        {/if}
      </span>
      <button class="ghost save-button" type="button" disabled={!saved || saving} onclick={save}>Сохранить</button>
    </div>
  </div>

  {#if message?.error}
    <p class="err-text result" role="alert">{message.text}</p>
    {#if !saved}
      <button class="ghost" type="button" onclick={() => load()}>Повторить загрузку</button>
    {/if}
  {/if}

  {#if saved}
    {#if saved.warning}
      <p class="err-text result" role="alert">Применение политики Horizon не подтверждено. {saved.warning}</p>
    {/if}
    {#if saved.legacy}
      <p class="muted result" role="status">Первое сохранение применит общую политику Horizon ко всем группам.</p>
    {/if}

    {#if devices.length}
      <p class="muted move-hint">Перетащите карточку. Группа сохранится автоматически.</p>
      <span class="visually-hidden" id="horizon-device-drag-help">
        Пробел или Enter — взять карточку и перенести её в другую группу. Escape отменяет перенос.
      </span>
      <span class="visually-hidden" role="status">
        {drag?.kind === 'keyboard'
          ? `Перенос в группу «${isProcessed(drag.id) ? groupNames.bypass : groupNames.through}». Пробел для завершения.`
          : ''}
      </span>
      <div class="device-groups" aria-busy={saving}>
        {#each groups as group (group.title)}
          <section aria-label={group.title}
            data-horizon-group={group.processed ? 'through' : 'bypass'}
            class={['device-group', { 'drop-target': isDropTarget(group.processed) }]}
            ondragover={(event) => allowDrop(event, group.processed)}
            ondrop={(event) => drop(event, group.processed)}>
            <h3>{group.title} <span class="muted">{group.devices.length}</span></h3>
            {#if group.devices.length}
              <ul class="device-list">
                {#each group.devices as device (device.id)}
                  <li>
                    <button class={['device-card', { 'dragged': drag?.id === device.id }]}
                      type="button" id={`horizon-device-card-${device.id}`}
                      aria-describedby="horizon-device-drag-help"
                      aria-pressed={drag?.id === device.id}
                      aria-disabled={saving}
                      draggable={!saving}
                      ondragstart={(event) => startDrag(event, device.id)}
                      ondragend={() => { if (drag?.kind === 'mouse') cancelDrag(); }}
                      onkeydown={(event) => handleKey(event, device.id)}
                      onclick={(event) => { if (event.detail === 0) keyboardDrag(device.id); }}
                      onblur={() => { if (drag?.kind === 'keyboard' && drag.id === device.id) cancelDrag(); }}
                      onpointerdown={(event) => touchStart(event, device.id)}
                      onpointermove={touchMove}
                      onpointerup={touchEnd}
                      onpointercancel={touchCancel}
                      onlostpointercapture={touchCancel}>
                      <span class="device-details">
                        <span class="device-name">{device.name || device.id}</span>
                        <span class="device-meta">
                          {#if device.name && device.name !== device.id}
                            <span class="mono">{device.id}</span>
                          {/if}
                          {#if device.ipv4}
                            <span class="mono">{device.ipv4}</span>
                          {:else if !device.listed}
                            <span>Устройство отсутствует в списке роутера</span>
                          {/if}
                        </span>
                      </span>
                      <span class="drag-grip" aria-hidden="true"></span>
                    </button>
                  </li>
                {/each}
              </ul>
            {:else}
              <p class="muted empty-group">В группе пока нет устройств.</p>
            {/if}
          </section>
        {/each}
      </div>
    {:else}
      <p class="muted">На роутере нет зарегистрированных устройств.</p>
    {/if}
  {:else if !message}
    <p class="muted" role="status">Загружаем устройства…</p>
  {/if}
</section>
{/if}

{#if drag?.kind === 'touch' && touchDevice}
  <div class="touch-preview" aria-hidden="true" style:left={`${drag.x}px`} style:top={`${drag.y}px`}>
    {touchDevice.name || touchDevice.id}
  </div>
{/if}

<style>
  .policy-header, .save-controls {
    display: flex;
    align-items: center;
    flex-wrap: wrap;
    justify-content: space-between;
    gap: 8px 12px;
  }

  .save-controls {
    justify-content: flex-end;
  }

  .save-button {
    min-height: 36px;
  }

  .save-status {
    display: inline-flex;
    align-items: center;
    font-size: 13px;
  }

  .save-spinner {
    width: 16px;
    height: 16px;
    border: 2px solid var(--line);
    border-top-color: var(--accent);
    border-radius: 50%;
    animation: save-spin 0.8s linear infinite;
  }

  @keyframes save-spin {
    to { transform: rotate(360deg); }
  }

  @media (prefers-reduced-motion: reduce) {
    .save-spinner { animation: none; }
  }

  .move-hint, .result {
    margin: 0 0 12px;
  }

  .device-groups {
    display: grid;
    grid-template-columns: repeat(auto-fit, minmax(min(100%, 300px), 1fr));
    gap: 12px;
  }

  .device-group {
    min-width: 0;
    min-height: 132px;
    border: 1px solid var(--line);
    border-radius: 8px;
    padding: 12px;
    background: var(--surface);
  }

  .device-group.drop-target {
    border-color: var(--accent);
    background: var(--accent-soft);
  }

  .device-group h3 {
    display: flex;
    justify-content: space-between;
    gap: 8px;
    margin: 0 0 10px;
    font-size: 1rem;
  }

  .device-list {
    display: grid;
    gap: 8px;
    list-style: none;
    margin: 0;
    padding: 0;
  }

  .device-card {
    display: grid;
    grid-template-columns: minmax(0, 1fr) 44px;
    align-items: center;
    text-align: left;
    width: 100%;
    min-height: 64px;
    padding: 6px 6px 6px 12px;
    border: 1px solid var(--line);
    border-radius: 8px;
    background: var(--surface-2);
    color: var(--ink);
    user-select: none;
    cursor: grab;
  }

  .device-card:hover, .device-card.dragged {
    border-color: var(--accent);
  }

  .device-card.dragged {
    background: var(--accent-soft);
    cursor: grabbing;
  }

  .device-card[aria-disabled='true'] {
    cursor: wait;
  }

  .device-details {
    display: grid;
    gap: 3px;
    overflow-wrap: anywhere;
  }

  .device-name {
    font-weight: 600;
  }

  .device-meta {
    display: flex;
    flex-wrap: wrap;
    gap: 2px 8px;
    color: var(--ink-2);
    font-size: 12px;
  }

  .drag-grip {
    display: grid;
    place-items: center;
    width: 44px;
    height: 44px;
    touch-action: none;
  }

  .drag-grip::before {
    content: '';
    width: 12px;
    height: 18px;
    background: radial-gradient(circle, var(--muted) 1.4px, transparent 1.6px) 0 0 / 6px 6px;
  }

  .touch-preview {
    position: fixed;
    z-index: 20;
    max-width: 68vw;
    max-width: min(240px, 68vw);
    padding: 10px 12px;
    transform: translate(-50%, calc(-100% - 14px));
    border: 1px solid var(--accent);
    border-radius: 8px;
    background: var(--surface-2);
    color: var(--ink);
    overflow-wrap: anywhere;
    pointer-events: none;
  }

  .empty-group {
    margin: 12px 0 0;
  }

  .visually-hidden {
    position: absolute;
    width: 1px;
    height: 1px;
    overflow: hidden;
    clip-path: inset(50%);
    white-space: nowrap;
  }
</style>
