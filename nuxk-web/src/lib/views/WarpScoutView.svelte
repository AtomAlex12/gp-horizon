<script lang="ts">
  import type { Snippet } from 'svelte';
  import { api, HttpError, type WarpScoutOptions, type WarpScoutProfile, type WarpScoutResult, type WarpScoutStatus, type WarpTransportStatus } from '../api';

  let {
    scout, update, recovery, installJournal, scanStatusStale,
    activeProfile, activeProbeAt, activeProbeOK, profileChecks, canApply, apply, applying,
  }: {
    scout: WarpScoutStatus | null;
    update: (state: WarpScoutStatus) => void;
    recovery?: Snippet;
    installJournal?: Snippet;
    scanStatusStale: boolean;
    activeProfile?: string;
    activeProbeAt?: number;
    activeProbeOK?: boolean;
    profileChecks?: WarpTransportStatus['profile_checks'];
    canApply: (profile: WarpScoutProfile) => boolean;
    apply: (profile: WarpScoutProfile) => void;
    applying: boolean;
  } = $props();

  let options = $state<WarpScoutOptions>({
    protocol: 'awg',
    ipv6: false,
    full: false,
    tun_ping: true,
    speed: true,
    exclude_node: 'DME',
  });
  let preview = $state<string[]>([]);
  let previewError = $state('');
  let busy = $state(false);
  let error = $state('');
  let downloadingProfile = $state<string>();
  let downloadError = $state<{ id: string; message: string }>();
  let endpoint = $state('');
  let name = $state('');
  let stoppingJobId = $state<string>();
  let progressLog = $state<HTMLDivElement>();
  let viewedJobId: string | undefined;
  let followLog = true;
  const labels = { awg: 'AmneziaWG', wg: 'WireGuard', masque: 'MASQUE · QUIC', 'masque-h2': 'MASQUE · HTTP/2' };
  const running = $derived(scout?.job?.state === 'running');
  const registered = $derived(!recovery && scout?.available === true && scout.registered);
  const masque = $derived(options.protocol?.startsWith('masque'));
  const scan = $derived(scout?.job?.kind === 'scan' ? scout.job : undefined);
  const progress = $derived(scan?.progress ?? []);
  const stopping = $derived(running && !!scan && scan.id === stoppingJobId);
  const showTunnelMetrics = $derived(scan?.options?.tun_ping === true);
  const showSpeed = $derived(scan?.options?.speed === true);
  const working = $derived(scan?.results.filter((row) => row.ok) ?? []);
  const dropped = $derived(scan?.results.filter((row) => !row.ok) ?? []);
  const emptyResults = $derived.by(() => {
    if (!scout?.registered) return 'Зарегистрируйте устройство WARP, чтобы запустить поиск.';
    if (!scan) return 'Результаты появятся после поиска.';
    if (scan.state === 'running') return 'Результаты появятся после завершения поиска.';
    if (scan.state === 'error' || scan.state === 'stopped') return 'Подходящих вариантов нет.';
    return 'Подходящих вариантов не найдено.';
  });
  const request = $derived.by(() => {
    const form = { ...options };
    if (form.full) delete form.sample;
    if (form.port) delete form.sweep_ports;
    if (!form.tun_ping) {
      delete form.ping_target;
      delete form.tun_ping_count;
    }
    if (form.protocol !== 'awg') {
      delete form.gen_i1;
      delete form.gen_junk;
    }
    if (masque) {
      delete form.node;
      delete form.exclude_node;
      delete form.country;
      delete form.exclude_country;
      delete form.sweep_ports;
    } else {
      delete form.masque_sni;
      delete form.masque_attempts;
    }
    return form;
  });

  $effect(() => {
    const data = request;
    if (!registered) return;
    let stale = false;
    preview = [];
    previewError = '';
    const timer = setTimeout(async () => {
      try {
        const result = await api.warpScoutPreview(data);
        if (!stale) preview = result.args;
      } catch (err) {
        if (!stale) previewError = err instanceof Error ? err.message : String(err);
      }
    }, 180);
    return () => { stale = true; clearTimeout(timer); };
  });

  $effect(() => {
    const id = scan?.id;
    const box = progressLog;
    void progress.at(-1)?.seq;
    if (id !== viewedJobId) {
      viewedJobId = id;
      followLog = true;
    }
    if (box && followLog) queueMicrotask(() => {
      if (box === progressLog && followLog) box.scrollTop = box.scrollHeight;
    });
  });

  function trackLogScroll(event: Event & { currentTarget: HTMLDivElement }) {
    const box = event.currentTarget;
    followLog = box.scrollHeight - box.scrollTop - box.clientHeight <= 12;
  }

  async function act(action: () => Promise<void>) {
    if (busy) return;
    error = '';
    busy = true;
    try {
      await action();
    } catch (err) {
      error = err instanceof Error ? err.message : String(err);
    } finally {
      busy = false;
    }
  }

  const register = () => act(async () => {
    if (confirm('Зарегистрировать новое устройство WARP в Cloudflare?')) update(await api.warpScoutRegister());
  });
  const start = (event: SubmitEvent) => {
    event.preventDefault();
    void act(async () => {
      update(await api.warpScoutStart(request));
      endpoint = '';
      name = '';
    });
  };
  const stop = () => act(async () => {
    stoppingJobId = scan?.id;
    try {
      update(await api.warpScoutStop());
    } catch (err) {
      stoppingJobId = undefined;
      throw err;
    }
  });
  const save = (event: SubmitEvent) => {
    event.preventDefault();
    const id = scan?.id;
    if (!id || !endpoint || !name.trim()) return;
    void act(async () => {
      await api.warpScoutSave(id, endpoint, name.trim());
      update(await api.warpScout());
      endpoint = '';
      name = '';
    });
  };

  function canExportKeenetic(profile: WarpScoutProfile) {
    return profile.protocol === 'awg' || profile.protocol === 'wg';
  }

  async function downloadKeenetic(id: string) {
    if (downloadingProfile) return;
    downloadingProfile = id;
    downloadError = undefined;
    try {
      const config = await api.warpScoutKeeneticConfig(id);
      const link = document.createElement('a');
      const url = URL.createObjectURL(config);
      try {
        link.href = url;
        link.download = 'warp-keenetic.conf';
        document.body.append(link);
        link.click();
      } finally {
        link.remove();
        setTimeout(() => URL.revokeObjectURL(url), 1000);
      }
    } catch (err) {
      const message = err instanceof HttpError ? err.message : 'Проверьте подключение и попробуйте ещё раз.';
      downloadError = { id, message };
    } finally {
      downloadingProfile = undefined;
    }
  }

  function pick(row: WarpScoutResult) {
    endpoint = row.endpoint;
    name = row.node && row.node !== '-' ? `${labels[scan?.options?.protocol ?? 'awg']} · ${row.node}` : row.endpoint;
  }

  function formatArgs(args: string[], executable = true) {
    return [executable ? 'warpscout' : '', ...args].filter(Boolean)
      .map((arg) => /^[a-z0-9_:.@/,[\]-]+$/i.test(arg) ? arg : JSON.stringify(arg))
      .join(' ');
  }
  const measure = (value: number | undefined, unit: string) =>
    value === undefined ? '—' : `${value.toLocaleString('ru-RU')}${unit}`;
</script>

{#snippet results(rows: WarpScoutResult[], label: string, selectable: boolean, emptyMessage?: string)}
  <!-- svelte-ignore a11y_no_noninteractive_tabindex (keyboard access to scrollable results) -->
  <div class="results-scroll" role="region" aria-label={label} tabindex="0">
    <table>
      <thead><tr>
        <th scope="col">Точка подключения</th><th scope="col">Узел</th><th scope="col">Город и страна</th>
        <th scope="col">Виден как</th><th scope="col">Пинг точки</th>
        <th scope="col">Пинг в туннеле</th><th scope="col">Потери</th><th scope="col">Скорость</th>
      </tr></thead>
      <tbody>
        {#each rows as row (row.endpoint)}
          <tr class:chosen={selectable && endpoint === row.endpoint}>
            <td class="mono">
              {#if selectable}
                <label class="row"><input type="radio" name="warp-scout-endpoint" checked={endpoint === row.endpoint}
                  onchange={() => pick(row)} disabled={running || busy} /> {row.endpoint}</label>
              {:else}{row.endpoint}{/if}
            </td>
            <td>{row.node || '—'}</td><td>{row.node_location || '—'}</td><td>{row.seen_as || '—'}</td>
            <td>{measure(row.endpoint_ping_ms, ' мс')}</td>
            <td>{measure(showTunnelMetrics ? row.tunnel_ping_ms : undefined, ' мс')}</td>
            <td>{measure(showTunnelMetrics ? row.loss_percent : undefined, '%')}</td>
            <td>{measure(showSpeed ? row.speed_mbps : undefined, ' Мбит/с')}</td>
          </tr>
        {:else}
          <tr><td class="empty-results" colspan="8">{emptyMessage}</td></tr>
        {/each}
      </tbody>
    </table>
  </div>
{/snippet}

<div class="scout-layout">
  <section class="card" aria-label="Конструктор поиска">
    {#if recovery}
      <h2>WARPSCOUT недоступен</h2>
      {@render recovery()}
    {:else if scout === null}
      <h2>WARPSCOUT</h2>
      <p class="hint">Агент пока не предоставил состояние WARPSCOUT.</p>
    {:else if !scout.available}
      <h2>WARPSCOUT недоступен</h2>
      <p class="hint">Установка из панели недоступна.</p>
    {:else if !scout.registered}
      <div class="action-strip">
        <div><h2>Требуется регистрация WARP</h2><p class="muted small">После регистрации откроется конструктор поиска.</p></div>
        <button type="button" disabled={busy || running} onclick={register}>{running ? 'Регистрируем…' : 'Зарегистрировать'}</button>
      </div>
      {#if scout.job?.kind === 'register' && scout.job.error}<p class="err-text" role="alert">{scout.job.error}</p>{/if}
    {:else}
      <div class="card-head"><h2>Конструктор поиска</h2><span class="chip ok">Устройство зарегистрировано</span></div>
      <form onsubmit={start}>
        <div class="action-strip scan-toolbar">
          <div class="request"><div class="small muted">Запрос WARPSCOUT</div>
            <code>{preview.length ? formatArgs(preview) : '—'}</code>
          </div>
          {#if running}<button class="ghost" type="button" disabled={busy || stopping} onclick={stop}>
            {stopping ? 'Останавливаем…' : 'Остановить'}
          </button>
          {:else}<button type="submit" disabled={busy || !preview.length}>Запустить поиск</button>{/if}
        </div>
        {#if previewError}<p class="err-text" role="alert">{previewError}</p>{/if}
        <fieldset disabled={busy || running}>
          <div class="scout-fields">
            <label>Протокол <select bind:value={options.protocol}>
              {#each Object.entries(labels) as [value, label] (value)}<option {value}>{label}</option>{/each}
            </select></label>
            <label>Адреса <select bind:value={options.ipv6}><option value={false}>IPv4</option><option value={true}>IPv6</option></select></label>
          </div>
          <label class="check"><input type="checkbox" bind:checked={options.tun_ping} /> Измерять пинг и потери в туннеле</label>
          <label class="check"><input type="checkbox" bind:checked={options.speed} /> Измерять скорость скачивания</label>
          {#if !masque}
            <details open><summary>Фильтры узлов и стран</summary>
              <div class="scout-fields">
                <label>Включить узлы <input placeholder="FRA, AMS" maxlength="64" bind:value={options.node} /></label>
                <label>Исключить узлы <input placeholder="WAW" maxlength="64" bind:value={options.exclude_node} /></label>
                <label>Страны узлов <input placeholder="DE, NL" maxlength="64" bind:value={options.country} /></label>
                <label>Исключить страны узлов <input placeholder="PL" maxlength="64" bind:value={options.exclude_country} /></label>
              </div>
              <p class="hint">Страна узла Cloudflare и регион выхода показаны в разных столбцах.</p>
            </details>
          {/if}
          <details><summary>Охват и параметры проверки</summary>
            <div class="scout-fields">
              <label class="span">Свои IP или подсети <input placeholder="Пулы WARPSCOUT" maxlength="160" bind:value={options.target} /></label>
              <label>Объём поиска <select bind:value={options.full}><option value={false}>Выборка по подсетям</option><option value={true}>Все адреса</option></select></label>
              <label>Адресов на подсеть <input type="number" min="1" max="4096" disabled={options.full} bind:value={options.sample} /></label>
              <label>Фиксированный порт <input type="number" min="1" max="65535" bind:value={options.port} /></label>
              {#if !masque}<label>Варианты портов <select bind:value={options.sweep_ports} disabled={!!options.port}>
                <option value="">Первый доступный</option><option value="open">Все открытые</option><option value="all">Все известные</option>
              </select></label>{/if}
              <label>Цель пинга в туннеле <input maxlength="64" disabled={!options.tun_ping} bind:value={options.ping_target} /></label>
              <label>Число пингов <input type="number" min="5" max="100" disabled={!options.tun_ping} bind:value={options.tun_ping_count} /></label>
              <label>Таймаут запроса, с <input type="number" min="1" max="30" bind:value={options.timeout} /></label>
              <label>Параллельных туннелей <input type="number" min="1" max="64" bind:value={options.tunnel_jobs} /></label>
            </div>
          </details>
          {#if options.protocol === 'awg'}
            <details open><summary>Параметры AmneziaWG</summary>
              <div class="scout-fields">
                <label>Начальный пакет I1 <select bind:value={options.gen_i1}>
                  <option value="">По умолчанию</option>
                  {#each ['quic', 'dns', 'sip', 'stun', 'random'] as value (value)}<option {value}>{value}</option>{/each}
                </select></label>
                <label class="check"><input type="checkbox" bind:checked={options.gen_junk} /> Случайные параметры на запуск</label>
              </div>
            </details>
          {:else if masque}
            <details><summary>Параметры MASQUE</summary>
              <div class="scout-fields">
                <label>SNI <input maxlength="64" bind:value={options.masque_sni} /></label>
                <label>Попыток проверки <input type="number" min="1" max="20" bind:value={options.masque_attempts} /></label>
              </div>
            </details>
          {/if}
        </fieldset>
      </form>
    {/if}
    {#if error && (!scout?.available || !scan || running)}<p class="err-text" role="alert">{error}</p>{/if}
  </section>

  <section class="card saved">
    <div class="card-head"><h2>Сохранённые профили</h2><span class="muted small">{scout?.profiles.length ?? 0}</span></div>
    {#if scout?.profiles.length}
      {#if scout.profiles.some(canExportKeenetic)}
        <p class="hint">Импортируйте .conf вручную в разделе Keenetic «Интернет → Другие подключения». Файл содержит приватный ключ.</p>
      {/if}
      {#each scout.profiles as profile (profile.id)}
        <div class="saved-item">
          <strong>{profile.name}</strong>
          <div class="small muted">{labels[profile.protocol]} · <span class="mono">{profile.endpoint}</span></div>
          {#if profile.id === activeProfile}
            <p class="hint">{activeProbeAt
              ? `${activeProbeOK ? 'Проверка прошла' : 'Проверка не прошла'} · ${new Date(activeProbeAt * 1000).toLocaleTimeString('ru-RU')}`
              : 'Ожидаем проверку через действующий туннель.'}</p>
            <span class="chip ok">Применён</span>
          {:else if !canExportKeenetic(profile) || canApply(profile)}
            {@const check = profileChecks?.[profile.id]}
            {#if check}<p class="hint">Последняя проверка · {check.ok ? 'Успешно' : 'Ошибка'} · {new Date(check.at * 1000).toLocaleTimeString('ru-RU')}</p>{/if}
            {#if !canExportKeenetic(profile)}<p class="hint">Проверка при подключении профиля.</p>{/if}
            <button class="ghost" type="button" disabled={applying || !canApply(profile)} onclick={() => apply(profile)}>
              {canExportKeenetic(profile) ? 'Применить к WireGuard Keenetic' : 'Применить'}
            </button>
          {/if}
          {#if canExportKeenetic(profile)}
            <button class="ghost" type="button" disabled={!!downloadingProfile} onclick={() => downloadKeenetic(profile.id)}>
              {downloadingProfile === profile.id ? 'Скачиваем…' : 'Скачать .conf для Keenetic'}
            </button>
            {#if downloadError?.id === profile.id}
              <p class="err-text" role="alert">Не удалось скачать .conf для Keenetic. {downloadError.message}</p>
            {/if}
          {/if}
        </div>
      {/each}
    {:else}
      <p class="muted">Здесь появятся профили, сохранённые из результатов поиска.</p>
    {/if}
  </section>

  {#if scout?.available}
    <section class="card matches">
      <div class="card-head"><h2>Результаты поиска</h2><span class="muted small">{working.length} подходящих</span></div>
      {#if scan?.state === 'error'}<p class="err-text" role="alert">{scan.error || 'Поиск завершился ошибкой.'}</p>
      {:else if scan?.state === 'stopped'}<p class="hint" role="status">Поиск остановлен.</p>
      {/if}
      {#if !running && scan?.args?.length}
        <details><summary>Параметры этого запуска</summary><code>{formatArgs(scan.args)}</code></details>
      {/if}
      {@render results(working, 'Подходящие варианты', scan?.state === 'done', emptyResults)}
      {#if !running && dropped.length}<details><summary>Соединение оборвалось · {dropped.length}</summary>{@render results(dropped, 'Соединение оборвалось', false)}</details>{/if}
      {#if endpoint && scan?.state === 'done'}
        <form class="save-form" onsubmit={save}>
          <label>Название профиля <input maxlength="48" required bind:value={name} /></label>
          <button type="submit" disabled={busy}>Сохранить профиль</button>
        </form>
      {/if}
      {#if error && scan && !running}<p class="err-text" role="alert">{error}</p>{/if}
    </section>
  {/if}

  {#if scout?.available || installJournal || scan}
    <section class="card scout-journal">
      <div class="card-head">
        <h2 id="scout-journal-title">Журнал WARPSCOUT</h2>
      </div>
      {#if scan?.state === 'running'}
        <p class="scan-state" role="status">
          {#if scanStatusStale}
            Не удалось обновить состояние поиска. Показаны последние полученные данные.
          {:else if stopping}
            Останавливаем поиск…
          {:else}
            Идёт поиск
          {/if}
        </p>
      {/if}
      <!-- svelte-ignore a11y_no_noninteractive_tabindex (keyboard access to scrollable journal) -->
      <div class="scan-log" role="log" aria-labelledby="scout-journal-title" tabindex="0"
        bind:this={progressLog} onscroll={trackLogScroll}>
        {#if installJournal || progress.length}
          <ol role="list">
            {#if installJournal}<li class="install-entry">{@render installJournal()}</li>{/if}
            {#if scan && progress.length}
              {#each progress as event (`${scan.id}:${event.seq}`)}
                {@const at = new Date(event.at * 1000)}
                <li><time datetime={at.toISOString()}>{at.toLocaleTimeString('ru-RU')}</time><span>{event.message}</span></li>
              {/each}
            {/if}
          </ol>
        {:else if !scan}
          <p class="hint">Записи появятся после запуска поиска.</p>
        {/if}
        {#if scan?.state === 'running' && !progress.length && !scanStatusStale && !stopping}
          <p class="hint">Ожидаем первые сообщения от WARPSCOUT.</p>
        {/if}
      </div>
    </section>
  {/if}
</div>

<style>
  .scout-layout { display: grid; grid-template-columns: minmax(0, 1.65fr) minmax(0, 1fr); gap: 1rem; align-items: start; }
  .scout-layout > section, .request { min-width: 0; }
  .action-strip, .save-form { display: flex; gap: .75rem; align-items: end; flex-wrap: wrap; }
  .action-strip > div, .save-form > label { flex: 1 1 14rem; }
  .scan-toolbar { padding-block: .3rem .8rem; border-bottom: 1px solid var(--line); }
  .matches, .scout-journal { grid-column: 1 / -1; }
  .scan-state { margin: 0 0 .35rem; color: var(--ink-2); font-size: .85rem; }
  .scan-log { max-block-size: 9rem; overflow: auto; font-size: .85rem; }
  .scan-log ol { list-style: none; margin: 0; padding: 0; }
  .scan-log li { display: flex; align-items: baseline; gap: .65rem; padding-block: .15rem; }
  .scan-log time { color: var(--muted); font-variant-numeric: tabular-nums; flex: none; }
  .scan-log li span, .install-entry { overflow-wrap: anywhere; }
  .install-entry > :global(p) { margin: 0; }
  code { display: block; background: var(--bg); padding: .6rem; border-radius: 6px; overflow-wrap: anywhere; }
  fieldset { border: 0; min-inline-size: 0; margin: 0; padding: .75rem 0 0; }
  label { display: grid; gap: .35rem; }
  .scout-fields { display: grid; grid-template-columns: repeat(2, minmax(0, 1fr)); gap: .65rem; }
  .scout-fields input, .scout-fields select, .save-form input { min-width: 0; width: 100%; }
  .span { grid-column: 1 / -1; }
  .check { display: flex; align-items: center; gap: .5rem; margin-top: .45rem; }
  details { border-top: 1px solid var(--line); margin-top: .65rem; padding-top: .65rem; }
  details .scout-fields { margin-top: .6rem; }
  summary { cursor: pointer; }
  .saved-item { display: grid; gap: .4rem; border-top: 1px solid var(--line); padding-block: .75rem; }
  .saved-item button, .saved-item .chip { justify-self: start; }
  .saved-item p { margin: 0; }
  .results-scroll { overflow-x: auto; margin-top: .65rem; }
  table { width: 100%; min-width: 45rem; border-collapse: collapse; }
  th, td { text-align: start; padding: .5rem; border-bottom: 1px solid var(--line); }
  th { color: var(--muted); font-size: .83rem; white-space: nowrap; }
  .empty-results { color: var(--muted); font-size: .9rem; }
  td label { display: flex; gap: .35rem; align-items: center; }
  .chosen { background: var(--bg); }
  .save-form { margin-top: .75rem; }
  @media (max-width: 1050px) { .scout-layout { grid-template-columns: minmax(0, 1fr); } }
  @media (max-width: 550px) { .scout-fields { grid-template-columns: minmax(0, 1fr); } }
</style>
