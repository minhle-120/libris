<script lang="ts">
  import Button from './Button.svelte';
  import Icon from './Icon.svelte';

  /**
   * Puts `text` on the clipboard and says so with a check for a moment. What goes across is
   * the caller's choice, not the screen's: an answer leaves without its citation labels, a
   * question leaves exactly as it was typed. A write that fails stays silent — a check that
   * lied about a copy would be worse than none. When the button appears is the turn's
   * business (Chat.svelte reveals it); this owns only the state.
   */
  let { text, label }: { text: string; label: string } = $props();

  let copied = $state(false);
  let timer: ReturnType<typeof setTimeout> | undefined;

  async function copy() {
    try {
      await navigator.clipboard.writeText(text);
    } catch {
      // Unavailable or refused — the clipboard simply does not confirm then.
      return;
    }
    copied = true;
    clearTimeout(timer);
    timer = setTimeout(() => (copied = false), 1600);
  }

  $effect(() => () => clearTimeout(timer));
</script>

<Button
  variant="ghost"
  shape="icon"
  klass={copied ? 'copy-btn done' : 'copy-btn'}
  title={copied ? 'Copied' : label}
  ariaLabel={copied ? 'Copied' : label}
  onclick={copy}
>
  <Icon name={copied ? 'check' : 'copy'} />
</Button>