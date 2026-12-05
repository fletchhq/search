package search_test

import (
	"context"
	"errors"
	"slices"
	"testing"

	"github.com/fletchhq/search"
	"github.com/fletchhq/search/searchtest"
)

func TestQueryNormalize(t *testing.T) {
	q := search.Query{}.Normalize()
	if q.Page != 1 || q.PerPage != search.DefaultPerPage || q.HighlightPreTag != "<em>" || q.HighlightPostTag != "</em>" {
		t.Errorf("defaults = %+v", q)
	}
	q = search.Query{Page: 3, PerPage: 5000, HighlightPreTag: "[", HighlightPostTag: "]"}.Normalize()
	if q.PerPage != search.MaxPerPage || q.Offset() != 2*search.MaxPerPage || q.HighlightPreTag != "[" {
		t.Errorf("clamped = %+v offset %d", q, q.Offset())
	}
	if q := (search.Query{Page: -4, PerPage: -1}).Normalize(); q.Page != 1 || q.PerPage != search.DefaultPerPage {
		t.Errorf("negative paging = %+v", q)
	}
}

func TestValidNames(t *testing.T) {
	for _, ok := range []string{"posts", "Posts_2", "a-b", "0day", "a"} {
		if err := search.ValidIndexName(ok); err != nil {
			t.Errorf("ValidIndexName(%q) = %v", ok, err)
		}
	}
	for _, bad := range []string{"", "_x", "-x", "a b", `a"b`, "a.b", "ü", "a/b"} {
		if err := search.ValidIndexName(bad); !errors.Is(err, search.ErrInvalidIndexName) {
			t.Errorf("ValidIndexName(%q) = %v", bad, err)
		}
	}
	for _, ok := range []string{"title", "meta.tier", "_x", "a-b.c_d"} {
		if err := search.ValidField(ok); err != nil {
			t.Errorf("ValidField(%q) = %v", ok, err)
		}
	}
	for _, bad := range []string{"", "1a", "a..b", ".a", "a.", `a"b`, "a b", "a'b", "a;b", "$x"} {
		if err := search.ValidField(bad); !errors.Is(err, search.ErrInvalidField) {
			t.Errorf("ValidField(%q) = %v", bad, err)
		}
	}
}

func TestQueryValidate(t *testing.T) {
	bad := []search.Query{
		{Filters: map[string]any{"a b": 1}},
		{Facets: []string{"x;"}},
		{Sort: []search.SortKey{{Field: "1"}}},
		{HighlightFields: []string{"a'b"}},
	}
	for _, q := range bad {
		if err := q.Validate(); !errors.Is(err, search.ErrInvalidField) {
			t.Errorf("Validate(%+v) = %v", q, err)
		}
	}
	ok := search.Query{Sort: []search.SortKey{{Field: search.ScoreField}}, HighlightFields: []string{"text"}}
	if err := ok.Validate(); err != nil {
		t.Errorf("Validate(%+v) = %v", ok, err)
	}
}

func TestDocumentValidate(t *testing.T) {
	if err := (search.Document{}).Validate(); !errors.Is(err, search.ErrEmptyID) {
		t.Errorf("empty id = %v", err)
	}
	if err := (search.Document{ID: "1", Fields: map[string]any{"a b": 1}}).Validate(); !errors.Is(err, search.ErrInvalidField) {
		t.Errorf("bad field = %v", err)
	}
	if err := (search.Document{ID: "1", Fields: map[string]any{"ok": 1}}).Validate(); err != nil {
		t.Errorf("valid document = %v", err)
	}
}

func TestTokens(t *testing.T) {
	got := search.Tokens("Hello, WORLD! It's 3.5 — Crème-brûlée ü2")
	want := []string{"hello", "world", "it", "s", "3", "5", "crème", "brûlée", "ü2"}
	if !slices.Equal(got, want) {
		t.Errorf("Tokens = %q, want %q", got, want)
	}
	if got := search.Tokens("  ...  "); len(got) != 0 {
		t.Errorf("Tokens of punctuation = %q", got)
	}
}

func TestHighlight(t *testing.T) {
	for _, tc := range []struct {
		text  string
		terms []string
		want  string
	}{
		{"Go is fun, go!", []string{"go"}, "<em>Go</em> is fun, <em>go</em>!"},
		{"Crème brûlée", []string{"brûlée"}, "Crème <em>brûlée</em>"},
		{"nothing here", []string{"go"}, ""},
		{"anything", nil, ""},
		{"", []string{"go"}, ""},
		{"gopher", []string{"go"}, ""},
	} {
		if got := search.Highlight(tc.text, tc.terms, "<em>", "</em>"); got != tc.want {
			t.Errorf("Highlight(%q, %q) = %q, want %q", tc.text, tc.terms, got, tc.want)
		}
	}
}

func TestSearchableStrings(t *testing.T) {
	d := search.Document{Text: "body", Fields: map[string]any{
		"b": "two", "a": []string{"one", "uno"}, "n": 3, "l": []any{"x", 4, "y"},
	}}
	if got := d.SearchableStrings(); !slices.Equal(got, []string{"body", "one", "uno", "two", "x", "y"}) {
		t.Errorf("SearchableStrings = %q", got)
	}
}

func TestFilterValues(t *testing.T) {
	s := "x"
	for _, tc := range []struct {
		in   any
		want []any
	}{
		{"a", []any{"a"}},
		{true, []any{true}},
		{7, []any{int64(7)}},
		{uint8(7), []any{int64(7)}},
		{1.5, []any{1.5}},
		{&s, []any{"x"}},
		{[]string{"a", "b"}, []any{"a", "b"}},
		{[]any{1, "a", false}, []any{int64(1), "a", false}},
		{[]int{}, []any{}},
	} {
		got, err := search.FilterValues(tc.in)
		if err != nil || !slices.Equal(got, tc.want) {
			t.Errorf("FilterValues(%#v) = %#v, %v; want %#v", tc.in, got, err, tc.want)
		}
	}
	var nilPtr *string
	for _, bad := range []any{nil, nilPtr, map[string]any{}, [][]int{{1}}, struct{}{}, []any{nil}} {
		if _, err := search.FilterValues(bad); err == nil {
			t.Errorf("FilterValues(%#v) succeeded", bad)
		}
	}
}

type article struct {
	ID    string `json:"id"`
	Title string `json:"title"`
	Views int    `json:"views"`
}

func (a article) SearchIndex() string { return "articles" }
func (a article) ToSearchDocument() search.Document {
	return search.Document{ID: a.ID, Text: a.Title, Fields: map[string]any{"id": a.ID, "title": a.Title, "views": a.Views}}
}

type note struct{ id string }

func (n note) SearchIndex() string { return "notes" }
func (n note) ToSearchDocument() search.Document {
	return search.Document{ID: n.id, Text: "note " + n.id}
}

func TestManagerIndexSearchDelete(t *testing.T) {
	ctx := context.Background()
	engine := searchtest.NewFakeEngine()
	m := search.NewManager(engine)
	if m.Engine() != engine {
		t.Error("Engine() is not the engine given")
	}
	if err := m.IndexRecord(ctx, article{"1", "Go generics", 10}); err != nil {
		t.Fatal(err)
	}
	err := m.IndexBatch(ctx, article{"2", "Go channels", 30}, note{"a"}, article{"3", "Rust traits", 5}, note{"b"})
	if err != nil {
		t.Fatal(err)
	}

	res, err := m.Search(ctx, "articles", search.Query{Text: "go"})
	if err != nil || res.Total != 2 {
		t.Fatalf("Search = %+v, %v", res, err)
	}
	if res, _ := m.Search(ctx, "notes", search.Query{}); res.Total != 2 {
		t.Errorf("notes total = %d, want 2", res.Total)
	}

	typed, err := search.Search[article](ctx, m, "articles", search.Query{Text: "go", Sort: []search.SortKey{{Field: "views", Desc: true}}}, nil)
	if err != nil {
		t.Fatal(err)
	}
	if len(typed.Items) != 2 || typed.Items[0].ID != "2" || typed.Items[0].Views != 30 || typed.Items[1].Title != "Go generics" {
		t.Errorf("typed items = %+v", typed.Items)
	}
	if typed.Total != 2 || len(typed.Hits) != 2 {
		t.Errorf("typed result = total %d hits %d", typed.Total, len(typed.Hits))
	}

	titles, err := search.Search(ctx, m, "articles", search.Query{Text: "rust"}, func(h search.Hit) (string, error) {
		return h.Document.Text, nil
	})
	if err != nil || len(titles.Items) != 1 || titles.Items[0] != "Rust traits" {
		t.Errorf("custom decode = %+v, %v", titles.Items, err)
	}

	if err := m.DeleteRecord(ctx, article{ID: "2"}); err != nil {
		t.Fatal(err)
	}
	if res, _ := m.Search(ctx, "articles", search.Query{Text: "go"}); res.Total != 1 {
		t.Errorf("total after DeleteRecord = %d", res.Total)
	}
}

func TestManagerErrors(t *testing.T) {
	ctx := context.Background()
	m := search.NewManager(searchtest.NewFakeEngine())

	err := m.IndexBatch(ctx, article{"", "no id", 0}, note{"ok"})
	if !errors.Is(err, search.ErrEmptyID) {
		t.Errorf("IndexBatch err = %v, want ErrEmptyID", err)
	}
	if res, _ := m.Search(ctx, "notes", search.Query{}); res.Total != 1 {
		t.Errorf("a failing index must not block the others; notes total = %d", res.Total)
	}

	_, err = search.Search(ctx, m, "bad name", search.Query{}, func(search.Hit) (int, error) { return 0, nil })
	if !errors.Is(err, search.ErrInvalidIndexName) {
		t.Errorf("Search on a bad index = %v", err)
	}

	if err := m.IndexRecord(ctx, note{"z"}); err != nil {
		t.Fatal(err)
	}
	boom := errors.New("boom")
	_, err = search.Search(ctx, m, "notes", search.Query{}, func(search.Hit) (int, error) { return 0, boom })
	if !errors.Is(err, boom) {
		t.Errorf("decode error = %v, want boom", err)
	}
}
