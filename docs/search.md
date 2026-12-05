# Search

`github.com/fletchhq/search` provides full-text search for Go and Fletch applications with a Laravel Scout-style workflow. The root package is stdlib-only and compiles with `CGO_ENABLED=0`. Concrete backends, async job workers, and test helpers live in subpackages so applications import only what they run.

When `github.com/fletchhq/search` is in a Fletch app's `go.mod`, `fletch ax sync` and `fletch docs` discover this guide and `skills/search/SKILL.md` automatically.

## Packages

| Package | Dependencies | Role |
| --- | --- | --- |
| `github.com/fletchhq/search` | Go stdlib | `Document`, `Searchable`, `Query`, `Result`, `Engine`, `Index`, `Manager`, `Search[T]`, highlighting, validation. |
| `github.com/fletchhq/search/nock` | `fletch/nock` | SQLite FTS5 and Postgres `tsvector`/GIN engine. |
| `github.com/fletchhq/search/meilisearch` | Go stdlib (`net/http`) | Meilisearch HTTP engine without a third-party SDK. |
| `github.com/fletchhq/search/quiver` | `fletch/quiver` | Background batch-indexing jobs and transactional enqueue helpers. |
| `github.com/fletchhq/search/searchtest` | Go stdlib | In-memory `FakeEngine`, fixture corpus, and engine contract test suite. |

## Documents and `Searchable`

A `search.Document` separates searchable content from stored payload:

```go
type Document struct {
	ID       string
	Fields   map[string]any
	Text     string
	Metadata map[string]any
}
```

- `ID` identifies the document within an index and must be non-empty (`ErrEmptyID` otherwise).
- `Text` and string values inside `Fields` are indexed for full-text search.
- `Fields` also holds structured attributes used by `Filters`, `Facets`, `Sort`, and `DecodeFields[T]`.
- `Metadata` is stored and returned on every `Hit.Document`, but never searched. Put URLs, thumbnails, internal IDs, or display-only blobs here so they do not pollute search relevance.

Domain structs opt into indexing by implementing `search.Searchable`:

```go
type Searchable interface {
	SearchIndex() string
	ToSearchDocument() Document
}
```

### Validation and errors

Index and field names are validated before hitting storage or HTTP APIs:

- `ValidIndexName(name string)` checks index names; invalid names return `ErrInvalidIndexName`.
- `ValidField(name string)` checks field names; invalid names return `ErrInvalidField`.
- Missing document IDs return `ErrEmptyID`.

## Engine, Index, and Manager

Low-level access goes through `Engine` and `Index`:

```go
type Engine interface {
	Index(name string) Index
	DeleteIndex(ctx context.Context, name string) error
	Close() error
}

type Index interface {
	Upsert(ctx context.Context, docs ...Document) error
	Delete(ctx context.Context, ids ...string) error
	Flush(ctx context.Context) error
	Search(ctx context.Context, q Query) (Result, error)
}
```

`Manager` wraps an `Engine` with record-oriented helpers:

- `search.NewManager(engine)` creates a manager.
- `mgr.Engine()` returns the underlying `Engine`.
- `mgr.IndexRecord` and `mgr.IndexBatch` convert `Searchable` values via `ToSearchDocument` and upsert them into their `SearchIndex()`.
- `mgr.DeleteRecord` removes a `Searchable` record from its index.
- `mgr.Search` runs a `Query` against a named index and returns a `Result`.

### Typed search results

Use the generic `search.Search[T]` helper when you want decoded domain values alongside pagination and facet metadata:

```go
res, err := search.Search[Product](ctx, mgr, "products", query, nil)
```

`search.Search[T](ctx, mgr, index, q, decode)` returns `TypedResult[T]`, which embeds `Result` and adds `Items []T`.

- Pass `nil` for `decode` to decode each hit's `Document.Fields` using `search.DecodeFields[T]`.
- Pass a custom decoder function when you also need `Hit.ID`, `Document.Text`, `Document.Metadata`, or custom type conversions.

## Querying, filtering, facets, sorting, and highlights

```go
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

type SortKey struct {
	Field string
	Desc  bool
}
```

`Result` returns hits, pagination totals, facet counts, and elapsed time:

```go
type Result struct {
	Hits       []Hit
	Total      int64
	Page       int
	PerPage    int
	TotalPages int
	Facets     map[string][]FacetCount
	Took       time.Duration
}

type Hit struct {
	ID         string
	Score      float64
	Document   Document
	Highlights map[string]string
}

type FacetCount struct {
	Value string
	Count int64
}
```

### Pagination and sorting

- `PerPage` defaults to `DefaultPerPage` (`20`) and is capped at `MaxPerPage`.
- `Sort` accepts one or more `SortKey` values. Use `ScoreField` (`"_score"`) to sort explicitly by relevance score alongside tie-breaking fields.

### Filters

`Filters` reads from `Document.Fields`:

- A scalar filter value matches exact equality on scalar fields or membership (array-contains) on slice fields.
- A slice filter value matches any-of: a document matches if its field matches at least one element in the filter slice.
- Multiple keys in `Filters` are combined with logical AND.

`search.FilterValues` normalizes filter inputs when building custom engines or adapters.

### Facets

`Facets` names keys in `Document.Fields` to aggregate. Facet counts are computed over the entire filtered result set, not just the current page, and returned in `Result.Facets` as `[]FacetCount`.

### Highlighting

`HighlightFields` lists which fields should populate `Hit.Highlights`, wrapped with `HighlightPreTag` and `HighlightPostTag`:

- Requesting `"text"` highlights `Document.Text`. In `search/nock`, this uses SQLite `snippet()` or Postgres `ts_headline`.
- Requesting any other string field in `Document.Fields` uses `search.Highlight` (backed by `search.Tokens`).

## Database engine (`search/nock`)

`github.com/fletchhq/search/nock` runs full-text search inside your existing SQLite or Postgres database via `fletch/nock`, with no external search daemon.

```go
import searchnock "github.com/fletchhq/search/nock"

engine, err := searchnock.New(
	db,
	searchnock.WithTablePrefix("search_"),
	searchnock.WithTextConfig("english"),
)
if err != nil {
	return err
}
defer engine.Close()
```

### Options and schema management

- `WithTablePrefix(prefix)` sets the prefix for generated index tables.
- `WithTextConfig(config)` sets the Postgres text search configuration (for example `"english"` or `"simple"`).
- `engine.EnsureIndex(ctx, name)` creates the tables and indexes for `name` if they do not exist.
- `engine.DDL(name)` returns the DDL statements for `name` so you can place them directly into SQL migrations instead of creating tables at runtime.

### Backend behavior

- **SQLite:** Uses an FTS5 virtual table sharing the document table's `rowid`, ranks matches with `bm25()`, builds `"text"` snippets with `snippet()`, and evaluates filters and facets against JSON fields with `json_each`.
- **Postgres:** Uses `tsvector` columns (document body weighted `A`, string fields weighted `B`) backed by GIN indexes, parses queries with `websearch_to_tsquery`, ranks with `ts_rank`, highlights `"text"` with `ts_headline`, and evaluates filters with JSONB containment.

## Meilisearch engine (`search/meilisearch`)

`github.com/fletchhq/search/meilisearch` talks to Meilisearch directly over stdlib `net/http` with zero third-party SDK dependencies.

```go
import "github.com/fletchhq/search/meilisearch"

engine, err := meilisearch.New(
	"http://127.0.0.1:7700",
	meilisearch.WithAPIKey(apiKey),
	meilisearch.WithFilterable("category", "tags", "status"),
	meilisearch.WithSortable("created_at", "price"),
	meilisearch.WithWaitForTasks(5*time.Second),
)
if err != nil {
	return err
}
defer engine.Close()

if err := engine.EnsureIndex(ctx, "products"); err != nil {
	return err
}
```

### Options and helpers

- `WithAPIKey(key)` sets the bearer API key.
- `WithHTTPClient(c)` supplies a custom `*http.Client` (timeouts, transport, instrumentation).
- `WithWaitForTasks(timeout)` waits for Meilisearch asynchronous tasks (upserts, deletes, settings updates) to finish before returning. Useful in tests or scripts that require immediate read-after-write consistency.
- `WithPollInterval(d)` controls the task polling interval when waiting on tasks.
- `WithFilterable(fields...)` and `WithSortable(fields...)` declare attributes configured when calling `EnsureIndex(ctx, name)`.
- `EnsureIndex(ctx, name)` creates the index and applies filterable/sortable settings.
- `SearchRequest(q)` translates a `search.Query` into the Meilisearch search request payload (useful for logging or debugging).

### Error handling

- HTTP and API errors are returned as `*meilisearch.Error`.
- Failed asynchronous tasks are returned as `*meilisearch.TaskError`.
- `meilisearch.IndexNotFound(err)` reports whether an error indicates a missing index.

## Async indexing (`search/quiver`)

`github.com/fletchhq/search/quiver` decouples search writes from HTTP requests and ties index updates to database transactions using Quiver jobs.

### Job types and defaults

- `IndexBatchJob` (`KindIndexBatch = "search.index_batch"`): upserts a batch of documents.
- `DeleteBatchJob`: deletes a batch of document IDs.
- `FlushIndexJob`: clears an index.
- All jobs default to queue `DefaultQueue` (`"search"`), chunk size `DefaultChunkSize` (`500`), and `8` max attempts.

### Registering workers

Call `RegisterWorkers` when configuring your Quiver worker process:

```go
import searchquiver "github.com/fletchhq/search/quiver"

searchquiver.RegisterWorkers(queue, engine)
```

### Enqueuing updates

Create an `AsyncIndexer` with `NewAsyncIndexer(q, opts...)`:

- `WithChunkSize(n)` overrides `DefaultChunkSize` (`500`) when splitting large batches across jobs.
- `WithEnqueueOptions(opts...)` applies extra Quiver enqueue options to every scheduled search job.

`AsyncIndexer` exposes five operations, each with a transactional `...Tx(ctx, tx, ...)` twin:

| Method | Transactional twin | Action |
| --- | --- | --- |
| `Upsert` | `UpsertTx` | Enqueue `IndexBatchJob` chunks for raw documents. |
| `Delete` | `DeleteTx` | Enqueue `DeleteBatchJob` chunks for document IDs. |
| `Flush` | `FlushTx` | Enqueue `FlushIndexJob` to clear an index. |
| `IndexRecords` | `IndexRecordsTx` | Convert `Searchable` records and enqueue `IndexBatchJob` chunks. |
| `DeleteRecords` | `DeleteRecordsTx` | Enqueue `DeleteBatchJob` chunks for `Searchable` records. |

Prefer the `...Tx` methods whenever a database write mutates searchable state. If the transaction rolls back, the indexing job is never enqueued; if it commits, the worker is guaranteed to see the committed state.

## Testing (`search/searchtest`)

`github.com/fletchhq/search/searchtest` is stdlib-only and provides:

- `searchtest.NewFakeEngine() *FakeEngine`: an in-memory `search.Engine` implementing search, filters, facets, sorting, pagination, and highlighting for fast unit tests.
- `searchtest.RunEngineContract(t, factory)`: a shared test suite that verifies any `search.Engine` implementation against the package contract. Run it against custom engines or backend wrappers.
- `searchtest.Corpus()`: a deterministic fixture set of documents used by contract tests.
- `searchtest.Normalize(d)`: normalizes a `search.Document` for comparison in assertions.

```go
func TestArticleSearch(t *testing.T) {
	engine := searchtest.NewFakeEngine()
	mgr := search.NewManager(engine)
	// index fixtures and assert against search.Search[Article]
}
```

## Development

Run the full test suite and linter with CGO disabled:

```sh
GOWORK=off CGO_ENABLED=0 go test -race -count=1 ./...
CGO_ENABLED=0 scripts/lint.sh
```

`scripts/lint.sh` targets `golangci-lint v2.15.0`.
