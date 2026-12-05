package searchtest

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"testing"

	"github.com/fletchhq/search"
)

// Factory returns a fresh, empty engine for one subtest and arranges its
// cleanup with t.
type Factory func(t *testing.T) search.Engine

// Corpus is the set of documents the contract suite searches.
func Corpus() []search.Document {
	return []search.Document{
		{ID: "1", Text: "Concurrency patterns in Go with channels and goroutines",
			Fields:   map[string]any{"category": "books", "price": 30, "tags": []string{"go", "concurrency"}},
			Metadata: map[string]any{"source": "seed"}},
		{ID: "2", Text: "Learning SQLite full text search",
			Fields: map[string]any{"category": "books", "price": 20, "tags": []string{"sql", "search"}}},
		{ID: "3", Text: "Postgres full text search with tsvector",
			Fields: map[string]any{"category": "articles", "price": 10, "tags": []string{"sql", "postgres", "search"}}},
		{ID: "4", Text: "Gardening for beginners",
			Fields: map[string]any{"category": "articles", "price": 5, "tags": []string{"garden"}}},
		{ID: "5", Text: "Advanced Go internals",
			Fields: map[string]any{"category": "books", "price": 50, "tags": []string{"go"}}},
	}
}

type caseT struct {
	*testing.T
	ix search.Index
}

// RunEngineContract runs the engine contract against engines from factory.
func RunEngineContract(t *testing.T, factory Factory) {
	t.Helper()
	run := func(name string, fn func(c *caseT)) {
		t.Run(name, func(t *testing.T) {
			e := factory(t)
			ix := e.Index("docs")
			if err := ix.Upsert(t.Context(), Corpus()...); err != nil {
				t.Fatalf("seed upsert: %v", err)
			}
			fn(&caseT{T: t, ix: ix})
		})
	}
	ctx := context.Background()

	run("MatchAllOrderedByID", func(c *caseT) {
		t, ix := c.T, c.ix
		res := mustSearch(t, ix, search.Query{})
		wantIDs(t, res, "1", "2", "3", "4", "5")
		if res.Total != 5 || res.Page != 1 || res.PerPage != search.DefaultPerPage || res.TotalPages != 1 {
			t.Errorf("paging = total %d page %d perPage %d pages %d", res.Total, res.Page, res.PerPage, res.TotalPages)
		}
	})
	run("WordsMustAllMatch", func(c *caseT) {
		t, ix := c.T, c.ix
		wantIDs(t, mustSearch(t, ix, search.Query{Text: "full text"}), "2", "3")
		wantIDs(t, mustSearch(t, ix, search.Query{Text: "full gardening"}))
		wantIDs(t, mustSearch(t, ix, search.Query{Text: "GOROUTINES"}), "1")
	})
	run("SearchesStringFields", func(c *caseT) {
		t, ix := c.T, c.ix
		wantIDs(t, mustSearch(t, ix, search.Query{Text: "garden"}), "4")
	})
	run("ScoresDescend", func(c *caseT) {
		t, ix := c.T, c.ix
		res := mustSearch(t, ix, search.Query{Text: "go"})
		ids := []string{}
		for _, h := range res.Hits {
			ids = append(ids, h.ID)
		}
		slices.Sort(ids)
		if !slices.Equal(ids, []string{"1", "5"}) {
			t.Errorf("hit ids = %q, want 1 and 5", ids)
		}
		for i := 1; i < len(res.Hits); i++ {
			if res.Hits[i].Score > res.Hits[i-1].Score {
				t.Errorf("scores not descending: %v", res.Hits)
			}
		}
	})
	run("HostileQueryText", func(c *caseT) {
		t, ix := c.T, c.ix
		for _, text := range []string{`go" OR (`, `"`, `*`, `a:b NEAR(`, `'; DROP TABLE x; --`, `-go`, `!!!`} {
			if _, err := ix.Search(ctx, search.Query{Text: text}); err != nil {
				t.Errorf("Search(%q): %v", text, err)
			}
		}
	})
	run("RoundTripsDocument", func(c *caseT) {
		t, ix := c.T, c.ix
		res := mustSearch(t, ix, search.Query{Text: "goroutines"})
		if len(res.Hits) != 1 {
			t.Fatalf("hits = %d, want 1", len(res.Hits))
		}
		h := res.Hits[0]
		d := h.Document
		if h.ID != "1" || d.ID != "1" || d.Text != Corpus()[0].Text {
			t.Errorf("hit = %+v", h)
		}
		if d.Fields["category"] != "books" || d.Fields["price"] != float64(30) {
			t.Errorf("fields = %v", d.Fields)
		}
		if tags, _ := d.Fields["tags"].([]any); len(tags) != 2 || tags[0] != "go" {
			t.Errorf("tags = %v", d.Fields["tags"])
		}
		if d.Metadata["source"] != "seed" {
			t.Errorf("metadata = %v", d.Metadata)
		}
	})
	run("UpsertReplaces", func(c *caseT) {
		t, ix := c.T, c.ix
		err := ix.Upsert(ctx, search.Document{ID: "4", Text: "Rust ownership", Fields: map[string]any{"category": "books"}})
		if err != nil {
			t.Fatal(err)
		}
		wantIDs(t, mustSearch(t, ix, search.Query{Text: "gardening"}))
		wantIDs(t, mustSearch(t, ix, search.Query{Text: "rust"}), "4")
		if got := mustSearch(t, ix, search.Query{}).Total; got != 5 {
			t.Errorf("total = %d, want 5", got)
		}
		wantIDs(t, mustSearch(t, ix, search.Query{Filters: map[string]any{"category": "articles"}}), "3")
	})
	run("Delete", func(c *caseT) {
		t, ix := c.T, c.ix
		if err := ix.Delete(ctx, "2", "3", "missing"); err != nil {
			t.Fatal(err)
		}
		wantIDs(t, mustSearch(t, ix, search.Query{Text: "search"}))
		if got := mustSearch(t, ix, search.Query{}).Total; got != 3 {
			t.Errorf("total = %d, want 3", got)
		}
		if err := ix.Delete(ctx); err != nil {
			t.Errorf("Delete with no ids: %v", err)
		}
	})
	run("Flush", func(c *caseT) {
		t, ix := c.T, c.ix
		if err := ix.Flush(ctx); err != nil {
			t.Fatal(err)
		}
		if got := mustSearch(t, ix, search.Query{}).Total; got != 0 {
			t.Errorf("total = %d after Flush", got)
		}
		if err := ix.Upsert(ctx, Corpus()[0]); err != nil {
			t.Fatalf("Upsert after Flush: %v", err)
		}
		wantIDs(t, mustSearch(t, ix, search.Query{}), "1")
	})
	run("FilterScalar", func(c *caseT) {
		t, ix := c.T, c.ix
		wantIDs(t, mustSearch(t, ix, search.Query{Filters: map[string]any{"category": "articles"}}), "3", "4")
		wantIDs(t, mustSearch(t, ix, search.Query{Filters: map[string]any{"price": 20}}), "2")
		wantIDs(t, mustSearch(t, ix, search.Query{Filters: map[string]any{"category": "nope"}}))
		wantIDs(t, mustSearch(t, ix, search.Query{Filters: map[string]any{"missing": "x"}}))
	})
	run("FilterInList", func(c *caseT) {
		t, ix := c.T, c.ix
		wantIDs(t, mustSearch(t, ix, search.Query{Filters: map[string]any{"price": []int{5, 50}}}), "4", "5")
		wantIDs(t, mustSearch(t, ix, search.Query{Filters: map[string]any{"category": []string{"articles", "books"}}}), "1", "2", "3", "4", "5")
	})
	run("FilterArrayField", func(c *caseT) {
		t, ix := c.T, c.ix
		wantIDs(t, mustSearch(t, ix, search.Query{Filters: map[string]any{"tags": "go"}}), "1", "5")
		wantIDs(t, mustSearch(t, ix, search.Query{Filters: map[string]any{"tags": []string{"postgres", "garden"}}}), "3", "4")
	})
	run("FiltersAreAnded", func(c *caseT) {
		t, ix := c.T, c.ix
		q := search.Query{Text: "search", Filters: map[string]any{"category": "books", "tags": "sql"}}
		wantIDs(t, mustSearch(t, ix, q), "2")
	})
	run("Facets", func(c *caseT) {
		t, ix := c.T, c.ix
		res := mustSearch(t, ix, search.Query{Facets: []string{"category", "tags"}, PerPage: 1})
		wantFacet(t, res, "category", "books:3", "articles:2")
		wantFacet(t, res, "tags", "go:2", "search:2", "sql:2", "concurrency:1", "garden:1", "postgres:1")
		res = mustSearch(t, ix, search.Query{Text: "search", Facets: []string{"category"}})
		wantFacet(t, res, "category", "articles:1", "books:1")
		res = mustSearch(t, ix, search.Query{Facets: []string{"price"}, Filters: map[string]any{"category": "articles"}})
		wantFacet(t, res, "price", "10:1", "5:1")
	})
	run("Highlights", func(c *caseT) {
		t, ix := c.T, c.ix
		res := mustSearch(t, ix, search.Query{Text: "sqlite", HighlightFields: []string{"text"}})
		wantIDs(t, res, "2")
		if got := res.Hits[0].Highlights["text"]; !strings.Contains(got, "<em>SQLite</em>") {
			t.Errorf("highlight = %q", got)
		}
		res = mustSearch(t, ix, search.Query{Text: "sqlite", HighlightFields: []string{"text"}, HighlightPreTag: "[", HighlightPostTag: "]"})
		if got := res.Hits[0].Highlights["text"]; !strings.Contains(got, "[SQLite]") {
			t.Errorf("custom-tag highlight = %q", got)
		}
		res = mustSearch(t, ix, search.Query{Text: "sqlite"})
		if len(res.Hits[0].Highlights) != 0 {
			t.Errorf("unrequested highlights: %v", res.Hits[0].Highlights)
		}
	})
	run("Pagination", func(c *caseT) {
		t, ix := c.T, c.ix
		res := mustSearch(t, ix, search.Query{PerPage: 2, Page: 1})
		wantIDs(t, res, "1", "2")
		if res.Total != 5 || res.TotalPages != 3 || res.Page != 1 || res.PerPage != 2 {
			t.Errorf("page 1 = total %d pages %d page %d perPage %d", res.Total, res.TotalPages, res.Page, res.PerPage)
		}
		wantIDs(t, mustSearch(t, ix, search.Query{PerPage: 2, Page: 3}), "5")
		res = mustSearch(t, ix, search.Query{PerPage: 2, Page: 4})
		wantIDs(t, res)
		if res.Total != 5 {
			t.Errorf("total beyond last page = %d, want 5", res.Total)
		}
	})
	run("SortByField", func(c *caseT) {
		t, ix := c.T, c.ix
		wantIDs(t, mustSearch(t, ix, search.Query{Sort: []search.SortKey{{Field: "price"}}}), "4", "3", "2", "1", "5")
		wantIDs(t, mustSearch(t, ix, search.Query{Sort: []search.SortKey{{Field: "price", Desc: true}}}), "5", "1", "2", "3", "4")
		q := search.Query{Sort: []search.SortKey{{Field: "category"}, {Field: "price", Desc: true}}}
		wantIDs(t, mustSearch(t, ix, q), "3", "4", "5", "1", "2")
	})
	run("RejectsInvalidInput", func(c *caseT) {
		t, ix := c.T, c.ix
		if err := ix.Upsert(ctx, search.Document{}); !errors.Is(err, search.ErrEmptyID) {
			t.Errorf("empty ID err = %v", err)
		}
		bad := search.Document{ID: "x", Fields: map[string]any{`a"b`: 1}}
		if err := ix.Upsert(ctx, bad); !errors.Is(err, search.ErrInvalidField) {
			t.Errorf("bad field err = %v", err)
		}
		for _, q := range []search.Query{
			{Filters: map[string]any{"a b": 1}},
			{Facets: []string{"x'y"}},
			{Sort: []search.SortKey{{Field: "a;b"}}},
		} {
			if _, err := ix.Search(ctx, q); !errors.Is(err, search.ErrInvalidField) {
				t.Errorf("Search(%+v) err = %v, want ErrInvalidField", q, err)
			}
		}
	})
	run("OddIDs", func(c *caseT) {
		t, ix := c.T, c.ix
		ids := []string{"a/b", `q"uote`, "sp ace", "ü-1", "x'; --"}
		var docs []search.Document
		for _, id := range ids {
			docs = append(docs, search.Document{ID: id, Text: "oddity"})
		}
		if err := ix.Upsert(ctx, docs...); err != nil {
			t.Fatal(err)
		}
		res := mustSearch(t, ix, search.Query{Text: "oddity"})
		var got []string
		for _, h := range res.Hits {
			got = append(got, h.ID)
		}
		slices.Sort(got)
		want := slices.Sorted(slices.Values(ids))
		if !slices.Equal(got, want) {
			t.Errorf("ids = %q, want %q", got, want)
		}
		if err := ix.Delete(ctx, ids...); err != nil {
			t.Fatal(err)
		}
		wantIDs(t, mustSearch(t, ix, search.Query{Text: "oddity"}))
	})

	t.Run("IndexesAreIsolated", func(t *testing.T) {
		e := factory(t)
		a, b := e.Index("alpha"), e.Index("beta-2")
		if err := a.Upsert(ctx, search.Document{ID: "1", Text: "shared word"}); err != nil {
			t.Fatal(err)
		}
		if err := b.Upsert(ctx, search.Document{ID: "2", Text: "shared word"}); err != nil {
			t.Fatal(err)
		}
		wantIDs(t, mustSearch(t, a, search.Query{Text: "shared"}), "1")
		wantIDs(t, mustSearch(t, b, search.Query{Text: "shared"}), "2")
		if err := a.Flush(ctx); err != nil {
			t.Fatal(err)
		}
		wantIDs(t, mustSearch(t, b, search.Query{Text: "shared"}), "2")
	})
	t.Run("DeleteIndex", func(t *testing.T) {
		e := factory(t)
		if err := e.DeleteIndex(ctx, "never-created"); err != nil {
			t.Errorf("DeleteIndex of unknown index: %v", err)
		}
		ix := e.Index("docs")
		if err := ix.Upsert(ctx, Corpus()...); err != nil {
			t.Fatal(err)
		}
		if err := e.DeleteIndex(ctx, "docs"); err != nil {
			t.Fatal(err)
		}
		wantIDs(t, mustSearch(t, e.Index("docs"), search.Query{}))
		if err := e.Index("docs").Upsert(ctx, Corpus()[0]); err != nil {
			t.Fatalf("Upsert after DeleteIndex: %v", err)
		}
		wantIDs(t, mustSearch(t, e.Index("docs"), search.Query{}), "1")
	})
	t.Run("InvalidIndexName", func(t *testing.T) {
		e := factory(t)
		for _, name := range []string{"", "a b", `a"b`, "../x", strings.Repeat("a", 65)} {
			ix := e.Index(name)
			if err := ix.Upsert(ctx, Corpus()[0]); !errors.Is(err, search.ErrInvalidIndexName) {
				t.Errorf("Upsert on %q err = %v", name, err)
			}
			if _, err := ix.Search(ctx, search.Query{}); !errors.Is(err, search.ErrInvalidIndexName) {
				t.Errorf("Search on %q err = %v", name, err)
			}
		}
	})
	t.Run("CanceledContext", func(t *testing.T) {
		e := factory(t)
		c, cancel := context.WithCancel(ctx)
		cancel()
		if _, err := e.Index("docs").Search(c, search.Query{}); err == nil {
			t.Error("Search with a canceled context succeeded")
		}
	})
}

func mustSearch(t *testing.T, ix search.Index, q search.Query) search.Result {
	t.Helper()
	res, err := ix.Search(t.Context(), q)
	if err != nil {
		t.Fatalf("Search(%+v): %v", q, err)
	}
	return res
}

func wantIDs(t *testing.T, res search.Result, want ...string) {
	t.Helper()
	got := make([]string, 0, len(res.Hits))
	for _, h := range res.Hits {
		got = append(got, h.ID)
	}
	if len(want) == 0 {
		want = []string{}
	}
	if !slices.Equal(got, want) {
		t.Errorf("hit ids = %q, want %q", got, want)
	}
}

func wantFacet(t *testing.T, res search.Result, field string, want ...string) {
	t.Helper()
	var got []string
	for _, c := range res.Facets[field] {
		got = append(got, fmt.Sprintf("%s:%d", c.Value, c.Count))
	}
	if !slices.Equal(got, want) {
		t.Errorf("facet %q = %q, want %q", field, got, want)
	}
}
