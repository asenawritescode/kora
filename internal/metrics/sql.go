package metrics

import (
	"fmt"
	"slices"
	"strings"

	"github.com/asenawritescode/kora/internal/db"
	"github.com/asenawritescode/kora/internal/doctype"
)

// Table name prefixes of a fact model: _kora_fact_<model> and _kora_fact_summary_<model>.
const (
	factTablePrefix    = "_kora_fact_"
	summaryTablePrefix = "_kora_fact_summary_"
)

// build renders the plan as one statement and returns its arguments in placeholder order.
// Every placeholder is "?"; db.Rebind converts them for the dialect.
func (p plan) build(d db.Dialect) (string, []any) {
	if p.summary {
		return p.summarySQL(d)
	}
	return p.factsSQL(d)
}

// summarySQL reads one row per business day and group from the daily summary.
func (p plan) summarySQL(d db.Dialect) (string, []any) {
	q := d.QuoteIdent
	var args []any
	sel := []string{q("business_date")}
	group := []string{q("business_date")}
	grain := ""
	if len(p.dims) == 1 {
		grain = p.dims[0].name
		sel = append(sel, q("grain_value"))
		group = append(group, q("grain_value"))
	}
	for _, s := range p.series {
		value := q("row_count")
		if s.agg == aggSum {
			value = q(s.column)
		}
		sel = append(sel, "SUM("+p.withConds(d, "", s.conds, value, &args)+")")
	}
	args = append(args, grain)
	where := append([]string{q("grain") + " = ?"}, p.rangeConds(d, "", &args)...)
	where = append(where, p.scopeConds(d, "", false, &args)...)
	where = append(where, p.filterConds(d, "", &args)...)
	having := p.keepGroups(d, "", true, &args)
	stmt := fmt.Sprintf("SELECT %s FROM %s WHERE %s GROUP BY %s%s",
		strings.Join(sel, ", "), q(p.summaryTable()), strings.Join(where, " AND "), strings.Join(group, ", "), having)
	return stmt, args
}

// factsSQL aggregates the fact rows, header and line, per day and group. Measures sum over every row,
// as the summary does. A count takes header rows only, so a record with lines counts once, unless the
// query groups by a line dimension: then it reads the line rows only and counts distinct records.
func (p plan) factsSQL(d db.Dialect) (string, []any) {
	q := d.QuoteIdent
	var args []any
	const f = "f."
	sel := []string{f + q("business_date")}
	group := []string{f + q("business_date")}
	for _, dim := range p.dims {
		sel = append(sel, f+q(dim.alias))
		group = append(group, f+q(dim.alias))
	}
	for _, s := range p.series {
		sel = append(sel, p.factsAggregate(d, f, s, &args))
	}
	union := p.factsUnion(d, &args)
	having := p.keepGroups(d, f, false, &args)
	stmt := fmt.Sprintf("SELECT %s FROM (%s) AS f GROUP BY %s%s",
		strings.Join(sel, ", "), union, strings.Join(group, ", "), having)
	return stmt, args
}

// keepGroups is the HAVING clause that keeps a group only when one of its rows meets the conditions of a
// series, so a group no metric matches (a status a sales metric leaves out) is not shown at zero. It is
// empty when a series has no conditions, because every row then matches. Its arguments are appended to args
// after the ones already rendered, which is the order the statement reads them in.
func (p plan) keepGroups(d db.Dialect, prefix string, summary bool, args *[]any) string {
	conds := make([][]predicate, len(p.series))
	for i, s := range p.series {
		conds[i] = p.seriesConds(s, summary)
		if len(conds[i]) == 0 {
			return ""
		}
	}
	parts := make([]string, 0, len(p.series))
	for _, c := range conds {
		parts = append(parts, "("+p.condition(d, prefix, c, args)+")")
	}
	return " HAVING MAX(CASE WHEN " + strings.Join(parts, " OR ") + " THEN 1 ELSE 0 END) = 1"
}

// seriesConds are the conditions a row must meet to feed a series, the same ones the aggregates use: a header
// count takes header rows only, a count_distinct skips empty values. The summary has one row count and no
// line_id, so its counts take the series' own conditions alone.
func (p plan) seriesConds(s series, summary bool) []predicate {
	switch s.agg {
	case aggCount:
		if summary || p.hasLineDim() {
			return s.conds
		}
		return append([]predicate{{field: "line_id", op: "=", value: ""}}, s.conds...)
	case aggCountDistinct:
		return append([]predicate{{field: s.column, op: "!=", value: ""}}, s.conds...)
	}
	return s.conds
}

// factsUnion is the fact rows the query reads: the header rows unless a line dimension is grouped by,
// and the line rows when the record type has lines. Its arguments are appended to args.
func (p plan) factsUnion(d db.Dialect, args *[]any) string {
	var parts []string
	if !p.hasLineDim() {
		parts = append(parts, p.factsPart(d, p.model.Facts.TableName(p.model), false, args))
	}
	if p.model.Facts.Lines != "" {
		parts = append(parts, p.factsPart(d, p.model.Facts.LineTableName(p.model), true, args))
	}
	return strings.Join(parts, " UNION ALL ")
}

// factsAggregate renders one series over the derived table alias f.
func (p plan) factsAggregate(d db.Dialect, f string, s series, args *[]any) string {
	switch s.agg {
	case aggCount:
		if p.hasLineDim() {
			// A line dimension reads line rows, so a record with several lines in one group counts once.
			if len(s.conds) == 0 {
				return "COUNT(DISTINCT " + f + d.QuoteIdent("record_id") + ")"
			}
			return "COUNT(DISTINCT CASE WHEN " + p.condition(d, f, s.conds, args) + " THEN " + f + d.QuoteIdent("record_id") + " ELSE NULL END)"
		}
		// Without a line dimension a count takes header rows only.
		conds := append([]predicate{{field: "line_id", op: "=", value: ""}}, s.conds...)
		return "SUM(" + p.caseWhen(d, f, conds, "1", args) + ")"
	case aggSum:
		return "SUM(" + p.withConds(d, f, s.conds, f+d.QuoteIdent(s.column), args) + ")"
	}
	// count_distinct: an empty value is not a value, so it is not counted.
	conds := append([]predicate{{field: s.column, op: "!=", value: ""}}, s.conds...)
	// NULL, not 0, is the else branch: Postgres rejects a CASE that mixes a text value with an integer.
	return "COUNT(DISTINCT CASE WHEN " + p.condition(d, f, conds, args) + " THEN " + f + d.QuoteIdent(s.column) + " ELSE NULL END)"
}

// factsPart selects the rows of one fact table that fall in the query's scope and range. Fact columns
// are qualified with the fact alias, because the joins of a path dimension bring in other tables with
// the same column names. A line table part keeps only rows with a line id: a line row with an empty id
// is never a header, so it cannot be counted as one.
func (p plan) factsPart(d db.Dialect, table string, lines bool, args *[]any) string {
	q := d.QuoteIdent
	var selects []string
	for _, c := range p.factsColumns() {
		selects = append(selects, factAlias+"."+q(c))
	}
	selects = append(selects, p.pathSelects(d)...)
	where := p.factsWhere(d, args)
	if lines {
		where = append(where, factAlias+"."+q("line_id")+" <> ''")
		where = append(where, p.lineTableWhere(d, args)...)
	}
	from := q(table) + " AS " + factAlias + p.joinClauses(d)
	return fmt.Sprintf("SELECT %s FROM %s WHERE %s", strings.Join(selects, ", "), from, strings.Join(where, " AND "))
}

// lineTableWhere keeps the line rows of the child table a line dimension reads, when the model has more
// than one: the other tables' rows carry no value for it. Rows of the table facts lines names, and rows
// written before the column existed, have an empty or NULL line_table.
func (p plan) lineTableWhere(d db.Dialect, args *[]any) []string {
	f := p.model.Facts
	table, _ := p.lineDimTable()
	if table == "" || len(f.LineFields()) < 2 {
		return nil
	}
	col := factAlias + "." + d.QuoteIdent(doctype.LineTableColumn)
	if table == f.Lines {
		return []string{"(" + col + " IS NULL OR " + col + " = '')"}
	}
	*args = append(*args, table)
	return []string{col + " = ?"}
}

// factsColumns lists the fact columns a fact part selects, each once: the fixed columns, the plain
// dimensions, the measures and the columns the filters read.
func (p plan) factsColumns() []string {
	cols := []string{"record_id", "business_date", "line_id", "status"}
	if p.records {
		cols = append(cols, "occurred_at")
	}
	add := func(name string) {
		if !slices.Contains(cols, name) {
			cols = append(cols, name)
		}
	}
	for _, dim := range p.dims {
		if dim.leaf == "" {
			add(dim.alias)
		}
	}
	for _, s := range p.series {
		if s.column != "" && s.agg != aggCount {
			add(s.column)
		}
		for _, c := range s.conds {
			add(p.columnName(c.field))
		}
	}
	for _, c := range p.where {
		add(p.columnName(c.field))
	}
	return cols
}

// pathSelects selects the leaf of each path dimension's last join under the dimension's alias.
func (p plan) pathSelects(d db.Dialect) []string {
	var out []string
	for _, dim := range p.dims {
		if dim.leaf != "" {
			out = append(out, dim.lastAlias()+"."+d.QuoteIdent(dim.leaf)+" AS "+d.QuoteIdent(dim.alias))
		}
	}
	return out
}

// factsWhere holds a fact part to its range, its live rows, the caller's scope and the query's filters.
func (p plan) factsWhere(d db.Dialect, args *[]any) []string {
	const t = factAlias + "."
	where := append(p.rangeConds(d, t, args), t+d.QuoteIdent("deleted")+" = ?")
	*args = append(*args, db.BoolParam(d, false))
	where = append(where, p.scopeConds(d, t, true, args)...)
	return append(where, p.filterConds(d, t, args)...)
}

// rangeConds bounds business_date to From through To, both inclusive. An opening reads every day
// before From instead; its one bucket is the balance a range starts from.
func (p plan) rangeConds(d db.Dialect, prefix string, args *[]any) []string {
	col := prefix + d.QuoteIdent("business_date")
	if p.opening {
		*args = append(*args, p.from.String())
		return []string{col + " < ?"}
	}
	*args = append(*args, p.from.String(), p.to.String())
	return []string{col + " >= ?", col + " <= ?"}
}

// scopeConds are the caller's scope as conditions. Owner exists only on the fact tables.
func (p plan) scopeConds(d db.Dialect, prefix string, facts bool, args *[]any) []string {
	var conds []string
	if p.scope.LegalEntity != "" {
		conds = append(conds, prefix+d.QuoteIdent("legal_entity")+" = ?")
		*args = append(*args, p.scope.LegalEntity)
	}
	if facts && p.scope.Owner != "" {
		conds = append(conds, prefix+d.QuoteIdent("owner")+" = ?")
		*args = append(*args, p.scope.Owner)
	}
	return conds
}

// filterConds are the query's own filters.
func (p plan) filterConds(d db.Dialect, prefix string, args *[]any) []string {
	conds := make([]string, 0, len(p.where))
	for _, c := range p.where {
		conds = append(conds, p.predicateSQL(d, prefix, c, args))
	}
	return conds
}

// withConds renders value, or CASE WHEN conds THEN value ELSE 0 END when there are conds.
func (p plan) withConds(d db.Dialect, prefix string, conds []predicate, value string, args *[]any) string {
	if len(conds) == 0 {
		return value
	}
	return p.caseWhen(d, prefix, conds, value, args)
}

// caseWhen renders CASE WHEN conds THEN value ELSE 0 END, appending the conditions' arguments.
func (p plan) caseWhen(d db.Dialect, prefix string, conds []predicate, value string, args *[]any) string {
	return "CASE WHEN " + p.condition(d, prefix, conds, args) + " THEN " + value + " ELSE 0 END"
}

// condition renders conds joined with AND, appending their arguments.
func (p plan) condition(d db.Dialect, prefix string, conds []predicate, args *[]any) string {
	parts := make([]string, len(conds))
	for i, c := range conds {
		parts[i] = p.predicateSQL(d, prefix, c, args)
	}
	return strings.Join(parts, " AND ")
}

// predicateSQL renders one comparison. The operator was checked against a whitelist when planned.
func (p plan) predicateSQL(d db.Dialect, prefix string, c predicate, args *[]any) string {
	col := prefix + d.QuoteIdent(p.column(c.field))
	if c.op == "in" {
		list, _ := c.value.([]any)
		*args = append(*args, list...)
		return col + " IN (" + strings.TrimSuffix(strings.Repeat("?, ", len(list)), ", ") + ")"
	}
	*args = append(*args, c.value)
	return col + " " + c.op + " ?"
}

// columnName is the fact column a filter field reads: the status column, or the dimension itself.
func (p plan) columnName(field string) string {
	if field == p.model.Facts.StatusField {
		return "status"
	}
	return field
}

// column is columnName on the chosen source. The summary keeps its one dimension in grain_value.
func (p plan) column(field string) string {
	if p.summary && field != p.model.Facts.StatusField {
		return "grain_value"
	}
	return p.columnName(field)
}

// summaryTable is _kora_fact_summary_<model>, named as the facts package names it.
func (p plan) summaryTable() string {
	return summaryTablePrefix + strings.TrimPrefix(p.model.Facts.TableName(p.model), factTablePrefix)
}
