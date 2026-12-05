package nock

import (
	"encoding/json"
	"fmt"
	"strconv"
	"strings"

	"github.com/fletchhq/search"
)

// postgresDialect keeps documents in one table with a weighted tsvector
// column (body A, string fields B) under a GIN index.
type postgresDialect struct{ config string }

func (postgresDialect) ddl(t table) []stmt {
	tbl := quoteIdent(t.base)
	return []stmt{
		{sql: `CREATE TABLE IF NOT EXISTS ` + tbl + ` (
	id text PRIMARY KEY,
	text text NOT NULL DEFAULT '',
	fields jsonb NOT NULL DEFAULT '{}',
	metadata jsonb NOT NULL DEFAULT '{}',
	tsv tsvector NOT NULL
)`},
		{sql: `CREATE INDEX IF NOT EXISTS ` + quoteIdent(t.base+"_tsv_idx") + ` ON ` + tbl + ` USING GIN (tsv)`},
		{sql: `CREATE INDEX IF NOT EXISTS ` + quoteIdent(t.base+"_fields_idx") + ` ON ` + tbl + ` USING GIN (fields jsonb_path_ops)`},
	}
}

func (d postgresDialect) upsert(t table, r row) []stmt {
	return []stmt{{
		sql: `INSERT INTO ` + quoteIdent(t.base) + ` (id, text, fields, metadata, tsv)
VALUES ($1, $2, $3::jsonb, $4::jsonb, setweight(to_tsvector($5::regconfig, $2), 'A') || setweight(to_tsvector($5::regconfig, $6), 'B'))
ON CONFLICT (id) DO UPDATE SET text = excluded.text, fields = excluded.fields, metadata = excluded.metadata, tsv = excluded.tsv`,
		args: []any{r.id, r.text, r.fields, r.metadata, d.config, r.extra},
	}}
}

func (postgresDialect) deleteIDs(t table, ids []string) []stmt {
	if len(ids) == 0 {
		return nil
	}
	args := make([]any, len(ids))
	for i, id := range ids {
		args[i] = id
	}
	in := placeholders(len(ids), func(i int) string { return "$" + strconv.Itoa(i+1) })
	return []stmt{{sql: `DELETE FROM ` + quoteIdent(t.base) + ` WHERE id IN (` + in + `)`, args: args}}
}

func (postgresDialect) flush(t table) []stmt {
	return []stmt{{sql: `DELETE FROM ` + quoteIdent(t.base)}}
}

func (postgresDialect) drop(t table) []stmt {
	return []stmt{{sql: `DROP TABLE IF EXISTS ` + quoteIdent(t.base)}}
}

// pgArgs numbers placeholders in the order arguments are added.
type pgArgs struct{ list []any }

func (a *pgArgs) add(v any) string {
	a.list = append(a.list, v)
	return "$" + strconv.Itoa(len(a.list))
}

// pgPath renders a field name as a text[] path literal: a.b becomes {a,b}.
func pgPath(field string) string { return "{" + strings.Join(pathSegments(field), ",") + "}" }

func (d postgresDialect) search(t table, q search.Query) (searchPlan, error) {
	tbl := quoteIdent(t.base)
	words := search.Tokens(q.Text)
	ranked := len(words) > 0

	// Every statement shares the FROM and WHERE below, so each builds its own
	// argument list in the same order: config and text first, then filters.
	build := func(a *pgArgs) (from, where string, err error) {
		from = ` FROM ` + tbl + ` AS d`
		var conds []string
		if ranked {
			from += ` CROSS JOIN websearch_to_tsquery(` + a.add(d.config) + `::regconfig, ` + a.add(q.Text) + `) AS q`
			conds = append(conds, `d.tsv @@ q`)
		}
		for _, field := range sortedKeys(q.Filters) {
			vals, err := search.FilterValues(q.Filters[field])
			if err != nil {
				return "", "", filterErr(field, err)
			}
			if len(vals) == 0 {
				conds = append(conds, `FALSE`)
				continue
			}
			path := a.add(pgPath(field))
			alts := make([]string, len(vals))
			for i, v := range vals {
				b, err := json.Marshal(v)
				if err != nil {
					return "", "", filterErr(field, err)
				}
				alts[i] = `(d.fields #> ` + path + `::text[]) @> ` + a.add(string(b)) + `::jsonb`
			}
			conds = append(conds, `(`+strings.Join(alts, ` OR `)+`)`)
		}
		if len(conds) > 0 {
			where = ` WHERE ` + strings.Join(conds, ` AND `)
		}
		return from, where, nil
	}

	plan := searchPlan{headlineField: search.HighlightTextKey}

	var a pgArgs
	from, where, err := build(&a)
	if err != nil {
		return searchPlan{}, err
	}
	plan.count = stmt{sql: `SELECT count(*)` + from + where, args: a.list}

	a = pgArgs{}
	from, where, err = build(&a)
	if err != nil {
		return searchPlan{}, err
	}
	sel := `SELECT d.id, d.text, d.fields, d.metadata, `
	if ranked {
		sel += `ts_rank(d.tsv, q)::float8, `
	} else {
		sel += `0::float8, `
	}
	if ranked && wantsTextHighlight(q) {
		sel += `ts_headline(` + a.add(d.config) + `::regconfig, d.text, q, ` + a.add(headlineOptions(q)) + `)`
	} else {
		sel += `NULL::text`
	}
	var order []string
	for _, k := range q.Sort {
		if k.Field == search.ScoreField {
			if ranked {
				order = append(order, `ts_rank(d.tsv, q) `+sortDir(k.Desc))
			}
			continue
		}
		p := a.add(pgPath(k.Field))
		order = append(order,
			`(d.fields #> `+p+`::text[]) IS NULL`,
			`(d.fields #> `+p+`::text[]) `+sortDir(k.Desc))
	}
	if len(q.Sort) == 0 && ranked {
		order = append(order, `ts_rank(d.tsv, q) DESC`)
	}
	order = append(order, `d.id COLLATE "C" ASC`)
	plan.rows = stmt{
		sql: sel + from + where + ` ORDER BY ` + strings.Join(order, `, `) +
			` LIMIT ` + a.add(q.PerPage) + ` OFFSET ` + a.add(q.Offset()),
		args: a.list,
	}

	for _, field := range q.Facets {
		a = pgArgs{}
		from, where, err = build(&a)
		if err != nil {
			return searchPlan{}, err
		}
		p := a.add(pgPath(field))
		join := `, LATERAL jsonb_array_elements(CASE jsonb_typeof(d.fields #> ` + p + `::text[])` +
			` WHEN 'array' THEN d.fields #> ` + p + `::text[]` +
			` ELSE jsonb_build_array(d.fields #> ` + p + `::text[]) END) AS e(v)`
		cond := `jsonb_typeof(e.v) NOT IN ('null', 'object', 'array')`
		if where == "" {
			where = ` WHERE ` + cond
		} else {
			where += ` AND ` + cond
		}
		plan.facets = append(plan.facets, facetStmt{
			field: field,
			stmt: stmt{
				sql:  `SELECT e.v #>> '{}' AS val, count(*) AS c` + from + join + where + ` GROUP BY 1 ORDER BY c DESC, (e.v #>> '{}') COLLATE "C" ASC`,
				args: a.list,
			},
		})
	}
	return plan, nil
}

// headlineOptions renders the ts_headline option string; tags are quoted so
// commas and spaces in them survive.
func headlineOptions(q search.Query) string {
	quote := func(s string) string { return `"` + strings.ReplaceAll(s, `"`, `""`) + `"` }
	return fmt.Sprintf("StartSel=%s, StopSel=%s, MaxFragments=1, MaxWords=32, MinWords=8",
		quote(q.HighlightPreTag), quote(q.HighlightPostTag))
}
