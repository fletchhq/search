package quiver_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"testing"

	fq "github.com/fletchhq/fletch/quiver"

	"github.com/fletchhq/search"
	sq "github.com/fletchhq/search/quiver"
	"github.com/fletchhq/search/searchtest"
)

type post struct {
	index, id, title string
}

func (p post) SearchIndex() string { return p.index }
func (p post) ToSearchDocument() search.Document {
	return search.Document{ID: p.id, Text: p.title, Fields: map[string]any{"kind": p.index}}
}

type env struct {
	d      *fq.MemoryDriver
	q      fq.Queue
	engine *searchtest.FakeEngine
	ix     *sq.AsyncIndexer
}

func newEnv(t *testing.T, opts ...sq.Option) *env {
	t.Helper()
	d := fq.NewMemoryDriver()
	q := fq.New(d)
	e := searchtest.NewFakeEngine()
	sq.RegisterWorkers(q, e)
	return &env{d: d, q: q, engine: e, ix: sq.NewAsyncIndexer(q, opts...)}
}

func (e *env) drain(t *testing.T) int {
	t.Helper()
	n, err := e.q.RunDue(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	return n
}

func (e *env) ids(t *testing.T, index string) []string {
	t.Helper()
	res, err := e.engine.Index(index).Search(t.Context(), search.Query{PerPage: search.MaxPerPage})
	if err != nil {
		t.Fatal(err)
	}
	out := []string{}
	for _, h := range res.Hits {
		out = append(out, h.ID)
	}
	return out
}

func docs(n int) []search.Document {
	out := make([]search.Document, n)
	for i := range out {
		out[i] = search.Document{ID: fmt.Sprint(i + 1), Text: "doc"}
	}
	return out
}

func TestUpsertChunksIntoJobs(t *testing.T) {
	e := newEnv(t, sq.WithChunkSize(2))
	jobIDs, err := e.ix.Upsert(t.Context(), "docs", docs(5)...)
	if err != nil || len(jobIDs) != 3 {
		t.Fatalf("job ids = %v, err %v; want 3 jobs", jobIDs, err)
	}
	if got := e.ids(t, "docs"); len(got) != 0 {
		t.Fatalf("documents indexed before the workers ran: %v", got)
	}
	if n := e.drain(t); n != 3 {
		t.Errorf("RunDue handled %d jobs, want 3", n)
	}
	if got := e.ids(t, "docs"); !slices.Equal(got, []string{"1", "2", "3", "4", "5"}) {
		t.Errorf("indexed ids = %v", got)
	}
}

func TestJobsRunOnSearchQueueWithDefaults(t *testing.T) {
	e := newEnv(t)
	if _, err := e.ix.Upsert(t.Context(), "docs", docs(1)...); err != nil {
		t.Fatal(err)
	}
	jobs, err := e.d.ListJobs(t.Context(), fq.JobFilter{})
	if err != nil || len(jobs) != 1 {
		t.Fatalf("jobs = %v, err %v", jobs, err)
	}
	j := jobs[0]
	if j.Kind != sq.KindIndexBatch || j.Queue != sq.DefaultQueue || j.MaxAttempts != 8 {
		t.Errorf("job = kind %q queue %q maxAttempts %d", j.Kind, j.Queue, j.MaxAttempts)
	}
}

func TestEnqueueOptionsOverrideDefaults(t *testing.T) {
	e := newEnv(t, sq.WithEnqueueOptions(fq.OnQueue("bulk"), fq.Priority(3)))
	if _, err := e.ix.Flush(t.Context(), "docs"); err != nil {
		t.Fatal(err)
	}
	jobs, _ := e.d.ListJobs(t.Context(), fq.JobFilter{})
	if len(jobs) != 1 || jobs[0].Queue != "bulk" || jobs[0].Priority != 3 {
		t.Errorf("jobs = %+v", jobs)
	}
}

func TestDeleteAndFlushJobs(t *testing.T) {
	e := newEnv(t, sq.WithChunkSize(2))
	ctx := t.Context()
	if err := e.engine.Index("docs").Upsert(ctx, docs(5)...); err != nil {
		t.Fatal(err)
	}
	if _, err := e.ix.Delete(ctx, "docs", "1", "2", "3"); err != nil {
		t.Fatal(err)
	}
	e.drain(t)
	if got := e.ids(t, "docs"); !slices.Equal(got, []string{"4", "5"}) {
		t.Errorf("after delete = %v", got)
	}
	if _, err := e.ix.Flush(ctx, "docs"); err != nil {
		t.Fatal(err)
	}
	e.drain(t)
	if got := e.ids(t, "docs"); len(got) != 0 {
		t.Errorf("after flush = %v", got)
	}
}

func TestRecordsGroupByIndex(t *testing.T) {
	e := newEnv(t)
	recs := []search.Searchable{
		post{"posts", "1", "a"}, post{"pages", "1", "b"}, post{"posts", "2", "c"},
	}
	jobIDs, err := e.ix.IndexRecords(t.Context(), recs...)
	if err != nil || len(jobIDs) != 2 {
		t.Fatalf("job ids = %v, err %v; want one job per index", jobIDs, err)
	}
	e.drain(t)
	if got := e.ids(t, "posts"); !slices.Equal(got, []string{"1", "2"}) {
		t.Errorf("posts = %v", got)
	}
	if got := e.ids(t, "pages"); !slices.Equal(got, []string{"1"}) {
		t.Errorf("pages = %v", got)
	}
	if _, err := e.ix.DeleteRecords(t.Context(), recs[0], recs[2]); err != nil {
		t.Fatal(err)
	}
	e.drain(t)
	if got := e.ids(t, "posts"); len(got) != 0 {
		t.Errorf("posts after DeleteRecords = %v", got)
	}
	if got := e.ids(t, "pages"); len(got) != 1 {
		t.Errorf("pages after DeleteRecords = %v", got)
	}
}

func TestNothingToEnqueue(t *testing.T) {
	e := newEnv(t)
	for _, f := range []func() ([]string, error){
		func() ([]string, error) { return e.ix.Upsert(t.Context(), "docs") },
		func() ([]string, error) { return e.ix.Delete(t.Context(), "docs") },
		func() ([]string, error) { return e.ix.IndexRecords(t.Context()) },
		func() ([]string, error) { return e.ix.UpsertTx(t.Context(), e.d.Begin(), "docs") },
	} {
		if ids, err := f(); ids != nil || err != nil {
			t.Errorf("empty enqueue = %v, %v", ids, err)
		}
	}
	if n := e.drain(t); n != 0 {
		t.Errorf("handled %d jobs", n)
	}
}

func TestTransactionalEnqueue(t *testing.T) {
	e := newEnv(t)
	ctx := t.Context()

	tx := e.d.Begin()
	if _, err := e.ix.UpsertTx(ctx, tx, "docs", docs(2)...); err != nil {
		t.Fatal(err)
	}
	if _, err := e.ix.IndexRecordsTx(ctx, tx, post{"docs", "9", "x"}); err != nil {
		t.Fatal(err)
	}
	if n := e.drain(t); n != 0 {
		t.Fatalf("jobs ran before commit: %d", n)
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	if n := e.drain(t); n != 2 {
		t.Errorf("jobs after commit = %d, want 2", n)
	}
	if got := e.ids(t, "docs"); !slices.Equal(got, []string{"1", "2", "9"}) {
		t.Errorf("ids = %v", got)
	}

	tx = e.d.Begin()
	if _, err := e.ix.DeleteTx(ctx, tx, "docs", "1"); err != nil {
		t.Fatal(err)
	}
	if _, err := e.ix.FlushTx(ctx, tx, "docs"); err != nil {
		t.Fatal(err)
	}
	if _, err := e.ix.DeleteRecordsTx(ctx, tx, post{"docs", "9", ""}); err != nil {
		t.Fatal(err)
	}
	_ = tx.Rollback()
	if n := e.drain(t); n != 0 {
		t.Errorf("rolled-back jobs ran: %d", n)
	}
	if got := e.ids(t, "docs"); len(got) != 3 {
		t.Errorf("ids after rollback = %v", got)
	}
}

func TestEnqueueTxWithoutSupportFails(t *testing.T) {
	e := newEnv(t)
	_, err := e.ix.UpsertTx(t.Context(), struct{}{}, "docs", docs(1)...)
	if !errors.Is(err, fq.ErrNoTx) {
		t.Errorf("err = %v, want ErrNoTx", err)
	}
}

func TestPayloadRoundTrip(t *testing.T) {
	in := sq.IndexBatchJob{Index: "docs", Documents: []search.Document{{
		ID: "1", Text: "t", Fields: map[string]any{"a": "b"}, Metadata: map[string]any{"m": true},
	}}}
	b, err := json.Marshal(in)
	if err != nil {
		t.Fatal(err)
	}
	var out sq.IndexBatchJob
	if err := json.Unmarshal(b, &out); err != nil {
		t.Fatal(err)
	}
	if out.Index != "docs" || out.Documents[0].Fields["a"] != "b" || out.Documents[0].Metadata["m"] != true {
		t.Errorf("round trip = %+v", out)
	}
}

type flaky struct {
	search.Engine
	err error
}

func (f flaky) Index(name string) search.Index { return flakyIndex{f.Engine.Index(name), f.err} }

type flakyIndex struct {
	search.Index
	err error
}

func (i flakyIndex) Upsert(context.Context, ...search.Document) error { return i.err }

func TestWorkerFailureRetriesAndBadInputIsDiscarded(t *testing.T) {
	for _, tc := range []struct {
		name  string
		index string
		err   error
		want  fq.JobState
	}{
		{"transient error retries", "docs", errors.New("backend down"), fq.JobPending},
		{"invalid document is discarded", "docs", fmt.Errorf("x: %w", search.ErrEmptyID), fq.JobFailed},
		{"invalid index name is discarded", "bad name", nil, fq.JobFailed},
	} {
		t.Run(tc.name, func(t *testing.T) {
			d := fq.NewMemoryDriver()
			q := fq.New(d)
			sq.RegisterWorkers(q, flaky{searchtest.NewFakeEngine(), tc.err})
			if _, err := fq.Enqueue(t.Context(), q, sq.IndexBatchJob{Index: tc.index, Documents: docs(1)}); err != nil {
				t.Fatal(err)
			}
			if _, err := q.RunDue(t.Context()); err != nil {
				t.Fatal(err)
			}
			jobs, _ := d.ListJobs(t.Context(), fq.JobFilter{})
			if len(jobs) != 1 || jobs[0].State != tc.want {
				t.Fatalf("jobs = %+v, want state %q", jobs, tc.want)
			}
		})
	}
}
