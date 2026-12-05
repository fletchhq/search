// Package quiver indexes search documents in the background through a
// github.com/fletchhq/fletch/quiver queue. AsyncIndexer enqueues chunked
// batch jobs, optionally inside the caller's database transaction;
// RegisterWorkers makes a queue run them against a search.Engine.
package quiver

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"time"

	fq "github.com/fletchhq/fletch/quiver"

	"github.com/fletchhq/search"
)

// Job kinds.
const (
	KindIndexBatch  = "search.index_batch"
	KindDeleteBatch = "search.delete_batch"
	KindFlushIndex  = "search.flush_index"
)

// DefaultQueue is the queue the jobs run on unless WithQueue says otherwise.
const DefaultQueue = "search"

func defaults() fq.JobDefaults {
	return fq.JobDefaults{Queue: DefaultQueue, MaxAttempts: 8, Timeout: 2 * time.Minute}
}

// IndexBatchJob upserts Documents into Index. Upserts are idempotent, so a
// retried job is safe.
type IndexBatchJob struct {
	Index     string            `json:"index"`
	Documents []search.Document `json:"documents"`
}

// Kind implements fq.JobArgs.
func (IndexBatchJob) Kind() string { return KindIndexBatch }

// Defaults implements fq.JobArgsWithDefaults.
func (IndexBatchJob) Defaults() fq.JobDefaults { return defaults() }

// DeleteBatchJob deletes IDs from Index.
type DeleteBatchJob struct {
	Index string   `json:"index"`
	IDs   []string `json:"ids"`
}

// Kind implements fq.JobArgs.
func (DeleteBatchJob) Kind() string { return KindDeleteBatch }

// Defaults implements fq.JobArgsWithDefaults.
func (DeleteBatchJob) Defaults() fq.JobDefaults { return defaults() }

// FlushIndexJob removes every document from Index.
type FlushIndexJob struct {
	Index string `json:"index"`
}

// Kind implements fq.JobArgs.
func (FlushIndexJob) Kind() string { return KindFlushIndex }

// Defaults implements fq.JobArgsWithDefaults.
func (FlushIndexJob) Defaults() fq.JobDefaults { return defaults() }

// RegisterWorkers registers the handlers of the three job kinds on q, each
// running against engine. A job whose index name is invalid is discarded
// rather than retried.
func RegisterWorkers(q fq.Queue, engine search.Engine) {
	fq.Handle(q, func(ctx context.Context, j *fq.Job[IndexBatchJob]) error {
		return run(j.Args.Index, func() error {
			return engine.Index(j.Args.Index).Upsert(ctx, j.Args.Documents...)
		})
	})
	fq.Handle(q, func(ctx context.Context, j *fq.Job[DeleteBatchJob]) error {
		return run(j.Args.Index, func() error {
			return engine.Index(j.Args.Index).Delete(ctx, j.Args.IDs...)
		})
	})
	fq.Handle(q, func(ctx context.Context, j *fq.Job[FlushIndexJob]) error {
		return run(j.Args.Index, func() error {
			return engine.Index(j.Args.Index).Flush(ctx)
		})
	})
}

func run(index string, fn func() error) error {
	if err := search.ValidIndexName(index); err != nil {
		return fq.Discard(err)
	}
	err := fn()
	if errors.Is(err, search.ErrEmptyID) || errors.Is(err, search.ErrInvalidField) {
		return fq.Discard(err)
	}
	return err
}

// DefaultChunkSize is the number of documents or ids per job unless
// WithChunkSize says otherwise.
const DefaultChunkSize = 500

// AsyncIndexer enqueues indexing work as quiver jobs.
type AsyncIndexer struct {
	q     fq.Queue
	chunk int
	opts  []fq.EnqueueOption
}

// Option configures NewAsyncIndexer.
type Option func(*AsyncIndexer)

// WithChunkSize sets how many documents or ids go in one job. Values below 1
// keep the default.
func WithChunkSize(n int) Option {
	return func(a *AsyncIndexer) {
		if n >= 1 {
			a.chunk = n
		}
	}
}

// WithEnqueueOptions adds options to every job, such as fq.OnQueue or
// fq.Priority. They override the jobs' defaults.
func WithEnqueueOptions(opts ...fq.EnqueueOption) Option {
	return func(a *AsyncIndexer) { a.opts = append(a.opts, opts...) }
}

// NewAsyncIndexer returns an AsyncIndexer that enqueues on q.
func NewAsyncIndexer(q fq.Queue, opts ...Option) *AsyncIndexer {
	a := &AsyncIndexer{q: q, chunk: DefaultChunkSize}
	for _, o := range opts {
		o(a)
	}
	return a
}

// Upsert enqueues jobs that index docs in index, and returns the job ids.
func (a *AsyncIndexer) Upsert(ctx context.Context, index string, docs ...search.Document) ([]string, error) {
	return a.enqueue(ctx, nil, a.upsertItems(index, docs))
}

// UpsertTx is Upsert inside tx: the jobs exist only if tx commits. tx is
// whatever the queue's driver accepts: a *sql.Tx, a *nock.Transaction, a
// pgx.Tx, and so on. It returns fq.ErrNoTx when the queue cannot use tx.
func (a *AsyncIndexer) UpsertTx(ctx context.Context, tx any, index string, docs ...search.Document) ([]string, error) {
	return a.enqueue(ctx, tx, a.upsertItems(index, docs))
}

// Delete enqueues jobs that remove ids from index.
func (a *AsyncIndexer) Delete(ctx context.Context, index string, ids ...string) ([]string, error) {
	return a.enqueue(ctx, nil, a.deleteItems(index, ids))
}

// DeleteTx is Delete inside tx.
func (a *AsyncIndexer) DeleteTx(ctx context.Context, tx any, index string, ids ...string) ([]string, error) {
	return a.enqueue(ctx, tx, a.deleteItems(index, ids))
}

// Flush enqueues a job that removes every document from index.
func (a *AsyncIndexer) Flush(ctx context.Context, index string) ([]string, error) {
	return a.enqueue(ctx, nil, []fq.EnqueueItem{fq.NewEnqueueItem(FlushIndexJob{Index: index}, a.opts...)})
}

// FlushTx is Flush inside tx.
func (a *AsyncIndexer) FlushTx(ctx context.Context, tx any, index string) ([]string, error) {
	return a.enqueue(ctx, tx, []fq.EnqueueItem{fq.NewEnqueueItem(FlushIndexJob{Index: index}, a.opts...)})
}

// IndexRecords enqueues the documents of records, grouped by index.
func (a *AsyncIndexer) IndexRecords(ctx context.Context, records ...search.Searchable) ([]string, error) {
	return a.enqueue(ctx, nil, a.recordItems(records))
}

// IndexRecordsTx is IndexRecords inside tx.
func (a *AsyncIndexer) IndexRecordsTx(ctx context.Context, tx any, records ...search.Searchable) ([]string, error) {
	return a.enqueue(ctx, tx, a.recordItems(records))
}

// DeleteRecords enqueues the removal of records from their indexes.
func (a *AsyncIndexer) DeleteRecords(ctx context.Context, records ...search.Searchable) ([]string, error) {
	return a.enqueue(ctx, nil, a.deleteRecordItems(records))
}

// DeleteRecordsTx is DeleteRecords inside tx.
func (a *AsyncIndexer) DeleteRecordsTx(ctx context.Context, tx any, records ...search.Searchable) ([]string, error) {
	return a.enqueue(ctx, tx, a.deleteRecordItems(records))
}

func (a *AsyncIndexer) upsertItems(index string, docs []search.Document) []fq.EnqueueItem {
	var items []fq.EnqueueItem
	for c := range slices.Chunk(docs, a.chunk) {
		items = append(items, fq.NewEnqueueItem(IndexBatchJob{Index: index, Documents: c}, a.opts...))
	}
	return items
}

func (a *AsyncIndexer) deleteItems(index string, ids []string) []fq.EnqueueItem {
	var items []fq.EnqueueItem
	for c := range slices.Chunk(ids, a.chunk) {
		items = append(items, fq.NewEnqueueItem(DeleteBatchJob{Index: index, IDs: c}, a.opts...))
	}
	return items
}

func groupRecords[T any](records []search.Searchable, pick func(search.Document) T) (order []string, groups map[string][]T) {
	groups = map[string][]T{}
	for _, r := range records {
		name := r.SearchIndex()
		if _, ok := groups[name]; !ok {
			order = append(order, name)
		}
		groups[name] = append(groups[name], pick(r.ToSearchDocument()))
	}
	return order, groups
}

func (a *AsyncIndexer) recordItems(records []search.Searchable) []fq.EnqueueItem {
	order, groups := groupRecords(records, func(d search.Document) search.Document { return d })
	var items []fq.EnqueueItem
	for _, name := range order {
		items = append(items, a.upsertItems(name, groups[name])...)
	}
	return items
}

func (a *AsyncIndexer) deleteRecordItems(records []search.Searchable) []fq.EnqueueItem {
	order, groups := groupRecords(records, func(d search.Document) string { return d.ID })
	var items []fq.EnqueueItem
	for _, name := range order {
		items = append(items, a.deleteItems(name, groups[name])...)
	}
	return items
}

func (a *AsyncIndexer) enqueue(ctx context.Context, tx any, items []fq.EnqueueItem) ([]string, error) {
	if len(items) == 0 {
		return nil, nil
	}
	var (
		ids []string
		err error
	)
	if tx != nil {
		ids, err = a.q.EnqueueRawTx(ctx, tx, items...)
	} else {
		ids, err = a.q.EnqueueRaw(ctx, items...)
	}
	if err != nil {
		return nil, fmt.Errorf("search/quiver: enqueue: %w", err)
	}
	return ids, nil
}
