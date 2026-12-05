package nock

import (
	"slices"
	"strings"

	"github.com/fletchhq/search"
)

// sqliteDialect keeps documents in a table and their words in an FTS5 table
// that shares the table's rowid.
type sqliteDialect struct{}

func sqliteNames(t table) (docs, fts string) {
	return quoteIdent(t.base), quoteIdent(t.base + "_fts")
}

func (sqliteDialect) ddl(t table) []stmt {
	docs, fts := sqliteNames(t)
	return []stmt{
		{sql: `CREATE TABLE IF NOT EXISTS ` + docs + ` (
	id TEXT PRIMARY KEY,
	text TEXT NOT NULL DEFAULT '',
	fields TEXT NOT NULL DEFAULT '{}',
	metadata TEXT NOT NULL DEFAULT '{}'
)`},
		{sql: `CREATE VIRTUAL TABLE IF NOT EXISTS ` + fts + ` USING fts5(text, extra, tokenize = 'unicode61 remove_diacritics 2')`},
	}
}

func (sqliteDialect) upsert(t table, r row) []stmt {
	docs, fts := sqliteNames(t)
	return []stmt{
		{
			sql: `INSERT INTO ` + docs + ` (id, text, fields, metadata) VALUES (?, ?, ?, ?)
ON CONFLICT (id) DO UPDATE SET text = excluded.text, fields = excluded.fields, metadata = excluded.metadata`,
			args: []any{r.id, r.text, r.fields, r.metadata},
		},
		{sql: `DELETE FROM ` + fts + ` WHERE rowid = (SELECT rowid FROM ` + docs + ` WHERE id = ?)`, args: []any{r.id}},
		{
			sql:  `INSERT INTO ` + fts + ` (rowid, text, extra) SELECT rowid, ?, ? FROM ` + docs + ` WHERE id = ?`,
			args: []any{r.text, r.extra, r.id},
		},
	}
}

func (sqliteDialect) deleteIDs(t table, ids []string) []stmt {
	if len(ids) == 0 {
		return nil
	}
	docs, fts := sqliteNames(t)
	in := placeholders(len(ids), func(int) string { return "?" })
	args := make([]any, len(ids))
	for i, id := range ids {
		args[i] = id
	}
	return []stmt{
		{sql: `DELETE FROM ` + fts + ` WHERE rowid IN (SELECT rowid FROM ` + docs + ` WHERE id IN (` + in + `))`, args: args},
		{sql: `DELETE FROM ` + docs + ` WHERE id IN (` + in + `)`, args: slices.Clone(args)},
	}
}

func (sqliteDialect) flush(t table) []stmt {
	docs, fts := sqliteNames(t)
	return []stmt{{sql: `DELETE FROM ` + fts}, {sql: `DELETE FROM ` + docs}}
}

func (sqliteDialect) drop(t table) []stmt {
	docs, fts := sqliteNames(t)
	return []stmt{{sql: `DROP TABLE IF EXISTS ` + fts}, {sql: `DROP TABLE IF EXISTS ` + docs}}
}

// sqlitePath renders a field name as a JSON path: a.b becomes $."a"."b".
func sqlitePath(field string) string {
	segs := pathSegments(field)
	for i, s := range segs {
		segs[i] = `"` + s + `"`
	}
	return "$." + strings.Join(segs, ".")
}

// ftsMatch renders words as quoted FTS5 terms, which FTS5 ANDs.
func ftsMatch(words []string) string {
	q := make([]string, len(words))
	for i, w := range words {
		q[i] = `"` + w + `"`
	}
	return strings.Join(q, " ")
}

func (sqliteDialect) search(t table, q search.Query) (searchPlan, error) {
	docs, fts := sqliteNames(t)
	words := search.Tokens(q.Text)
	ranked := len(words) > 0

	from := ` FROM ` + docs + ` AS d`
	var fromArgs []any
	where := []string{}
	var whereArgs []any
	if ranked {
		from += ` JOIN ` + fts + ` ON ` + fts + `.rowid = d.rowid`
		where = append(where, fts+` MATCH ?`)
		whereArgs = append(whereArgs, ftsMatch(words))
	}
	for _, field := range sortedKeys(q.Filters) {
		vals, err := search.FilterValues(q.Filters[field])
		if err != nil {
			return searchPlan{}, filterErr(field, err)
		}
		cond, args := sqliteFilter(field, vals)
		where = append(where, cond)
		whereArgs = append(whereArgs, args...)
	}
	whereSQL := ""
	if len(where) > 0 {
		whereSQL = ` WHERE ` + strings.Join(where, ` AND `)
	}

	plan := searchPlan{headlineField: search.HighlightTextKey}
	plan.count = stmt{
		sql:  `SELECT count(*)` + from + whereSQL,
		args: append(slices.Clone(fromArgs), whereArgs...),
	}

	sel := `SELECT d.id, d.text, d.fields, d.metadata, `
	var selArgs []any
	if ranked {
		sel += `-bm25(` + fts + `), `
	} else {
		sel += `0.0, `
	}
	if ranked && wantsTextHighlight(q) {
		sel += `snippet(` + fts + `, 0, ?, ?, '...', 32)`
		selArgs = append(selArgs, q.HighlightPreTag, q.HighlightPostTag)
	} else {
		sel += `NULL`
	}

	var order []string
	var orderArgs []any
	for _, k := range q.Sort {
		if k.Field == search.ScoreField {
			if ranked {
				order = append(order, `bm25(`+fts+`) `+sortDir(!k.Desc))
			}
			continue
		}
		path := sqlitePath(k.Field)
		order = append(order,
			`json_extract(d.fields, ?) IS NULL`,
			`json_extract(d.fields, ?) `+sortDir(k.Desc))
		orderArgs = append(orderArgs, path, path)
	}
	if len(q.Sort) == 0 && ranked {
		order = append(order, `bm25(`+fts+`) ASC`)
	}
	order = append(order, `d.id ASC`)

	rowsSQL := sel + from + whereSQL + ` ORDER BY ` + strings.Join(order, `, `) + ` LIMIT ? OFFSET ?`
	args := slices.Concat(selArgs, fromArgs, whereArgs, orderArgs, []any{q.PerPage, q.Offset()})
	plan.rows = stmt{sql: rowsSQL, args: args}

	for _, field := range q.Facets {
		fsql := `SELECT CASE j.type WHEN 'true' THEN 'true' WHEN 'false' THEN 'false' ELSE CAST(j.value AS TEXT) END AS v, count(*) AS c` +
			from + `, json_each(d.fields, ?) AS j` + whereSQL
		if len(where) > 0 {
			fsql += ` AND `
		} else {
			fsql += ` WHERE `
		}
		fsql += `j.type NOT IN ('null', 'object', 'array') GROUP BY v ORDER BY c DESC, v ASC`
		plan.facets = append(plan.facets, facetStmt{
			field: field,
			stmt:  stmt{sql: fsql, args: slices.Concat(fromArgs, []any{sqlitePath(field)}, whereArgs)},
		})
	}
	return plan, nil
}

// sqliteFilter matches a document whose field, or one element of the
// field's array, equals any of vals.
func sqliteFilter(field string, vals []any) (string, []any) {
	var conds []string
	args := []any{sqlitePath(field)}
	var plain []any
	for _, v := range vals {
		switch b := v.(type) {
		case bool:
			if b {
				conds = append(conds, `jf.type = 'true'`)
			} else {
				conds = append(conds, `jf.type = 'false'`)
			}
		default:
			plain = append(plain, v)
		}
	}
	if len(plain) > 0 {
		conds = append(conds, `jf.value IN (`+placeholders(len(plain), func(int) string { return "?" })+`)`)
		args = append(args, plain...)
	}
	if len(conds) == 0 {
		return `0`, nil
	}
	return `EXISTS (SELECT 1 FROM json_each(d.fields, ?) AS jf WHERE ` + strings.Join(conds, ` OR `) + `)`, args
}

func sortedKeys(m map[string]any) []string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	slices.Sort(keys)
	return keys
}
