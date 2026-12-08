<script lang="ts">
  import Icon from './ui/Icon.svelte';
  import type { Citation, SearchStep } from './types';

  let panels = 0;

  /** `aria-controls` has to name something, so every instance needs an id of its own —
   *  two answers in one conversation cannot share one. */
  function nextPanel() {
    return `research-${++panels}`;
  }

  /**
   * How an answer was reached: the searches the research ran — each query exactly as
   * the model sent it, and the chunks each search brought back with the match strength
   * behind them.
   *
   * Collapsed by default for the same reason Reasoning is: this is neither the answer
   * nor the evidence for it. But unlike the thinking, which is one model's private
   * account of itself, this is a record of what the library was actually asked and
   * what it gave back — the difference between "trust me" and "here is the looking".
   * A reader weighing an answer can see whether the queries were sharp, whether the
   * best match was 0.9 or 0.4, and which chunks came along by position rather than by
   * rank. A search that found nothing stays in the record: "looked here, empty" is
   * half of why a turn answers what it does.
   *
   * `live` is the same record while the research is still running. Steps arrive whole
   * and in order, and nothing here edits them — the row keeps the same freeze, so
   * what was watched and what is read later cannot disagree.
   */
  let {
    steps,
    citations = [],
    live = false
  }: {
    steps: SearchStep[];
    citations?: Citation[];
    live?: boolean;
  } = $props();

  const panel = nextPanel();
  let open = $state(false);

  // The count is the record's own shape, not a judgment on it: the row says what
  // opens before the reader opens it.
  const label = $derived(
    live
      ? 'researching…'
      : `how this was answered · ${steps.length} ${steps.length === 1 ? 'search' : 'searches'}`
  );

  /** The bar is proportion, not decoration: a match strength out of the best possible
   *  one. Clamped because a score is a similarity, and similarities can overshoot 1. */
  function width(score: number) {
    return `${(Math.max(0, Math.min(1, score)) * 100).toFixed(0)}%`;
  }

  // What the answer ended up resting on, in the labels the hit rows use — the thread
  // from "searched for this" to "answered from that". Citations arrive before the
  // prose, so this appears at the same moment the chips above it do.
  const cited = $derived(citations.map((c) => `Chunk ${c.chunk}`).join(', '));
</script>

<div class="research" class:open class:live>
  <button
    class="row"
    type="button"
    aria-expanded={open}
    aria-controls={panel}
    onclick={() => (open = !open)}
  >
    <span class="chev" aria-hidden="true"><Icon name="expand" size={11} /></span>
    <span class="label">{label}</span>
    {#if live}<span class="caret" aria-hidden="true"></span>{/if}
  </button>

  <!-- Hidden rather than unmounted, so `aria-controls` names a real element whether or
       not the row is open. Nothing inside it takes focus, so nothing focusable is hidden. -->
  <div id={panel} class="panel" role="region" aria-label="How the answer was researched">
    <ol class="steps">
      {#each steps as s, i (i)}
        <li class="step">
          <div class="query"><span class="n" aria-hidden="true">{i + 1}</span>“{s.query}”</div>
          {#if s.hits.length}
            <ul class="hits">
              {#each s.hits as h (h.chunk)}
                <li class="hit">
                  <span class="bar" aria-hidden="true"><span class="fill" style="width: {width(h.score)}"></span></span>
                  <span class="score">{h.score.toFixed(2)}</span>
                  <span class="where">{h.source_name} · Chunk {h.chunk}</span>
                  {#if h.neighbour}<span class="nbr">beside a match</span>{/if}
                </li>
              {/each}
            </ul>
          {:else}
            <div class="empty">nothing matched</div>
          {/if}
        </li>
      {/each}
    </ol>
    {#if cited}
      <p class="final">answered from {cited}</p>
    {/if}
  </div>
</div>

<style>
  .research {
    margin-bottom: 6px;
  }

  .row {
    display: inline-flex;
    align-items: center;
    gap: 5px;
    margin-left: -3px;
    padding: 3px 5px;
    border: 0;
    border-radius: var(--r);
    background: none;
    color: var(--muted);
    font: 500 var(--fs-xs)/1 var(--mono);
    cursor: pointer;
  }

  .row:hover {
    background: var(--hover);
    color: var(--text);
  }

  /* The chevron points along the direction the click goes: right when there is nothing
     below it, down when there is. */
  .chev {
    display: inline-flex;
    transition: transform 120ms ease-out;
  }

  .open .chev {
    transform: rotate(90deg);
  }

  .panel {
    display: none;
    margin: 2px 0 10px;
    padding-left: 10px;
    border-left: 2px solid var(--border);
  }

  .open .panel {
    display: block;
    animation: research-in 120ms ease-out;
  }

  .steps {
    list-style: none;
    margin: 0;
    padding: 0;
    display: flex;
    flex-direction: column;
    gap: 8px;
  }

  /* The query is the model's own sentence, kept verbatim — mono says "this is a record"
     rather than "this is prose to read". */
  .query {
    display: flex;
    gap: 6px;
    align-items: baseline;
    color: var(--text);
    font-family: var(--mono);
    font-size: var(--fs-xs);
    line-height: var(--lh);
    overflow-wrap: anywhere;
  }

  .n {
    flex: none;
    min-width: 1.2em;
    color: var(--muted);
    text-align: right;
    font-variant-numeric: tabular-nums;
  }

  .hits {
    list-style: none;
    margin: 3px 0 0;
    padding: 0;
    display: flex;
    flex-direction: column;
    gap: 2px;
  }

  .hit {
    display: flex;
    align-items: center;
    gap: 6px;
    color: var(--muted);
    font-size: var(--fs-xs);
  }

  .bar {
    flex: none;
    width: 56px;
    height: 4px;
    border-radius: 2px;
    background: var(--deep);
    overflow: hidden;
  }

  .fill {
    display: block;
    height: 100%;
    border-radius: 2px;
    background: var(--accent);
    opacity: 0.55;
  }

  .score {
    flex: none;
    min-width: 4ch;
    font-family: var(--mono);
    font-variant-numeric: tabular-nums;
  }

  .where {
    overflow: hidden;
    text-overflow: ellipsis;
    white-space: nowrap;
  }

  /* Italic and muted rather than badged: this is a footnote on the row, not a warning
     about it — the chunk is evidence too, it just arrived by position. */
  .nbr {
    flex: none;
    font-style: italic;
    opacity: 0.75;
  }

  .empty {
    margin-top: 2px;
    color: var(--muted);
    font-size: var(--fs-xs);
    font-style: italic;
  }

  .final {
    margin: 8px 0 0;
    padding-top: 6px;
    border-top: 1px solid var(--border-soft);
    color: var(--muted);
    font-size: var(--fs-xs);
  }

  @keyframes research-in {
    from {
      opacity: 0;
      transform: translateY(-2px);
    }
    to {
      opacity: 1;
      transform: none;
    }
  }

  @media (prefers-reduced-motion: reduce) {
    .chev,
    .open .panel,
    .caret {
      animation: none;
      transition: none;
    }
  }
</style>