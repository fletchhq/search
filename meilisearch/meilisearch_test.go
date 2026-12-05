package meilisearch_test

import (
	"context"
	"errors"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/fletchhq/search"
	"github.com/fletchhq/search/meilisearch"
	"github.com/fletchhq/search/searchtest"
)

const apiKey = "master-key"

func TestMeilisearchEngineContract(t *testing.T) {
	searchtest.RunEngineContract(t, func(t *testing.T) search.Engine {
		t.Helper()
		_, srv := newFakeMeili(t, apiKey)
		e, err := meilisearch.New(srv.URL,
			meilisearch.WithAPIKey(apiKey),
			meilisearch.WithWaitForTasks(5*time.Second),
			meilisearch.WithPollInterval(time.Millisecond),
			meilisearch.WithFilterable("category", "price", "tags"),
			meilisearch.WithSortable("price", "category"))
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = e.Close() })
		return e
	})
}

func TestNewRejectsBadURL(t *testing.T) {
	for _, u := range []string{"", "localhost:7700", "ftp://x", "http://"} {
		if _, err := meilisearch.New(u); err == nil {
			t.Errorf("New(%q) succeeded", u)
		}
	}
	if _, err := meilisearch.New("http://localhost:7700", meilisearch.WithFilterable(`a"b`)); !errors.Is(err, search.ErrInvalidField) {
		t.Errorf("bad filterable err = %v", err)
	}
}

func TestEnsureIndexCreatesAndConfigures(t *testing.T) {
	f, srv := newFakeMeili(t, apiKey)
	e, err := meilisearch.New(srv.URL+"/", meilisearch.WithAPIKey(apiKey),
		meilisearch.WithFilterable("category"), meilisearch.WithSortable("price"),
		meilisearch.WithPollInterval(time.Millisecond))
	if err != nil {
		t.Fatal(err)
	}
	for range 2 {
		if err := e.EnsureIndex(t.Context(), "posts"); err != nil {
			t.Fatal(err)
		}
	}
	want := []string{"GET /indexes/posts", "POST /indexes", "GET /tasks/1", "GET /tasks/1", "PATCH /indexes/posts/settings", "GET /tasks/2", "GET /tasks/2"}
	if !slices.Equal(f.requests, want) {
		t.Errorf("requests = %q\nwant %q", f.requests, want)
	}
	s := f.settings["posts"]
	if got := s["filterableAttributes"]; !slices.Equal(toStrings(got), []string{"fields.category"}) {
		t.Errorf("filterableAttributes = %v", got)
	}
	if got := s["sortableAttributes"]; !slices.Equal(toStrings(got), []string{"fields.price"}) {
		t.Errorf("sortableAttributes = %v", got)
	}
	if got := s["searchableAttributes"]; !slices.Equal(toStrings(got), []string{"text", "fields"}) {
		t.Errorf("searchableAttributes = %v", got)
	}
}

func toStrings(v any) []string {
	var out []string
	for _, e := range v.([]any) {
		out = append(out, e.(string))
	}
	return out
}

func TestSearchRequestBody(t *testing.T) {
	req, err := meilisearch.SearchRequest(search.Query{
		Text:            "go",
		Filters:         map[string]any{"category": "books", "price": []int{5, 50}, "live": true, "q": `a"b`},
		Facets:          []string{"tags"},
		Sort:            []search.SortKey{{Field: search.ScoreField, Desc: true}, {Field: "price", Desc: true}},
		Page:            2,
		PerPage:         10,
		HighlightFields: []string{"text", "title"},
	})
	if err != nil {
		t.Fatal(err)
	}
	if req["q"] != "go" || req["page"] != 2 || req["hitsPerPage"] != 10 {
		t.Errorf("q/page/hitsPerPage = %v %v %v", req["q"], req["page"], req["hitsPerPage"])
	}
	wantFilter := []string{
		`fields.category = "books"`,
		`fields.live = true`,
		`fields.price IN [5, 50]`,
		`fields.q = "a\"b"`,
	}
	if got := req["filter"].([]string); !slices.Equal(got, wantFilter) {
		t.Errorf("filter = %q, want %q", got, wantFilter)
	}
	if got := req["sort"].([]string); !slices.Equal(got, []string{"fields.price:desc"}) {
		t.Errorf("sort = %q", got)
	}
	if got := req["facets"].([]string); !slices.Equal(got, []string{"fields.tags"}) {
		t.Errorf("facets = %q", got)
	}
	if got := req["attributesToHighlight"].([]string); !slices.Equal(got, []string{"text", "fields.title"}) {
		t.Errorf("attributesToHighlight = %q", got)
	}
	if req["highlightPreTag"] != "<em>" || req["highlightPostTag"] != "</em>" {
		t.Errorf("tags = %v %v", req["highlightPreTag"], req["highlightPostTag"])
	}
	if _, err := meilisearch.SearchRequest(search.Query{Filters: map[string]any{"k": nil}}); err == nil {
		t.Error("nil filter value accepted")
	}
	if _, err := meilisearch.SearchRequest(search.Query{Filters: map[string]any{"k": []int{}}}); err == nil {
		t.Error("empty filter list accepted")
	}
}

func TestWritesAreFireAndForgetWithoutWait(t *testing.T) {
	f, srv := newFakeMeili(t, "")
	e, _ := meilisearch.New(srv.URL)
	if err := e.Index("docs").Upsert(t.Context(), search.Document{ID: "1", Text: "x"}); err != nil {
		t.Fatal(err)
	}
	for _, r := range f.requests {
		if strings.Contains(r, "/tasks/") && r != "GET /tasks/1" && r != "GET /tasks/2" {
			t.Errorf("unexpected task poll %q", r)
		}
	}
	if last := f.requests[len(f.requests)-1]; last != "POST /indexes/docs/documents" {
		t.Errorf("last request = %q, want the document write (no wait)", last)
	}
}

func TestFailedTaskIsReturned(t *testing.T) {
	f, srv := newFakeMeili(t, "")
	e, _ := meilisearch.New(srv.URL, meilisearch.WithWaitForTasks(time.Second), meilisearch.WithPollInterval(time.Millisecond))
	ix := e.Index("docs")
	if err := ix.Flush(t.Context()); err != nil {
		t.Fatal(err)
	}
	f.mu.Lock()
	f.failWrites = true
	f.mu.Unlock()
	err := ix.Upsert(t.Context(), search.Document{ID: "1", Text: "x"})
	var te *meilisearch.TaskError
	if !errors.As(err, &te) || te.Status != "failed" || te.Err.Code != "invalid_document" {
		t.Fatalf("err = %v, want a failed TaskError", err)
	}
}

func TestAPIKeyRejected(t *testing.T) {
	_, srv := newFakeMeili(t, apiKey)
	e, _ := meilisearch.New(srv.URL, meilisearch.WithAPIKey("wrong"))
	_, err := e.Index("docs").Search(t.Context(), search.Query{})
	var me *meilisearch.Error
	if !errors.As(err, &me) || me.Status != 401 || me.Code != "invalid_api_key" {
		t.Fatalf("err = %v, want 401 invalid_api_key", err)
	}
}

func TestWaitHonorsTimeout(t *testing.T) {
	_, srv := newFakeMeili(t, "")
	e, _ := meilisearch.New(srv.URL, meilisearch.WithWaitForTasks(time.Nanosecond))
	err := e.Index("docs").Upsert(t.Context(), search.Document{ID: "1"})
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("err = %v, want deadline exceeded", err)
	}
}

func TestServerDownIsAnError(t *testing.T) {
	_, srv := newFakeMeili(t, "")
	srv.Close()
	e, _ := meilisearch.New(srv.URL)
	if _, err := e.Index("docs").Search(t.Context(), search.Query{}); err == nil {
		t.Error("Search against a closed server succeeded")
	}
}

func TestIDsAreBase64URL(t *testing.T) {
	_, srv := newFakeMeili(t, "")
	e, _ := meilisearch.New(srv.URL, meilisearch.WithWaitForTasks(time.Second), meilisearch.WithPollInterval(time.Millisecond))
	ix := e.Index("docs")
	const odd = "a/b c?d=ü"
	if err := ix.Upsert(t.Context(), search.Document{ID: odd, Text: "odd"}); err != nil {
		t.Fatal(err)
	}
	res, err := ix.Search(t.Context(), search.Query{})
	if err != nil || len(res.Hits) != 1 || res.Hits[0].ID != odd || res.Hits[0].Document.ID != odd {
		t.Fatalf("hits = %+v, err %v", res.Hits, err)
	}
}
