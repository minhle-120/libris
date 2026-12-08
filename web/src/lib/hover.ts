import { chipLabel } from './format';
import type { Citation } from './types';

/**
 * The preview a citation chip shows when the pointer rests on it: where the citation points,
 * and — for a chunk that has words of its own — those words.
 *
 * One module because there are two surfaces that show chips (the row above an answer and the
 * buttons inside its sentences) and a reader comparing them should not have to learn two
 * previews. The header line comes from lib/format.ts for the same reason the labels do: one
 * rule for both.
 *
 * It is a floating element on <body> rather than a `title` attribute or a child of the chip:
 * a native tooltip cannot carry the chunk's text legibly, and both chip surfaces live inside
 * scrolling containers that would clip anything anchored to the chip itself.
 */

let tip: HTMLDivElement | undefined;

/** Scrolling away is hiding: a preview pinned to where the chip used to be describes nothing.
 *  Captured at the window because the scroll happens in the thread, not on the window. */
function onScroll(): void {
  hideCitationPreview();
}

/** Show the preview for `c` beside the chip that was entered. Wired to mouseenter, whose
 *  currentTarget is the chip itself — the element the pointer actually left from is not one
 *  this page gets a vote on. */
export function showCitationPreview(event: MouseEvent, c: Citation): void {
  const anchor = event.currentTarget;
  if (!(anchor instanceof HTMLElement)) return;
  hideCitationPreview();

  const el = document.createElement('div');
  el.className = 'cite-hover';

  const head = document.createElement('div');
  head.className = 'cite-hover-head';
  head.textContent = `${c.source_name} — ${chipLabel(c)}`;
  el.append(head);

  // A page raster with no text of its own cites an asset, and there is nothing here to say
  // about it beyond the header: the chip's job in that case is to be opened, not read.
  if (c.quote) {
    const quote = document.createElement('div');
    quote.className = 'cite-hover-quote';
    quote.textContent = c.quote;
    el.append(quote);
  }

  document.body.append(el);

  // Measured after appending: the width cap and the clamp are CSS, so the box only has a
  // size once it is in the document. Below the chip when there is room, above it when there
  // is not — a preview half off the bottom of the window is the one placement worse than
  // none, because it is unreadable and covers the chip at the same time.
  const gap = 6;
  const edge = 8;
  const r = anchor.getBoundingClientRect();
  const t = el.getBoundingClientRect();
  let top = r.bottom + gap;
  if (top + t.height > window.innerHeight - edge) {
    top = Math.max(edge, r.top - t.height - gap);
  }
  let left = r.left;
  if (left + t.width > window.innerWidth - edge) left = window.innerWidth - edge - t.width;
  if (left < edge) left = edge;
  el.style.top = `${Math.round(top)}px`;
  el.style.left = `${Math.round(left)}px`;

  tip = el;
  window.addEventListener('scroll', onScroll, true);
  // Pressing the chip opens the source at the cited place; the preview has said what it had
  // to say by then.
  window.addEventListener('pointerdown', hideCitationPreview, true);
}

export function hideCitationPreview(): void {
  tip?.remove();
  tip = undefined;
  window.removeEventListener('scroll', onScroll, true);
  window.removeEventListener('pointerdown', hideCitationPreview, true);
}