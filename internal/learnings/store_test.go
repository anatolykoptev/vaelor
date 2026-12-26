package learnings

import (
	"context"
	"errors"
	"os"
	"slices"
	"testing"

	"github.com/jackc/pgx/v5"
)

// fakeRows serves canned projection rows; a nil *string column stands for NULL.
// Methods scanRecords does not use panic through the nil embedded interface.
type fakeRows struct {
	pgx.Rows
	rows    [][7]*string
	next    int
	scanErr error
	err     error
}

func (f *fakeRows) Next() bool {
	f.next++
	return f.next <= len(f.rows)
}

func (f *fakeRows) Err() error { return f.err }

func (f *fakeRows) Scan(dest ...any) error {
	if f.scanErr != nil {
		return f.scanErr
	}
	for i, v := range f.rows[f.next-1] {
		switch d := dest[i].(type) {
		case *string:
			*d = *v
		case **string:
			*d = v
		}
	}
	return nil
}

// TestScanRecords pins the row mapping shared by Nearest and NearestByRepo
// without needing a database.
func TestScanRecords(t *testing.T) {
	row := func(symbol string, risk, outcome *string) [7]*string {
		return [7]*string{new("foo/bar"), new(symbol), risk, outcome, new("flag"), new("note"), new("https://x/1")}
	}
	rows := [][7]*string{row("B", new("high"), nil), row("A", nil, new("good"))}
	want := []Record{
		{Repo: "foo/bar", Symbol: "B", RiskLevel: "high", Flag: "flag", Note: "note", PRURL: "https://x/1"},
		{Repo: "foo/bar", Symbol: "A", ReviewOutcome: "good", Flag: "flag", Note: "note", PRURL: "https://x/1"},
	}

	got, err := scanRecords(&fakeRows{rows: rows})
	if err != nil || !slices.Equal(got, want) {
		t.Errorf("scanRecords = %+v, %v; want %+v, nil", got, err, want)
	}

	if got, err := scanRecords(&fakeRows{}); err != nil || got != nil {
		t.Errorf("no rows: got %+v, %v; want nil, nil", got, err)
	}

	errBoom := errors.New("boom")
	if got, err := scanRecords(&fakeRows{rows: rows, scanErr: errBoom}); !errors.Is(err, errBoom) || got != nil {
		t.Errorf("scan error: got %+v, %v; want nil, %v", got, err, errBoom)
	}

	// An iteration error keeps the rows already read.
	got, err = scanRecords(&fakeRows{rows: rows, err: errBoom})
	if !errors.Is(err, errBoom) || !slices.Equal(got, want) {
		t.Errorf("iteration error: got %+v, %v; want %+v, %v", got, err, want, errBoom)
	}
}

func TestStoreRoundtrip(t *testing.T) {
	dsn := os.Getenv("DATABASE_URL")
	if dsn == "" {
		t.Skip("DATABASE_URL not set")
	}
	s, err := New(context.Background(), dsn, nil /* embedder */)
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	t.Cleanup(s.Close)

	rec := Record{Repo: "foo/bar", Symbol: "Svc.DoThing", RiskLevel: "medium", Flag: "policy:forbidden_import", Note: "use stdlib", PRURL: "https://x/1"}
	if err := s.Upsert(context.Background(), rec); err != nil {
		t.Fatalf("Upsert: %v", err)
	}
	got, err := s.Nearest(context.Background(), "foo/bar", "Svc.DoThing", 3)
	if err != nil {
		t.Fatalf("Nearest: %v", err)
	}
	if len(got) == 0 {
		t.Fatal("expected at least 1 record")
	}
	recent, err := s.NearestByRepo(context.Background(), rec.Repo, 1)
	if err != nil || len(recent) != 1 || recent[0].Repo != rec.Repo || recent[0].Symbol != rec.Symbol || recent[0].Note != rec.Note {
		t.Fatalf("NearestByRepo: got %+v, err %v", recent, err)
	}
}

// fakeEmbedder returns pre-seeded embeddings for known inputs. Unknown inputs
// fall through to the default vector so callers still get a non-empty result.
type fakeEmbedder struct {
	vecs       map[string][]float32
	defaultVec []float32
	model      string
}

func (f *fakeEmbedder) Embed(_ context.Context, text string) ([]float32, error) {
	if v, ok := f.vecs[text]; ok {
		return v, nil
	}
	return f.defaultVec, nil
}

func (f *fakeEmbedder) Model() string { return f.model }

// unitVector builds a 768-dim vector with 1.0 at the given index and zeros
// elsewhere. Cosine distance between any two such vectors is 1 unless they
// share the same index (distance 0).
func unitVector(idx int) []float32 {
	v := make([]float32, 768)
	v[idx] = 1
	return v
}

func TestStore_NearestByVector(t *testing.T) {
	dsn := os.Getenv("DATABASE_URL")
	if dsn == "" {
		t.Skip("DATABASE_URL not set; skipping pgvector integration test")
	}

	ctx := context.Background()
	const tag = "__test_vec__"

	// Seed embeddings: key them by the exact text Upsert will embed (flag+": "+note).
	emb := &fakeEmbedder{
		vecs: map[string][]float32{
			"flag-a: note-a":   unitVector(0),
			"flag-b: note-b":   unitVector(1),
			"flag-c: note-c":   unitVector(2),
			"query for flag-b": unitVector(1),
		},
		defaultVec: unitVector(100),
	}

	s, err := New(ctx, dsn, emb)
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	t.Cleanup(s.Close)

	// Clean any leaked rows from prior runs, and clean up after ourselves.
	cleanup := func() {
		if _, err := s.pool.Exec(ctx, "DELETE FROM review_learnings WHERE repo = $1", tag); err != nil {
			t.Logf("cleanup delete: %v", err)
		}
	}
	cleanup()
	t.Cleanup(cleanup)

	seeds := []Record{
		{Repo: tag, Symbol: "pkg.A", ReviewOutcome: "good", Flag: "flag-a", Note: "note-a"},
		{Repo: tag, Symbol: "pkg.B", ReviewOutcome: "neutral", Flag: "flag-b", Note: "note-b"},
		{Repo: tag, Symbol: "pkg.C", ReviewOutcome: "bad", Flag: "flag-c", Note: "note-c"},
	}
	for _, r := range seeds {
		if err := s.Upsert(ctx, r); err != nil {
			t.Fatalf("Upsert %q: %v", r.Symbol, err)
		}
	}

	// Query vector is equal to seed B's vector, so B must come first.
	got, err := s.NearestVector(ctx, "query for flag-b", 3)
	if err != nil {
		t.Fatalf("NearestVector: %v", err)
	}
	if len(got) == 0 {
		t.Fatal("expected at least 1 record")
	}

	// Filter to our tagged rows (other tests may have leaked rows).
	var ours []Record
	for _, r := range got {
		if r.Repo == tag {
			ours = append(ours, r)
		}
	}
	if len(ours) == 0 {
		t.Fatalf("no tagged rows returned; got %+v", got)
	}
	if ours[0].Symbol != "pkg.B" {
		t.Fatalf("expected closest to be pkg.B, got %q (full: %+v)", ours[0].Symbol, ours)
	}
}

// TestStore_NearestVector_ModelFilter pins the per-row embed_model read
// contract (#839): rows stamped by a different embedding model occupy a
// foreign vector space and must never be served. Mutation check: removing
// `AND embed_model = $3` from NearestVector returns the foreign row → red.
func TestStore_NearestVector_ModelFilter(t *testing.T) {
	dsn := os.Getenv("DATABASE_URL")
	if dsn == "" {
		t.Skip("DATABASE_URL not set; skipping pgvector integration test")
	}

	ctx := context.Background()
	const tag = "__test_model_ns__"

	embA := &fakeEmbedder{
		vecs:       map[string][]float32{"flag-a: note-a": unitVector(0), "q": unitVector(0)},
		defaultVec: unitVector(100),
		model:      "model-a",
	}
	sA, err := New(ctx, dsn, embA)
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	t.Cleanup(sA.Close)
	cleanup := func() {
		if _, err := sA.pool.Exec(ctx, "DELETE FROM review_learnings WHERE repo = $1", tag); err != nil {
			t.Logf("cleanup delete: %v", err)
		}
	}
	cleanup()
	t.Cleanup(cleanup)

	if err := sA.Upsert(ctx, Record{Repo: tag, Symbol: "pkg.A", Flag: "flag-a", Note: "note-a"}); err != nil {
		t.Fatalf("Upsert: %v", err)
	}

	// Same embedding space → row found.
	got, err := sA.NearestVector(ctx, "q", 5)
	if err != nil {
		t.Fatalf("NearestVector same-model: %v", err)
	}
	found := false
	for _, r := range got {
		if r.Repo == tag {
			found = true
		}
	}
	if !found {
		t.Fatal("same-space row not returned")
	}

	// A store with a different active model must not see the row.
	embB := &fakeEmbedder{
		vecs:       map[string][]float32{"q": unitVector(0)},
		defaultVec: unitVector(100),
		model:      "model-b",
	}
	sB, err := New(ctx, dsn, embB)
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	t.Cleanup(sB.Close)

	got, err = sB.NearestVector(ctx, "q", 5)
	if err != nil {
		t.Fatalf("NearestVector foreign-model: %v", err)
	}
	for _, r := range got {
		if r.Repo == tag {
			t.Fatalf("foreign-space row returned by NearestVector: %+v", r)
		}
	}
}

func TestStore_NearestVectorNoEmbedder(t *testing.T) {
	dsn := os.Getenv("DATABASE_URL")
	if dsn == "" {
		t.Skip("DATABASE_URL not set; skipping pgvector integration test")
	}
	s, err := New(context.Background(), dsn, nil)
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	t.Cleanup(s.Close)
	if _, err := s.NearestVector(context.Background(), "anything", 3); err == nil {
		t.Fatal("expected error when embedder is nil")
	}
}
