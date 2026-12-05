// Package nock is a search.Engine on a SQL database reached through
// github.com/fletchhq/fletch/nock. It supports SQLite (FTS5 with bm25
// ranking and snippet highlights) and Postgres (tsvector with a GIN index,
// websearch_to_tsquery, ts_rank and ts_headline). Filters and facets read
// the JSON of Document.Fields (json_each on SQLite, jsonb on Postgres).
//
// Each index is one table named prefix+name, plus an FTS5 table on SQLite.
// Tables are created on first use, or ahead of time with EnsureIndex.
package nock

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"regexp"
	"strings"
	"sync"
	"time"

	fnock "github.com/fletchhq/fletch/nock"

	"github.com/fletchhq/search"
)

// Engine implements search.Engine on a nock database. It does not own the
// database: Close does not close it.
type Engine struct {
	db      fnock.DB
	dialect dialect
	prefix  string
	config  string

	mu      sync.Mutex
	ensured map[string]struct{}
}

var _ search.Engine = (*Engine)(nil)

// Option configures New.
type Option func(*Engine)

var (
	prefixRE = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]{0,31}$`)
	configRE = regexp.MustCompile(`^[a-z_]{1,32}$`)
)

// WithTablePrefix sets the prefix of the index tables. The default is
// "search_".
func WithTablePrefix(prefix string) Option { return func(e *Engine) { e.prefix = prefix } }

// WithTextConfig sets the Postgres text search configuration (regconfig)
// that indexes and queries use. The default is "english". SQLite ignores it.
func WithTextConfig(config string) Option { return func(e *Engine) { e.config = config } }

// New returns an Engine on db. The dialect is db's: nock.SQLite or
// nock.Postgres. Other dialects, and an invalid prefix or text config, are
// errors.
func New(db fnock.DB, opts ...Option) (*Engine, error) {
	e := &Engine{db: db, prefix: "search_", config: "english", ensured: map[string]struct{}{}}
	for _, o := range opts {
		o(e)
	}
	if !prefixRE.MatchString(e.prefix) {
		return nil, fmt.Errorf("search/nock: invalid table prefix %q", e.prefix)
	}
	if !configRE.MatchString(e.config) {
		return nil, fmt.Errorf("search/nock: invalid text search config %q", e.config)
	}
	switch db.Dialect() {
	case fnock.SQLite:
		e.dialect = sqliteDialect{}
	case fnock.Postgres:
		e.dialect = postgresDialect{config: e.config}
	default:
		return nil, fmt.Errorf("search/nock: unsupported dialect %q", db.Dialect())
	}
	return e, nil
}

// Close implements search.Engine. It leaves the database open.
func (e *Engine) Close() error { return nil }

// EnsureIndex creates the tables and indexes of the index called name if
// they do not exist.
func (e *Engine) EnsureIndex(ctx context.Context, name string) error {
	t, err := e.table(name)
	if err != nil {
		return err
	}
	return e.ensure(ctx, t)
}

// Index implements search.Engine.
func (e *Engine) Index(name string) search.Index { return &index{e: e, name: name} }

// DeleteIndex implements search.Engine.
func (e *Engine) DeleteIndex(ctx context.Context, name string) error {
	t, err := e.table(name)
	if err != nil {
		return err
	}
	if err := e.exec(ctx, e.dialect.drop(t)); err != nil {
		return err
	}
	e.mu.Lock()
	delete(e.ensured, t.base)
	e.mu.Unlock()
	return nil
}

// DDL returns the statements EnsureIndex runs for the index called name.
func (e *Engine) DDL(name string) ([]string, error) {
	t, err := e.table(name)
	if err != nil {
		return nil, err
	}
	var out []string
	for _, s := range e.dialect.ddl(t) {
		out = append(out, s.sql)
	}
	return out, nil
}

func (e *Engine) table(name string) (table, error) {
	if err := search.ValidIndexName(name); err != nil {
		return table{}, err
	}
	t := table{base: e.prefix + name}
	if e.db.Dialect() == fnock.Postgres && len(t.base)+len("_fields_idx") > 63 {
		return table{}, fmt.Errorf("%w: %q is too long for Postgres identifiers with prefix %q", search.ErrInvalidIndexName, name, e.prefix)
	}
	return t, nil
}

func (e *Engine) ensure(ctx context.Context, t table) error {
	e.mu.Lock()
	_, ok := e.ensured[t.base]
	e.mu.Unlock()
	if ok {
		return nil
	}
	if err := e.exec(ctx, e.dialect.ddl(t)); err != nil {
		return err
	}
	e.mu.Lock()
	e.ensured[t.base] = struct{}{}
	e.mu.Unlock()
	return nil
}

func (e *Engine) exec(ctx context.Context, stmts []stmt) (err error) {
	if len(stmts) == 0 {
		return nil
	}
	tx, err := e.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() {
		if err != nil {
			_ = tx.Rollback()
		}
	}()
	for _, s := range stmts {
		if _, err = tx.ExecContext(ctx, s.sql, s.args...); err != nil {
			return fmt.Errorf("search/nock: %w", err)
		}
	}
	return tx.Commit()
}

type index struct {
	e    *Engine
	name string
}

var _ search.Index = (*index)(nil)

func (ix *index) prepare(ctx context.Context) (table, error) {
	if err := ctx.Err(); err != nil {
		return table{}, err
	}
	t, err := ix.e.table(ix.name)
	if err != nil {
		return table{}, err
	}
	return t, ix.e.ensure(ctx, t)
}

func (ix *index) Upsert(ctx context.Context, docs ...search.Document) error {
	t, err := ix.prepare(ctx)
	if err != nil {
		return err
	}
	var stmts []stmt
	for _, d := range docs {
		if err := d.Validate(); err != nil {
			return err
		}
		fields, err := marshalObject(d.Fields)
		if err != nil {
			return fmt.Errorf("search/nock: encode fields of %q: %w", d.ID, err)
		}
		meta, err := marshalObject(d.Metadata)
		if err != nil {
			return fmt.Errorf("search/nock: encode metadata of %q: %w", d.ID, err)
		}
		stmts = append(stmts, ix.e.dialect.upsert(t, row{
			id: d.ID, text: d.Text, extra: strings.Join(d.FieldStrings(), " "),
			fields: fields, metadata: meta,
		})...)
	}
	return ix.e.exec(ctx, stmts)
}

func marshalObject(m map[string]any) (string, error) {
	if len(m) == 0 {
		return "{}", nil
	}
	b, err := json.Marshal(m)
	return string(b), err
}

const deleteChunk = 500

func (ix *index) Delete(ctx context.Context, ids ...string) error {
	t, err := ix.prepare(ctx)
	if err != nil {
		return err
	}
	var stmts []stmt
	for start := 0; start < len(ids); start += deleteChunk {
		stmts = append(stmts, ix.e.dialect.deleteIDs(t, ids[start:min(start+deleteChunk, len(ids))])...)
	}
	return ix.e.exec(ctx, stmts)
}

func (ix *index) Flush(ctx context.Context) error {
	t, err := ix.prepare(ctx)
	if err != nil {
		return err
	}
	return ix.e.exec(ctx, ix.e.dialect.flush(t))
}

func (ix *index) Search(ctx context.Context, q search.Query) (search.Result, error) {
	start := time.Now()
	t, err := ix.prepare(ctx)
	if err != nil {
		return search.Result{}, err
	}
	if err := q.Validate(); err != nil {
		return search.Result{}, err
	}
	q = q.Normalize()
	plan, err := ix.e.dialect.search(t, q)
	if err != nil {
		return search.Result{}, err
	}

	res := search.Result{Page: q.Page, PerPage: q.PerPage, Hits: []search.Hit{}}
	if err := ix.e.query(ctx, plan.count, func(r *sql.Rows) error {
		return r.Scan(&res.Total)
	}); err != nil {
		return search.Result{}, err
	}
	res.TotalPages = int((res.Total + int64(q.PerPage) - 1) / int64(q.PerPage))

	terms := search.Tokens(q.Text)
	err = ix.e.query(ctx, plan.rows, func(r *sql.Rows) error {
		var (
			id, text       string
			fields, meta   []byte
			score          sql.NullFloat64
			headline       sql.NullString
			highlightField = plan.headlineField
		)
		if err := r.Scan(&id, &text, &fields, &meta, &score, &headline); err != nil {
			return err
		}
		doc := search.Document{ID: id, Text: text}
		if err := json.Unmarshal(fields, &doc.Fields); err != nil {
			return fmt.Errorf("decode fields of %q: %w", id, err)
		}
		if err := json.Unmarshal(meta, &doc.Metadata); err != nil {
			return fmt.Errorf("decode metadata of %q: %w", id, err)
		}
		if len(doc.Fields) == 0 {
			doc.Fields = nil
		}
		if len(doc.Metadata) == 0 {
			doc.Metadata = nil
		}
		hit := search.Hit{ID: id, Score: score.Float64, Document: doc}
		hl := map[string]string{}
		if headline.Valid && headline.String != "" && strings.Contains(headline.String, q.HighlightPreTag) {
			hl[highlightField] = headline.String
		}
		for _, f := range q.HighlightFields {
			if f == search.HighlightTextKey {
				continue
			}
			if s, ok := doc.Fields[f].(string); ok {
				if h := search.Highlight(s, terms, q.HighlightPreTag, q.HighlightPostTag); h != "" {
					hl[f] = h
				}
			}
		}
		if len(hl) > 0 {
			hit.Highlights = hl
		}
		res.Hits = append(res.Hits, hit)
		return nil
	})
	if err != nil {
		return search.Result{}, err
	}

	for _, f := range plan.facets {
		var counts []search.FacetCount
		err := ix.e.query(ctx, f.stmt, func(r *sql.Rows) error {
			var c search.FacetCount
			if err := r.Scan(&c.Value, &c.Count); err != nil {
				return err
			}
			counts = append(counts, c)
			return nil
		})
		if err != nil {
			return search.Result{}, err
		}
		if len(counts) > 0 {
			if res.Facets == nil {
				res.Facets = map[string][]search.FacetCount{}
			}
			res.Facets[f.field] = counts
		}
	}
	res.Took = time.Since(start)
	return res, nil
}

func (e *Engine) query(ctx context.Context, s stmt, each func(*sql.Rows) error) error {
	rows, err := e.db.QueryContext(ctx, s.sql, s.args...)
	if err != nil {
		return fmt.Errorf("search/nock: %w", err)
	}
	defer rows.Close()
	for rows.Next() {
		if err := each(rows); err != nil {
			return fmt.Errorf("search/nock: %w", err)
		}
	}
	return rows.Err()
}
