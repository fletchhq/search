package nock

import (
	"fmt"
	"strings"

	"github.com/fletchhq/search"
)

type table struct{ base string }

type stmt struct {
	sql  string
	args []any
}

type row struct {
	id, text, extra, fields, metadata string
}

type facetStmt struct {
	field string
	stmt  stmt
}

// searchPlan is every statement one Search runs. The rows statement selects
// id, text, fields, metadata, score, headline; the headline is of
// headlineField.
type searchPlan struct {
	count         stmt
	rows          stmt
	facets        []facetStmt
	headlineField string
}

type dialect interface {
	ddl(t table) []stmt
	upsert(t table, r row) []stmt
	deleteIDs(t table, ids []string) []stmt
	flush(t table) []stmt
	drop(t table) []stmt
	search(t table, q search.Query) (searchPlan, error)
}

func quoteIdent(s string) string { return `"` + s + `"` }

// wantsTextHighlight reports whether q asks for a highlight of the body.
func wantsTextHighlight(q search.Query) bool {
	for _, f := range q.HighlightFields {
		if f == search.HighlightTextKey {
			return true
		}
	}
	return false
}

// pathSegments splits a validated field name into its dot-separated parts.
func pathSegments(field string) []string { return strings.Split(field, ".") }

func placeholders(n int, one func(i int) string) string {
	parts := make([]string, n)
	for i := range parts {
		parts[i] = one(i)
	}
	return strings.Join(parts, ", ")
}

func sortDir(desc bool) string {
	if desc {
		return "DESC"
	}
	return "ASC"
}

func filterErr(field string, err error) error {
	return fmt.Errorf("search/nock: filter %q: %w", field, err)
}
