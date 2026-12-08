// Types shared with the Go backend. Field names are snake_case because that is
// what internal/domain marshals — the JSON, not the Go, is the contract.
//
// Settings are NOT defined here: internal/config generates ./config.gen.ts,
// which is the single source for defaults, labels, ranges and enums.
export type {
  Settings,
  SettingField,
  SettingGroup,
  SettingKind,
} from "./config.gen";
export { defaultSettings, settingGroups } from "./config.gen";

export type Notebook = {
  id: string;
  name: string;
  created_at: number; // unix seconds
  source_count: number; // read from the database, so it is 0 on a brand-new notebook
  chat_count: number; // conversations inside it; the delete confirm must not promise otherwise
};

export type SourceKind = "pdf" | "image" | "audio" | "video" | "text" | "unsupported";

/**
 * Whether a kind runs in seconds. A clip of a recording and a clip of a video are the
 * same kind of evidence in that respect — no words, a window, and a player that can be
 * told where to start — so everything keyed on "seconds" asks this rather than naming one
 * of the two.
 */
export const hasTimeline = (kind: string): boolean => kind === "audio" || kind === "video";

/**
 * Async ingest state. `processing` covers everything from queue to chunking; while a
 * source sits there, `embedded_count` of its `segment_count` chunks have vectors, which
 * is what the row counts on. `stopped` is a run someone halted: what was built is still
 * there and still inert — the search path only reads `ready` — and `resume` continues it
 * where it stopped.
 */
export type SourceStatus =
  | "processing"
  | "ready"
  | "unsupported"
  | "failed"
  | "stopped";

/**
 * What a run noticed on its way to a status. `tool_missing` names a program this machine does
 * not have — the only finding whose fix lives outside libris, so it is phrased as the action it
 * implies. `stage_failed` is the pipeline giving up on part of this one file; re-running it is a
 * guess, so the row says what was lost and stops there.
 *
 * The codes are the backend's vocabulary (`internal/domain`), and the two are all there is: a
 * failure big enough to need a third word is the outcome itself, and arrives as `detail`.
 */
export type FindingCode = "tool_missing" | "stage_failed";

export type Finding = { code: FindingCode; detail: string };

/** Where a program libris runs but did not write came from. `bundled` is the folder that
 *  travels with the executable; `path` is one this machine's owner installed; `missing` is
 *  neither, which is the only one a reader is told about. */
export type ProgramOrigin = "bundled" | "path" | "missing";

export type Program = { name: string; origin: ProgramOrigin; path?: string };

/**
 * GET /api/host/tools: what this machine provides to read a file, and whether libris brought
 * it along. `bundled` is the fact a sentence about a missing program turns on — "install it"
 * is true advice on a machine that uses a package manager and a dead end on one whose programs
 * were in the download and got left behind when somebody moved libris.
 */
export type ToolsReport = {
  bundled: boolean;
  dir?: string;
  programs: Program[];
};

export type Source = {
  id: string; // sha256 of the contents
  name: string;
  kind: SourceKind;
  sha256: string;
  bytes: number;
  status: SourceStatus;
  detail?: string; // why unsupported or failed
  findings?: Finding[]; // non-fatal: a stage skipped, a tool absent
  added_at: number;
  segment_count: number;
  /**
   * How many of those chunks have vectors. It grows while the source is processing,
   * and it is what a resume reads: the chunks without a vector are the work left.
   */
  embedded_count: number;
  /**
   * How many notebooks list this file. Removing it from the last one deletes the
   * original and everything derived from it, so the row that says `1` is the row
   * whose trash can costs something — and the tooltip says so.
   */
  notebooks_using: number;
};

export type Asset = {
  id: string; // also the URL path under /api/assets/
  // No path field on purpose: absolute paths stay on the server, and files are
  // fetched by ID through /api/assets/ or /api/sources/{id}/original.
  mime: string;
  bytes: number;
};

/**
 * Points back into the original. Char offsets are page-local; `page_end` is
 * present only when a chunk straddles a page break.
 *
 * `t0` is where a clip of a recording starts, in seconds, and `t1` where it ends — the clip
 * *is* its span, so a chunk of a recording has no other coordinates and no text. `t0` has no
 * optional marker because the first clip of a recording legitimately starts at zero, and a
 * missing value would have to mean something different from that.
 */
export type Provenance = {
  page?: number;
  page_end?: number;
  char_start?: number;
  char_end?: number;
  t0?: number;
  t1?: number;
};

export type Segment = {
  id: string;
  source_id: string;
  doc_id: string; // a PDF yields two documents: the text and the page rasters
  // A video yields two as well: the frames of it, and its soundtrack.
  kind: "text" | "image" | "audio" | "video";
  ordinal: number;
  text: string;
  asset?: Asset;
  span: Provenance;
};

/** The two views the right-hand panel offers. Chat is not one of them: the chat is
 * the page the panel sits beside, not a place you navigate to from it. */
export type Panel = "sources" | "activity";

/** One level of the header breadcrumb. No `onclick` means "this is the page you are
 * on", which is the only honest reason a crumb is not a link. */
export type Crumb = { label: string; onclick?: () => void };

// ── the conversation ──────────────────────────────────────────────

/** One conversation inside a notebook. `title` is the first question asked. */
export type Chat = {
  id: string;
  notebook_id: string;
  title: string;
  created_at: number;
};

export type MessageRole = "user" | "assistant";

/**
 * How an assistant turn ended. These are different claims about the sentence in
 * front of the reader, so they are drawn differently: an unchecked answer must not
 * look like a grounded one, and an interrupted one says so.
 */
export type MessageStatus =
  "answered" | "no-info" | "ungrounded" | "canceled" | "interrupted";

/**
 * What a `[[Chunk N]]` label resolved to, frozen when the answer was written.
 *
 * Self-contained on purpose: re-ingesting a source deletes and rewrites its segment
 * rows, so an old answer stored as a list of segment ids would lose its sources. The
 * quote, the span and the asset are copied out, and history still renders, still
 * cites and still opens.
 */
export type Citation = {
  chunk: number;
  segment_id: string;
  doc_id: string;
  source_id: string;
  source_name: string;
  kind: "text" | "image" | "audio" | "video";
  ordinal: number;
  quote?: string;
  /** The page raster a citation opens. */
  asset?: Asset;
  span: Provenance;
};

/**
 * One chunk a search brought back, frozen small when the turn was written: enough
 * to say what was found and how strongly it matched. The quote belongs to Citation —
 * a hit row is a record of the looking, not something to open.
 */
export type StepHit = {
  /** The [[Chunk N]] label the turn minted for it — the same numbering the
   *  citations use, which is what ties "answered from Chunk 3" to the search that
   *  surfaced it. */
  chunk: number;
  source_name: string;
  ordinal: number;
  score: number;
  /** Came along by position — beside a match, not itself one. Its score is the
   *  seed's borrowed one, which is why this says so. Absent for direct hits. */
  neighbour?: boolean;
};

/**
 * One search the research ran: the query as the model sent it — the query *is* the
 * research, not a paraphrase of it — and the chunks it added to the turn's evidence,
 * best match first.
 */
export type SearchStep = {
  query: string;
  hits: StepHit[];
};

export type Message = {
  id: number;
  chat_id: string;
  role: MessageRole;
  content: string;
  status?: MessageStatus;
  created_at: number;
  citations?: Citation[];
  /** What the model said to itself before Content, stored so the answer's disclosure still
   *  opens a week later. Never part of Content, and never given back to a model. */
  reasoning?: string;
  /** How long it took, in milliseconds; absent when nothing was thought. */
  reasoning_ms?: number;
  /** The searches the turn ran, frozen when it was written so a deep dive opens days
   *  later exactly as the research went. Never part of Content, and never given back
   *  to a model. Absent for a turn that never searched. */
  steps?: SearchStep[];
};

// ── the machine ──────────────────────────────────────────────────
// These mirror the JSON of /api/host/*, which is deviceinfo.Report and app.EngineView
// marshalled by internal/domain's rules — snake_case, and an empty list is null.

export type EngineState =
  "idle" | "downloading" | "verifying" | "unpacking" | "done" | "failed";

export type EngineProgress = {
  state: EngineState;
  tag?: string;
  asset?: string;
  done: number;
  total: number;
  error?: string;
  since?: string;
  resumed?: boolean;
};

export type InstalledEngine = {
  tag: string;
  backend: string;
  path: string;
  bytes: number;
  installed_at: string;
  sha256?: string;
  upstream?: string;
};

/** One round trip answers the whole section: what is here, what is new, how the
 *  download is going, and how much a stopped one is still holding. */
/** libris's own llama-server, in router mode: one process, one port, every model on disk.
 *  Absent from an EngineView when libris is set to external servers, because
 *  there is nothing here to run and "stopped" would be a field about a thing that does not
 *  exist in that mode. */
export type Serving = {
  running: boolean;
  pid?: number;
  started_at?: string;
  port: number;
  models?: string[];
  /** The device key the preset the router read actually carried — which is not always the
   *  setting: a blank setting means libris picked, and a hand-edited preset means the file
   *  picked. The page shows this, because the process is what an answer came out of. */
  device?: string;
  /** Where the server's own output went. A model that will not load says why there. */
  log?: string;
  /** The last start that failed, in one sentence. Cleared by a good one, so it cannot
   *  outlive the port conflict that caused it. */
  error?: string;
};

/** One file of a catalogue entry: the weights, or the vision projector beside them. */
export type ModelPart = {
  name: string;
  bytes: number;
  present: boolean;
};

/** One model libris offers to download. The catalogue is server-side and pinned — repo,
 *  commit, digest — because a model that changes underneath a saved corpus silently
 *  invalidates every vector in it. */
export type ModelEntry = {
  id: string;
  role: string;
  label: string;
  quant: string;
  note: string;
  repo: string;
  revision: string;
  bytes: number;
  dir: string;
  parts: ModelPart[];
  complete: boolean;
  /** Every byte was fetched by libris and hashed on the way in. Weaker than `complete`, and
   *  the difference is real: a file copied in by hand can be the right size and the wrong
   *  file. */
  verified: boolean;
  partialBytes: number;
  downloading: boolean;
};

/** A model download, as the card sees it. The bar covers one entry's weights and projector
 *  together, because a bar that restarts when the projector begins reads as a failure. */
export type ModelProgress = {
  id: string;
  state: 'idle' | 'downloading' | 'verifying' | 'failed';
  part?: string;
  done: number;
  total: number;
  error?: string;
};

export type ModelsView = {
  dir: string;
  entries: ModelEntry[];
  bytesTotal: number;
  partialBytes: number;
  progress: ModelProgress;
  serve?: Serving;
  /** Something complete on disk is not loaded by the running server. The preset is read at
   *  start, so a model that arrived while it was up needs a restart to be usable. */
  needsRestart: boolean;
};

/** One GGUF on this disk that libris knows how to use. */
export type EngineModel = {
  role: string;
  alias: string;
  file: string;
  path: string;
  bytes: number;
  mmproj?: string;
  draft?: string;
};

export type EngineView = {
  installed?: InstalledEngine;
  /** Which half of the machine section this is. The server says it rather than the page
   *  inferring it, so a device list cannot be shown for a mode that has no device to pick. */
  mode: string;
  /** What managed mode derives instead of asking for: one loopback address, one port, the
   *  two names from the preset libris wrote. */
  endpoint?: string;
  port?: number;
  aliases?: string[];
  /** Whether this machine can answer yet, and what is in the way — the same answer libris's
   *  own start-up obeys, so the wizard cannot call a step unfinished that the program has
   *  already acted on. */
  setup?: SetupView;
  /** What confirming the device row records today: a key naming this engine build on this
   *  machine. The page sends it back unchanged rather than computing it. */
  device_ack_now?: string;
  serve?: Serving;
  models?: EngineModel[];
  backend: string;
  latest?: { tag: string; published: string; url?: string };
  asset?: { name: string; url: string; size: number; sha256?: string };
  update_available: boolean;
  check_error?: string;
  /** A check is running in the background and a later poll will carry its answer. Absent
   *  means there is nothing in flight — which is not the same as having failed. */
  checking?: boolean;
  progress: EngineProgress;
  dir: string;
  parts_bytes: number;
};

/** One thing standing between this machine and an answer. */
export type Fact = 'engine' | 'device' | 'models' | 'serving';

export type SetupView = {
  ready: boolean;
  /** The only thing missing is libris's own model server, which its start-up is bringing up.
   *  Nothing is left for a person to do, so this is not a reason to show the wizard — unlike
   *  ready, which is still false while the model loads. */
  starting: boolean;
  /** The first thing to do about it; absent when there is nothing left to do. */
  step?: Fact;
  engine: boolean;
  device: boolean;
  models: boolean;
  serving: boolean;
  blocking?: Fact[];
};

export type Device = {
  kind: string;
  /** The slot llama.cpp named ("Vulkan0"), which is what a -dev flag would take. Two
   *  backends over one card are joined here ("CUDA0 / Vulkan0"), not two rows. */
  name: string;
  total_bytes?: number;
  /** The card's own words ("NVIDIA GeForce RTX 3070"), and what the chip shows. */
  description?: string;
  /** What is free at the moment of asking, which only a live ggml init can know. */
  free_bytes?: number;
  source?: string;
};

export type DeviceReport = {
  os: string;
  arch: string;
  devices: Device[];
  warnings?: string[];
  fingerprint?: string;
  checked_at: string;
  /** Set only when the server read its cache: "somebody asked this morning", not "we asked". */
  cached?: boolean;
};
