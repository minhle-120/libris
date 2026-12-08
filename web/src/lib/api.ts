import { hasTimeline } from "./types";
import type {
  Asset,
  Chat,
  Citation,
  DeviceReport,
  EngineView,
  Message,
  ModelsView,
  Notebook,
  SearchStep,
  Segment,
  Serving,
  Source,
  ToolsReport,
} from "./types";
import type { Settings } from "./config.gen";

/** The one place in the frontend that talks to /api. */

async function request<T>(path: string, init?: RequestInit): Promise<T> {
  const headers = new Headers(init?.headers);
  // Only JSON bodies get the type header: a FormData body must keep the
  // multipart boundary the browser generates for it.
  if (typeof init?.body === "string" && !headers.has("Content-Type")) {
    headers.set("Content-Type", "application/json");
  }

  const res = await fetch(path, { ...init, headers });

  const body = await res.text();
  let data: unknown = null;
  if (body) {
    try {
      data = JSON.parse(body);
    } catch {
      // A non-JSON body (proxy error page, truncated stream) still needs to
      // surface as an error rather than a parse failure.
      throw new Error(`${res.status} ${res.statusText}: ${body.slice(0, 200)}`);
    }
  }

  if (!res.ok) {
    const message = (data as { error?: string } | null)?.error;
    throw new Error(message ?? `${res.status} ${res.statusText}`);
  }
  return data as T;
}

/** Go marshals an empty slice as null, and callers should never see that. */
const list = <T>(value: T[] | null): T[] => value ?? [];

// ── settings ─────────────────────────────────────────────────────

/** Effective configuration: environment defaults overlaid with the settings file. */
export function getSettings(): Promise<Settings> {
  return request<Settings>("/api/settings");
}

/** Partial update; absent keys keep their current value. Returns the result. */
export function putSettings(settings: Settings): Promise<Settings> {
  return request<Settings>("/api/settings", {
    method: "PUT",
    body: JSON.stringify(settings),
  });
}

// ── notebooks ────────────────────────────────────────────────────

export async function listNotebooks(): Promise<Notebook[]> {
  return list(await request<Notebook[] | null>("/api/notebooks"));
}

export function createNotebook(name: string): Promise<Notebook> {
  return request<Notebook>("/api/notebooks", {
    method: "POST",
    body: JSON.stringify({ name }),
  });
}

export function renameNotebook(id: string, name: string): Promise<void> {
  return request<void>(`/api/notebooks/${id}`, {
    method: "PATCH",
    body: JSON.stringify({ name }),
  });
}

export function deleteNotebook(id: string): Promise<void> {
  return request<void>(`/api/notebooks/${id}`, { method: "DELETE" });
}

// ── sources ──────────────────────────────────────────────────────

export async function listSources(notebookId: string): Promise<Source[]> {
  return list(
    await request<Source[] | null>(`/api/notebooks/${notebookId}/sources`),
  );
}

/**
 * Uploads one file. The response is the source in `processing` state — the
 * server answers as soon as the bytes are stored, and ingest continues in the
 * background, so the caller polls (or reloads) to see the outcome.
 */
export function uploadSource(notebookId: string, file: File): Promise<Source> {
  const form = new FormData();
  form.append("file", file, file.name);
  return request<Source>(`/api/notebooks/${notebookId}/sources`, {
    method: "POST",
    body: form,
  });
}

/** Removes a source from a notebook. The file and its derived data are kept. */
export function detachSource(
  notebookId: string,
  sourceId: string,
): Promise<void> {
  return request<void>(`/api/notebooks/${notebookId}/sources/${sourceId}`, {
    method: "DELETE",
  });
}

export function getSource(sourceId: string): Promise<Source> {
  return request<Source>(`/api/sources/${sourceId}`);
}

/**
 * Re-runs a source through the whole pipeline from its kept original: chunks,
 * page rasters and vectors all derived again. Use it when a source failed — the
 * embedding server was not reachable when the file arrived, say — and again when
 * the pipeline changed underneath a source that worked.
 *
 * Answers 202 with the source back in `processing`, so the caller keeps polling
 * the row it already has. A source that is processing is refused with 400.
 */
export function reingestSource(sourceId: string): Promise<Source> {
  return request<Source>(`/api/sources/${sourceId}/reingest`, {
    method: "POST",
  });
}

/**
 * Halt a source where it stands. The run's own work is cancelled — page rasters,
 * ffmpeg, the embedding request in flight — and the row comes back `stopped`.
 *
 * Nothing is deleted: the chunks and vectors written so far stay, which is what makes
 * `resumeSource` mean something. The answer is the row as it was read, usually still
 * `processing`, because the run records the stop a heartbeat after being cancelled; the
 * caller keeps polling and the row catches up.
 */
export function stopSource(sourceId: string): Promise<Source> {
  return request<Source>(`/api/sources/${sourceId}/stop`, { method: "POST" });
}

/**
 * Continue a stopped source. Chunks that already have vectors are left alone and only
 * the rest are embedded again; a file stopped before any chunk was written starts over,
 * because there is nothing stored to continue from.
 *
 * Answers 202 with the row back at `processing`, so the caller keeps polling it.
 */
export function resumeSource(sourceId: string): Promise<Source> {
  return request<Source>(`/api/sources/${sourceId}/resume`, { method: "POST" });
}

/** How many of a source's chunks the server answers with at a time. The viewer scrolls a
 *  window at a time and asks for the next one as the reader nears the end, because a long
 *  source holds thousands of chunks and no screen shows more than a screen: fetching all of
 *  them to paint the first is what turns opening a viewer into waiting for one. */
export const SEGMENT_WINDOW = 400;

/** One window of a source's chunks, and what the file holds of each kind. */
export interface SegmentWindow {
  segments: Segment[];
  /** Chunks per kind for the whole file, not for this window — so a heading can describe a
   *  source whose chunks are only partly on the page. */
  kinds: Record<string, number>;
}

export async function listSegments(sourceId: string, offset = 0): Promise<SegmentWindow> {
  const page = await request<{
    segments?: Segment[] | null;
    kinds?: Record<string, number> | null;
  }>(`/api/sources/${sourceId}/segments?offset=${offset}&limit=${SEGMENT_WINDOW}`);
  return { segments: list(page.segments ?? null), kinds: page.kinds ?? {} };
}

// ── stored files ─────────────────────────────────────────────────

/** The kept original, streamed by the backend. Open in a tab, or seek with Range. */
export function originalURL(sourceId: string): string {
  return `/api/sources/${sourceId}/original`;
}

/**
 * A recording opened as a page rather than as a file. Whether a browser plays a bare
 * audio file or downloads it is decided by the MIME type it was handed and by what it
 * can decode, and neither answer is the same on two machines. The page takes the
 * decision away from the browser.
 */
export function playerURL(sourceId: string): string {
  return `/api/sources/${sourceId}/player`;
}

/**
 * Where a citation sends the browser, as a URL the browser can open by itself.
 *
 * The document, not a rendering of it: a PDF tab is the browser's own viewer, Range
 * requests and all, and `#page=` is the one pointer it reliably honours. Something that
 * runs in seconds — a recording, or a video and the soundtrack cut from it — gets the
 * player page rather than the file, with the clip's window in the media fragment the page
 * reads out of the hash. A source with no pages and no timeline — markdown, plain text —
 * has nothing to point at, so its citation opens at the top.
 */
export function citationURL(c: Citation): string {
  if (hasTimeline(c.kind)) {
    const { t0, t1 } = c.span;
    const at = t1 && t1 > (t0 ?? 0) ? `${t0},${t1}` : `${t0 ?? 0}`;
    return `${playerURL(c.source_id)}#t=${at}`;
  }
  const page = c.span.page ?? 0;
  return page > 0 ? `${originalURL(c.source_id)}#page=${page}` : originalURL(c.source_id);
}

/** A derived page raster. The asset id contains slashes, which
 * are the path here, so only each segment is escaped. */
export function assetURL(asset: Pick<Asset, "id">): string {
  return `/api/assets/${asset.id.split("/").map(encodeURIComponent).join("/")}`;
}

// ── the conversation ───────────────────────────────────────────────

export async function listChats(notebookId: string): Promise<Chat[]> {
  return list(
    await request<Chat[] | null>(`/api/notebooks/${notebookId}/chats`),
  );
}

/** A conversation's title, after its reader decided what it should be. */
export function renameChat(
  notebookId: string,
  chatId: string,
  title: string,
): Promise<void> {
  return request<void>(`/api/notebooks/${notebookId}/chats/${chatId}`, {
    method: "PATCH",
    body: JSON.stringify({ title }),
  });
}

export function createChat(notebookId: string, title: string): Promise<Chat> {
  return request<Chat>(`/api/notebooks/${notebookId}/chats`, {
    method: "POST",
    body: JSON.stringify({ title }),
  });
}

export function deleteChat(notebookId: string, chatId: string): Promise<void> {
  return request<void>(`/api/notebooks/${notebookId}/chats/${chatId}`, {
    method: "DELETE",
  });
}

export async function listMessages(
  notebookId: string,
  chatId: string,
): Promise<Message[]> {
  return list(
    await request<Message[] | null>(
      `/api/notebooks/${notebookId}/chats/${chatId}/messages`,
    ),
  );
}

/** What a running question reports. Every callback is optional. */
export type AskEvents = {
  /** A sentence for the status line. Never part of the answer, never stored. */
  onStatus?: (text: string) => void;
  /** Fires once per search as the research runs: the query and what came back for
   *  it. The same freeze the turn's row keeps, so the record does not change once
   *  the answer lands. */
  onStep?: (step: SearchStep) => void;
  /** Fires once, before the answer streams, so the sources can be shown while it is written. */
  onCitations?: (citations: Citation[]) => void;
  /** The answer arriving. `reasoning` is a model thinking out loud: show it as
   * progress, never append it to the answer. */
  onDelta?: (text: string, reasoning: string) => void;
  /** The finished message, exactly as the server stored it. */
  onDone?: (message: Message) => void;
};

/**
 * Ask one question and stream what happens, resolving when the turn ends.
 *
 * `fetch` rather than `EventSource` because the request is a POST with a body. The
 * `signal` is the stop button: the backend treats the client hanging up as the
 * cancellation, which is why there is no stop endpoint to fall out of sync with.
 */
export async function ask(
  notebookId: string,
  chatId: string,
  question: string,
  events: AskEvents,
  signal?: AbortSignal,
): Promise<void> {
  // A question is asked in a notebook; `chatId` empty means the turn starts the
  // conversation and the server names it after the question. The id comes back on the
  // done frame, which is the only way the caller learns which row appeared.
  const res = await fetch(`/api/notebooks/${notebookId}/ask`, {
    method: "POST",
    headers: { "Content-Type": "application/json" },
    body: JSON.stringify({ question, chat_id: chatId }),
    signal,
  });

  // A refusal happens before the stream opens, so it is a normal JSON error and
  // deserves the same message the rest of the API produces.
  if (!res.ok) {
    const body = await res.text();
    let message = `${res.status} ${res.statusText}`;
    try {
      message = (JSON.parse(body) as { error?: string }).error ?? message;
    } catch {
      if (body) message = `${message}: ${body.slice(0, 200)}`;
    }
    throw new Error(message);
  }
  if (!res.body) throw new Error("the answer stream is empty");

  const reader = res.body.getReader();
  const decoder = new TextDecoder();
  let buffer = "";

  for (;;) {
    const { done, value } = await reader.read();
    if (done) break;
    buffer += decoder.decode(value, { stream: true });

    // A frame is a block terminated by a blank line. Only complete blocks are
    // parsed, because the network can split one anywhere — including mid-JSON.
    let cut = buffer.indexOf(FRAME_END);
    while (cut >= 0) {
      dispatch(buffer.slice(0, cut), events);
      buffer = buffer.slice(cut + FRAME_END.length);
      cut = buffer.indexOf(FRAME_END);
    }
  }
}

const FRAME_END = "\n\n";

function dispatch(frame: string, events: AskEvents) {
  let name = "message";
  const data: string[] = [];
  for (const line of frame.split("\n")) {
    if (line.startsWith("event: ")) name = line.slice(7).trim();
    else if (line.startsWith("data: ")) data.push(line.slice(6));
  }
  if (!data.length) return;

  let payload: unknown;
  try {
    payload = JSON.parse(data.join("\n"));
  } catch {
    return; // a frame we cannot read is not worth losing the rest of the answer over
  }

  switch (name) {
    case "status":
      events.onStatus?.((payload as { text?: string }).text ?? "");
      break;
    case "step":
      events.onStep?.(payload as SearchStep);
      break;
    case "citations":
      events.onCitations?.(payload as Citation[]);
      break;
    case "delta": {
      const d = payload as { text?: string; reasoning?: string };
      events.onDelta?.(d.text ?? "", d.reasoning ?? "");
      break;
    }
    case "done":
      events.onDone?.(payload as Message);
      break;
    case "error":
      throw new Error(
        (payload as { error?: string }).error ?? "the question failed",
      );
  }
}

// ── the machine ──────────────────────────────────────────────────

/** The engine on this disk, the newest one upstream offers, and where the download is. */
export function getEngine(check = false): Promise<EngineView> {
  return request<EngineView>(`/api/host/engine${check ? "?check=1" : ""}`);
}

/** The programs libris runs but did not write — the ones that read a PDF — and whether this
 *  install brought them. Read when a row needs to say what to do about a missing one, because
 *  the answer is about the machine rather than the file. */
export function getTools(): Promise<ToolsReport> {
  return request<ToolsReport>("/api/host/tools");
}

/** Starts a download and answers as soon as it is underway — the fetch itself is minutes
 *  long, and progress is polled from getEngine rather than held open on this request. */
export function installEngine(
  tag?: string,
): Promise<{ tag: string; state: string }> {
  return request("/api/host/engine", {
    method: "POST",
    body: JSON.stringify(tag ? { tag } : {}),
  });
}

/** Interrupts a download and keeps its bytes, so the next attempt resumes. */
export function stopEngine(): Promise<{ stopped: boolean }> {
  return request("/api/host/engine/stop", { method: "POST" });
}

export function removeEngine(): Promise<{ removed: boolean }> {
  return request("/api/host/engine", { method: "DELETE" });
}

/** The button that means "cancel": unlike Stop, this one frees the space. */
export function discardEngineParts(): Promise<{ parts_removed: boolean }> {
  return request("/api/host/engine/parts", { method: "DELETE" });
}

/** Runs libris's own llama-server. This request is as long as the first model
 *  load: the server answers when the router is up, rather than pretending a process that dies
 *  forty seconds later is running. Progress while it waits is polled from getEngine. */
export function startEngineServe(): Promise<Serving> {
  return request("/api/host/engine/serve", { method: "POST" });
}

/** Stops it. Deleting a server that was never running is not an error, so this answers with
 *  the state rather than a failure. */
export function stopEngineServe(): Promise<Serving> {
  return request("/api/host/engine/serve", { method: "DELETE" });
}

// ── the model catalogue ──────────────────────────────────────────

/** Every model libris offers, and which of its files are on this disk. */
export function getModels(): Promise<ModelsView> {
  return request<ModelsView>('/api/host/models');
}

/** Start a download. The answer is the card, not an acknowledgment: the caller re-renders
 *  from it rather than guessing what its own click did. The bytes arrive later. */
export function installModel(id: string): Promise<ModelsView> {
  return request<ModelsView>('/api/host/models', {
    method: 'POST',
    body: JSON.stringify({ id })
  });
}

/** Interrupt the running download and keep its bytes. */
export function stopModelDownload(): Promise<ModelsView> {
  return request<ModelsView>('/api/host/models/stop', { method: 'POST' });
}

/** Throw a stopped download's bytes away. */
export function discardModel(id: string): Promise<ModelsView> {
  return request<ModelsView>('/api/host/models/discard', {
    method: 'POST',
    body: JSON.stringify({ id })
  });
}

export function removeModel(id: string): Promise<ModelsView> {
  return request<ModelsView>(`/api/host/models/${encodeURIComponent(id)}`, {
    method: 'DELETE'
  });
}

export async function getDevices(refresh = false): Promise<DeviceReport> {
  const rep = await request<DeviceReport>(
    `/api/host/devices${refresh ? "?refresh=1" : ""}`,
  );
  return { ...rep, devices: list(rep.devices) };
}
