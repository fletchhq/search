package nock_test

import (
	"slices"
	"strconv"
	"strings"
	"testing"

	fnock "github.com/fletchhq/fletch/nock"

	"github.com/fletchhq/search"
	searchnock "github.com/fletchhq/search/nock"
)

func pgEngine(t *testing.T) *searchnock.Engine {
	t.Helper()
	e, err := searchnock.New(fnock.Wrap(nil, fnock.Postgres))
	if err != nil {
		t.Fatal(err)
	}
	return e
}

func mustContain(t *testing.T, sql string, parts ...string) {
	t.Helper()
	for _, p := range parts {
		if !strings.Contains(sql, p) {
			t.Errorf("SQL lacks %q:\n%s", p, sql)
		}
	}
}

func TestPostgresSearchPlan(t *testing.T) {
	q := search.Query{
		Text:            "full text",
		Filters:         map[string]any{"category": []string{"books", "articles"}, "price": 20},
		Facets:          []string{"tags"},
		Sort:            []search.SortKey{{Field: "price", Desc: true}},
		Page:            2,
		PerPage:         10,
		HighlightFields: []string{"text"},
		HighlightPreTag: "<b>",
	}
	count, rows, facets, err := searchnock.PlanSearch(pgEngine(t), "docs", q)
	if err != nil {
		t.Fatal(err)
	}
	mustContain(t, count.SQL, `SELECT count(*) FROM "search_docs" AS d`, `websearch_to_tsquery($1::regconfig, $2)`, `d.tsv @@ q`)
	mustContain(t, rows.SQL,
		`ts_rank(d.tsv, q)::float8`,
		`ts_headline(`,
		`(d.fields #> $`,
		`::text[]) @> $`,
		` OR `,
		`ORDER BY (d.fields #> `,
		`IS NULL`,
		`DESC`,
		`d.id COLLATE "C" ASC`,
		`LIMIT $`, `OFFSET $`,
	)
	if got := rows.Args[0:2]; !slices.Equal(got, []any{"english", "full text"}) {
		t.Errorf("leading args = %v", got)
	}
	last := rows.Args[len(rows.Args)-2:]
	if !slices.Equal(last, []any{10, 10}) {
		t.Errorf("limit/offset args = %v", last)
	}
	if !slices.Contains(rows.Args, any(`"books"`)) || !slices.Contains(rows.Args, any(`20`)) {
		t.Errorf("filter args are not JSON literals: %v", rows.Args)
	}
	if !slices.Contains(rows.Args, any(`StartSel="<b>", StopSel="</em>", MaxFragments=1, MaxWords=32, MinWords=8`)) {
		t.Errorf("headline options missing: %v", rows.Args)
	}
	f, ok := facets["tags"]
	if !ok {
		t.Fatal("no tags facet statement")
	}
	mustContain(t, f.SQL, `jsonb_array_elements(CASE jsonb_typeof(`, `jsonb_typeof(e.v) NOT IN`, `GROUP BY 1`)
}

func TestPostgresPlaceholdersMatchArgs(t *testing.T) {
	q := search.Query{Text: "a", Filters: map[string]any{"x": 1, "y": []int{1, 2}}, Facets: []string{"z"}, HighlightFields: []string{"text"}, Sort: []search.SortKey{{Field: "x"}}}
	count, rows, facets, err := searchnock.PlanSearch(pgEngine(t), "docs", q)
	if err != nil {
		t.Fatal(err)
	}
	for name, p := range map[string]searchnock.Plan{"count": count, "rows": rows, "facet": facets["z"]} {
		for i := range p.Args {
			if !strings.Contains(p.SQL, "$"+strconv.Itoa(i+1)) {
				t.Errorf("%s: placeholder $%d unused in %s", name, i+1, p.SQL)
			}
		}
		if strings.Contains(p.SQL, "$"+strconv.Itoa(len(p.Args)+1)) {
			t.Errorf("%s: placeholder beyond %d args in %s", name, len(p.Args), p.SQL)
		}
	}
}

func TestPostgresMatchAllHasNoTextSearch(t *testing.T) {
	count, rows, _, err := searchnock.PlanSearch(pgEngine(t), "docs", search.Query{Text: "!!!"})
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(count.SQL, "tsquery") || strings.Contains(rows.SQL, "tsquery") {
		t.Errorf("punctuation-only text must match all:\n%s", rows.SQL)
	}
	mustContain(t, rows.SQL, `0::float8`, `NULL::text`)
}

func TestPostgresUpsertWeightsBodyOverFields(t *testing.T) {
	plans, err := searchnock.PlanUpsert(pgEngine(t), "docs", search.Document{ID: "1", Text: "x"})
	if err != nil || len(plans) != 1 {
		t.Fatalf("plans = %v, err %v", plans, err)
	}
	mustContain(t, plans[0].SQL, `ON CONFLICT (id) DO UPDATE`, `setweight(to_tsvector($5::regconfig, $2), 'A')`, `setweight(to_tsvector($5::regconfig, $6), 'B')`)
}

func TestSearchPlansRejectBadFilters(t *testing.T) {
	for _, f := range []any{nil, map[string]any{"a": 1}, [][]int{{1}}, struct{}{}} {
		_, _, _, err := searchnock.PlanSearch(pgEngine(t), "docs", search.Query{Filters: map[string]any{"k": f}})
		if err == nil {
			t.Errorf("filter value %#v accepted", f)
		}
	}
}
