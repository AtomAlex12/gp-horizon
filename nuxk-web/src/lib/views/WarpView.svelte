<script lang="ts">
  import { api, type Components, type LogEntry, type WarpScoutProfile, type WarpScoutStatus, type WarpTransportStatus } from '../api';
  import { refresh, status } from '../status.svelte';
  import { fmtBytes, fmtDur, healthChip, HEALTH_LABEL, planeOf, probeText } from '../ui';
  import WarpScoutView from './WarpScoutView.svelte';

  let { go }: { go: (tab: string) => void } = $props();
  type Transport = WarpTransportStatus['transport'];
  type Operation = 'switch' | 'profile' | 'engine' | 'probe' | 'install';
  const recoveryNames = { awg: 'AmneziaWG', scout: 'WARPSCOUT' };
  type RecoveryId = keyof typeof recoveryNames;
  const e = $derived(status.data?.engines.find((engine) => engine.kind === 'usque'));
  const plane = $derived(planeOf(status.data));
  const domains = $derived([...new Set((plane?.lists ?? []).filter((list) => list.mode === 'warp').flatMap((list) => list.domains))]);
  let warp = $state<WarpTransportStatus | null>(null);
  let scout = $state<WarpScoutStatus | null>(null);
  let scanStatusStale = $state(false);
  let journal = $state<LogEntry[]>([]);
  let subpage = $state<'connection' | 'scout'>('connection');
  let pickedProfile = $state('');
  let components = $state<Components | null>(null);
  let componentStatusError = $state('');
  let installErrors = $state<Partial<Record<RecoveryId, string>>>({});
  let startingInstall = $state<RecoveryId | null>(null);
  let operation = $state<Operation | null>(null);
  let error = $state('');
  let importOpen = $state(false);
  let mode = $state<'file' | 'text'>('file');
  let file = $state<File>();
  let config = $state('');
  let profileError = $state('');
  let profileSaved = $state(false);
  let requestNumber = 0;
  let scoutRevision = 0;
  const selected = $derived(warp?.transport ?? (e?.detail?.transport === 'amneziawg' ? 'amneziawg' : 'usque'));
  const current = $derived(e && !warp?.pending && (e.detail?.transport ?? 'usque') === selected ? e : undefined);
  const probe = $derived(current?.running ? current.probe : undefined);
  const route = $derived(plane?.groups?.find((group) => group.mode === 'warp'));
  const routeLabel = $derived.by(() => {
    if (!plane) return 'Недоступна';
    if (!domains.length) return 'Список пуст';
    if (!plane.apply) return 'Только план';
    if (plane.last_error) return 'Ошибка применения списков';
    if (!route) return 'Маршрут не найден';
    if (plane.pending?.some((op) => op.group === route.name)) return 'Ожидает применения';
    return route.interface;
  });
  const awgComponent = $derived(components?.items.find((item) => item.id === 'awg'));
  const scoutRun = $derived(components?.run?.task === 'scout' ? components.run : null);
  const scoutInstallRunning = $derived(startingInstall === 'scout' || scoutRun?.state === 'running');
  const installRunning = $derived(components?.run?.state === 'running');
  const locked = $derived(operation !== null || warp?.pending === true ||
    (installRunning && (components?.run?.task === 'awg' || components?.run?.task === 'scout')));
  const awgRecovery = $derived(!warp?.native_interface &&
    (warp?.awg_installed === false || needsRecovery('awg')));
  const scoutRecovery = $derived(scout?.available === false || needsRecovery('scout'));
  const canImport = $derived(warp?.available === true && !warp.native_interface && selected === 'usque');
  const awgReady = $derived(warp?.available === true && warp.awg_installed !== false && warp.profile_configured !== false);
  const awgProfiles = $derived(scout?.profiles.filter((item) => item.protocol === 'awg' || item.protocol === 'wg') ?? []);
  const activeProfile = $derived(awgProfiles.find((item) => item.id === warp?.profile_id));
  const activeUSQUEProfile = $derived(scout?.profiles.find((item) => item.id === warp?.usque_profile_id));
  const picked = $derived(awgProfiles.find((item) => item.id === pickedProfile) ?? activeProfile ?? awgProfiles[0]);
  const headline = $derived(selected === 'amneziawg' ? 'AmneziaWG' : 'USQUE');

  function timestamp(value: string | number | undefined) {
    const date = new Date(Number(value) * 1000);
    return Number(value) > 0 && Number.isFinite(date.getTime()) ? date.toLocaleString('ru-RU') : '—';
  }

  function traffic(value: string | undefined) {
    const bytes = Number(value);
    return value && Number.isFinite(bytes) && bytes >= 0 ? fmtBytes(bytes) : '—';
  }

  function needsRecovery(id: RecoveryId) {
    const component = components?.items.find((item) => item.id === id);
    return startingInstall === id || (installRunning && components?.run?.task === id) ||
      !!component && (!component.installed || !!component.broken);
  }

  function scoutInstallMessage(message: string) {
    // Download diagnostics can contain a configurable release URL.
    return message.replace(/\bhttps?:\/\/\S+/gi, (url) => {
      const file = url.match(/\/(warpscout-[a-z0-9_-]+|BUILD|SHA256SUMS(?:\.sig)?)(?=[:?#]|$)/i)?.[1];
      return (file || 'файл релиза') + (url.endsWith(':') ? ':' : '');
    });
  }

  async function loadComponents() {
    try {
      return { data: await api.components(), error: '' };
    } catch (err) {
      return { data: null, error: err instanceof Error ? err.message : String(err) };
    }
  }

  function updateScout(value: WarpScoutStatus) {
    ++scoutRevision;
    scout = value;
    scanStatusStale = false;
  }

  $effect(() => {
    let mounted = true;
    let activeRequest: AbortController | undefined;
    let deadline: ReturnType<typeof setTimeout> | undefined;
    let nextPoll: ReturnType<typeof setTimeout> | undefined;

    async function pollScout() {
      if (!mounted) return;
      const revision = scoutRevision;
      const request = new AbortController();
      activeRequest = request;
      deadline = setTimeout(() => request.abort(), 5000);
      try {
        const nextScout = await api.warpScout(request.signal).catch(() => null);
        if (!mounted || revision !== scoutRevision) return;
        if (nextScout) updateScout(nextScout);
        else scanStatusStale = scout?.job?.kind === 'scan' && scout.job.state === 'running';
      } finally {
        clearTimeout(deadline);
        activeRequest = undefined;
        if (mounted) nextPoll = setTimeout(pollScout, 2000);
      }
    }

    queueMicrotask(pollScout);
    return () => {
      mounted = false;
      clearTimeout(nextPoll);
      clearTimeout(deadline);
      activeRequest?.abort();
    };
  });

  $effect(() => {
    let mounted = true;
    let timer: ReturnType<typeof setTimeout>;
    async function poll() {
      try {
        if (!mounted || operation) return;
        const id = requestNumber;
        const checkComponents = !components || awgRecovery || scoutRecovery || installRunning;
        const [result, logs, nextComponents] = await Promise.all([
          api.warpTransport().catch(() => null),
          api.logs(journal.at(-1)?.seq ?? 0).catch(() => []),
          checkComponents ? loadComponents() : null,
        ]);
        if (!mounted || id !== requestNumber) return;
        const changed = result && warp?.pending && !result.pending;
        if (result) warp = result;
        const events = logs.filter((entry) => entry.attrs?.includes('warp_event=true'));
        if (events.length) journal = [...journal, ...events].slice(-50);
        if (nextComponents) {
          if (nextComponents.data) components = nextComponents.data;
          componentStatusError = nextComponents.error;
        }
        if (changed) await refresh();
      } finally {
        if (mounted) timer = setTimeout(poll, 2000);
      }
    }
    queueMicrotask(poll);
    return () => { mounted = false; clearTimeout(timer); };
  });

  async function install(id: RecoveryId) {
    const component = components?.items.find((item) => item.id === id);
    if (locked || installRunning || !component?.can_install ||
        !confirm(`${component.broken ? 'Переустановить' : 'Установить'} ${recoveryNames[id]}?\n\n${component.confirm}`)) return;
    ++requestNumber;
    operation = 'install';
    startingInstall = id;
    installErrors[id] = '';
    try {
      components = await api.installComponent(id);
      componentStatusError = '';
    } catch (err) {
      installErrors[id] = err instanceof Error ? err.message : String(err);
    } finally {
      startingInstall = null;
      operation = null;
    }
  }

  function canApply(profile: WarpScoutProfile) {
    if (profile.protocol === 'masque' || profile.protocol === 'masque-h2') {
      return warp?.masque_available === true && (selected === 'usque' || warp.available === true);
    }
    return warp?.available === true && warp.awg_installed === true && !warp.native_interface &&
      (profile.protocol === 'awg' || profile.protocol === 'wg');
  }

  async function applyScout(profile: WarpScoutProfile) {
    if (locked || !canApply(profile) || !confirm(`Применить профиль «${profile.name}»? WARP переподключится.`)) return;
    ++requestNumber;
    operation = 'switch';
    error = '';
    try {
      const next = await api.warpScoutApply(profile.id);
      warp = warp ? { ...warp, ...next, error: next.error } : next;
      pickedProfile = profile.id;
    } catch (err) {
      error = err instanceof Error ? err.message : String(err);
    } finally {
      operation = null;
    }
  }

  async function change(target: Transport) {
    ++requestNumber;
    operation = 'switch';
    error = '';
    try {
      const next = await api.setWarpTransport(target);
      warp = warp ? { ...warp, ...next, error: next.error } : next;
      clearImport();
    } catch (err) {
      error = err instanceof Error ? err.message : String(err);
    } finally {
      operation = null;
    }
  }

  async function act(action: 'start' | 'stop' | 'restart' | 'probe') {
    operation = action === 'probe' ? 'probe' : 'engine';
    error = '';
    try {
      if (action === 'probe') {
        await api.engineProbe('usque');
      } else {
        await api.engineAction('usque', action);
      }
      await refresh();
    } catch (err) {
      error = err instanceof Error ? err.message : String(err);
    } finally {
      operation = null;
    }
  }

  function clearImport() {
    config = '';
    file = undefined;
    profileError = '';
    importOpen = false;
  }

  function chooseMode(next: typeof mode) {
    if (mode === next) return;
    mode = next;
    config = '';
    file = undefined;
    profileError = '';
  }

  async function saveProfile(event: SubmitEvent) {
    event.preventDefault();
    if (locked || !canImport) return;
    ++requestNumber;
    operation = 'profile';
    profileError = '';
    try {
      if (mode === 'file' && (!file || !/\.conf$/i.test(file.name))) {
        throw new Error('Выберите файл с расширением .conf.');
      }
      if (file && file.size > 32768) throw new Error('Файл больше 32 КиБ.');
      const text = mode === 'file' && file ? await file.text() : config;
      if (!text.trim()) throw new Error('Добавьте текст конфигурации.');
      if (new TextEncoder().encode(text).length > 32768) throw new Error('Профиль больше 32 КиБ.');
      await api.setWarpProfile(text);
      if (warp) warp = { ...warp, profile_configured: true };
      profileSaved = true;
      clearImport();
    } catch (err) {
      profileError = err instanceof Error ? err.message : String(err);
    } finally {
      operation = null;
    }
  }
</script>

{#snippet currentControls()}
  <div class="row warp-actions">
    {#if current?.running}
      <button type="button" class="ghost" onclick={() => act('probe')} disabled={locked}>{operation === 'probe' ? 'Проверяем…' : 'Проверить'}</button>
      <button type="button" class="ghost" onclick={() => act('restart')} disabled={locked}>Перезапустить</button>
      <button type="button" class="ghost" onclick={() => act('stop')} disabled={locked}>Остановить</button>
    {:else}
      <button type="button" onclick={() => act('start')} disabled={locked || !current}>Запустить</button>
    {/if}
  </div>
{/snippet}

{#snippet transportState(transport: Transport)}
  {#if selected === transport && current}
    <span class="chip {healthChip(current)}">{HEALTH_LABEL[current.health]}</span>
  {:else if selected !== transport && warp?.available && (transport === 'usque' || awgReady)}
    <span class="chip">Резервный</span>
  {/if}
{/snippet}

{#snippet diagnostics()}
  <dl class="kv diagnostics">
    <dt>Туннель</dt><dd>{current?.running ? (current.detail?.tunnel_state === 'connected' ? 'Соединён' : 'Запущен') : current ? 'Остановлен' : '—'}</dd>
    <dt>Адрес подключения</dt><dd class="mono">{current?.endpoint || '—'}</dd>
    {#if selected === 'amneziawg'}
      <dt>Последнее рукопожатие</dt><dd>{timestamp(current?.detail?.handshake_unix)}</dd>
    {/if}
    <dt>Принято / отправлено</dt><dd>{traffic(current?.detail?.rx_bytes)} / {traffic(current?.detail?.tx_bytes)}</dd>
    <dt>Выходной IP WARP</dt><dd class="mono">{probe?.ok ? probe.egress_ip || '—' : '—'}</dd>
    <dt>Последняя проверка</dt><dd>{timestamp(probe ? current?.probe_at : undefined)}</dd>
  </dl>
  {#if probe}<p class={probe.ok ? 'ok-text' : 'err-text'} role="status">{probeText({ probe })}</p>{/if}
{/snippet}

{#snippet installAction(id: RecoveryId)}
  {@const component = components?.items.find((item) => item.id === id)}
  <button type="button" onclick={() => install(id)} disabled={locked || installRunning || !component?.can_install}>
    {component?.broken ? 'Переустановить' : 'Установить'} {recoveryNames[id]}
  </button>
{/snippet}

{#snippet installFeedback(id: RecoveryId)}
  {@const run = components?.run?.task === id ? components.run : null}
  {#if startingInstall === id || run?.state === 'running'}
    <p class="hint" role="status">{startingInstall === id ? 'Запускаем установку…' : run?.message || 'Установка идёт…'}</p>
  {:else}
    {#if installErrors[id]}
      <p class="err-text" role="alert">{installErrors[id]}</p>
    {:else if run && run.state !== 'done'}
      <p class="err-text" role="alert">{run.message || 'Установка прервалась.'}</p>
    {/if}
    {@render installAvailability(id)}
  {/if}
{/snippet}

{#snippet installAvailability(id: RecoveryId)}
  {@const component = components?.items.find((item) => item.id === id)}
  {#if component?.broken}<p class="err-text">{component.broken}</p>{/if}
  {#if component?.cannot}
    <p class="hint">{component.cannot}</p>
  {:else if !component?.can_install}
    <p class="hint">{componentStatusError || (components ? 'Установка из панели недоступна.' : 'Проверяем доступность установки…')}</p>
  {:else if installRunning}
    <p class="hint">Дождитесь окончания другой установки.</p>
  {/if}
{/snippet}

{#snippet scoutInstall()}
  <div class="row">{@render installAction('scout')}</div>
  {#if !scoutInstallRunning}{@render installAvailability('scout')}{/if}
{/snippet}

{#snippet scoutInstallJournal()}
  {#if startingInstall === 'scout'}
    <p class="hint">Запускаем установку…</p>
  {:else if installErrors.scout}
    <p class="err-text">{scoutInstallMessage(installErrors.scout)}</p>
  {:else if scoutRun?.state === 'running'}
    <p class="hint">{scoutInstallMessage(scoutRun.message || 'Установка WARPSCOUT идёт')}</p>
  {:else if scoutRun?.state === 'done'}
    <p class="ok-text">{scoutInstallMessage(scoutRun.message || 'WARPSCOUT установлен.')}</p>
  {:else if scoutRun}
    <p class="err-text">{scoutInstallMessage(scoutRun.message || 'Установка WARPSCOUT завершилась ошибкой.')}</p>
  {/if}
{/snippet}

<div class="card-head status-line">
  <nav class="warp-nav" aria-label="Разделы WARP">
    <button type="button" class="ghost" aria-current={subpage === 'connection' ? 'page' : undefined}
      onclick={() => { subpage = 'connection'; }}>Подключение</button>
    <button type="button" class="ghost" aria-current={subpage === 'scout' ? 'page' : undefined}
      onclick={() => { subpage = 'scout'; }}>Подбор профиля <small>WARPSCOUT</small></button>
  </nav>
  {#if current?.running}<span class="chip {healthChip(current)}">{headline} · {HEALTH_LABEL[current.health]}</span>{/if}
</div>

{#if subpage === 'scout'}
  <WarpScoutView {scout} {scanStatusStale} update={updateScout}
    activeProfile={selected === 'amneziawg' ? activeProfile?.id : activeUSQUEProfile?.id}
    activeProbeAt={current?.probe_at} activeProbeOK={probe?.ok}
    profileChecks={warp?.profile_checks}
    {canApply} apply={applyScout} applying={locked}
    recovery={scoutRecovery ? scoutInstall : undefined}
    installJournal={scoutInstallRunning || scoutRun || installErrors.scout ? scoutInstallJournal : undefined} />
{:else}
<div class="grid g2 warp-grid">
  <section class="card transport">
    <div class="card-head">
      <h2>USQUE / MASQUE</h2>
      {@render transportState('usque')}
      <span class="spacer"></span>
      {#if selected === 'usque' && e?.version}<span class="mono muted small">{e.version}</span>{/if}
    </div>
    <dl class="kv">
      <dt>Интерфейс</dt>
      <dd class="mono">{(selected === 'usque' ? e?.iface : undefined) || '—'}</dd>
      {#if activeUSQUEProfile}<dt>Профиль</dt><dd>{activeUSQUEProfile.name}</dd>{/if}
      {#if selected === 'usque' && e}
        <dt>Аптайм</dt><dd>{e.running && e.uptime_sec ? fmtDur(e.uptime_sec) : '—'}</dd>
        <dt>SNI</dt><dd class="mono">{e.detail?.sni || '—'}</dd>
        <dt>HTTP/2</dt><dd>{e.detail?.http2 === '1' ? 'Вкл.' : 'Выкл.'}</dd>
      {/if}
    </dl>
    {#if selected === 'usque' && e}
      {@render diagnostics()}
      {@render currentControls()}
    {:else if selected === 'amneziawg'}
      <div class="row warp-actions"><button type="button" class="ghost" onclick={() => change('usque')} disabled={locked || !warp?.available}>Переключить на USQUE</button></div>
    {:else if !e}
      <p class="hint">Статус USQUE пока недоступен.</p>
    {/if}
  </section>

  <section class="card transport">
    <div class="card-head">
      <h2>{warp?.native_interface ? "AmneziaWG · Keenetic" : "AmneziaWG"}</h2>
      {#if awgRecovery && awgComponent?.broken}
        <span class="chip warn">Не работает</span>
      {:else if warp?.awg_installed !== undefined}
        <span class="chip {warp.awg_installed ? 'ok' : ''}">{warp.awg_installed ? 'Установлен' : 'Не установлен'}</span>
      {/if}
      {@render transportState('amneziawg')}
    </div>
    <dl class="kv">
      <dt>Интерфейс</dt><dd class="mono">{warp?.native_interface ?? "awg0"}</dd>
      <dt>Профиль</dt><dd>{warp?.native_interface ? "Настраивается в KeeneticOS" : activeProfile?.name ?? (warp?.profile_configured ? 'warp-awg.conf' : 'Не добавлен')}</dd>
    </dl>
    {#if !warp?.native_interface}
      <label class="profile-pick" for="warp-awg-profile">Профиль для подключения
        <select id="warp-awg-profile" value={picked?.id ?? ''} disabled={locked || !awgProfiles.length}
          onchange={(event) => { pickedProfile = event.currentTarget.value; }}>
          {#if !awgProfiles.length}<option value="">Нет сохранённых профилей</option>{/if}
          {#each awgProfiles as profile (profile.id)}
            <option value={profile.id}>{profile.name} · {profile.endpoint}</option>
          {/each}
        </select>
      </label>
    {/if}
    <div class="row warp-actions">
      {#if awgRecovery}{@render installAction('awg')}{/if}
      {#if !warp?.native_interface}
      <button type="button" class="ghost" disabled={locked || !canImport} aria-expanded={importOpen} aria-controls="warp-profile-import"
        onclick={() => {
          if (importOpen) clearImport();
          else { importOpen = true; profileSaved = false; }
        }}>Импорт .conf</button>
      {/if}
      <button type="button" class="ghost" onclick={() => { subpage = 'scout'; }}>Подобрать профиль</button>
      {#if picked}
        <button type="button" disabled={locked || !canApply(picked) || (selected === 'amneziawg' && picked.id === activeProfile?.id)}
          onclick={() => { if (picked) void applyScout(picked); }}>{selected === 'amneziawg' ? 'Применить профиль' : 'Переключить на AmneziaWG'}</button>
      {:else if selected !== 'amneziawg'}
        <button type="button" class="ghost" disabled={locked || !awgReady} onclick={() => change('amneziawg')}>Переключить на AmneziaWG</button>
      {/if}
    </div>
    {#if awgRecovery}{@render installFeedback('awg')}{/if}
    {#if selected === 'amneziawg'}
      {@render diagnostics()}
      {@render currentControls()}
      {#if !warp?.native_interface}<p class="hint">Для замены профиля сначала выберите USQUE.</p>{/if}
    {:else if warp && !warp.available}
      <p class="hint">{warp.unavailable_reason || 'На этом узле AmneziaWG ещё не настроен.'}</p>
    {:else if !warp}
      <p class="hint">Настройки AmneziaWG недоступны. Проверьте версию агента.</p>
    {/if}
    {#if profileSaved}<p class="ok-text" role="status">Профиль сохранён.</p>{/if}

    <div id="warp-profile-import" hidden={!importOpen}>
      {#if importOpen}
        <form class="import" onsubmit={saveProfile} aria-label="Импорт профиля WG / AWG">
          <h3>Импорт конфигурации WG / AWG</h3>
          <div class="row">
            <button type="button" class="ghost" aria-pressed={mode === 'file'} onclick={() => chooseMode('file')} disabled={locked}>Выбрать файл</button>
            <button type="button" class="ghost" aria-pressed={mode === 'text'} onclick={() => chooseMode('text')} disabled={locked}>Вставить текст</button>
          </div>
          {#if mode === 'file'}
            <label for="warp-config-file">Файл .conf</label>
            <input id="warp-config-file" type="file" accept=".conf,text/plain" disabled={locked}
              onchange={(event) => { file = event.currentTarget.files?.[0]; profileError = ''; }} />
          {:else}
            <label for="warp-config-text">Конфигурация WG / AWG</label>
            <textarea id="warp-config-text" class="mono" rows="6" maxlength="32768" spellcheck="false" autocomplete="off"
              placeholder="[Interface]" bind:value={config} disabled={locked}></textarea>
          {/if}
          <div class="row">
            <button type="submit" disabled={locked || !canImport || (mode === 'file' ? !file : !config.trim())}>{operation === 'profile' ? 'Сохранение…' : 'Проверить и сохранить'}</button>
            <button type="button" class="ghost" disabled={locked} onclick={clearImport}>Отмена</button>
          </div>
          {#if profileError}<p class="err-text" role="alert">{profileError}</p>{/if}
          <p class="hint">Профиль хранится на роутере. Переключение выполняется отдельной кнопкой.</p>
        </form>
      {/if}
    </div>
  </section>
</div>

{#if warp?.pending || operation === 'switch'}
  <p class="hint" role="status">Переключение и проверка WARP…</p>
{:else if error}
  <p class="err-text" role="alert">{error}</p>
{/if}

{#if warp?.error && !warp.pending && operation !== 'switch'}
  <details class="card warp-report">
    <summary>Последнее переключение завершилось ошибкой</summary>
    <p>Не удалось переключиться на {warp.transport === 'amneziawg' ? 'USQUE / MASQUE' : 'AmneziaWG'}. {warp.error}</p>
  </details>
{/if}
{#if current?.last_error}
  <details class="card warp-report">
    <summary>Последняя ошибка команды WARP</summary>
    <p>{current.last_error}</p>
  </details>
{/if}

<section class="card warp-domains">
  <div class="card-head">
    <h2>Домены через WARP</h2>
    {#if plane}<span class="chip">{domains.length}</span>{/if}
    <span class="spacer"></span>
    <button class="ghost sm" type="button" onclick={() => go('lists')}>Списки →</button>
  </div>
  <dl class="kv"><dt>Маршрутизация</dt><dd>{routeLabel}</dd></dl>
  {#if !plane}<p class="hint">Маршрутизация WARP недоступна.</p>
  {:else if domains.length}
    <div class="row">{#each domains as domain (domain)}<span class="chip mono domain">{domain}</span>{/each}</div>
  {:else}<p class="hint">Список WARP пуст.</p>{/if}
</section>

<section class="card warp-report">
  <h2>Журнал подключения WARP</h2>
  {#if journal.length}
    <!-- svelte-ignore a11y_no_noninteractive_tabindex (keyboard access to the connection log) -->
    <div class="warp-journal" role="log" aria-label="Журнал подключения WARP" tabindex="0">
      <ol>
        {#each journal as entry (entry.seq)}
          <li><time datetime={new Date(entry.ts).toISOString()}>{new Date(entry.ts).toLocaleTimeString('ru-RU')}</time> <span>{entry.msg}</span></li>
        {/each}
      </ol>
    </div>
  {:else}<p class="hint">События подключения появятся здесь.</p>{/if}
</section>
{/if}

{#if subpage === 'scout' && (warp?.pending || error || warp?.error)}
  <p class={error || warp?.error ? 'err-text' : 'hint'} role="status">{error || warp?.error || 'Переключение и проверка WARP…'}</p>
{/if}

<style>
  .status-line { justify-content: space-between; border-bottom: 1px solid var(--line); padding-bottom: .5rem; margin-bottom: 1rem; flex-wrap: wrap; }
  .warp-nav { display: flex; gap: .35rem; flex-wrap: wrap; }
  .warp-nav button { border: 1px solid transparent; }
  .warp-nav button[aria-current="page"] { border-color: var(--accent); color: var(--accent); }
  .warp-nav small { margin-inline-start: .3rem; }
  .profile-pick { display: grid; gap: .35rem; margin-top: .65rem; }
  .profile-pick select { width: 100%; min-width: 0; }
  .warp-journal { max-height: 11rem; overflow-y: auto; }
  .warp-journal ol { list-style: none; padding: 0; }
  .warp-journal li { padding: .35rem 0; }
  .warp-journal time { color: var(--muted); margin-right: .5rem; }
  .warp-grid { grid-template-columns: repeat(2, minmax(0, 1fr)); }
  .transport { min-width: 0; }
  .transport :is(p, .import) { margin-top: 10px; }
  .warp-actions { margin-top: 12px; padding-top: 12px; border-top: 1px solid var(--line); }
  .diagnostics { margin-top: 12px; }
  .diagnostics dd { overflow-wrap: anywhere; }
  .import { display: grid; gap: 8px; border: 1px solid var(--line); border-radius: 8px; padding: 12px; }
  .import h3, .import p { margin: 0; }
  .import textarea { width: 100%; resize: vertical; }
  .import input { max-width: 100%; }
  .import button[aria-pressed="true"] { color: var(--accent); border-color: var(--accent); }
  .warp-domains, .warp-report { margin-top: 12px; }
  .domain { max-width: 100%; overflow-wrap: anywhere; white-space: normal; }
  @media (max-width: 880px) { .warp-grid { grid-template-columns: minmax(0, 1fr); } }
</style>
