package nock

import "github.com/fletchhq/search"

// Plan is a rendered statement for tests.
type Plan struct {
	SQL  string
	Args []any
}

// PlanSearch renders the statements a Search of the given dialect runs.
func PlanSearch(e *Engine, name string, q search.Query) (count, rows Plan, facets map[string]Plan, err error) {
	t, err := e.table(name)
	if err != nil {
		return
	}
	p, err := e.dialect.search(t, q.Normalize())
	if err != nil {
		return
	}
	facets = map[string]Plan{}
	for _, f := range p.facets {
		facets[f.field] = Plan{f.stmt.sql, f.stmt.args}
	}
	return Plan{p.count.sql, p.count.args}, Plan{p.rows.sql, p.rows.args}, facets, nil
}

// PlanUpsert renders the upsert statements of one document.
func PlanUpsert(e *Engine, name string, d search.Document) ([]Plan, error) {
	t, err := e.table(name)
	if err != nil {
		return nil, err
	}
	var out []Plan
	for _, s := range e.dialect.upsert(t, row{id: d.ID, text: d.Text, extra: "", fields: "{}", metadata: "{}"}) {
		out = append(out, Plan{s.sql, s.args})
	}
	return out, nil
}
