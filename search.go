// Package search is a full-text search abstraction: documents go into named
// indexes, and queries come back as ranked, filtered, faceted, paginated
// results. Engines in sibling packages implement it over SQL (search/nock) or
// Meilisearch (search/meilisearch); search/searchtest has an in-memory engine
// and a contract suite for any Engine. This package imports only the
// standard library.
package search

import (
	"context"
	"errors"
	"fmt"
	"math"
	"reflect"
	"regexp"
	"time"
)

// Errors returned by engines and the Manager.
var (
	ErrInvalidIndexName = errors.New("search: invalid index name")
	ErrInvalidField     = errors.New("search: invalid field name")
	ErrEmptyID          = errors.New("search: document id is empty")
)

// Document is one searchable record.
//
// Text is the full-text body. String values in Fields (and string elements
// of slice values) are searched as well. Fields also drive filters, facets,
// and sorting. Metadata is stored and returned with hits, and is never
// searched or filtered.
type Document struct {
	ID       string         `json:"id"`
	Fields   map[string]any `json:"fields,omitempty"`
	Text     string         `json:"text,omitempty"`
	Metadata map[string]any `json:"metadata,omitempty"`
}

// Searchable is a record that knows its index and how to become a Document.
type Searchable interface {
	SearchIndex() string
	ToSearchDocument() Document
}

// SortKey orders results by a document field. The field "_score" sorts by
// relevance.
type SortKey struct {
	Field string
	Desc  bool
}

// ScoreField is the SortKey field that means relevance.
const ScoreField = "_score"

// Query describes a search.
//
// Text is matched as a set of words that must all occur; empty Text matches
// every document. Each Filters entry restricts a field: a scalar value
// matches documents whose field equals it (or, for a slice field, contains
// it), and a slice value matches any of its elements. Entries are ANDed.
// Facets names the fields to count over the whole filtered result set, not
// only the requested page.
//
// Page is 1-based. Zero Page and PerPage mean page 1 and DefaultPerPage.
// HighlightFields names the fields to highlight ("text" is Document.Text);
// the tags default to <em> and </em>.
type Query struct {
	Text             string
	Filters          map[string]any
	Facets           []string
	Sort             []SortKey
	Page             int
	PerPage          int
	HighlightFields  []string
	HighlightPreTag  string
	HighlightPostTag string
}

// Pagination and highlighting defaults.
const (
	DefaultPerPage   = 20
	MaxPerPage       = 1000
	DefaultPreTag    = "<em>"
	DefaultPostTag   = "</em>"
	HighlightTextKey = "text"
)

// Normalize returns q with defaults applied and bounds enforced.
func (q Query) Normalize() Query {
	if q.Page < 1 {
		q.Page = 1
	}
	if q.PerPage < 1 {
		q.PerPage = DefaultPerPage
	}
	q.PerPage = min(q.PerPage, MaxPerPage)
	if q.HighlightPreTag == "" {
		q.HighlightPreTag = DefaultPreTag
	}
	if q.HighlightPostTag == "" {
		q.HighlightPostTag = DefaultPostTag
	}
	return q
}

// Offset returns the number of hits before the page of a normalized query.
func (q Query) Offset() int { return (q.Page - 1) * q.PerPage }

// Validate reports an invalid field name in the filters, facets, sort keys,
// or highlight fields.
func (q Query) Validate() error {
	for f := range q.Filters {
		if err := ValidField(f); err != nil {
			return err
		}
	}
	for _, f := range q.Facets {
		if err := ValidField(f); err != nil {
			return err
		}
	}
	for _, s := range q.Sort {
		if s.Field != ScoreField {
			if err := ValidField(s.Field); err != nil {
				return err
			}
		}
	}
	for _, f := range q.HighlightFields {
		if err := ValidField(f); err != nil {
			return err
		}
	}
	return nil
}

// FacetCount is one value of a facet and the number of matching documents
// that have it. Values are formatted with fmt.Sprint.
type FacetCount struct {
	Value string
	Count int64
}

// Hit is one matching document.
type Hit struct {
	ID         string
	Score      float64
	Document   Document
	Highlights map[string]string
}

// Result is one page of search results.
type Result struct {
	Hits       []Hit
	Total      int64
	Page       int
	PerPage    int
	TotalPages int
	Facets     map[string][]FacetCount
	Took       time.Duration
}

// Engine is a search backend holding named indexes.
type Engine interface {
	// Index returns the index called name. It does not contact the backend;
	// an invalid name makes the Index's methods fail with ErrInvalidIndexName.
	Index(name string) Index
	// DeleteIndex removes the index and all its documents.
	DeleteIndex(ctx context.Context, name string) error
	Close() error
}

// Index is one named collection of documents.
type Index interface {
	// Upsert inserts docs, replacing documents with the same ID.
	Upsert(ctx context.Context, docs ...Document) error
	// Delete removes the documents with ids; unknown ids are ignored.
	Delete(ctx context.Context, ids ...string) error
	// Flush removes every document and keeps the index.
	Flush(ctx context.Context) error
	Search(ctx context.Context, q Query) (Result, error)
}

var (
	indexNameRE = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9_-]{0,63}$`)
	fieldRE     = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_-]{0,63}(\.[A-Za-z_][A-Za-z0-9_-]{0,63})*$`)
)

// ValidIndexName reports whether name is a legal index name: 1 to 64
// letters, digits, '_' or '-', starting with a letter or digit.
func ValidIndexName(name string) error {
	if !indexNameRE.MatchString(name) {
		return fmt.Errorf("%w: %q", ErrInvalidIndexName, name)
	}
	return nil
}

// ValidField reports whether name is a legal field name: dot-separated
// segments of letters, digits, '_' and '-', each starting with a letter or
// '_'. "text" is allowed here because it also names the body in highlights.
func ValidField(name string) error {
	if !fieldRE.MatchString(name) {
		return fmt.Errorf("%w: %q", ErrInvalidField, name)
	}
	return nil
}

// Validate reports a document an engine must refuse: an empty ID or an
// invalid field name.
func (d Document) Validate() error {
	if d.ID == "" {
		return ErrEmptyID
	}
	for f := range d.Fields {
		if err := ValidField(f); err != nil {
			return err
		}
	}
	return nil
}

// FilterValues returns the scalar values a Query.Filters entry matches: v
// itself for a scalar, or the elements of a slice. Scalars are normalized to
// string, bool, int64 or float64. A nil value, a nested slice, a map, or any
// other type is an error.
func FilterValues(v any) ([]any, error) {
	rv := reflect.ValueOf(v)
	if !rv.IsValid() {
		return nil, errors.New("search: nil filter value")
	}
	if rv.Kind() == reflect.Slice || rv.Kind() == reflect.Array {
		out := make([]any, 0, rv.Len())
		for i := range rv.Len() {
			s, err := filterScalar(rv.Index(i))
			if err != nil {
				return nil, err
			}
			out = append(out, s)
		}
		return out, nil
	}
	s, err := filterScalar(rv)
	if err != nil {
		return nil, err
	}
	return []any{s}, nil
}

func filterScalar(rv reflect.Value) (any, error) {
	for rv.Kind() == reflect.Interface || rv.Kind() == reflect.Pointer {
		if rv.IsNil() {
			return nil, errors.New("search: nil filter value")
		}
		rv = rv.Elem()
	}
	switch rv.Kind() {
	case reflect.String:
		return rv.String(), nil
	case reflect.Bool:
		return rv.Bool(), nil
	case reflect.Int, reflect.Int8, reflect.Int16, reflect.Int32, reflect.Int64:
		return rv.Int(), nil
	case reflect.Uint, reflect.Uint8, reflect.Uint16, reflect.Uint32, reflect.Uint64:
		u := rv.Uint()
		if u > math.MaxInt64 {
			return float64(u), nil
		}
		return int64(u), nil
	case reflect.Float32, reflect.Float64:
		return rv.Float(), nil
	}
	return nil, fmt.Errorf("search: unsupported filter value type %s", rv.Type())
}
