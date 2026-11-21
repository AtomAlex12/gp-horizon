<script lang="ts">
  import type { Snippet } from 'svelte';
  import Icon from './Icon.svelte';
  let { active, go, children, api, online, version, checking }: {
    active: string; go: (tab: string) => void; children: Snippet;
    api?: '1' | '2'; online: boolean; version: string; checking: boolean;
  } = $props();

  const links = [
    { id: 'runs', label: 'Поиск', icon: 'runs' },
    { id: 'strategies', label: 'Результаты', icon: 'strategies' },
    { id: 'results', label: 'История поисков', icon: 'logs' },
    { id: 'gpdata', label: 'Списки доменов', icon: 'lists' },
    { id: 'gpservice', label: 'Обслуживание', icon: 'system' },
  ];
</script>

<section class="workspace" aria-label="GP Plane">
  <header class="workspace-header">
    <nav aria-label="Разделы GP Plane">
      {#each links as link (link.id)}
        <button class={{ active: active === link.id }} aria-current={active === link.id ? 'page' : undefined} onclick={() => go(link.id)}>
          <Icon name={link.icon} size={16} />{link.label}
        </button>
      {/each}
    </nav>
    <span class="chip" role="status">
      <span class="dot {online ? 'ok' : checking ? 'idle' : 'warn'}" aria-hidden="true"></span>
      {online ? (api === '2' ? `Ядро подключено · ${version}` : 'Ядро подключено · API 1') : checking ? 'Проверяем подключение…' : 'Ядро недоступно'}
    </span>
  </header>
  {@render children()}
</section>

<style>
  .workspace {
    min-width: 0;
    --gp-surface: var(--surface);
    --gp-muted: var(--surface-2);
    --gp-text: var(--ink);
    --gp-secondary: var(--ink-2);
    --gp-line: var(--line);
    --gp-accent: var(--accent);
    --gp-on-accent: var(--on-accent);
    --gp-code-bg: var(--bg);
    --gp-error: var(--warn);
    --gp-error-bg: var(--warn-soft);
  }
  .workspace-header {
    display: flex;
    flex-wrap: wrap;
    align-items: center;
    gap: 8px 16px;
    justify-content: space-between;
    padding-inline: 12px;
    border-bottom: 1px solid var(--line);
    background: var(--surface);
    border-radius: 8px 8px 0 0;
    margin-bottom: 20px;
  }
  nav { display: flex; min-width: 0; flex-wrap: wrap; gap: 0 10px; }
  nav button {
    background: none;
    color: var(--ink-2);
    border: 0;
    border-bottom: 2px solid transparent;
    border-radius: 0;
    min-height: 44px;
    padding: 8px;
    white-space: normal;
  }
  nav button.active { color: var(--accent); border-bottom-color: var(--accent); }
  .chip { margin-block: 4px; }
</style>
