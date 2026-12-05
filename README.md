# search

Full-text search for Go and Fletch, built in the spirit of Laravel Scout. The root package depends only on the Go standard library (`CGO_ENABLED=0`), and engines plug in behind a small `Engine` / `Index` interface.

## Install

```sh
go get github.com/fletchhq/search
```

In a Fletch app, adding `github.com/fletchhq/search` to `go.mod` lets `fletch ax sync` and `fletch docs` discover `docs/search.md` and `skills/search/SKILL.md` automatically.

## Packages

| Package | Purpose |
| --- | --- |
| `github.com/fletchhq/search` | Core types (`Document`, `Query`, `Result`, `Manager`, `Searchable`), generic typed search, highlighting, and validation helpers. Stdlib-only. |
| `github.com/fletchhq/search/nock` | Database-backed engine over `fletch/nock`: SQLite FTS5 (`bm25()`, `snippet()`, `json_each`) and Postgres (`tsvector`, GIN, `ts_rank`, `ts_headline`, JSONB). |
| `github.com/fletchhq/search/meilisearch` | Meilisearch HTTP client built on stdlib `net/http` with no third-party SDK. |
| `github.com/fletchhq/search/quiver` | Async batch-indexing Quiver jobs and transactional `...Tx` hooks. |
| `github.com/fletchhq/search/searchtest` | Stdlib-only in-memory `FakeEngine` and `RunEngineContract` suite. |

## Quick start

Implement `search.Searchable` on a domain type:

```go
type Article struct {
	ID       string   `json:"id"`
	Title    string   `json:"title"`
	Body     string   `json:"body"`
	Category string   `json:"category"`
	Tags     []string `json:"tags"`
	Slug     string   `json:"slug"`
}

func (a Article) SearchIndex() string { return "articles" }

func (a Article) ToSearchDocument() search.Document {
	return search.Document{
		ID:   a.ID,
		Text: a.Title + "\n" + a.Body,
		Fields: map[string]any{
			"title":    a.Title,
			"category": a.Category,
			"tags":     a.Tags,
		},
		Metadata: map[string]any{
			"slug": a.Slug,
		},
	}
}
```

Open an engine, ensure the index exists, index records through `Manager`, and run typed queries with `search.Search[T]`:

```go
engine, err := searchnock.New(db, searchnock.WithTextConfig("english"))
if err != nil {
	return err
}
defer engine.Close()

if err := engine.EnsureIndex(ctx, "articles"); err != nil {
	return err
}

mgr := search.NewManager(engine)
if err := mgr.IndexRecord(ctx, article); err != nil {
	return err
}

res, err := search.Search[Article](ctx, mgr, "articles", search.Query{
	Text:            "fts5 ranking",
	Filters:         map[string]any{"category": "guides", "tags": []string{"go", "sqlite"}},
	Facets:          []string{"category", "tags"},
	HighlightFields: []string{"text", "title"},
	PerPage:         20,
}, nil)
if err != nil {
	return err
}
```

Passing `nil` as the decoder uses `search.DecodeFields[T]` to populate `res.Items` from each hit's `Fields`.

## Backends and async indexing

- Use `search/nock` when your app already runs SQLite or Postgres and you do not want a separate search service. Call `EnsureIndex` at startup or `DDL` to emit SQL into your migrations.
- Use `search/meilisearch` when you want a dedicated Meilisearch instance. Configure filterable and sortable attributes with `WithFilterable` and `WithSortable`, then call `EnsureIndex`.
- Use `search/quiver` to move index writes off the request path. Register workers with `RegisterWorkers` and enqueue updates inside your database transaction using the `...Tx` methods on `AsyncIndexer`.
- Use `search/searchtest` for unit tests (`NewFakeEngine`) and to verify custom engines (`RunEngineContract`).

See [docs/search.md](docs/search.md) for the full API reference and backend behavior.

## Development

```sh
GOWORK=off CGO_ENABLED=0 go test -race -count=1 ./...
CGO_ENABLED=0 scripts/lint.sh
```

`scripts/lint.sh` runs `golangci-lint v2.15.0`.

## Documentation

- [docs/search.md](docs/search.md): complete guide and API reference
- [skills/search/SKILL.md](skills/search/SKILL.md): agent skill instructions

## License

MIT or Apache-2.0, at your option. See `LICENSE-MIT` and `LICENSE-APACHE`.
