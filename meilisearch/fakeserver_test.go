package meilisearch_test

import (
	"encoding/base64"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"regexp"
	"strings"
	"sync"
	"testing"

	"github.com/fletchhq/search"
	"github.com/fletchhq/search/searchtest"
)

// fakeMeili speaks the subset of the Meilisearch HTTP API the engine uses,
// on top of searchtest.FakeEngine. It checks the wire format: ids must be
// Meilisearch-safe, filters and sorts must parse, and the API key must match.
type fakeMeili struct {
	t      *testing.T
	key    string
	engine *searchtest.FakeEngine

	mu         sync.Mutex
	indexes    map[string]bool
	settings   map[string]map[string]any
	tasks      map[int64]*fakeTask
	nextTask   int64
	failWrites bool
	requests   []string
	polls      map[int64]int
}

type fakeTask struct {
	status string
	err    map[string]string
}

func newFakeMeili(t *testing.T, key string) (*fakeMeili, *httptest.Server) {
	t.Helper()
	f := &fakeMeili{
		t: t, key: key, engine: searchtest.NewFakeEngine(),
		indexes: map[string]bool{}, settings: map[string]map[string]any{},
		tasks: map[int64]*fakeTask{}, polls: map[int64]int{},
	}
	srv := httptest.NewServer(f)
	t.Cleanup(srv.Close)
	return f, srv
}

var safeID = regexp.MustCompile(`^[A-Za-z0-9_-]{1,511}$`)

func (f *fakeMeili) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.requests = append(f.requests, r.Method+" "+r.URL.Path)
	if f.key != "" && r.Header.Get("Authorization") != "Bearer "+f.key {
		f.fail(w, 401, "invalid_api_key", "The provided API key is invalid.")
		return
	}
	parts := strings.Split(strings.Trim(r.URL.Path, "/"), "/")
	switch {
	case len(parts) == 2 && parts[0] == "tasks" && r.Method == http.MethodGet:
		f.getTask(w, parts[1])
	case len(parts) == 1 && parts[0] == "indexes" && r.Method == http.MethodPost:
		var body struct{ UID, PrimaryKey string }
		decode(f.t, r, &body)
		f.indexes[body.UID] = true
		f.accept(w, "succeeded")
	case len(parts) == 2 && parts[0] == "indexes":
		f.index(w, r, parts[1])
	case len(parts) >= 3 && parts[0] == "indexes":
		f.indexOp(w, r, parts[1], strings.Join(parts[2:], "/"))
	default:
		f.fail(w, 404, "not_found", "no route "+r.URL.Path)
	}
}

func (f *fakeMeili) index(w http.ResponseWriter, r *http.Request, uid string) {
	switch r.Method {
	case http.MethodGet:
		if !f.indexes[uid] {
			f.fail(w, 404, "index_not_found", "Index `"+uid+"` not found.")
			return
		}
		writeJSON(w, 200, map[string]string{"uid": uid})
	case http.MethodDelete:
		if !f.indexes[uid] {
			f.fail(w, 404, "index_not_found", "Index `"+uid+"` not found.")
			return
		}
		delete(f.indexes, uid)
		_ = f.engine.DeleteIndex(r.Context(), uid)
		f.accept(w, "succeeded")
	default:
		f.fail(w, 405, "bad_method", r.Method)
	}
}

func (f *fakeMeili) indexOp(w http.ResponseWriter, r *http.Request, uid, op string) {
	if !f.indexes[uid] {
		f.fail(w, 404, "index_not_found", "Index `"+uid+"` not found.")
		return
	}
	ix := f.engine.Index(uid)
	ctx := r.Context()
	switch {
	case op == "settings" && r.Method == http.MethodPatch:
		var s map[string]any
		decode(f.t, r, &s)
		f.settings[uid] = s
		f.accept(w, "succeeded")
	case op == "documents" && r.Method == http.MethodPost:
		if r.URL.Query().Get("primaryKey") != "id" {
			f.fail(w, 400, "bad_primary_key", "primaryKey must be id")
			return
		}
		var docs []struct {
			ID       string         `json:"id"`
			Text     string         `json:"text"`
			Fields   map[string]any `json:"fields"`
			Metadata map[string]any `json:"metadata"`
		}
		decode(f.t, r, &docs)
		if f.failWrites {
			f.accept(w, "failed")
			return
		}
		for _, d := range docs {
			id := f.realID(d.ID)
			if err := ix.Upsert(ctx, search.Document{ID: id, Text: d.Text, Fields: d.Fields, Metadata: d.Metadata}); err != nil {
				f.fail(w, 400, "invalid_document", err.Error())
				return
			}
		}
		f.accept(w, "succeeded")
	case op == "documents/delete-batch" && r.Method == http.MethodPost:
		var ids []string
		decode(f.t, r, &ids)
		for i := range ids {
			ids[i] = f.realID(ids[i])
		}
		_ = ix.Delete(ctx, ids...)
		f.accept(w, "succeeded")
	case op == "documents" && r.Method == http.MethodDelete:
		_ = ix.Flush(ctx)
		f.accept(w, "succeeded")
	case op == "search" && r.Method == http.MethodPost:
		f.search(w, r, ix)
	default:
		f.fail(w, 404, "not_found", r.Method+" "+op)
	}
}

func (f *fakeMeili) realID(wire string) string {
	if !safeID.MatchString(wire) {
		f.t.Errorf("document id %q is not Meilisearch-safe", wire)
	}
	b, err := base64.RawURLEncoding.DecodeString(wire)
	if err != nil {
		f.t.Errorf("document id %q is not base64url: %v", wire, err)
	}
	return string(b)
}

var filterRE = regexp.MustCompile(`^fields\.([A-Za-z0-9_.-]+) (=|IN) (.+)$`)

func (f *fakeMeili) search(w http.ResponseWriter, r *http.Request, ix search.Index) {
	var req struct {
		Q                     string   `json:"q"`
		Filter                []string `json:"filter"`
		Facets                []string `json:"facets"`
		Sort                  []string `json:"sort"`
		Page                  int      `json:"page"`
		HitsPerPage           int      `json:"hitsPerPage"`
		AttributesToHighlight []string `json:"attributesToHighlight"`
		HighlightPreTag       string   `json:"highlightPreTag"`
		HighlightPostTag      string   `json:"highlightPostTag"`
	}
	decode(f.t, r, &req)
	q := search.Query{
		Text: req.Q, Page: req.Page, PerPage: req.HitsPerPage,
		HighlightPreTag: req.HighlightPreTag, HighlightPostTag: req.HighlightPostTag,
		Filters: map[string]any{},
	}
	for _, flt := range req.Filter {
		m := filterRE.FindStringSubmatch(flt)
		if m == nil {
			f.fail(w, 400, "invalid_search_filter", "cannot parse "+flt)
			return
		}
		var v any
		if err := json.Unmarshal([]byte(m[3]), &v); err != nil {
			f.fail(w, 400, "invalid_search_filter", "bad literal in "+flt)
			return
		}
		if m[2] == "=" {
			if _, isList := v.([]any); isList {
				f.fail(w, 400, "invalid_search_filter", "= with a list: "+flt)
				return
			}
		} else if _, isList := v.([]any); !isList {
			f.fail(w, 400, "invalid_search_filter", "IN without a list: "+flt)
			return
		}
		q.Filters[m[1]] = v
	}
	for _, fa := range req.Facets {
		name, ok := strings.CutPrefix(fa, "fields.")
		if !ok {
			f.fail(w, 400, "invalid_search_facets", fa)
			return
		}
		q.Facets = append(q.Facets, name)
	}
	for _, s := range req.Sort {
		spec, ok := strings.CutPrefix(s, "fields.")
		name, dir, ok2 := strings.Cut(spec, ":")
		if !ok || !ok2 || (dir != "asc" && dir != "desc") {
			f.fail(w, 400, "invalid_search_sort", s)
			return
		}
		q.Sort = append(q.Sort, search.SortKey{Field: name, Desc: dir == "desc"})
	}
	for _, a := range req.AttributesToHighlight {
		q.HighlightFields = append(q.HighlightFields, strings.TrimPrefix(a, "fields."))
	}
	res, err := ix.Search(r.Context(), q)
	if err != nil {
		f.fail(w, 400, "invalid_search", err.Error())
		return
	}
	hits := []map[string]any{}
	for _, h := range res.Hits {
		d := h.Document
		hit := map[string]any{
			"id": base64.RawURLEncoding.EncodeToString([]byte(d.ID)), "text": d.Text,
			"_rankingScore": h.Score,
		}
		if d.Fields != nil {
			hit["fields"] = d.Fields
		}
		if d.Metadata != nil {
			hit["metadata"] = d.Metadata
		}
		if len(h.Highlights) > 0 {
			ff := map[string]any{}
			formatted := map[string]any{"fields": ff}
			for k, v := range h.Highlights {
				if k == "text" {
					formatted["text"] = v
				} else {
					ff[k] = v
				}
			}
			hit["_formatted"] = formatted
		}
		hits = append(hits, hit)
	}
	dist := map[string]map[string]int64{}
	for field, counts := range res.Facets {
		m := map[string]int64{}
		for _, c := range counts {
			m[c.Value] = c.Count
		}
		dist["fields."+field] = m
	}
	writeJSON(w, 200, map[string]any{
		"hits": hits, "totalHits": res.Total, "totalPages": res.TotalPages,
		"page": res.Page, "hitsPerPage": res.PerPage, "facetDistribution": dist,
	})
}

func (f *fakeMeili) accept(w http.ResponseWriter, final string) {
	f.nextTask++
	t := &fakeTask{status: final}
	if final == "failed" {
		t.err = map[string]string{"message": "document rejected", "code": "invalid_document", "type": "invalid_request"}
	}
	f.tasks[f.nextTask] = t
	writeJSON(w, 202, map[string]any{"taskUid": f.nextTask, "status": "enqueued"})
}

func (f *fakeMeili) getTask(w http.ResponseWriter, id string) {
	var uid int64
	if _, err := fmt.Sscan(id, &uid); err != nil || f.tasks[uid] == nil {
		f.fail(w, 404, "task_not_found", "no task "+id)
		return
	}
	f.polls[uid]++
	t := f.tasks[uid]
	status := t.status
	if f.polls[uid] == 1 {
		status = "processing"
	}
	body := map[string]any{"uid": uid, "status": status}
	if status == "failed" {
		body["error"] = t.err
	}
	writeJSON(w, 200, body)
}

func (f *fakeMeili) fail(w http.ResponseWriter, status int, code, msg string) {
	writeJSON(w, status, map[string]string{"message": msg, "code": code, "type": "invalid_request", "link": "https://docs.meilisearch.com/errors#" + code})
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

func decode(t *testing.T, r *http.Request, v any) {
	t.Helper()
	if r.Header.Get("Content-Type") != "application/json" {
		t.Errorf("%s %s Content-Type = %q", r.Method, r.URL.Path, r.Header.Get("Content-Type"))
	}
	if err := json.NewDecoder(r.Body).Decode(v); err != nil {
		t.Errorf("decode %s %s: %v", r.Method, r.URL.Path, err)
	}
}
