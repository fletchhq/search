// Package searchtest has an in-memory search.Engine and a contract suite
// that every search.Engine must pass.
package searchtest

import (
	"cmp"
	"context"
	"encoding/json"
	"fmt"
	"slices"
	"sync"
	"time"

	"github.com/fletchhq/search"
)

// FakeEngine is an in-memory search.Engine. It matches whole words
// (search.Tokens) over Document.Text and string fields, scores by word
// frequency, and supports filters, facets, sorting, highlights and
// pagination. It is safe for concurrent use.
type FakeEngine struct {
	mu      sync.RWMutex
	indexes map[string]map[string]search.Document
}

var _ search.Engine = (*FakeEngine)(nil)

// NewFakeEngine returns an empty FakeEngine.
func NewFakeEngine() *FakeEngine {
	return &FakeEngine{indexes: map[string]map[string]search.Document{}}
}

// Index implements search.Engine.
func (e *FakeEngine) Index(name string) search.Index { return &fakeIndex{e: e, name: name} }

// DeleteIndex implements search.Engine.
func (e *FakeEngine) DeleteIndex(ctx context.Context, name string) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if err := search.ValidIndexName(name); err != nil {
		return err
	}
	e.mu.Lock()
	defer e.mu.Unlock()
	delete(e.indexes, name)
	return nil
}

// Close implements search.Engine.
func (e *FakeEngine) Close() error { return nil }

type fakeIndex struct {
	e    *FakeEngine
	name string
}

func (i *fakeIndex) Upsert(ctx context.Context, docs ...search.Document) error {
	if err := i.check(ctx); err != nil {
		return err
	}
	norm := make([]search.Document, len(docs))
	for n, d := range docs {
		if err := d.Validate(); err != nil {
			return err
		}
		c, err := Normalize(d)
		if err != nil {
			return err
		}
		norm[n] = c
	}
	i.e.mu.Lock()
	defer i.e.mu.Unlock()
	m := i.e.indexes[i.name]
	if m == nil {
		m = map[string]search.Document{}
		i.e.indexes[i.name] = m
	}
	for _, d := range norm {
		m[d.ID] = d
	}
	return nil
}

func (i *fakeIndex) Delete(ctx context.Context, ids ...string) error {
	if err := i.check(ctx); err != nil {
		return err
	}
	i.e.mu.Lock()
	defer i.e.mu.Unlock()
	for _, id := range ids {
		delete(i.e.indexes[i.name], id)
	}
	return nil
}

func (i *fakeIndex) Flush(ctx context.Context) error {
	if err := i.check(ctx); err != nil {
		return err
	}
	i.e.mu.Lock()
	defer i.e.mu.Unlock()
	clear(i.e.indexes[i.name])
	return nil
}

func (i *fakeIndex) check(ctx context.Context) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	return search.ValidIndexName(i.name)
}

type scored struct {
	doc   search.Document
	score float64
}

func (i *fakeIndex) Search(ctx context.Context, q search.Query) (search.Result, error) {
	start := time.Now()
	if err := i.check(ctx); err != nil {
		return search.Result{}, err
	}
	if err := q.Validate(); err != nil {
		return search.Result{}, err
	}
	q = q.Normalize()
	filters, err := normalizeFilters(q.Filters)
	if err != nil {
		return search.Result{}, err
	}
	terms := search.Tokens(q.Text)

	i.e.mu.RLock()
	var matched []scored
	for _, d := range i.e.indexes[i.name] {
		score, ok := match(d, terms)
		if ok && matchFilters(d, filters) {
			matched = append(matched, scored{d, score})
		}
	}
	i.e.mu.RUnlock()

	slices.SortFunc(matched, func(a, b scored) int { return compareScored(a, b, q.Sort, len(terms) > 0) })

	res := search.Result{
		Total:   int64(len(matched)),
		Page:    q.Page,
		PerPage: q.PerPage,
		Hits:    []search.Hit{},
	}
	res.TotalPages = int((res.Total + int64(q.PerPage) - 1) / int64(q.PerPage))
	if len(q.Facets) > 0 {
		res.Facets = facets(matched, q.Facets)
	}
	lo := min(q.Offset(), len(matched))
	hi := min(lo+q.PerPage, len(matched))
	for _, m := range matched[lo:hi] {
		res.Hits = append(res.Hits, search.Hit{
			ID:         m.doc.ID,
			Score:      m.score,
			Document:   m.doc,
			Highlights: highlights(m.doc, q, terms),
		})
	}
	res.Took = time.Since(start)
	return res, nil
}

// Normalize returns d as a JSON round trip makes it: numbers become float64
// and containers become map[string]any and []any. Engines that store JSON
// return documents in this shape.
func Normalize(d search.Document) (search.Document, error) {
	b, err := json.Marshal(d)
	if err != nil {
		return search.Document{}, fmt.Errorf("searchtest: encode document %q: %w", d.ID, err)
	}
	var out search.Document
	if err := json.Unmarshal(b, &out); err != nil {
		return search.Document{}, err
	}
	return out, nil
}

func normalizeFilters(f map[string]any) (map[string][]any, error) {
	out := make(map[string][]any, len(f))
	for k, v := range f {
		b, err := json.Marshal(v)
		if err != nil {
			return nil, fmt.Errorf("searchtest: encode filter %q: %w", k, err)
		}
		var nv any
		if err := json.Unmarshal(b, &nv); err != nil {
			return nil, err
		}
		if list, ok := nv.([]any); ok {
			out[k] = list
		} else {
			out[k] = []any{nv}
		}
	}
	return out, nil
}

func match(d search.Document, terms []string) (float64, bool) {
	if len(terms) == 0 {
		return 0, true
	}
	counts := map[string]int{}
	for _, s := range d.SearchableStrings() {
		for _, t := range search.Tokens(s) {
			counts[t]++
		}
	}
	var score float64
	for _, t := range terms {
		n := counts[t]
		if n == 0 {
			return 0, false
		}
		score += float64(n)
	}
	return score, true
}

func fieldValues(d search.Document, field string) []any {
	v, ok := d.Fields[field]
	if !ok || v == nil {
		return nil
	}
	if list, ok := v.([]any); ok {
		return list
	}
	return []any{v}
}

func matchFilters(d search.Document, filters map[string][]any) bool {
	for field, want := range filters {
		have := fieldValues(d, field)
		if !slices.ContainsFunc(have, func(h any) bool { return slices.Contains(want, h) }) {
			return false
		}
	}
	return true
}

func facets(matched []scored, fields []string) map[string][]search.FacetCount {
	out := map[string][]search.FacetCount{}
	for _, f := range fields {
		counts := map[string]int64{}
		for _, m := range matched {
			for _, v := range fieldValues(m.doc, f) {
				counts[fmt.Sprint(v)]++
			}
		}
		if len(counts) == 0 {
			continue
		}
		list := make([]search.FacetCount, 0, len(counts))
		for v, c := range counts {
			list = append(list, search.FacetCount{Value: v, Count: c})
		}
		slices.SortFunc(list, func(a, b search.FacetCount) int {
			return cmp.Or(cmp.Compare(b.Count, a.Count), cmp.Compare(a.Value, b.Value))
		})
		out[f] = list
	}
	return out
}

func compareScored(a, b scored, keys []search.SortKey, ranked bool) int {
	for _, k := range keys {
		var c int
		if k.Field == search.ScoreField {
			c = cmp.Compare(a.score, b.score)
		} else {
			c = compareField(a.doc, b.doc, k.Field, k.Desc)
			if c != 0 {
				return c
			}
			continue
		}
		if k.Desc {
			c = -c
		}
		if c != 0 {
			return c
		}
	}
	if len(keys) == 0 && ranked {
		if c := cmp.Compare(b.score, a.score); c != 0 {
			return c
		}
	}
	return cmp.Compare(a.doc.ID, b.doc.ID)
}

// compareField orders by field with missing values last in either direction.
func compareField(a, b search.Document, field string, desc bool) int {
	av, bv := fieldValues(a, field), fieldValues(b, field)
	switch {
	case len(av) == 0 && len(bv) == 0:
		return 0
	case len(av) == 0:
		return 1
	case len(bv) == 0:
		return -1
	}
	c := compareAny(av[0], bv[0])
	if desc {
		c = -c
	}
	return c
}

func compareAny(a, b any) int {
	switch x := a.(type) {
	case float64:
		if y, ok := b.(float64); ok {
			return cmp.Compare(x, y)
		}
	case string:
		if y, ok := b.(string); ok {
			return cmp.Compare(x, y)
		}
	}
	return cmp.Compare(fmt.Sprint(a), fmt.Sprint(b))
}

func highlights(d search.Document, q search.Query, terms []string) map[string]string {
	if len(q.HighlightFields) == 0 || len(terms) == 0 {
		return nil
	}
	out := map[string]string{}
	for _, f := range q.HighlightFields {
		var text string
		if f == search.HighlightTextKey {
			text = d.Text
		} else if s, ok := d.Fields[f].(string); ok {
			text = s
		}
		if h := search.Highlight(text, terms, q.HighlightPreTag, q.HighlightPostTag); h != "" {
			out[f] = h
		}
	}
	if len(out) == 0 {
		return nil
	}
	return out
}
