package nock_test

import (
	"strings"
	"testing"

	fnock "github.com/fletchhq/fletch/nock"
	nsqlite "github.com/fletchhq/fletch/nock/sqlite"

	"github.com/fletchhq/search"
	searchnock "github.com/fletchhq/search/nock"
	"github.com/fletchhq/search/searchtest"
)

func newSQLite(t *testing.T, opts ...searchnock.Option) (*searchnock.Engine, *nsqlite.DB) {
	t.Helper()
	db := nsqlite.Memory(t)
	e, err := searchnock.New(db, opts...)
	if err != nil {
		t.Fatal(err)
	}
	return e, db
}

func TestSQLiteEngineContract(t *testing.T) {
	searchtest.RunEngineContract(t, func(t *testing.T) search.Engine {
		t.Helper()
		e, _ := newSQLite(t)
		t.Cleanup(func() { _ = e.Close() })
		return e
	})
}

func TestNewRejectsBadConfig(t *testing.T) {
	db := nsqlite.Memory(t)
	for _, opt := range []searchnock.Option{
		searchnock.WithTablePrefix(`a"b`),
		searchnock.WithTablePrefix(""),
		searchnock.WithTextConfig("english; drop"),
	} {
		if _, err := searchnock.New(db, opt); err == nil {
			t.Error("New accepted a bad option")
		}
	}
	if _, err := searchnock.New(fnock.Wrap(db.StdDB(), fnock.Dialect("mysql"))); err == nil {
		t.Error("New accepted an unsupported dialect")
	}
}

func TestEnsureIndexCreatesTablesOnce(t *testing.T) {
	e, db := newSQLite(t, searchnock.WithTablePrefix("ftx_"))
	for range 2 {
		if err := e.EnsureIndex(t.Context(), "posts"); err != nil {
			t.Fatal(err)
		}
	}
	count := func() (n int, err error) {
		err = db.StdDB().QueryRow(`SELECT count(*) FROM sqlite_master WHERE name IN ('ftx_posts', 'ftx_posts_fts')`).Scan(&n)
		return n, err
	}
	if n, err := count(); err != nil || n != 2 {
		t.Fatalf("tables = %d, err %v; want 2", n, err)
	}
	if err := e.DeleteIndex(t.Context(), "posts"); err != nil {
		t.Fatal(err)
	}
	n, err := count()
	if err != nil {
		t.Fatal(err)
	}
	if n != 0 {
		t.Errorf("tables after DeleteIndex = %d", n)
	}
}

func TestFTSMirrorsDocuments(t *testing.T) {
	e, db := newSQLite(t)
	ix := e.Index("docs")
	ctx := t.Context()
	if err := ix.Upsert(ctx, searchtest.Corpus()...); err != nil {
		t.Fatal(err)
	}
	if err := ix.Upsert(ctx, search.Document{ID: "1", Text: "replaced"}); err != nil {
		t.Fatal(err)
	}
	if err := ix.Delete(ctx, "2"); err != nil {
		t.Fatal(err)
	}
	var docs, fts int
	if err := db.StdDB().QueryRow(`SELECT count(*) FROM "search_docs"`).Scan(&docs); err != nil {
		t.Fatal(err)
	}
	if err := db.StdDB().QueryRow(`SELECT count(*) FROM "search_docs_fts"`).Scan(&fts); err != nil {
		t.Fatal(err)
	}
	if docs != 4 || fts != 4 {
		t.Errorf("docs = %d, fts rows = %d; want 4 and 4", docs, fts)
	}
}

func TestSQLiteBooleanAndNestedFields(t *testing.T) {
	e, _ := newSQLite(t)
	ix := e.Index("docs")
	ctx := t.Context()
	err := ix.Upsert(ctx,
		search.Document{ID: "a", Text: "alpha", Fields: map[string]any{"live": true, "meta": map[string]any{"tier": "gold"}}},
		search.Document{ID: "b", Text: "beta", Fields: map[string]any{"live": false, "meta": map[string]any{"tier": "tin"}}},
	)
	if err != nil {
		t.Fatal(err)
	}
	res, err := ix.Search(ctx, search.Query{Filters: map[string]any{"live": true}, Facets: []string{"live"}})
	if err != nil {
		t.Fatal(err)
	}
	if len(res.Hits) != 1 || res.Hits[0].ID != "a" {
		t.Errorf("live=true hits = %+v", res.Hits)
	}
	if got := res.Facets["live"]; len(got) != 1 || got[0].Value != "true" {
		t.Errorf("live facet = %v", got)
	}
	res, err = ix.Search(ctx, search.Query{Filters: map[string]any{"meta.tier": "tin"}, Facets: []string{"meta.tier"}})
	if err != nil {
		t.Fatal(err)
	}
	if len(res.Hits) != 1 || res.Hits[0].ID != "b" || res.Facets["meta.tier"][0].Value != "tin" {
		t.Errorf("meta.tier hits = %+v facets = %v", res.Hits, res.Facets)
	}
}

func TestSQLiteHighlightsStringFieldsInGo(t *testing.T) {
	e, _ := newSQLite(t)
	ix := e.Index("docs")
	if err := ix.Upsert(t.Context(), search.Document{ID: "a", Text: "x", Fields: map[string]any{"title": "Hello World"}}); err != nil {
		t.Fatal(err)
	}
	res, err := ix.Search(t.Context(), search.Query{Text: "hello", HighlightFields: []string{"title"}})
	if err != nil {
		t.Fatal(err)
	}
	if got := res.Hits[0].Highlights["title"]; got != "<em>Hello</em> World" {
		t.Errorf("title highlight = %q", got)
	}
}

func TestSQLiteDiacriticsAndUnicode(t *testing.T) {
	e, _ := newSQLite(t)
	ix := e.Index("docs")
	if err := ix.Upsert(t.Context(), search.Document{ID: "a", Text: "Crème brûlée recipe"}); err != nil {
		t.Fatal(err)
	}
	res, err := ix.Search(t.Context(), search.Query{Text: "creme brulee"})
	if err != nil {
		t.Fatal(err)
	}
	if len(res.Hits) != 1 {
		t.Errorf("diacritic-insensitive hits = %d, want 1", len(res.Hits))
	}
}

func TestPostgresSQLGeneration(t *testing.T) {
	db := fnock.Wrap(nil, fnock.Postgres)
	e, err := searchnock.New(db, searchnock.WithTextConfig("simple"))
	if err != nil {
		t.Fatal(err)
	}
	ddl, err := e.DDL("posts")
	if err != nil {
		t.Fatal(err)
	}
	joined := strings.Join(ddl, "\n")
	for _, want := range []string{
		`CREATE TABLE IF NOT EXISTS "search_posts"`,
		`tsv tsvector NOT NULL`,
		`USING GIN (tsv)`,
		`USING GIN (fields jsonb_path_ops)`,
	} {
		if !strings.Contains(joined, want) {
			t.Errorf("DDL lacks %q:\n%s", want, joined)
		}
	}
	if _, err := e.DDL(strings.Repeat("a", 60)); err == nil {
		t.Error("DDL accepted an index name too long for Postgres identifiers")
	}
}
