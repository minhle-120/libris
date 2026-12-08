// Package retrieve answers one question: which of a notebook's chunks should a
// model be shown, and under what label?
//
// It is recall → evidence registry, and nothing else. No prompts, no LLM turns,
// no knowledge that a research loop exists — chat owns the tools and the wording,
// and this package owns the two properties the loop depends on:
//
//   - Stable labels. Every recalled segment gets a dense, 1-based id for the rest
//     of the turn, so [[Chunk 3]] means the same passage in iteration 1 and in the
//     final answer, and the answer's citations resolve without anyone re-searching.
//   - One score scale. A score is what the vector scan measured, and a chunk recalled
//     for being next door to one inherits its seed's instead of being given a number of
//     its own — so two scores side by side still mean one thing.
//   - Context by position. A recalled chunk brings the chunks beside it, so a hit in
//     the middle of a document arrives as a passage rather than a fragment. See
//     Options.Neighbours.
package retrieve

import (
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"os"
	"slices"
	"strings"

	"libris/internal/domain"
	"libris/internal/index"
	"libris/internal/llm"
)

// ErrNoQuery means the caller asked for a search with nothing to search on. It
// is distinct from an empty result because the two need different answers: one is
// a model that forgot to fill in the arguments, the other is a library that has
// nothing on the subject.
var ErrNoQuery = errors.New("retrieve: no query provided")

// Corpus is the store surface recall needs, declared by the consumer.
type Corpus interface {
	// SearchSegments returns the closest segments in one notebook to vector, best
	// first. model is the identity of the space to search — only vectors written by
	// that model are comparable, so the store filters the rest out.
	SearchSegments(ctx context.Context, notebookID string, vector []float32, model string, limit int) ([]domain.Hit, error)

	// SegmentsAt returns the chunks at these positions in this notebook, reading
	// order, scoring none of them: it is how a recalled chunk's neighbours are fetched,
	// and a neighbour is wanted because of where it sits, not because of what it is
	// similar to.
	SegmentsAt(ctx context.Context, notebookID string, refs []domain.SegmentRef) ([]domain.Hit, error)
}

// Embedder vectors the query. Only the query side of the pair is embedded
// here; the document side was embedded at ingest.
type Embedder interface {
	EmbedQuery(ctx context.Context, prefix, text string) ([]float32, error)
	Identity() string
}

// Assets reads the derived files a segment points at, so a page raster can be
// shown as pixels rather than described as text.
type Assets interface {
	Read(asset domain.Asset) ([]byte, error)
}

// FileAssets reads assets from the paths the store holds. Those paths are written
// by our own sink — a directory under the data dir, names we generate, no ".." and
// never a path that crosses the API — so reading them back is a lookup, not a
// parser. The size guard is the one index already applies to the same bytes.
type FileAssets struct{}

func (FileAssets) Read(asset domain.Asset) ([]byte, error) {
	if asset.Path == "" {
		return nil, fmt.Errorf("retrieve: asset %s has no path", asset.ID)
	}
	raw, err := os.ReadFile(asset.Path)
	if err != nil {
		return nil, fmt.Errorf("retrieve: read asset %s: %w", asset.ID, err)
	}
	if len(raw) > index.MaxAssetBytes {
		return nil, fmt.Errorf("retrieve: asset %s is %d bytes, over the %d byte inline limit",
			asset.ID, len(raw), index.MaxAssetBytes)
	}
	return raw, nil
}

// Retriever is a wired-up set of those three things. It is stateless: the per-turn
// state lives in the Registry the caller passes to Search.
type Retriever struct {
	corpus Corpus
	embed  Embedder
	assets Assets // may be nil, which means media is described rather than shown
	caps   *llm.Caps
}

// New wires a retriever. Two of the four arguments may be nil, and each nil means
// something different:
//
//   - assets nil: the derived files cannot be read here, so a media chunk is
//     labelled and described instead of shown.
//   - caps nil: nobody asked the serving model what it takes, so media is sent and a
//     server that cannot take it answers with its own error. See llm.Caps.
func New(corpus Corpus, embed Embedder, assets Assets, caps *llm.Caps) *Retriever {
	return &Retriever{corpus: corpus, embed: embed, assets: assets, caps: caps}
}

// Options is one search's depth, passed per call rather than read from a snapshot:
// a saved setting takes effect on the next job, and a search is a job.
type Options struct {
	// TopK is how many chunks the scan's ranking earns a place for, every kind counted.
	// They are the seeds: Neighbours hangs off them rather than out of this number.
	TopK int

	// Neighbours is how many chunks each seed brings with it on each side — 1 asks for
	// the chunk before and the chunk after, so a seed in the middle of a document
	// arrives as three. It is counted per seed and not per search because a run of
	// adjacent seeds shares its interior: five seeds in one unbroken line is seven
	// chunks, not fifteen.
	//
	// Its zero value turns the whole thing off, so unlike TopK it has no fallback
	// default: a radius wide enough to be worth having is a thing a person asked for, and
	// the setting supplies it. Inventing one here would make Options{} — which every test
	// and any future caller writes — mean something its author did not write.
	Neighbours int
}

// DefaultTopK is the budget when the caller names none, matching the setting's default.
const DefaultTopK = 5

// recallPool is how many candidates the vector scan is asked for, as a multiple of
// the budget. It has to be a multiple rather than the budget itself because dedupe
// runs after the scan: every chunk this turn already showed is thrown out of what a
// later search returns, so a pool the size of the budget would return nearly nothing
// new on the second search and every search after it.
//
// It is derived rather than configured because it is a step nobody can see or want to
// tune — a setting whose effect is invisible is a setting that gets set wrong.
const recallPool = 4

// Evidence is a chunk the model may cite, with the label it must use.
type Evidence struct {
	Index      int // the number in [[Chunk N]]; dense, 1-based, per turn
	Segment    domain.Segment
	SourceName string // the source's display name, for labels and for citations
	Score      float64

	// Neighbour marks a chunk that came along by position — beside a match rather
	// than itself one. Its Score is then the seed's, borrowed because nothing
	// compared it to the query; the flag is what keeps the borrowed number from
	// reading as a measurement. Set by Search, which is the only place that knows
	// which candidates earned their place by ranking.
	Neighbour bool
}

// Search runs recall, hangs each hit's neighbours off it, and returns everything the
// registry gained, in document order — which is also the order their labels ascend.
//
// query is the embedding probe, and it is the whole request rather than a list of
// terms, because it is the only thing the embedding model is given: no history, and
// no rest of the conversation. A subject that lives in that conversation is a subject
// retrieval never receives, so the request travels to the search as a sentence.
//
// An already-registered chunk does not re-enter the returned list: it keeps its
// first id and the model sees it once. That is what keeps a turn that searched four
// times from pasting the same page four times.
func (r *Retriever) Search(
	ctx context.Context,
	reg *Registry,
	notebookID, query string,
	opts Options,
) ([]Evidence, error) {
	if reg == nil {
		return nil, errors.New("retrieve: search without a registry")
	}
	query = strings.TrimSpace(query)
	if query == "" {
		return nil, ErrNoQuery
	}
	if opts.TopK <= 0 {
		opts.TopK = DefaultTopK
	}

	vector, err := r.embed.EmbedQuery(ctx, index.QuerySearch, query)
	if err != nil {
		return nil, err
	}

	hits, err := r.corpus.SearchSegments(ctx, notebookID, vector, r.embed.Identity(), opts.TopK*recallPool)
	if err != nil {
		return nil, err
	}
	if len(hits) == 0 {
		return nil, nil
	}

	// Truncation happens before registration, so the registry holds exactly the
	// chunks a model was shown. A label for a passage nobody read would be a
	// citation the answer could make and no one could check.
	// The budget is applied to the deduped set, so it is a count of what the model is
	// actually shown — one number for text and media together, not one per kind.
	cands := dedupe(hits, reg)
	if len(cands) > opts.TopK {
		cands = cands[:opts.TopK]
	}

	// Neighbours join after the cut, never before it. Hanging them off the seeds is
	// what makes the two numbers mean separate things: TopK is the budget for what the
	// ranking earned, Neighbours is context paid for by position. Cut afterwards and a
	// wide radius would simply be a way of asking for fewer real hits.
	//
	// Which candidates earned their place by ranking is recorded before around runs:
	// afterwards the two are one list in document order, and the record a reader is
	// shown says which hits the search matched and which came along by position.
	seeds := make(map[string]bool, len(cands))
	for _, s := range cands {
		seeds[key(s)] = true
	}
	cands, err = r.around(ctx, notebookID, reg, cands, opts.Neighbours)
	if err != nil {
		return nil, err
	}

	// Registered in document order, so the numbers the model is shown ascend in the
	// order it reads. A search's labels therefore say where a chunk sits next to its
	// neighbours rather than how well it matched — see register.
	ordered := orderHits(cands)
	evidence := r.register(reg, ordered)
	// register hands back one evidence per hit in the order they went in, so the
	// flag lands on the row it belongs to without a second lookup.
	for i, h := range ordered {
		if !seeds[key(h)] {
			evidence[i].Neighbour = true
		}
	}
	return evidence, nil
}

// around fetches and filters every seed's neighbours.
//
// A neighbour's score is its seed's, because it has no score of its own: nothing about
// it was compared to the query, and a zero would rank it below every real hit wherever
// the two were listed together. Where two seeds reach the same neighbour — the chunk
// between two adjacent seeds — the better seed's score is the one it inherits.
//
// What comes back is filtered by the same rule dedupe applies to the scan: a chunk this
// turn already showed is not shown twice, and the neighbour that turns out to be another
// seed of this same search is not pasted twice either. Both fall out of key(), so they
// are decided on the chunk's own content and not on the position that happened to fetch
// it — which matters, because two positions in one document can name the same text.
func (r *Retriever) around(
	ctx context.Context,
	notebookID string,
	reg *Registry,
	seeds []domain.Hit,
	radius int,
) ([]domain.Hit, error) {
	refs, want := neighbourRefs(seeds, radius)
	if len(refs) == 0 {
		return seeds, nil
	}

	found, err := r.corpus.SegmentsAt(ctx, notebookID, refs)
	if err != nil {
		return nil, err
	}

	seen := make(map[string]bool, len(seeds))
	for _, s := range seeds {
		seen[key(s)] = true
	}
	out := slices.Clone(seeds)
	for _, h := range found {
		if reg.Holds(h) || seen[key(h)] {
			continue
		}
		h.Score = want[position{DocID: h.Segment.DocID, Ordinal: h.Segment.Ordinal}]
		seen[key(h)] = true
		out = append(out, h)
	}
	return out, nil
}

// neighbourRefs is every position within radius of a seed that is not itself a seed:
// one ask for the store, and the score each fetched chunk should inherit.
//
// Every position a seed occupies is marked before anything is asked for, so a seed is
// never fetched as a neighbour — including as the neighbour of the seed next to it.
// That is what makes a run of adjacent seeds cost one interior chunk rather than one
// per seed reaching it.
func neighbourRefs(seeds []domain.Hit, radius int) ([]domain.SegmentRef, map[position]float64) {
	if radius <= 0 || len(seeds) == 0 {
		return nil, nil
	}

	taken := make(map[position]bool, len(seeds))
	for _, s := range seeds {
		taken[position{DocID: s.Segment.DocID, Ordinal: s.Segment.Ordinal}] = true
	}

	want := make(map[position]float64, len(seeds)*2*radius)
	refs := make([]domain.SegmentRef, 0, len(seeds)*2*radius)
	for _, s := range seeds {
		// Ordinal+d < 0 is a seed at the top of its document: there is no chunk before
		// the first one, and the answer is the shorter run, not a padded request.
		for d := -radius; d <= radius; d++ {
			if d == 0 || s.Segment.Ordinal+d < 0 {
				continue
			}
			p := position{DocID: s.Segment.DocID, Ordinal: s.Segment.Ordinal + d}
			if taken[p] {
				continue
			}
			if best, asked := want[p]; !asked {
				refs = append(refs, p)
				want[p] = s.Score
			} else if s.Score > best {
				want[p] = s.Score
			}
		}
	}
	return refs, want
}

// position is a SegmentRef under a name short enough to read in a loop that builds
// them. It is the same type, not a copy of it: a position asked for and a position
// fetched have to be the same thing for the scoring map to line up.
type position = domain.SegmentRef

// orderHits is Order's comparator on the unlabelled side of registration. The two are
// separate because a label is what Order sorts, and a candidate has not been given one
// yet.
func orderHits(hits []domain.Hit) []domain.Hit {
	slices.SortStableFunc(hits, func(a, b domain.Hit) int {
		if a.Segment.DocID != b.Segment.DocID {
			return strings.Compare(a.Segment.DocID, b.Segment.DocID)
		}
		return a.Segment.Ordinal - b.Segment.Ordinal
	})
	return hits
}

// dedupe drops every candidate the registry already has a label for — whether this
// search produced it twice or an earlier one did.
//
// That is a deliberate difference from the reference, which re-pastes a known chunk
// into the tool result with its original id. Here the transcript is append-only, so
// re-pasting costs the same tokens in every later iteration of the turn, and the
// signal it carries — "your refined query found the same page" — is worth less than
// the context it burns.
func dedupe(hits []domain.Hit, reg *Registry) []domain.Hit {
	seen := make(map[string]bool, len(hits))
	out := make([]domain.Hit, 0, len(hits))
	for _, h := range hits {
		if reg.Holds(h) || seen[key(h)] {
			continue
		}
		seen[key(h)] = true
		out = append(out, h)
	}
	return out
}

// register gives each candidate its id and returns the new evidence.
//
// Registration order is document order, so the numbers ascend in the order the model
// reads them: [[Chunk 4]] sits between [[Chunk 3]] and [[Chunk 5]] in the file, not
// merely above it in the prompt. That is a deliberate trade — a number no longer says
// how well a chunk matched, and a search's best hit is not reliably its lowest number.
// What buys back is the property neighbours made necessary: with a run of adjacent
// chunks on screen, a numbering that jumped around inside the run would leave the model
// unable to tell which chunks are continuous.
//
// A chunk that arrives a second time keeps the id it was first given, so the numbering
// is per turn rather than per search: what a later search adds continues upward.
func (r *Retriever) register(reg *Registry, hits []domain.Hit) []Evidence {
	out := make([]Evidence, 0, len(hits))
	for _, h := range hits {
		out = append(out, reg.Register(h))
	}
	return out
}

// Order puts evidence in reading order: document, then position in it.
//
// A search registers in this order already, so what it returns is ordered twice over:
// by id, and by the document. This is the ordering the *answer* needs, because the
// synthesiser is handed only the chunks the researcher cited — scattered across however
// many searches found them, in whatever order the model listed the indices — and pastes
// them as one block.
func Order(evidence []Evidence) []Evidence {
	slices.SortStableFunc(evidence, func(a, b Evidence) int {
		if a.Segment.DocID != b.Segment.DocID {
			return strings.Compare(a.Segment.DocID, b.Segment.DocID)
		}
		return a.Segment.Ordinal - b.Segment.Ordinal
	})
	return evidence
}

// ChunkSeparator sits between two chunks of one rendered set, so a search result
// reads as separate passages rather than one run-on page. It is exported because the
// research tools append their own note after a rendered set and the note wants the
// same gap the chunks have from each other.
const ChunkSeparator = "\n\n"

// clipBudget bounds how much media of each kind one model call is given, counted in clips.
//
// A clip of a recording costs 25.4 prompt tokens a second, and the server spends about 0.14 s
// decoding each 15-second one, so ten clips is four thousand tokens of audio and a second and a
// half spent before the model has read a word — which a notebook of recordings reaches easily,
// since a seed brings its neighbours as surely as it brings itself. What gets dropped is the
// tail of what was recalled, so it is the least likely to have been quoted anyway. Its label
// stays in the prompt: the model learns the recording goes on, rather than concluding the clip
// it was shown is all there is.
//
// A clip of a video is a different size of thing, and the number for it is smaller rather than
// larger: 107 tokens a frame at one frame a second, so three windows of 15 seconds is about
// 4,900 tokens and 45 frames in one call. Measured on the shipped chat model, that is already
// where content starts getting lost — two clips of a sentence in the pictures returned only
// what the first clip quoted, and three is past where the model enumerates what it was given at
// all. So video gets one, which is the smallest number the measurements support rather than one
// anybody would choose: a question about a video is a question about one moment of it.
//
// A kind missing from this map is uncapped, which is what an image is: the answer to a question
// about a page is not the second page.
var clipBudget = map[llm.MediaKind]int{
	llm.MediaAudio: 3,
	llm.MediaVideo: 1,
}

// shownVerb is the verb a clipped kind is refused with, in the sentence the model reads. A
// recording is played and a moving picture is shown, and the sentence is the only thing telling
// the model what it did not get.
func shownVerb(kind llm.MediaKind) string {
	if kind == llm.MediaAudio {
		return "played"
	}
	return "shown"
}

// Render turns evidence into the content a model is shown. Both consumers are built
// here — the research turn's tool result and the answer's knowledge block — and that
// is the point: the model deciding what to cite sees what the model writing the
// answer will see, pixels included.
//
// A text chunk becomes "[[Chunk N]]" over its text. A media chunk becomes a label
// naming the page and the source, then the file itself, because the model can read a
// raster and a description of one is not the same thing.
//
// Two properties are this function's to keep, which is why the callers do not do
// either for themselves:
//
//   - Order. The parts come back in evidence order and must stay there: the server
//     pairs each media file with the marker it leaves in the rendered prompt by
//     position (see llm.MediaPart), so reordering would attach one page's pixels to
//     another page's label.
//   - Separation. Chunks are divided here rather than by the caller, because a raster
//     is two parts — its label, then its pixels — and a divider added between them
//     would leave a page's label detached from its image.
//
// Evidence holding media the serving model was never started to take is an error
// rather than a silently smaller prompt: see canShow.
func (r *Retriever) Render(evidence []Evidence) ([]llm.ContentPart, error) {
	if len(evidence) == 0 {
		return nil, nil
	}
	if err := r.canShow(evidence); err != nil {
		return nil, err
	}

	parts := make([]llm.ContentPart, 0, 2*len(evidence))
	// Counted per kind, because the budgets are per kind and a prompt holding three
	// recordings has not shown the model a single picture.
	shown := map[llm.MediaKind]int{}
	for i, e := range evidence {
		if i > 0 {
			parts = append(parts, llm.TextPart(ChunkSeparator))
		}
		switch {
		case e.Segment.Kind == domain.KindText || e.Segment.Asset == nil:
			parts = append(parts, llm.TextPart(label(e)+"\n"+e.Segment.Text))
		default:
			made, given, err := r.mediaPart(e, shown)
			if err != nil {
				return nil, err
			}
			if given {
				if kind, _, ok := index.MediaForm(e.Segment.Kind); ok {
					shown[kind]++
				}
			}
			parts = append(parts, made...)
		}
	}
	return parts, nil
}

// canShow refuses an evidence set holding media the serving model cannot be given.
//
// Stopping here rather than sending it is the whole reason: a model started without
// the projector for a modality throws on the request, and the account of that failure
// is a sentence from C++ about somebody's mmproj — arriving where a person expected an
// answer. This says which model, which modality, and how many pieces of evidence it
// cost.
//
// The count is over the whole set because Render is handed the whole set: one refusal
// per turn, naming every page the model would have missed. A nil Caps is allowed
// through on purpose — not asking is not the same as knowing the answer is no.
func (r *Retriever) canShow(evidence []Evidence) error {
	if r.assets == nil {
		return nil // nothing here would have carried pixels anyway
	}
	for _, e := range evidence {
		kind, _, ok := index.MediaForm(e.Segment.Kind)
		if !ok || r.caps.Allows(kind) {
			continue
		}
		n := 0
		for _, o := range evidence {
			if k, _, ok := index.MediaForm(o.Segment.Kind); ok && k == kind && o.Segment.Asset != nil {
				n++
			}
		}
		return &llm.MediaUnsupported{Kind: kind, Model: r.caps.Model, Count: n}
	}
	return nil
}

// mediaPart is one evidence row's media, or the sentence explaining why the model is not
// getting it.
//
// It takes how many clips of each kind have already gone out, and answers whether this one did,
// because the clip budget is a property of the rendered set and this is the only place that
// knows which set a row is being rendered into.
func (r *Retriever) mediaPart(e Evidence, shown map[llm.MediaKind]int) (parts []llm.ContentPart, given bool, err error) {
	if r.assets == nil {
		return []llm.ContentPart{llm.TextPart(label(e) +
			"\n(" + string(e.Segment.Kind) + " itself is not available to this model)")}, false, nil
	}
	kind, mimeDefault, ok := index.MediaForm(e.Segment.Kind)
	if !ok {
		return nil, false, fmt.Errorf("retrieve: no wire shape for segment kind %q", e.Segment.Kind)
	}
	if limit, capped := clipBudget[kind]; capped && shown[kind] >= limit {
		return []llm.ContentPart{llm.TextPart(label(e) + fmt.Sprintf(
			"\n(%s is not %s to you this turn; this prompt already holds %d of them)",
			string(e.Segment.Kind), shownVerb(kind), limit))}, false, nil
	}

	raw, err := r.assets.Read(*e.Segment.Asset)
	if err != nil {
		return nil, false, err
	}
	mime := e.Segment.Asset.MIME
	if mime == "" {
		mime = mimeDefault
	}
	media, err := llm.MediaPart(kind, mime, base64.StdEncoding.EncodeToString(raw))
	if err != nil {
		return nil, false, err
	}
	return []llm.ContentPart{llm.TextPart(label(e) + "\n"), media}, true, nil
}

// label is the citation handle plus, for media, what it is: a bare [[Chunk N]] over an
// image gives the model nothing to reason about when it decides whether this evidence
// answers the question — the pixels are the content, and the only thing a label can
// point at is where they came from.
//
// A clip's label carries its window — in a recording, or in a video, which is the same kind of
// moment — for the same reason, and a second one: a clip has no words, so the span is the only
// thing about it that can match the question. It also has to sit in the text directly above its
// own media part, because position is the only pairing the server keeps between a name and a
// payload — measured with four clips and four names in one text blob, which mis-assigned one of
// them. Video makes that pairing weaker rather than stronger: a clip of sound is one continuous
// thing, while a clip of pictures is a dozen images with the server's own timestamps woven
// between them, and those timestamps were read back as clip boundaries. The label still goes
// directly above the part it names, which is the only place it can.
func label(e Evidence) string {
	if e.Segment.Kind == domain.KindText {
		return fmt.Sprintf("[[Chunk %d]]", e.Index)
	}
	page := ""
	if e.Segment.Span.Page > 0 {
		page = fmt.Sprintf(" page %d", e.Segment.Span.Page)
	}
	span := ""
	if e.Segment.Kind == domain.KindAudio || e.Segment.Kind == domain.KindVideo {
		span = " " + clock(e.Segment.Span.T0) + "–" + clock(e.Segment.Span.T1)
	}
	return fmt.Sprintf("[[Chunk %d]] %s%s — %s%s", e.Index, e.SourceName, page, e.Segment.Kind, span)
}

// clock writes seconds as m:ss, or h:mm:ss once there is an hour to name. It is the shape
// the UI uses for the same number, so the citation and the player agree.
func clock(seconds float64) string {
	total := int64(seconds + 0.5)
	h, m, s := total/3600, total/60%60, total%60
	if h > 0 {
		return fmt.Sprintf("%d:%02d:%02d", h, m, s)
	}
	return fmt.Sprintf("%d:%02d", m, s)
}
