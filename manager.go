package search

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
)

// Manager indexes and searches Searchable records through an Engine.
type Manager struct {
	engine Engine
}

// NewManager returns a Manager over engine.
func NewManager(engine Engine) *Manager { return &Manager{engine: engine} }

// Engine returns the Manager's engine.
func (m *Manager) Engine() Engine { return m.engine }

// IndexRecord upserts the document of r into its index.
func (m *Manager) IndexRecord(ctx context.Context, r Searchable) error {
	return m.IndexBatch(ctx, r)
}

// IndexBatch upserts records, one Upsert per index.
func (m *Manager) IndexBatch(ctx context.Context, records ...Searchable) error {
	var order []string
	byIndex := map[string][]Document{}
	for _, r := range records {
		name := r.SearchIndex()
		if _, ok := byIndex[name]; !ok {
			order = append(order, name)
		}
		byIndex[name] = append(byIndex[name], r.ToSearchDocument())
	}
	var errs []error
	for _, name := range order {
		if err := m.engine.Index(name).Upsert(ctx, byIndex[name]...); err != nil {
			errs = append(errs, fmt.Errorf("index %q: %w", name, err))
		}
	}
	return errors.Join(errs...)
}

// DeleteRecord removes the document of r from its index.
func (m *Manager) DeleteRecord(ctx context.Context, r Searchable) error {
	return m.engine.Index(r.SearchIndex()).Delete(ctx, r.ToSearchDocument().ID)
}

// Search runs q on the index called name.
func (m *Manager) Search(ctx context.Context, name string, q Query) (Result, error) {
	return m.engine.Index(name).Search(ctx, q)
}

// TypedResult is a Result with each hit decoded into T. Items[i] belongs to
// Result.Hits[i].
type TypedResult[T any] struct {
	Result
	Items []T
}

// Search runs q on the index called name and decodes every hit with decode.
// A nil decode unmarshals Document.Fields into T through JSON, with the ID
// available under the field "id" only if the Fields hold it.
func Search[T any](ctx context.Context, m *Manager, name string, q Query, decode func(Hit) (T, error)) (TypedResult[T], error) {
	if decode == nil {
		decode = DecodeFields[T]
	}
	res, err := m.Search(ctx, name, q)
	if err != nil {
		return TypedResult[T]{}, err
	}
	out := TypedResult[T]{Result: res, Items: make([]T, 0, len(res.Hits))}
	for _, h := range res.Hits {
		v, err := decode(h)
		if err != nil {
			return TypedResult[T]{}, fmt.Errorf("search: decode hit %q: %w", h.ID, err)
		}
		out.Items = append(out.Items, v)
	}
	return out, nil
}

// DecodeFields unmarshals the Fields of h's document into T through JSON.
func DecodeFields[T any](h Hit) (T, error) {
	var v T
	b, err := json.Marshal(h.Document.Fields)
	if err != nil {
		return v, err
	}
	err = json.Unmarshal(b, &v)
	return v, err
}
