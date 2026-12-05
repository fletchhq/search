---
name: search
description: "Read when adding, configuring, querying, indexing, or testing full-text search with github.com/fletchhq/search in a Go or Fletch application."
---

# Search

Full reference: `docs/search.md`.

## Package selection

- Import `github.com/fletchhq/search` in domain and handler code. It is stdlib-only and keeps `CGO_ENABLED=0`.
- Use `github.com/fletchhq/search/nock` for SQLite FTS5 or Postgres `tsvector`/GIN search backed by `fletch/nock`.
- Use `github.com/fletchhq/search/meilisearch` for a Meilisearch server (stdlib `net/http`, no external SDK).
- Use `github.com/fletchhq/search/quiver` to move indexing off the request path and commit index jobs atomically with DB writes.
- Use `github.com/fletchhq/search/searchtest` in tests (`NewFakeEngine`, `RunEngineContract`).

## Modeling documents

- Implement `search.Searchable` (`SearchIndex() string`, `ToSearchDocument() search.Document`) on domain records.
- Put searchable body text in `Document.Text` and filterable/facetable/sortable attributes in `Document.Fields`. Both `Text` and string `Fields` are searched.
- Put display-only or non-searchable data in `Document.Metadata` (returned on hits, never searched).
- Keep `Document.ID` non-empty (`ErrEmptyID`) and use valid index/field names (`ValidIndexName`, `ValidField`).

## Querying

- Use `search.Search[T](ctx, mgr, index, q, nil)` to decode `Document.Fields` directly into `[]T` via `DecodeFields[T]`, or pass a custom decoder when you need `Hit.ID`, `Text`, or `Metadata`.
- Rely on filter semantics: scalar filter values match equality or array-contains; slice filter values match any-of.
- Expect `Result.Facets` counts to cover the full filtered set, not only the current page.
- Use `search.ScoreField` (`"_score"`) in `Query.Sort` when mixing relevance order with tie-breaker fields.
- Request `"text"` in `Query.HighlightFields` for SQL `snippet()`/`ts_headline` excerpts; other string fields use `search.Highlight`.

## Engine setup

- `search/nock`: pass `WithTablePrefix` if sharing a schema and `WithTextConfig` (e.g. `"english"`, `"simple"`) on Postgres. Call `EnsureIndex` on boot or emit `DDL(name)` into SQL migrations.
- `search/meilisearch`: declare every filtered or sorted field via `WithFilterable` and `WithSortable`, then call `EnsureIndex`. Pass `WithWaitForTasks` when read-after-write consistency is required (such as tests). Check missing indexes with `IndexNotFound(err)` and inspect `*Error` / `*TaskError`.

## Async indexing with Quiver

- Register workers once at worker startup: `searchquiver.RegisterWorkers(queue, engine)`.
- Enqueue writes via `AsyncIndexer` (`NewAsyncIndexer(queue, ...)`). Inside DB mutations, always call the transactional twin (`UpsertTx`, `DeleteTx`, `FlushTx`, `IndexRecordsTx`, `DeleteRecordsTx`) on the active transaction.
- Default queue is `"search"` (`DefaultQueue`), chunk size is `500` (`DefaultChunkSize`), and max attempts is `8`. Override chunking with `WithChunkSize`.
