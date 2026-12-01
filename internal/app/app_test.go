package app

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"libris/internal/config"
	"libris/internal/domain"
	"libris/internal/ingest"
	"libris/internal/store/sqlite"
)

// fakeProcessor stands in for the real pipeline: the file-processing behaviour
// is tested in ingest, what is tested here is what the service does with the
// answer.
type fakeProcessor struct {
	mu    sync.Mutex
	calls int
	path  string

	res *ingest.Result
	err error
}

func (f *fakeProcessor) Process(_ context.Context, path string) (*ingest.Result, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.calls++
	f.path = path
	if f.err != nil {
		return nil, f.err
	}
	if f.res != nil {
		return f.res, nil
	}
	// A real doc id is derived from the source, so two sources never collide on
	// a segment id. The stored original is named <sha>.<ext>, which is that.
	doc := strings.TrimSuffix(filepath.Base(path), filepath.Ext(path))
	return &ingest.Result{Segments: []domain.Segment{textSegment(doc, 0, "hello")}}, nil
}

func (f *fakeProcessor) called() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.calls
}

func textSegment(docID string, ordinal int, text string) domain.Segment {
	return domain.Segment{
		ID:      docID + ":" + pad(ordinal),
		DocID:   docID,
		Kind:    domain.KindText,
		Ordinal: ordinal,
		Text:    text,
	}
}

func pad(n int) string {
	s := []byte{'0', '0', '0', byte('0' + n%10)}
	return string(s)
}

func imageSegment(docID string, ordinal int, assetDir string) domain.Segment {
	return domain.Segment{
		ID:      docID + ":" + pad(ordinal),
		DocID:   docID,
		Kind:    domain.KindImage,
		Ordinal: ordinal,
		Asset: &domain.Asset{
			ID:    docID + "/page-1.png",
			Path:  filepath.Join(assetDir, "page-1.png"),
			MIME:  "image/png",
			Bytes: 4,
		},
	}
}

// fakeEmbedder stands in for internal/index. The wire behaviour is tested there;
// what is tested here is the promise ingest makes with it: a source does not
// become ready until every one of its segments has a vector.
type fakeEmbedder struct {
	mu       sync.Mutex
	calls    int
	embedded int
	segments []domain.Segment
	titles   []string // what the source was called, in embedding order
	once     sync.Once

	// entered is closed the first time Embed is reached, and block — when set — is
	// waited on there. A test that stops a run mid-embedding needs both: to know the
	// run is really inside the call, and to keep it there until the stop lands.
	entered chan struct{}
	block   chan struct{}

	dim int
	err error
}

// hold stands inside the embedding call until the test lets the run go, and reports the
// context's error when the run is cancelled while standing there — which is what a real
// embedder does with a request whose caller has gone away.
func (f *fakeEmbedder) hold(ctx context.Context) error {
	if f.entered != nil {
		f.once.Do(func() { close(f.entered) })
	}
	if f.block == nil {
		return nil
	}
	select {
	case <-f.block:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

// ids are the segments the fake has been asked to embed, in the order it was asked.
func (f *fakeEmbedder) ids() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	out := make([]string, 0, len(f.segments))
	for _, s := range f.segments {
		out = append(out, s.ID)
	}
	return out
}

// title is the document name the most recent batch was embedded under.
func (f *fakeEmbedder) title() string {
	f.mu.Lock()
	defer f.mu.Unlock()
	if len(f.titles) == 0 {
		return ""
	}
	return f.titles[len(f.titles)-1]
}

func (f *fakeEmbedder) Embed(ctx context.Context, title string, segs []domain.Segment, onBatch func([]domain.Embedding) error) ([]domain.Embedding, error) {
	if err := f.hold(ctx); err != nil {
		return nil, err
	}
	out, err := f.record(title, segs)
	if err != nil {
		return nil, err
	}
	if onBatch != nil && len(out) > 0 {
		// Handed over in two pieces when there are two or more, so a caller that counts
		// progress is tested against what a real embedder hands it rather than one lump.
		half := max(1, len(out)/2)
		if err := onBatch(out[:half]); err != nil {
			return nil, err
		}
		if half < len(out) {
			if err := onBatch(out[half:]); err != nil {
				return nil, err
			}
		}
	}
	return out, nil
}

// record is what the fake remembers about a call, and the vectors it owes for it.
func (f *fakeEmbedder) record(title string, segs []domain.Segment) ([]domain.Embedding, error) {
	f.mu.Lock()
	defer f.mu.Unlock()

	f.calls++
	f.titles = append(f.titles, title)
	f.embedded += len(segs)
	f.segments = append(f.segments, segs...)
	if f.err != nil {
		return nil, f.err
	}

	dim := f.dim
	if dim == 0 {
		dim = 3
	}
	out := make([]domain.Embedding, 0, len(segs))
	for _, s := range segs {
		out = append(out, domain.Embedding{
			SegmentID: s.ID, Model: "fake-embed", Dim: dim, Vector: make([]float32, dim),
		})
	}
	return out, nil
}

func (f *fakeEmbedder) stats() (calls, embedded int) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.calls, f.embedded
}

// setDim changes the vector length the fake server hands back, which is how a
// changed embedding model, --pooling or prompt scheme shows up in a test.
func (f *fakeEmbedder) setDim(dim int) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.dim = dim
}

// readCount is how many times the file was opened. Tests use it to prove that a
// re-embed touches vectors only.
func (f *fakeProcessor) readCount() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.calls
}

// failWith turns the fake server off or on mid-test. Written as a method because
// Embed reads the field under the same lock: assigning to f.err from the test
// goroutine would be a data race that -race only sometimes catches.
func (f *fakeEmbedder) failWith(err error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.err = err
}

// testService wires a real sqlite store to a fake pipeline. The store is real
// because the interesting failures are in how ingest's output lands in the
// schema — foreign keys, idempotency, the ready gate.
func testService(t *testing.T, proc Ingestor) (*Service, *sqlite.DB, string) {
	t.Helper()
	return testServiceWith(t, proc, &fakeEmbedder{})
}

func testServiceWith(t *testing.T, proc Ingestor, emb Embedder) (*Service, *sqlite.DB, string) {
	t.Helper()
	return testServiceWired(t, proc, func(config.Config) (Embedder, error) { return emb, nil })
}

// testServiceWired is the full knob: tests that care about how the embedder is
// built — a factory that itself fails, or one that sees the live settings — pass
// their own EmbedderFor.
func testServiceWired(t *testing.T, proc Ingestor, factory EmbedderFor) (*Service, *sqlite.DB, string) {
	t.Helper()
	return wiredService(t, proc, factory, nil, nil)
}

// wiredService is testServiceWired with the two memory knobs: what the app is told to do when the
// uploads stop, and what it asks before a job starts. Only those tests want them, and every other
// test should keep getting nil — a test service with a hook in it would be a test service doing
// something its author did not ask for.
func wiredService(t *testing.T, proc Ingestor, factory EmbedderFor, release, room func(context.Context) error) (*Service, *sqlite.DB, string) {
	t.Helper()

	dir := t.TempDir()
	db, err := sqlite.Open(filepath.Join(dir, "libris.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })

	cfg := config.Default()
	svc, err := New(Options{
		Store:    db,
		Settings: constSettings(cfg),
		Processor: func(config.Config, ingest.Sink) (Ingestor, error) {
			return proc, nil
		},
		Embedder: factory,
		// The app hands a context in, so the hook is checked at compile time against the
		// signature the worker calls. A test's hook that ignored it would pass.
		ReleaseEmbedder: release,
		RoomForIngest:   room,
		Originals:       filepath.Join(dir, "originals"),
		Assets:          filepath.Join(dir, "assets"),
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := svc.Start(context.Background()); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(svc.Close)
	return svc, db, dir
}

// segmentCount and storedVectors read the schema directly, so a test cannot be
// satisfied by the same bookkeeping it is checking.
func segmentCount(t *testing.T, db *sqlite.DB, sourceID string) int {
	t.Helper()
	segs, err := db.ListSegments(context.Background(), sourceID)
	if err != nil {
		t.Fatal(err)
	}
	return len(segs)
}

func storedVectors(t *testing.T, db *sqlite.DB, sourceID string) int {
	t.Helper()
	var n int
	if err := db.Raw().QueryRowContext(context.Background(),
		`SELECT COUNT(*) FROM segments WHERE source_id = ? AND embedding IS NOT NULL`, sourceID).
		Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n
}

type constSettings config.Config

func (c constSettings) Get() config.Config { return config.Config(c) }

// waitUntil polls a condition without sleeping for synchronisation: it fails
// the test when the condition never holds.
func waitUntil(t *testing.T, what string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		if cond() {
			return
		}
		time.Sleep(2 * time.Millisecond)
	}
	t.Fatalf("timed out waiting for %s", what)
}

func sourceStatus(t *testing.T, db *sqlite.DB, id string) domain.Source {
	t.Helper()
	got, err := db.GetSource(context.Background(), id)
	if err != nil {
		t.Fatal(err)
	}
	return got
}

// ── stopping a run ────────────────────────────────────────────

// A source stopped mid-embedding is left where it stood: the chunks extraction had
// written stay, nothing is written after the cancellation, and the row reads stopped.
// Not failed — nothing broke — and not left processing for a restart to sweep as
// though the machine had died.
func TestStopSourceLeavesTheRunWhereItStopped(t *testing.T) {
	emb := &fakeEmbedder{dim: 8, entered: make(chan struct{}), block: make(chan struct{})}
	svc, db, _ := testServiceWith(t, &fakeProcessor{res: &ingest.Result{Segments: []domain.Segment{
		textSegment("doc1", 0, "first"),
		textSegment("doc1", 1, "second"),
	}}}, emb)

	nb, _ := svc.CreateNotebook(context.Background(), "stop")
	src, err := svc.AddUpload(context.Background(), nb.ID, strings.NewReader("x"), "p.pdf")
	if err != nil {
		t.Fatal(err)
	}

	<-emb.entered // the run is inside the embedding call, held there by the test
	if _, err := svc.StopSource(context.Background(), src.ID); err != nil {
		t.Fatal(err)
	}
	// emb.block is never closed on purpose: the run must end on the cancellation, not
	// on being let go.

	waitUntil(t, "the stopped row", func() bool {
		return sourceStatus(t, db, src.ID).Status == domain.StatusStopped
	})
	got := sourceStatus(t, db, src.ID)
	if got.SegmentCount != 0 && got.EmbeddedCount > got.SegmentCount {
		t.Errorf("embedded_count %d exceeds segment_count %d", got.EmbeddedCount, got.SegmentCount)
	}
	if n := segmentCount(t, db, src.ID); n != 2 {
		t.Errorf("%d chunks stored, want the two extraction had already written", n)
	}
	if n := storedVectors(t, db, src.ID); n != 0 {
		t.Errorf("%d vectors stored, want none: the run died inside the first batch", n)
	}
	if got.EmbeddedCount != 0 {
		t.Errorf("embedded_count = %d, want 0", got.EmbeddedCount)
	}
}

// Stopping asks, and a source that is not being built has no run to cancel. The answer
// is a refusal, and the finished file is untouched by it.
func TestStopRefusesASourceThatIsNotBuilding(t *testing.T) {
	svc, db, _ := testServiceWith(t, &fakeProcessor{res: &ingest.Result{Segments: []domain.Segment{
		textSegment("doc1", 0, "one"),
	}}}, &fakeEmbedder{dim: 8})

	nb, _ := svc.CreateNotebook(context.Background(), "not running")
	src, err := svc.AddUpload(context.Background(), nb.ID, strings.NewReader("x"), "p.pdf")
	if err != nil {
		t.Fatal(err)
	}
	waitUntil(t, "the source to become ready", func() bool {
		return sourceStatus(t, db, src.ID).Status == domain.StatusReady
	})

	if _, err := svc.StopSource(context.Background(), src.ID); !errors.Is(err, ErrInvalid) {
		t.Errorf("StopSource error = %v, want ErrInvalid", err)
	}
	if got := sourceStatus(t, db, src.ID); got.Status != domain.StatusReady {
		t.Errorf("status = %s, want the finished source left as it was", got.Status)
	}
}

// A stop and then a resume, end to end: the resume embeds the chunks the cancelled run
// never got vectors for, does not extract the file again, and closes the row as ready.
func TestResumeAfterAStopFinishesTheEmbedding(t *testing.T) {
	emb := &fakeEmbedder{dim: 8, entered: make(chan struct{}), block: make(chan struct{})}
	proc := &fakeProcessor{res: &ingest.Result{Segments: []domain.Segment{
		textSegment("doc1", 0, "first"),
		textSegment("doc1", 1, "second"),
	}}}
	svc, db, _ := testServiceWith(t, proc, emb)

	nb, _ := svc.CreateNotebook(context.Background(), "resume")
	src, err := svc.AddUpload(context.Background(), nb.ID, strings.NewReader("x"), "p.pdf")
	if err != nil {
		t.Fatal(err)
	}
	<-emb.entered
	if _, err := svc.StopSource(context.Background(), src.ID); err != nil {
		t.Fatal(err)
	}
	waitUntil(t, "the stopped row", func() bool {
		return sourceStatus(t, db, src.ID).Status == domain.StatusStopped
	})
	close(emb.block) // let the cancelled request go; the fake outlives the run it blocked

	calls, embedded := emb.stats()
	if embedded != 0 {
		t.Fatalf("%d segments embedded before the stop, want the run caught red-handed", embedded)
	}

	if _, err := svc.ResumeSource(context.Background(), src.ID); err != nil {
		t.Fatal(err)
	}
	waitUntil(t, "the resumed source to become ready", func() bool {
		return sourceStatus(t, db, src.ID).Status == domain.StatusReady
	})

	// One embedder call in total, and it is the resume's: the first run was stopped
	// before it recorded anything.
	if got, n := emb.stats(); got != calls+1 || n != embedded+2 {
		t.Errorf("embedder saw %d calls / %d segments after resume, want one call for the two left over", got, n)
	}
	// The file was not taken apart again. Extraction is the stage with nothing to
	// continue from, and a resume that has chunks in the store must not redo it.
	if proc.called() != 1 {
		t.Errorf("pipeline ran %d times, want once", proc.calls)
	}
	if n := segmentCount(t, db, src.ID); n != 2 {
		t.Errorf("%d chunks stored, want the two from the first run", n)
	}
	if n := storedVectors(t, db, src.ID); n != 2 {
		t.Errorf("%d vectors stored, want both chunks vectorised at last", n)
	}
}

// The resume reads the store, not a note the stopped run left behind: half a file's
// vectors were written before the stop, and only the other half is asked for now.
func TestResumeEmbedsOnlyWhatHasNoVector(t *testing.T) {
	emb := &fakeEmbedder{dim: 8, entered: make(chan struct{}), block: make(chan struct{})}
	svc, db, _ := testServiceWith(t, &fakeProcessor{res: &ingest.Result{Segments: []domain.Segment{
		textSegment("doc1", 0, "first"),
		textSegment("doc1", 1, "second"),
		textSegment("doc1", 2, "third"),
	}}}, emb)

	nb, _ := svc.CreateNotebook(context.Background(), "half done")
	src, err := svc.AddUpload(context.Background(), nb.ID, strings.NewReader("x"), "p.pdf")
	if err != nil {
		t.Fatal(err)
	}
	<-emb.entered
	if _, err := svc.StopSource(context.Background(), src.ID); err != nil {
		t.Fatal(err)
	}
	waitUntil(t, "the stopped row", func() bool {
		return sourceStatus(t, db, src.ID).Status == domain.StatusStopped
	})
	close(emb.block)

	// A vector for one of the three, written by hand: this is what a run that got part
	// way through a long pass leaves behind.
	segs, err := db.ListSegments(context.Background(), src.ID)
	if err != nil || len(segs) != 3 {
		t.Fatalf("stored segments = %d, err %v", len(segs), err)
	}
	if err := db.PutEmbeddings(context.Background(), []domain.Embedding{
		{SegmentID: segs[0].ID, Vector: []float32{1, 2, 3, 4}},
	}); err != nil {
		t.Fatal(err)
	}

	if _, err := svc.ResumeSource(context.Background(), src.ID); err != nil {
		t.Fatal(err)
	}
	waitUntil(t, "the resumed source to become ready", func() bool {
		return sourceStatus(t, db, src.ID).Status == domain.StatusReady
	})

	if want := map[string]bool{segs[1].ID: true, segs[2].ID: true}; !sameIDs(emb.ids(), want) {
		t.Errorf("resume embedded %+v, want only the two chunks without a vector", emb.ids())
	}
	if n := storedVectors(t, db, src.ID); n != 3 {
		t.Errorf("%d vectors stored, want all three", n)
	}
}

// A stopped row with nothing in it is a run that died mid-extraction, where there is
// nothing to continue from. The resume says so by doing the whole thing.
func TestResumeWithoutStoredChunksRunsTheWholePipeline(t *testing.T) {
	emb := &fakeEmbedder{dim: 8}
	proc := &fakeProcessor{res: &ingest.Result{Segments: []domain.Segment{
		textSegment("doc1", 0, "first"),
	}}}
	svc, db, _ := testServiceWith(t, proc, emb)

	nb, _ := svc.CreateNotebook(context.Background(), "nothing stored")
	src, err := svc.AddUpload(context.Background(), nb.ID, strings.NewReader("x"), "p.pdf")
	if err != nil {
		t.Fatal(err)
	}
	waitUntil(t, "the source to become ready", func() bool {
		return sourceStatus(t, db, src.ID).Status == domain.StatusReady
	})
	// Back to a stopped row with its chunks deleted, as a run stopped before extraction
	// committed would leave it.
	if err := db.PutSegments(context.Background(), src.ID, nil); err != nil {
		t.Fatal(err)
	}
	if err := db.SetSourceStatus(context.Background(), src.ID, domain.StatusStopped, "stopped", nil); err != nil {
		t.Fatal(err)
	}

	if _, err := svc.ResumeSource(context.Background(), src.ID); err != nil {
		t.Fatal(err)
	}
	waitUntil(t, "the source to become ready again", func() bool {
		return sourceStatus(t, db, src.ID).Status == domain.StatusReady
	})
	if proc.called() != 2 {
		t.Errorf("pipeline ran %d times, want twice: nothing was stored to resume from", proc.calls)
	}
	if n := storedVectors(t, db, src.ID); n != 1 {
		t.Errorf("%d vectors stored, want the chunk rebuilt and vectorised", n)
	}
}

// Only a stopped source has a run to continue.
func TestResumeRefusesASourceThatIsNotStopped(t *testing.T) {
	svc, db, _ := testServiceWith(t, &fakeProcessor{res: &ingest.Result{Segments: []domain.Segment{
		textSegment("doc1", 0, "one"),
	}}}, &fakeEmbedder{dim: 8})

	nb, _ := svc.CreateNotebook(context.Background(), "not stopped")
	src, err := svc.AddUpload(context.Background(), nb.ID, strings.NewReader("x"), "p.pdf")
	if err != nil {
		t.Fatal(err)
	}
	waitUntil(t, "the source to become ready", func() bool {
		return sourceStatus(t, db, src.ID).Status == domain.StatusReady
	})

	if _, err := svc.ResumeSource(context.Background(), src.ID); !errors.Is(err, ErrInvalid) {
		t.Errorf("ResumeSource error = %v, want ErrInvalid", err)
	}
}

// sameIDs compares the ids a test asked for against the ids a fake recorded.
func sameIDs(got []string, want map[string]bool) bool {
	if len(got) != len(want) {
		return false
	}
	for _, id := range got {
		if !want[id] {
			return false
		}
	}
	return true
}

// ── embedding ─────────────────────────────────────────────────

func TestIngestEmbedsEverySegmentBeforeReady(t *testing.T) {
	proc := &fakeProcessor{res: &ingest.Result{Segments: []domain.Segment{
		textSegment("doc1", 0, "first"),
		textSegment("doc1", 1, "second"),
		imageSegment("doc1#pages", 0, t.TempDir()),
	}}}
	emb := &fakeEmbedder{dim: 8}
	svc, db, _ := testServiceWith(t, proc, emb)

	nb, _ := svc.CreateNotebook(context.Background(), "embed")
	src, err := svc.AddUpload(context.Background(), nb.ID, strings.NewReader("x"), "p.pdf")
	if err != nil {
		t.Fatal(err)
	}

	got := sourceStatus(t, db, src.ID)
	waitUntil(t, "the source to become ready", func() bool {
		got = sourceStatus(t, db, src.ID)
		return got.Status == domain.StatusReady
	})

	calls, embedded := emb.stats()
	if calls != 1 {
		t.Errorf("embedder called %d times, want one batch", calls)
	}
	// EmbeddingGemma steers text inputs with the document's name, so what the user
	// called the source has to reach the embedder — not its id, and not the path
	// libris stored it under, which is the one thing the API must never leak.
	if title := emb.title(); title != src.Name {
		t.Errorf("embedded under title %q, want the source name %q", title, src.Name)
	}
	if embedded != 3 {
		t.Errorf("%d segments embedded, want all 3", embedded)
	}

	// What `ready` promises: the vectors are in the database, not merely that ingest
	// finished.
	if n := storedVectors(t, db, src.ID); n != 3 {
		t.Errorf("%d of 3 segments carry a vector while the source says ready", n)
	}
}

func TestEmbeddingFailureLeavesTheSourceFailed(t *testing.T) {
	proc := &fakeProcessor{}
	emb := &fakeEmbedder{err: errors.New("embed server at http://127.0.0.1:8082: connection refused")}
	svc, db, _ := testServiceWith(t, proc, emb)

	nb, _ := svc.CreateNotebook(context.Background(), "offline")
	src, err := svc.AddUpload(context.Background(), nb.ID, strings.NewReader("x"), "p.pdf")
	if err != nil {
		t.Fatal(err)
	}

	var got domain.Source
	waitUntil(t, "the source to be marked failed", func() bool {
		got = sourceStatus(t, db, src.ID)
		return got.Status != domain.StatusProcessing
	})

	if got.Status != domain.StatusFailed {
		t.Fatalf("status = %s, want failed: a source nobody can search is not ready",
			got.Status)
	}
	// The reason has to name the server, because this string is what the user reads.
	if !strings.Contains(got.Detail, "8082") {
		t.Errorf("detail %q should say which server failed", got.Detail)
	}
	// The chunks stay: the source is still readable, and the inspector still works.
	if n := segmentCount(t, db, src.ID); n == 0 {
		t.Error("segments were discarded on an embedding failure")
	}
	if n := storedVectors(t, db, src.ID); n != 0 {
		t.Errorf("%d vectors stored after a failed embed", n)
	}
}

func TestEmbedderConstructionFailureIsRecorded(t *testing.T) {
	// Settings can be edited into something unusable while the process runs; the
	// source must report that rather than sit in processing forever.
	proc := &fakeProcessor{}
	svc, db, _ := testServiceWired(t, proc, func(config.Config) (Embedder, error) {
		return nil, errors.New("embedURL is not a URL")
	})

	nb, _ := svc.CreateNotebook(context.Background(), "bad settings")
	src, err := svc.AddUpload(context.Background(), nb.ID, strings.NewReader("x"), "p.pdf")
	if err != nil {
		t.Fatal(err)
	}

	var got domain.Source
	waitUntil(t, "the source to be marked failed", func() bool {
		got = sourceStatus(t, db, src.ID)
		return got.Status != domain.StatusProcessing
	})
	if got.Status != domain.StatusFailed || !strings.Contains(got.Detail, "embedURL") {
		t.Errorf("status = %s detail = %q", got.Status, got.Detail)
	}
}

func TestReingestRecoversAFailedSource(t *testing.T) {
	emb := &fakeEmbedder{err: errors.New("server down")}
	proc := &fakeProcessor{}
	svc, db, _ := testServiceWith(t, proc, emb)

	nb, _ := svc.CreateNotebook(context.Background(), "retry")
	src, err := svc.AddUpload(context.Background(), nb.ID, strings.NewReader("x"), "p.pdf")
	if err != nil {
		t.Fatal(err)
	}
	waitUntil(t, "the first attempt to fail", func() bool {
		return sourceStatus(t, db, src.ID).Status == domain.StatusFailed
	})

	// Retrying is a user action in the UI, so the returned source is what the row
	// is written from. If it still says "failed": the row looks unchanged, the UI
	// sees nothing in flight and stops polling, and the source only appears stuck
	// until the user reloads. Reading the database is not enough to catch that.
	back, err := svc.ReingestSource(context.Background(), src.ID)
	if err != nil {
		t.Fatal(err)
	}
	if back.Status != domain.StatusProcessing {
		t.Errorf("retry answered %s, want processing: the caller polls on this value", back.Status)
	}
	if back.Detail != "" {
		t.Errorf("retry kept the stale reason %q", back.Detail)
	}
	if got := sourceStatus(t, db, src.ID); got.Status == domain.StatusFailed {
		t.Errorf("a retried source still reports %s: %q", got.Status, got.Detail)
	}

	// Still broken: the second attempt has to fail and be *observed* as failed
	// before the next retry, or the retry would be refused as already processing.
	waitUntil(t, "the retry to fail as well", func() bool {
		calls, _ := emb.stats()
		return calls >= 2 && sourceStatus(t, db, src.ID).Status == domain.StatusFailed
	})

	emb.failWith(nil) // the server is fixed
	if _, err := svc.ReingestSource(context.Background(), src.ID); err != nil {
		t.Fatal(err)
	}
	waitUntil(t, "the source to become ready after the fix", func() bool {
		return sourceStatus(t, db, src.ID).Status == domain.StatusReady
	})
	if n := storedVectors(t, db, src.ID); n == 0 {
		t.Error("ready without a single stored vector")
	}
}

// ── uploads ──────────────────────────────────────────────────────

func TestAddUploadStoresThenProcesses(t *testing.T) {
	proc := &fakeProcessor{}
	svc, db, dir := testService(t, proc)

	nb, err := svc.CreateNotebook(context.Background(), "Quantum")
	if err != nil {
		t.Fatal(err)
	}

	src, err := svc.AddUpload(context.Background(), nb.ID, strings.NewReader("%PDF-1.4\nscan"), "paper.pdf")
	if err != nil {
		t.Fatal(err)
	}
	if src.Kind != domain.SourcePDF {
		t.Errorf("kind = %q, want pdf from the %%PDF magic", src.Kind)
	}
	if src.ID != src.SHA256 || len(src.ID) != 64 {
		t.Errorf("id = %q, want the content hash", src.ID)
	}
	if src.OriginalPath != filepath.Join(dir, "originals", src.ID+".pdf") {
		t.Errorf("original path = %q", src.OriginalPath)
	}

	waitUntil(t, "the source to become ready", func() bool {
		return sourceStatus(t, db, src.ID).Status == domain.StatusReady
	})

	got := sourceStatus(t, db, src.ID)
	if got.SegmentCount != 1 {
		t.Errorf("segment_count = %d, want 1", got.SegmentCount)
	}
	if proc.called() != 1 {
		t.Errorf("processor calls = %d, want 1", proc.called())
	}
	if proc.path != src.OriginalPath {
		t.Errorf("processor read %q, want the stored original", proc.path)
	}

	segments, kinds, err := svc.ListSegmentsPage(context.Background(), src.ID, 0, 10)
	if err != nil {
		t.Fatal(err)
	}
	if len(segments) != 1 || segments[0].Text != "hello" {
		t.Errorf("segments = %+v", segments)
	}
	if kinds[domain.KindText] != 1 {
		t.Errorf("kinds = %v, want the whole source counted regardless of the window", kinds)
	}
}

// The confirmation dialog tells the user what happens to their file, so this is
// that sentence as a test. A notebook is a grouping and a transcript; the document
// is shared and content-addressed, so while another notebook lists it,
// the row, the bytes and every other notebook's membership of them outlive this one.
// The companion tests below are the half where nothing else does.
func TestDeleteNotebookKeepsAFileAnotherNotebookCites(t *testing.T) {
	ctx := context.Background()
	svc, db, _ := testService(t, &fakeProcessor{})

	first, err := svc.CreateNotebook(ctx, "Quantum")
	if err != nil {
		t.Fatal(err)
	}
	second, err := svc.CreateNotebook(ctx, "Reading list")
	if err != nil {
		t.Fatal(err)
	}

	const body = "%PDF-1.4\nscan"
	src, err := svc.AddUpload(ctx, first.ID, strings.NewReader(body), "paper.pdf")
	if err != nil {
		t.Fatal(err)
	}
	waitUntil(t, "the source to become ready", func() bool {
		return sourceStatus(t, db, src.ID).Status == domain.StatusReady
	})
	// The same bytes in another notebook, so the sharing being claimed is real.
	if _, err := svc.AddUpload(ctx, second.ID, strings.NewReader(body), "paper.pdf"); err != nil {
		t.Fatal(err)
	}

	if err := svc.DeleteNotebook(ctx, first.ID); err != nil {
		t.Fatal(err)
	}

	if _, err := os.Stat(src.OriginalPath); err != nil {
		t.Errorf("the original went with the notebook: %v", err)
	}
	if got := sourceStatus(t, db, src.ID); got.Status != domain.StatusReady || got.SegmentCount != 1 {
		t.Errorf("source after the delete = %+v, want the ready row untouched", got)
	}
	rest, err := svc.ListSources(ctx, second.ID)
	if err != nil {
		t.Fatal(err)
	}
	if len(rest) != 1 || rest[0].ID != src.ID {
		t.Errorf("the other notebook's sources = %+v, want the shared source still listed", rest)
	}
	if _, err := svc.GetNotebook(ctx, first.ID); !errors.Is(err, domain.ErrNotFound) {
		t.Errorf("the notebook survived the delete: %v", err)
	}
}

// A source no notebook lists is not pending anything, so its original and its
// derived files go with it. This is the one action in libris that deletes bytes
// the user never asked to delete, so it is asserted on the filesystem rather than
// on a call log: a file left behind is only disk, and a file taken while another
// notebook cites it is a lie.
func TestDeleteNotebookTakesTheLastCopyWithIt(t *testing.T) {
	ctx := context.Background()
	svc, db, dir := testService(t, &fakeProcessor{})

	nb, err := svc.CreateNotebook(ctx, "Quantum")
	if err != nil {
		t.Fatal(err)
	}
	const body = "%PDF-1.4\nscan"
	src, err := svc.AddUpload(ctx, nb.ID, strings.NewReader(body), "paper.pdf")
	if err != nil {
		t.Fatal(err)
	}
	waitUntil(t, "the source to become ready", func() bool {
		return sourceStatus(t, db, src.ID).Status == domain.StatusReady
	})

	// The files a finished PDF really owns: page rasters, named under a directory
	// keyed by the source hash. Plus one the database never heard of — an ingest
	// that died between writing a raster and storing its row leaves exactly that,
	// and only the directory can find it.
	assetDir := filepath.Join(dir, "assets", src.ID, "pages")
	if err := os.MkdirAll(assetDir, 0o755); err != nil {
		t.Fatal(err)
	}
	raster := filepath.Join(assetDir, "page-0001.png")
	if err := os.WriteFile(raster, []byte("png"), 0o644); err != nil {
		t.Fatal(err)
	}
	stray := filepath.Join(assetDir, "page-0002.png")
	if err := os.WriteFile(stray, []byte("png"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := db.PutAssets(ctx, src.ID, []domain.Asset{{
		ID: src.ID + "/pages/page-0001.png", Path: raster, MIME: "image/png", Bytes: 3,
	}}); err != nil {
		t.Fatal(err)
	}
	// A second source, in a notebook that survives, whose files must too. Same
	// notebook would be pointless: its last membership went with this one.
	elsewhere, err := svc.CreateNotebook(ctx, "Elsewhere")
	if err != nil {
		t.Fatal(err)
	}
	other, err := svc.AddUpload(ctx, elsewhere.ID, strings.NewReader("%PDF-1.4\nother"), "other.pdf")
	if err != nil {
		t.Fatal(err)
	}
	waitUntil(t, "the second source to become ready", func() bool {
		return sourceStatus(t, db, other.ID).Status == domain.StatusReady
	})
	otherFile := filepath.Join(dir, "assets", other.ID, "keep.txt")
	if err := os.MkdirAll(filepath.Dir(otherFile), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(otherFile, []byte("keep"), 0o644); err != nil {
		t.Fatal(err)
	}

	if err := svc.DeleteNotebook(ctx, nb.ID); err != nil {
		t.Fatal(err)
	}

	if _, err := os.Stat(src.OriginalPath); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("the original survived the last notebook: %v", err)
	}
	if _, err := os.Stat(assetDir); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("the source's derived files survived: %v", err)
	}
	if _, err := os.Stat(otherFile); err != nil {
		t.Errorf("a file belonging to another source went with it: %v", err)
	}
	// Nothing may be left pointing at files that are gone: the rows go first, so
	// a citation can never resolve to a missing raster. Only the source another
	// notebook still lists is left in the database.
	if n := countRows(t, db, `SELECT COUNT(*) FROM sources`); n != 1 {
		t.Errorf("sources = %d, want only the one Elsewhere still lists", n)
	}
	if id := mustText1(t, db, `SELECT id FROM sources`); id != other.ID {
		t.Errorf("surviving source = %s, want %s", id, other.ID)
	}
}

// The same rule through the other door: removing a source from a notebook is a
// delete when it was the only notebook, and is not when it was one of two.
func TestDetachSourceDeletesOnlyTheLastMembership(t *testing.T) {
	ctx := context.Background()
	svc, db, dir := testService(t, &fakeProcessor{})

	a, err := svc.CreateNotebook(ctx, "A")
	if err != nil {
		t.Fatal(err)
	}
	b, err := svc.CreateNotebook(ctx, "B")
	if err != nil {
		t.Fatal(err)
	}
	const body = "%PDF-1.4\nscan"
	shared, err := svc.AddUpload(ctx, a.ID, strings.NewReader(body), "paper.pdf")
	if err != nil {
		t.Fatal(err)
	}
	solo, err := svc.AddUpload(ctx, a.ID, strings.NewReader("%PDF-1.4\nsolo"), "solo.pdf")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := svc.AddUpload(ctx, b.ID, strings.NewReader(body), "paper.pdf"); err != nil {
		t.Fatal(err)
	}
	waitUntil(t, "both sources to become ready", func() bool {
		return sourceStatus(t, db, shared.ID).Status == domain.StatusReady &&
			sourceStatus(t, db, solo.ID).Status == domain.StatusReady
	})

	if got := mustList(t, svc, a.ID); len(got) != 2 {
		t.Fatalf("A has %d sources, want 2", len(got))
	}
	if err := svc.DetachSource(ctx, a.ID, shared.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(shared.OriginalPath); err != nil {
		t.Errorf("B still lists this file and it is gone: %v", err)
	}

	if err := svc.DetachSource(ctx, a.ID, solo.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(solo.OriginalPath); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("the last notebook let go and the file stayed: %v", err)
	}
	if _, err := db.GetSource(ctx, solo.ID); !errors.Is(err, sqlite.ErrNotFound) {
		t.Errorf("GetSource = %v, want the row collected with its last membership", err)
	}
	// The directory the files lived in is the app's, not the user's, and goes too.
	if _, err := os.Stat(filepath.Join(dir, "assets", solo.ID)); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("the source's asset directory survived: %v", err)
	}
	// B's copy of the shared file, files and all, is untouched by A letting go.
	if err := os.MkdirAll(filepath.Join(dir, "assets", shared.ID), 0o755); err != nil {
		t.Fatal(err)
	}
	kept := filepath.Join(dir, "assets", shared.ID, "page-0001.png")
	if err := os.WriteFile(kept, []byte("png"), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := svc.GetSource(ctx, shared.ID); err != nil {
		t.Fatalf("the shared source went with a detach: %v", err)
	}
	if _, err := os.Stat(kept); err != nil {
		t.Errorf("the shared source's files went with a detach: %v", err)
	}
}

func mustList(t *testing.T, svc *Service, notebookID string) []domain.Source {
	t.Helper()
	list, err := svc.ListSources(context.Background(), notebookID)
	if err != nil {
		t.Fatal(err)
	}
	return list
}

func mustText1(t *testing.T, db *sqlite.DB, q string) string {
	t.Helper()
	var v string
	if err := db.Raw().QueryRow(q).Scan(&v); err != nil {
		t.Fatal(err)
	}
	return v
}

func countRows(t *testing.T, db *sqlite.DB, q string) int {
	t.Helper()
	var n int
	if err := db.Raw().QueryRow(q).Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n
}

func TestAddUploadReusesIdenticalBytes(t *testing.T) {
	proc := &fakeProcessor{}
	svc, db, _ := testService(t, proc)

	first, err := svc.CreateNotebook(context.Background(), "first")
	if err != nil {
		t.Fatal(err)
	}
	second, err := svc.CreateNotebook(context.Background(), "second")
	if err != nil {
		t.Fatal(err)
	}

	body := "%PDF-1.4\nidentical\n"
	a, err := svc.AddUpload(context.Background(), first.ID, strings.NewReader(body), "a.pdf")
	if err != nil {
		t.Fatal(err)
	}
	waitUntil(t, "the first copy to finish", func() bool {
		return sourceStatus(t, db, a.ID).Status == domain.StatusReady
	})

	b, err := svc.AddUpload(context.Background(), second.ID, strings.NewReader(body), "copy-under-another-name.pdf")
	if err != nil {
		t.Fatal(err)
	}
	if b.ID != a.ID {
		t.Fatalf("ids differ: %q vs %q", a.ID, b.ID)
	}

	list, err := svc.ListSources(context.Background(), second.ID)
	if err != nil {
		t.Fatal(err)
	}
	if len(list) != 1 {
		t.Fatalf("second notebook sees %d sources", len(list))
	}
	// Identity wins over filename: the row is shared, so it keeps the name it
	// was first offered under. Naming the same file differently per notebook is
	// a separate decision (an alias on the membership, not on the source).
	if list[0].Name != "a.pdf" {
		t.Errorf("shared source name = %q, want the first name it was offered under", list[0].Name)
	}

	// Ready sources are not re-rasterised.
	if got := proc.called(); got != 1 {
		t.Errorf("processor calls = %d, want the second upload to skip processing", got)
	}

	// Each notebook sees it, one row of segments serves both.
	for _, nb := range []string{first.ID, second.ID} {
		sources, err := svc.ListSources(context.Background(), nb)
		if err != nil {
			t.Fatal(err)
		}
		if len(sources) != 1 {
			t.Errorf("notebook %s has %d sources", nb, len(sources))
		}
	}
}

func TestAddUploadRequeuesAFailedSource(t *testing.T) {
	proc := &fakeProcessor{err: errors.New("pdftoppm went away")}
	svc, db, _ := testService(t, proc)

	nb, _ := svc.CreateNotebook(context.Background(), "retry")
	src, err := svc.AddUpload(context.Background(), nb.ID, strings.NewReader("%PDF-1.4\n"), "x.pdf")
	if err != nil {
		t.Fatal(err)
	}
	waitUntil(t, "the failure to be recorded", func() bool {
		return sourceStatus(t, db, src.ID).Status == domain.StatusFailed
	})
	if got := sourceStatus(t, db, src.ID).Detail; !strings.Contains(got, "pdftoppm") {
		t.Errorf("detail = %q, want the reason the user needs", got)
	}

	// Offering the same file again is the retry.
	proc.mu.Lock()
	proc.err = nil
	proc.mu.Unlock()

	again, err := svc.AddUpload(context.Background(), nb.ID, strings.NewReader("%PDF-1.4\n"), "x.pdf")
	if err != nil {
		t.Fatal(err)
	}
	if again.ID != src.ID {
		t.Fatalf("re-upload changed the id: %q vs %q", again.ID, src.ID)
	}
	waitUntil(t, "the retry to finish", func() bool {
		return sourceStatus(t, db, src.ID).Status == domain.StatusReady
	})
	if proc.called() != 2 {
		t.Errorf("processor calls = %d, want 2", proc.called())
	}
}

// A verdict and its findings travel together and both reach the row: the status says this file
// is not searchable, the findings say whether to blame the file or install something. The
// fixture is the pair the pipeline really produces when poppler is missing.
func TestAddUploadRecordsUnsupportedAndItsFindings(t *testing.T) {
	proc := &fakeProcessor{res: &ingest.Result{
		Unsupported: "no PDF tools on this machine",
		Findings: []domain.Finding{
			domain.ToolMissing("pdftotext"),
			domain.ToolMissing("pdftoppm"),
		},
	}}
	svc, db, _ := testService(t, proc)

	nb, _ := svc.CreateNotebook(context.Background(), "pdfs")
	src, err := svc.AddUpload(context.Background(), nb.ID, strings.NewReader("binary"), "scan.djvu")
	if err != nil {
		t.Fatal(err)
	}
	waitUntil(t, "the unsupported verdict", func() bool {
		return sourceStatus(t, db, src.ID).Status == domain.StatusUnsupported
	})

	got := sourceStatus(t, db, src.ID)
	if !strings.Contains(got.Detail, "no PDF tools") {
		t.Errorf("detail = %q", got.Detail)
	}
	if len(got.Findings) != 2 {
		t.Fatalf("findings = %+v", got.Findings)
	}
	for _, want := range []string{"pdftotext", "pdftoppm"} {
		found := false
		for _, f := range got.Findings {
			if f.Detail == want && f.Code == domain.FindingToolMissing {
				found = true
			}
		}
		if !found {
			t.Errorf("no tool_missing finding for %s: %+v", want, got.Findings)
		}
	}
	if got.SegmentCount != 0 {
		t.Errorf("segment_count = %d, want 0", got.SegmentCount)
	}
}

func TestIngestWritesAssetsBeforeSegments(t *testing.T) {
	// The schema enforces the asset foreign key, so the order is load-bearing:
	// reversed, every source with a page raster would fail to store.
	proc := &fakeProcessor{res: &ingest.Result{Segments: []domain.Segment{
		imageSegment("doc#pages", 0, "/tmp"),
		textSegment("doc", 1, "a page"),
	}}}
	svc, db, _ := testService(t, proc)

	nb, _ := svc.CreateNotebook(context.Background(), "images")
	src, err := svc.AddUpload(context.Background(), nb.ID, strings.NewReader("PNGDATA"), "figure.png")
	if err != nil {
		t.Fatal(err)
	}
	waitUntil(t, "an image source to store", func() bool {
		s := sourceStatus(t, db, src.ID)
		return s.Status == domain.StatusReady || s.Status == domain.StatusFailed
	})

	got := sourceStatus(t, db, src.ID)
	if got.Status != domain.StatusReady {
		t.Fatalf("status = %s detail = %s", got.Status, got.Detail)
	}
	if got.SegmentCount != 2 {
		t.Errorf("segment_count = %d, want 2", got.SegmentCount)
	}

	asset, err := svc.GetAsset(context.Background(), "doc#pages/page-1.png")
	if err != nil {
		t.Fatal(err)
	}
	if asset.MIME != "image/png" {
		t.Errorf("asset mime = %q", asset.MIME)
	}
}

func TestAddUploadRejectsOversizeAndEmpty(t *testing.T) {
	svc, _, _ := testService(t, &fakeProcessor{})
	nb, err := svc.CreateNotebook(context.Background(), "limits")
	if err != nil {
		t.Fatal(err)
	}

	// The cap is a setting, so the test moves the setting rather than the code.
	small := config.Default()
	small.MaxFileMB = 1
	svc.settings = constSettings(small)

	oversize := strings.NewReader(strings.Repeat("y", 2<<20))
	if _, err := svc.AddUpload(context.Background(), nb.ID, oversize, "big.txt"); !errors.Is(err, ErrTooLarge) {
		t.Errorf("oversize error = %v, want ErrTooLarge", err)
	}

	if _, err := svc.AddUpload(context.Background(), nb.ID, strings.NewReader(""), "empty.txt"); !errors.Is(err, ErrInvalid) {
		t.Errorf("empty error = %v, want ErrInvalid", err)
	}
}

func TestAddUploadNeedsAnExistingNotebook(t *testing.T) {
	svc, _, _ := testService(t, &fakeProcessor{})

	_, err := svc.AddUpload(context.Background(), "nope", strings.NewReader("hi"), "a.txt")
	if !errors.Is(err, domain.ErrNotFound) {
		t.Errorf("error = %v, want ErrNotFound", err)
	}
}

func TestNotebookNameIsRequired(t *testing.T) {
	svc, _, _ := testService(t, &fakeProcessor{})

	if _, err := svc.CreateNotebook(context.Background(), "   "); !errors.Is(err, ErrInvalid) {
		t.Errorf("create error = %v, want ErrInvalid", err)
	}
	if err := svc.RenameNotebook(context.Background(), "x", ""); !errors.Is(err, ErrInvalid) {
		t.Errorf("rename error = %v, want ErrInvalid", err)
	}
}

// ── queue and lifetime ───────────────────────────────────────────

// The queue holds every upload that is waiting, so a flood is accepted rather than
// answered with 429. What that promise has to keep is the draining: everything accepted
// still runs, one at a time, in the order it arrived.
func TestIngestQueueHoldsEveryUpload(t *testing.T) {
	release := make(chan struct{})
	block := &gateProcessor{gate: release}
	svc, db, _ := testService(t, block)
	// Release before Close: the worker is parked inside Process, and Close waits
	// for the job in flight. Once, because the drain below also releases it.
	releaseNow := sync.OnceFunc(func() { close(release) })
	t.Cleanup(releaseNow)

	nb, _ := svc.CreateNotebook(context.Background(), "flood")

	// Far more uploads than the queue used to admit. One occupies the worker, and every
	// other one waits instead of being refused.
	const uploads = 200
	ids := make([]string, 0, uploads)
	for i := 0; i < uploads; i++ {
		// Distinct bytes each time, or dedupe would skip the queue entirely.
		src, err := svc.AddUpload(context.Background(), nb.ID,
			strings.NewReader(fmt.Sprintf("source %d", i)),
			fmt.Sprintf("f%03d.txt", i))
		if err != nil {
			t.Fatalf("upload %d was refused: %v", i, err)
		}
		ids = append(ids, src.ID)
	}
	if got := svc.pending(); got == 0 {
		t.Fatalf("nothing is queued behind the job in flight; the uploads did not wait")
	}

	releaseNow()
	waitUntil(t, "the queue to drain", func() bool {
		for _, id := range ids {
			if sourceStatus(t, db, id).Status == domain.StatusProcessing {
				return false
			}
		}
		return true
	})
}

// gateProcessor blocks in Process until the gate opens, which is how a queue is
// observed filling without sleeping for synchronisation.
type gateProcessor struct {
	gate chan struct{}
}

func (g *gateProcessor) Process(ctx context.Context, _ string) (*ingest.Result, error) {
	select {
	case <-g.gate:
		return &ingest.Result{}, nil
	case <-ctx.Done():
		// A blocked ingest must still let the process exit.
		return nil, ctx.Err()
	}
}

func TestStartClosesOutInterruptedWork(t *testing.T) {
	dir := t.TempDir()
	db, err := sqlite.Open(filepath.Join(dir, "libris.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()

	nb, err := db.CreateNotebook(context.Background(), "crash")
	if err != nil {
		t.Fatal(err)
	}
	// A row left processing by a kill -9.
	if _, _, err := db.AddSource(context.Background(), nb.ID, domain.Source{
		ID: "abc", Name: "half.pdf", Kind: domain.SourcePDF, SHA256: "abc", Status: domain.StatusProcessing,
	}); err != nil {
		t.Fatal(err)
	}

	svc, err := New(Options{
		Store:     db,
		Settings:  constSettings(config.Default()),
		Processor: func(config.Config, ingest.Sink) (Ingestor, error) { return &fakeProcessor{}, nil },
		Embedder:  func(config.Config) (Embedder, error) { return &fakeEmbedder{}, nil },
		Originals: filepath.Join(dir, "originals"),
		Assets:    filepath.Join(dir, "assets"),
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := svc.Start(context.Background()); err != nil {
		t.Fatal(err)
	}
	defer svc.Close()

	got, err := db.GetSource(context.Background(), "abc")
	if err != nil {
		t.Fatal(err)
	}
	if got.Status != domain.StatusFailed {
		t.Errorf("status = %s, want failed so the UI offers a retry", got.Status)
	}
	if got.Detail == "" {
		t.Error("a swept source should say why")
	}
}

func TestCloseWaitsForTheJobInFlight(t *testing.T) {
	finished := make(chan struct{})
	proc := &finishProcessor{finished: finished}
	svc, db, _ := testService(t, proc)

	nb, _ := svc.CreateNotebook(context.Background(), "graceful")
	src, err := svc.AddUpload(context.Background(), nb.ID, strings.NewReader("body"), "g.txt")
	if err != nil {
		t.Fatal(err)
	}
	waitUntil(t, "ingest to start", func() bool { return proc.started() })

	svc.Close()

	select {
	case <-finished:
	default:
		t.Fatal("Close returned before the ingest in flight finished")
	}
	if got := sourceStatus(t, db, src.ID).Status; got != domain.StatusReady {
		t.Errorf("status after Close = %s, want the in-flight job to have completed", got)
	}
}

type finishProcessor struct {
	finished  chan struct{}
	startedMu sync.Mutex
	began     bool
}

func (f *finishProcessor) started() bool {
	f.startedMu.Lock()
	defer f.startedMu.Unlock()
	return f.began
}

func (f *finishProcessor) Process(context.Context, string) (*ingest.Result, error) {
	f.startedMu.Lock()
	f.began = true
	f.startedMu.Unlock()
	// Slow enough that Close would race past it if it did not wait.
	time.Sleep(30 * time.Millisecond)
	close(f.finished)
	return &ingest.Result{Segments: []domain.Segment{textSegment("doc", 0, "x")}}, nil
}

// ── the rest of the surface ──────────────────────────────────────

func TestNotebookAndSourceLifecycle(t *testing.T) {
	svc, db, _ := testService(t, &fakeProcessor{})
	ctx := context.Background()

	nb, err := svc.CreateNotebook(ctx, "Reading list")
	if err != nil {
		t.Fatal(err)
	}
	if got, err := svc.GetNotebook(ctx, nb.ID); err != nil || got.Name != "Reading list" {
		t.Fatalf("get = %+v, %v", got, err)
	}

	if err := svc.RenameNotebook(ctx, nb.ID, "Quantum reading"); err != nil {
		t.Fatal(err)
	}
	list, err := svc.ListNotebooks(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if len(list) != 1 || list[0].Name != "Quantum reading" {
		t.Errorf("list = %+v", list)
	}

	// Two files, one notebook.
	a, err := svc.AddUpload(ctx, nb.ID, strings.NewReader("first body"), "a.txt")
	if err != nil {
		t.Fatal(err)
	}
	b, err := svc.AddUpload(ctx, nb.ID, strings.NewReader("second body"), "b.txt")
	if err != nil {
		t.Fatal(err)
	}
	waitUntil(t, "both sources to finish", func() bool {
		return sourceStatus(t, db, a.ID).Status == domain.StatusReady &&
			sourceStatus(t, db, b.ID).Status == domain.StatusReady
	})

	sources, err := svc.ListSources(ctx, nb.ID)
	if err != nil {
		t.Fatal(err)
	}
	if len(sources) != 2 {
		t.Fatalf("sources = %d, want 2", len(sources))
	}
	if got, err := svc.GetSource(ctx, b.ID); err != nil || got.Name != "b.txt" {
		t.Fatalf("get source = %+v, %v", got, err)
	}

	// Re-attaching is how a shared file enters a second notebook, and it is also
	// what makes the next step a removal rather than a deletion.
	other, err := svc.CreateNotebook(ctx, "Shared")
	if err != nil {
		t.Fatal(err)
	}
	if err := svc.AttachSource(ctx, other.ID, b.ID); err != nil {
		t.Fatal(err)
	}

	// Detaching drops one membership and keeps the source, now that a second
	// notebook lists it — which is the only reason it is kept.
	if err := svc.DetachSource(ctx, nb.ID, b.ID); err != nil {
		t.Fatal(err)
	}
	if sources, err = svc.ListSources(ctx, nb.ID); err != nil || len(sources) != 1 {
		t.Fatalf("after detach: %d sources, %v", len(sources), err)
	}
	if got, err := svc.GetSource(ctx, b.ID); err != nil || got.NotebooksUsing != 1 {
		t.Errorf("a detached-but-shared source = %+v, %v; want it kept with one user left", got, err)
	}
	if list, err := svc.ListSources(ctx, other.ID); err != nil || len(list) != 1 {
		t.Fatalf("attached source missing from the second notebook: %d, %v", len(list), err)
	}
	if err := svc.AttachSource(ctx, other.ID, "no-such-source"); !errors.Is(err, domain.ErrNotFound) {
		t.Errorf("attaching an unknown source = %v, want ErrNotFound", err)
	}
	if err := svc.AttachSource(ctx, "no-such-notebook", a.ID); !errors.Is(err, domain.ErrNotFound) {
		t.Errorf("attaching into an unknown notebook = %v, want ErrNotFound", err)
	}

	// Letting go of the last membership is not a detach any more, it is a delete:
	// a file no notebook lists has nothing left to be kept for.
	if err := svc.DetachSource(ctx, other.ID, b.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := svc.GetSource(ctx, b.ID); !errors.Is(err, sqlite.ErrNotFound) {
		t.Errorf("the last membership went and the source survived: %v", err)
	}

	// Deleting a notebook takes its chats and memberships with it, and with them
	// any source that has no other notebook left. `a` was only ever in nb.
	if err := svc.DeleteNotebook(ctx, nb.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := svc.GetNotebook(ctx, nb.ID); !errors.Is(err, domain.ErrNotFound) {
		t.Errorf("get after delete = %v, want ErrNotFound", err)
	}
	if _, err := svc.GetSource(ctx, a.ID); !errors.Is(err, sqlite.ErrNotFound) {
		t.Errorf("a source with no notebook left survived its notebook: %v", err)
	}
	if _, err := svc.ListSources(ctx, nb.ID); !errors.Is(err, domain.ErrNotFound) {
		t.Errorf("listing a deleted notebook = %v, want ErrNotFound", err)
	}
}

func TestNewValidatesItsWiring(t *testing.T) {
	db, err := sqlite.Open(filepath.Join(t.TempDir(), "libris.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()

	processor := func(config.Config, ingest.Sink) (Ingestor, error) { return &fakeProcessor{}, nil }
	embedder := func(config.Config) (Embedder, error) { return &fakeEmbedder{}, nil }
	settings := constSettings(config.Default())

	good := Options{
		Store: db, Settings: settings, Processor: processor, Embedder: embedder,
		Originals: filepath.Join(t.TempDir(), "o"), Assets: filepath.Join(t.TempDir(), "a"),
	}

	for _, field := range []string{"Store", "Settings", "Processor", "Embedder", "Originals", "Assets"} {
		bad := good
		switch field {
		case "Store":
			bad.Store = nil
		case "Settings":
			bad.Settings = nil
		case "Processor":
			bad.Processor = nil
		case "Embedder":
			bad.Embedder = nil
		case "Originals":
			bad.Originals = ""
		case "Assets":
			bad.Assets = ""
		}
		if _, err := New(bad); err == nil {
			t.Errorf("New accepted a missing %s", field)
		}
	}

	if _, err := New(good); err != nil {
		t.Errorf("New rejected a complete wiring: %v", err)
	}
}

func TestProcessorFailureIsRecordedNotLost(t *testing.T) {
	// A processor that cannot even be built is a configuration fault, and the
	// source has to say so rather than sit in processing forever.
	dir := t.TempDir()
	db, err := sqlite.Open(filepath.Join(dir, "libris.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()

	svc, err := New(Options{
		Store:    db,
		Settings: constSettings(config.Default()),
		Processor: func(config.Config, ingest.Sink) (Ingestor, error) {
			return nil, errors.New("no writable assets directory")
		},
		Embedder:  func(config.Config) (Embedder, error) { return &fakeEmbedder{}, nil },
		Originals: filepath.Join(dir, "originals"),
		Assets:    filepath.Join(dir, "assets"),
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := svc.Start(context.Background()); err != nil {
		t.Fatal(err)
	}
	defer svc.Close()

	nb, _ := svc.CreateNotebook(context.Background(), "broken")
	src, err := svc.AddUpload(context.Background(), nb.ID, strings.NewReader("hi"), "a.txt")
	if err != nil {
		t.Fatal(err)
	}
	waitUntil(t, "the configuration fault to be recorded", func() bool {
		return sourceStatus(t, db, src.ID).Status == domain.StatusFailed
	})
	if got := sourceStatus(t, db, src.ID).Detail; !strings.Contains(got, "assets directory") {
		t.Errorf("detail = %q, want the reason", got)
	}
}

// storedDims reports the distinct vector lengths a source carries. A re-embed that
// only half lands leaves two lengths in one source, which is the state retrieval
// cannot detect on its own.
func storedDims(t *testing.T, db *sqlite.DB, sourceID string) []int {
	t.Helper()
	rows, err := db.Raw().QueryContext(context.Background(),
		`SELECT DISTINCT dim FROM segments
		 WHERE source_id = ? AND embedding IS NOT NULL ORDER BY dim`, sourceID)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()

	var dims []int
	for rows.Next() {
		var d int
		if err := rows.Scan(&d); err != nil {
			t.Fatal(err)
		}
		dims = append(dims, d)
	}
	return dims
}

// twoDocResult is a PDF's worth of segments: the page text and the page rasters,
// which are separate documents and must both move to a new vector space.
func twoDocResult() *ingest.Result {
	return &ingest.Result{Segments: []domain.Segment{
		textSegment("doc1", 0, "first page"),
		textSegment("doc1", 1, "second page"),
		textSegment("doc1#pages", 0, ""),
	}}
}

// A healthy source is rebuilt too, which is the point of one button: the embedding
// model, its --pooling, the prompt scheme or the chunker can all change identity
// underneath a corpus, and the fix is to run the file again.
func TestReingestRebuildsAHealthySource(t *testing.T) {
	emb := &fakeEmbedder{dim: 8}
	proc := &fakeProcessor{res: twoDocResult()}
	svc, db, _ := testServiceWith(t, proc, emb)

	nb, _ := svc.CreateNotebook(context.Background(), "reingest")
	src, err := svc.AddUpload(context.Background(), nb.ID, strings.NewReader("x"), "p.pdf")
	if err != nil {
		t.Fatal(err)
	}
	waitUntil(t, "the source to become ready", func() bool {
		return sourceStatus(t, db, src.ID).Status == domain.StatusReady
	})
	if dims := storedDims(t, db, src.ID); len(dims) != 1 || dims[0] != 8 {
		t.Fatalf("a fresh source carries dims %v, want [8]", dims)
	}

	emb.setDim(4) // the embedding server changed shape under the corpus
	back, err := svc.ReingestSource(context.Background(), src.ID)
	if err != nil {
		t.Fatal(err)
	}
	if back.Status != domain.StatusProcessing {
		t.Errorf("re-ingest answered %s, want processing: the caller polls on this value", back.Status)
	}
	// The row moves before the job runs, on purpose: a ready source in the queue is
	// a source about to lose its segments while retrieval still reads it as searchable.
	if got := sourceStatus(t, db, src.ID); got.Status == domain.StatusReady {
		t.Error("the row still says ready while a rebuild is queued")
	}

	waitUntil(t, "the source to be ready again", func() bool {
		return sourceStatus(t, db, src.ID).Status == domain.StatusReady
	})
	if reads := proc.readCount(); reads != 2 {
		t.Errorf("the file was read %d times, want twice", reads)
	}
	if dims := storedDims(t, db, src.ID); len(dims) != 1 || dims[0] != 4 {
		t.Errorf("after a rebuild the source carries dims %v, want [4]: half a corpus in each space is the state nothing can detect", dims)
	}
	if n := storedVectors(t, db, src.ID); n != 3 {
		t.Errorf("%d vectors after a rebuild, want all 3 segments", n)
	}
	segs, err := db.ListSegments(context.Background(), src.ID)
	if err != nil || len(segs) != 3 {
		t.Errorf("segments after a rebuild: %d, err %v", len(segs), err)
	}
	if title := emb.title(); title != src.Name {
		t.Errorf("rebuilt under title %q, want %q", title, src.Name)
	}
}

// Two pipelines writing one source's rows at once is not something that can be
// allowed, and the queue cannot stop it by itself: the first job is already
// running when the second request arrives.
func TestReingestRefusesAProcessingSource(t *testing.T) {
	release := make(chan struct{})
	defer close(release)
	svc, db, _ := testService(t, &gateProcessor{gate: release})

	nb, _ := svc.CreateNotebook(context.Background(), "reingest-busy")
	src, err := svc.AddUpload(context.Background(), nb.ID, strings.NewReader("x"), "p.pdf")
	if err != nil {
		t.Fatal(err)
	}
	waitUntil(t, "the source to start processing", func() bool {
		return sourceStatus(t, db, src.ID).Status == domain.StatusProcessing
	})

	if _, err := svc.ReingestSource(context.Background(), src.ID); !errors.Is(err, ErrInvalid) {
		t.Errorf("re-ingesting a source mid-flight: got %v, want ErrInvalid", err)
	}
	if got := sourceStatus(t, db, src.ID); got.Status != domain.StatusProcessing {
		t.Errorf("a refused rebuild moved the row to %s", got.Status)
	}
	if _, err := svc.ReingestSource(context.Background(), "nope"); !errors.Is(err, domain.ErrNotFound) {
		t.Errorf("re-ingesting a source that does not exist: got %v, want ErrNotFound", err)
	}
}
