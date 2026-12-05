// Package meilisearch is a search.Engine on a Meilisearch server, spoken to
// with net/http and encoding/json only.
//
// A search.Document is stored as {"id", "text", "fields", "metadata"}.
// Meilisearch accepts only letters, digits, '-' and '_' in document ids, so
// the id sent is the unpadded base64url of Document.ID; the engine encodes
// and decodes it, and ids of up to 383 bytes fit Meilisearch's 511-byte
// limit. Filters, facets and sorting address "fields.<name>", which the
// engine declares filterable (WithFilterable) and sortable (WithSortable)
// when it creates the index; "text" and "fields" are the searchable
// attributes, so metadata is never searched.
//
// Writes are asynchronous in Meilisearch. Without WithWaitForTasks a write
// returns once the server has queued it, and a search may not see it yet.
package meilisearch

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/fletchhq/search"
)

// Engine implements search.Engine on Meilisearch.
type Engine struct {
	base         string
	apiKey       string
	client       *http.Client
	wait         bool
	waitTimeout  time.Duration
	pollInterval time.Duration
	filterable   []string
	sortable     []string

	mu      sync.Mutex
	ensured map[string]struct{}
}

var _ search.Engine = (*Engine)(nil)

// Option configures New.
type Option func(*Engine)

// WithAPIKey authenticates requests with key as a bearer token.
func WithAPIKey(key string) Option { return func(e *Engine) { e.apiKey = key } }

// WithHTTPClient sets the client used for requests. The default has a
// 30-second timeout.
func WithHTTPClient(c *http.Client) Option { return func(e *Engine) { e.client = c } }

// WithWaitForTasks makes every write wait, up to timeout, until Meilisearch
// has processed its task, and return the task's error if it failed.
func WithWaitForTasks(timeout time.Duration) Option {
	return func(e *Engine) { e.wait, e.waitTimeout = true, timeout }
}

// WithPollInterval sets how often a waiting write polls its task. The
// default is 50ms.
func WithPollInterval(d time.Duration) Option { return func(e *Engine) { e.pollInterval = d } }

// WithFilterable declares the document fields that queries filter and facet
// on. Names are Document.Fields keys, such as "category".
func WithFilterable(fields ...string) Option {
	return func(e *Engine) { e.filterable = append(e.filterable, fields...) }
}

// WithSortable declares the document fields that queries sort by.
func WithSortable(fields ...string) Option {
	return func(e *Engine) { e.sortable = append(e.sortable, fields...) }
}

// New returns an Engine for the Meilisearch server at baseURL.
func New(baseURL string, opts ...Option) (*Engine, error) {
	u, err := url.Parse(baseURL)
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
		return nil, fmt.Errorf("meilisearch: invalid base URL %q", baseURL)
	}
	e := &Engine{
		base:         strings.TrimRight(u.String(), "/"),
		client:       &http.Client{Timeout: 30 * time.Second},
		pollInterval: 50 * time.Millisecond,
		ensured:      map[string]struct{}{},
	}
	for _, o := range opts {
		o(e)
	}
	for _, f := range slices.Concat(e.filterable, e.sortable) {
		if err := search.ValidField(f); err != nil {
			return nil, err
		}
	}
	return e, nil
}

// Close implements search.Engine.
func (e *Engine) Close() error {
	e.client.CloseIdleConnections()
	return nil
}

// Error is an error response from Meilisearch.
type Error struct {
	Status  int
	Code    string
	Type    string
	Message string
}

func (e *Error) Error() string {
	return fmt.Sprintf("meilisearch: %s (code %s, status %d)", e.Message, e.Code, e.Status)
}

// TaskError is a Meilisearch task that failed or was canceled.
type TaskError struct {
	UID    int64
	Status string
	Err    Error
}

func (e *TaskError) Error() string {
	return fmt.Sprintf("meilisearch: task %d %s: %s (code %s)", e.UID, e.Status, e.Err.Message, e.Err.Code)
}

// IndexNotFound reports whether err says the index does not exist.
func IndexNotFound(err error) bool {
	var me *Error
	return errors.As(err, &me) && me.Code == "index_not_found"
}

func (e *Engine) do(ctx context.Context, method, path string, body, out any) error {
	var rd io.Reader
	if body != nil {
		b, err := json.Marshal(body)
		if err != nil {
			return fmt.Errorf("meilisearch: encode request: %w", err)
		}
		rd = bytes.NewReader(b)
	}
	req, err := http.NewRequestWithContext(ctx, method, e.base+path, rd)
	if err != nil {
		return err
	}
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	req.Header.Set("Accept", "application/json")
	if e.apiKey != "" {
		req.Header.Set("Authorization", "Bearer "+e.apiKey)
	}
	resp, err := e.client.Do(req)
	if err != nil {
		return fmt.Errorf("meilisearch: %s %s: %w", method, path, err)
	}
	defer resp.Body.Close()
	data, err := io.ReadAll(io.LimitReader(resp.Body, 64<<20))
	if err != nil {
		return fmt.Errorf("meilisearch: read response: %w", err)
	}
	if resp.StatusCode >= 300 {
		me := &Error{Status: resp.StatusCode}
		if json.Unmarshal(data, me) != nil || me.Message == "" {
			me.Message = strings.TrimSpace(string(data))
		}
		return me
	}
	if out == nil {
		return nil
	}
	if err := json.Unmarshal(data, out); err != nil {
		return fmt.Errorf("meilisearch: decode %s %s response: %w", method, path, err)
	}
	return nil
}

// UnmarshalJSON reads Meilisearch's error body, whose keys are lower-case.
func (e *Error) UnmarshalJSON(b []byte) error {
	var raw struct {
		Message string `json:"message"`
		Code    string `json:"code"`
		Type    string `json:"type"`
	}
	if err := json.Unmarshal(b, &raw); err != nil {
		return err
	}
	e.Message, e.Code, e.Type = raw.Message, raw.Code, raw.Type
	return nil
}

type task struct {
	UID    int64  `json:"taskUid"`
	Status string `json:"status"`
	Error  *Error `json:"error"`
}

// write sends a write request and, when waiting is on or force is set,
// waits for its task.
func (e *Engine) write(ctx context.Context, force bool, method, path string, body any) error {
	var t task
	if err := e.do(ctx, method, path, body, &t); err != nil {
		return err
	}
	if !e.wait && !force {
		return nil
	}
	return e.waitTask(ctx, t.UID)
}

func (e *Engine) waitTask(ctx context.Context, uid int64) error {
	if e.waitTimeout > 0 {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, e.waitTimeout)
		defer cancel()
	}
	for {
		var t task
		if err := e.do(ctx, http.MethodGet, fmt.Sprintf("/tasks/%d", uid), nil, &t); err != nil {
			return err
		}
		switch t.Status {
		case "succeeded":
			return nil
		case "failed", "canceled":
			te := &TaskError{UID: uid, Status: t.Status}
			if t.Error != nil {
				te.Err = *t.Error
			}
			return te
		}
		select {
		case <-ctx.Done():
			return fmt.Errorf("meilisearch: waiting for task %d: %w", uid, ctx.Err())
		case <-time.After(e.pollInterval):
		}
	}
}

// EnsureIndex creates the index called name if it does not exist and applies
// the searchable, filterable and sortable attribute settings. It always
// waits for Meilisearch to finish.
func (e *Engine) EnsureIndex(ctx context.Context, name string) error {
	if err := search.ValidIndexName(name); err != nil {
		return err
	}
	e.mu.Lock()
	_, ok := e.ensured[name]
	e.mu.Unlock()
	if ok {
		return nil
	}
	path := "/indexes/" + name
	err := e.do(ctx, http.MethodGet, path, nil, nil)
	if IndexNotFound(err) {
		err = e.write(ctx, true, http.MethodPost, "/indexes", map[string]string{"uid": name, "primaryKey": "id"})
	}
	if err != nil {
		return err
	}
	settings := map[string]any{
		"searchableAttributes": []string{"text", "fields"},
		"filterableAttributes": prefixed(e.filterable),
		"sortableAttributes":   prefixed(e.sortable),
	}
	if err := e.write(ctx, true, http.MethodPatch, path+"/settings", settings); err != nil {
		return err
	}
	e.mu.Lock()
	e.ensured[name] = struct{}{}
	e.mu.Unlock()
	return nil
}

func prefixed(fields []string) []string {
	out := make([]string, len(fields))
	for i, f := range fields {
		out[i] = "fields." + f
	}
	return out
}

// Index implements search.Engine.
func (e *Engine) Index(name string) search.Index { return &index{e: e, name: name} }

// DeleteIndex implements search.Engine. An index that does not exist is not
// an error.
func (e *Engine) DeleteIndex(ctx context.Context, name string) error {
	if err := search.ValidIndexName(name); err != nil {
		return err
	}
	err := e.write(ctx, false, http.MethodDelete, "/indexes/"+name, nil)
	if err != nil && !IndexNotFound(err) {
		return err
	}
	e.mu.Lock()
	delete(e.ensured, name)
	e.mu.Unlock()
	return nil
}

type index struct {
	e    *Engine
	name string
}

var _ search.Index = (*index)(nil)

const batchSize = 1000

func encodeID(id string) string { return base64.RawURLEncoding.EncodeToString([]byte(id)) }

func decodeID(id string) (string, error) {
	b, err := base64.RawURLEncoding.DecodeString(id)
	if err != nil {
		return "", fmt.Errorf("meilisearch: document id %q is not base64url: %w", id, err)
	}
	return string(b), nil
}

type wireDoc struct {
	ID       string         `json:"id"`
	Text     string         `json:"text"`
	Fields   map[string]any `json:"fields,omitempty"`
	Metadata map[string]any `json:"metadata,omitempty"`
}

func (ix *index) prepare(ctx context.Context) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	return ix.e.EnsureIndex(ctx, ix.name)
}

func (ix *index) Upsert(ctx context.Context, docs ...search.Document) error {
	if err := ix.prepare(ctx); err != nil {
		return err
	}
	wire := make([]wireDoc, len(docs))
	for i, d := range docs {
		if err := d.Validate(); err != nil {
			return err
		}
		wire[i] = wireDoc{ID: encodeID(d.ID), Text: d.Text, Fields: d.Fields, Metadata: d.Metadata}
	}
	for chunk := range slices.Chunk(wire, batchSize) {
		if err := ix.e.write(ctx, false, http.MethodPost, "/indexes/"+ix.name+"/documents?primaryKey=id", chunk); err != nil {
			return err
		}
	}
	return nil
}

func (ix *index) Delete(ctx context.Context, ids ...string) error {
	if err := ix.prepare(ctx); err != nil {
		return err
	}
	enc := make([]string, len(ids))
	for i, id := range ids {
		enc[i] = encodeID(id)
	}
	for chunk := range slices.Chunk(enc, batchSize) {
		if err := ix.e.write(ctx, false, http.MethodPost, "/indexes/"+ix.name+"/documents/delete-batch", chunk); err != nil {
			return err
		}
	}
	return nil
}

func (ix *index) Flush(ctx context.Context) error {
	if err := ix.prepare(ctx); err != nil {
		return err
	}
	return ix.e.write(ctx, false, http.MethodDelete, "/indexes/"+ix.name+"/documents", nil)
}

// SearchRequest is the body of POST /indexes/{uid}/search for q.
func SearchRequest(q search.Query) (map[string]any, error) {
	if err := q.Validate(); err != nil {
		return nil, err
	}
	q = q.Normalize()
	req := map[string]any{
		"q":                q.Text,
		"page":             q.Page,
		"hitsPerPage":      q.PerPage,
		"showRankingScore": true,
	}
	var filters []string
	for _, field := range sortedKeys(q.Filters) {
		vals, err := search.FilterValues(q.Filters[field])
		if err != nil {
			return nil, fmt.Errorf("meilisearch: filter %q: %w", field, err)
		}
		lits := make([]string, len(vals))
		for i, v := range vals {
			b, err := json.Marshal(v)
			if err != nil {
				return nil, err
			}
			lits[i] = string(b)
		}
		switch len(lits) {
		case 0:
			return nil, fmt.Errorf("meilisearch: filter %q: empty list", field)
		case 1:
			filters = append(filters, "fields."+field+" = "+lits[0])
		default:
			filters = append(filters, "fields."+field+" IN ["+strings.Join(lits, ", ")+"]")
		}
	}
	if len(filters) > 0 {
		req["filter"] = filters
	}
	if len(q.Facets) > 0 {
		req["facets"] = prefixed(q.Facets)
	}
	var sorts []string
	for _, k := range q.Sort {
		if k.Field == search.ScoreField {
			continue
		}
		dir := "asc"
		if k.Desc {
			dir = "desc"
		}
		sorts = append(sorts, "fields."+k.Field+":"+dir)
	}
	if len(sorts) > 0 {
		req["sort"] = sorts
	}
	if len(q.HighlightFields) > 0 {
		attrs := make([]string, len(q.HighlightFields))
		for i, f := range q.HighlightFields {
			attrs[i] = highlightAttr(f)
		}
		req["attributesToHighlight"] = attrs
		req["highlightPreTag"] = q.HighlightPreTag
		req["highlightPostTag"] = q.HighlightPostTag
	}
	return req, nil
}

func highlightAttr(field string) string {
	if field == search.HighlightTextKey {
		return field
	}
	return "fields." + field
}

func sortedKeys(m map[string]any) []string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	slices.Sort(keys)
	return keys
}

type searchResponse struct {
	Hits []struct {
		wireDoc
		Formatted struct {
			Text   string         `json:"text"`
			Fields map[string]any `json:"fields"`
		} `json:"_formatted"`
		Score float64 `json:"_rankingScore"`
	} `json:"hits"`
	TotalHits  int64                       `json:"totalHits"`
	TotalPages int                         `json:"totalPages"`
	Page       int                         `json:"page"`
	PerPage    int                         `json:"hitsPerPage"`
	Facets     map[string]map[string]int64 `json:"facetDistribution"`
}

func (ix *index) Search(ctx context.Context, q search.Query) (search.Result, error) {
	start := time.Now()
	if err := ix.prepare(ctx); err != nil {
		return search.Result{}, err
	}
	req, err := SearchRequest(q)
	if err != nil {
		return search.Result{}, err
	}
	q = q.Normalize()
	var resp searchResponse
	if err := ix.e.do(ctx, http.MethodPost, "/indexes/"+ix.name+"/search", req, &resp); err != nil {
		return search.Result{}, err
	}
	res := search.Result{
		Hits:       make([]search.Hit, 0, len(resp.Hits)),
		Total:      resp.TotalHits,
		Page:       resp.Page,
		PerPage:    resp.PerPage,
		TotalPages: resp.TotalPages,
	}
	for _, h := range resp.Hits {
		id, err := decodeID(h.ID)
		if err != nil {
			return search.Result{}, err
		}
		hit := search.Hit{
			ID:    id,
			Score: h.Score,
			Document: search.Document{
				ID: id, Text: h.Text, Fields: nilIfEmpty(h.Fields), Metadata: nilIfEmpty(h.Metadata),
			},
		}
		for _, f := range q.HighlightFields {
			var got string
			if f == search.HighlightTextKey {
				got = h.Formatted.Text
			} else if s, ok := h.Formatted.Fields[f].(string); ok {
				got = s
			}
			if strings.Contains(got, q.HighlightPreTag) {
				if hit.Highlights == nil {
					hit.Highlights = map[string]string{}
				}
				hit.Highlights[f] = got
			}
		}
		res.Hits = append(res.Hits, hit)
	}
	for attr, counts := range resp.Facets {
		field, ok := strings.CutPrefix(attr, "fields.")
		if !ok || len(counts) == 0 {
			continue
		}
		list := make([]search.FacetCount, 0, len(counts))
		for v, c := range counts {
			list = append(list, search.FacetCount{Value: v, Count: c})
		}
		slices.SortFunc(list, func(a, b search.FacetCount) int {
			if a.Count != b.Count {
				return int(b.Count - a.Count)
			}
			return strings.Compare(a.Value, b.Value)
		})
		if res.Facets == nil {
			res.Facets = map[string][]search.FacetCount{}
		}
		res.Facets[field] = list
	}
	res.Took = time.Since(start)
	return res, nil
}

func nilIfEmpty(m map[string]any) map[string]any {
	if len(m) == 0 {
		return nil
	}
	return m
}
