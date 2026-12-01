package orm

import (
	"context"
	"database/sql"
	"fmt"
	"math"
	"strings"

	"github.com/asenawritescode/kora/internal/db"
	"github.com/asenawritescode/kora/internal/doctype"
)

// The observation window is the most recent observedLimit records created in the last 90 days,
// whichever set is smaller: a busy table is judged by its latest records, a quiet one by its
// last season, and neither by data old enough to describe how the site used to work.
const (
	observedLimit         = 500
	observedWindowSeconds = 90 * 24 * 60 * 60
)

// Observed is what a table's recent records show: how many there are, how often each option of
// each Select field occurs, and the median and upper quartile of each Currency or Float field.
type Observed struct {
	Records int                      `json:"records"`
	Fields  map[string]ObservedField `json:"fields"`
}

// ObservedField is one field's share of Observed. P50 and P75 are nearest-rank percentiles over
// the field's set values; they are absent when no record in the window sets the field.
type ObservedField struct {
	OptionCounts map[string]int `json:"option_counts,omitempty"`
	P50          *float64       `json:"p50,omitempty"`
	P75          *float64       `json:"p75,omitempty"`
}

// Observe summarises dt's records in the observation window with aggregate queries. Hidden
// fields are left out.
func Observe(ctx context.Context, database *sql.DB, dialect db.Dialect, dt *doctype.DocType) (Observed, error) {
	o := observation{ctx: ctx, database: database, dialect: dialect, dt: dt}
	var choices, numbers []string
	for _, f := range dt.NonTableDataFields() {
		switch {
		case f.Hidden:
		case f.Fieldtype == "Select":
			choices = append(choices, f.Fieldname)
		case f.Fieldtype == "Currency" || f.Fieldtype == "Float":
			numbers = append(numbers, f.Fieldname)
		}
	}
	counts, err := o.counts(numbers)
	if err != nil {
		return Observed{}, err
	}
	result := Observed{Records: counts[0], Fields: make(map[string]ObservedField, len(choices)+len(numbers))}
	for _, field := range choices {
		var observed ObservedField
		if observed.OptionCounts, err = o.optionCounts(field); err != nil {
			return Observed{}, err
		}
		result.Fields[field] = observed
	}
	for i, field := range numbers {
		var observed ObservedField
		if observed.P50, err = o.percentile(field, counts[i+1], 0.50); err != nil {
			return Observed{}, err
		}
		if observed.P75, err = o.percentile(field, counts[i+1], 0.75); err != nil {
			return Observed{}, err
		}
		result.Fields[field] = observed
	}
	return result, nil
}

type observation struct {
	ctx      context.Context
	database *sql.DB
	dialect  db.Dialect
	dt       *doctype.DocType
}

// window is the observation window as a derived table holding columns.
func (o observation) window(columns ...string) string {
	quoted := make([]string, 0, len(columns)+1)
	for _, column := range append([]string{"creation"}, columns...) {
		quoted = append(quoted, o.dialect.QuoteIdent(column))
	}
	creation, name := o.dialect.QuoteIdent("creation"), o.dialect.QuoteIdent("name")
	return fmt.Sprintf("(SELECT %s FROM %s WHERE %s >= %s ORDER BY %s DESC, %s DESC LIMIT %d) w",
		strings.Join(quoted, ", "), o.dialect.QuoteIdent(o.dt.RawTableName()), creation, o.dialect.NowMinusSeconds(), creation, name, observedLimit)
}

func (o observation) query(query string) (*sql.Rows, error) {
	rows, err := o.database.QueryContext(o.ctx, db.Rebind(o.dialect, query), observedWindowSeconds)
	if err != nil {
		return nil, fmt.Errorf("observing %s: %w", o.dt.Name, err)
	}
	return rows, nil
}

// counts is the number of records in the window followed by the number that set each of numbers.
func (o observation) counts(numbers []string) ([]int, error) {
	selected := []string{"COUNT(*)"}
	for _, field := range numbers {
		selected = append(selected, "COUNT("+o.dialect.QuoteIdent(field)+")")
	}
	rows, err := o.query("SELECT " + strings.Join(selected, ", ") + " FROM " + o.window(numbers...))
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	counts := make([]int, len(selected))
	targets := make([]any, len(counts))
	for i := range counts {
		targets[i] = &counts[i]
	}
	if !rows.Next() {
		return nil, fmt.Errorf("observing %s: no count row: %w", o.dt.Name, rows.Err())
	}
	if err := rows.Scan(targets...); err != nil {
		return nil, fmt.Errorf("observing %s: %w", o.dt.Name, err)
	}
	return counts, rows.Err()
}

func (o observation) optionCounts(field string) (map[string]int, error) {
	column := o.dialect.QuoteIdent(field)
	rows, err := o.query(fmt.Sprintf("SELECT %s, COUNT(*) FROM %s WHERE %s IS NOT NULL AND %s <> '' GROUP BY %s",
		column, o.window(field), column, column, column))
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	options := map[string]int{}
	for rows.Next() {
		var option string
		var count int
		if err := rows.Scan(&option, &count); err != nil {
			return nil, fmt.Errorf("observing %s.%s: %w", o.dt.Name, field, err)
		}
		options[option] = count
	}
	return options, rows.Err()
}

// percentile is the nearest-rank p-th percentile of the set values of field, which set values.
func (o observation) percentile(field string, set int, p float64) (*float64, error) {
	if set == 0 {
		return nil, nil
	}
	column := o.dialect.QuoteIdent(field)
	rank := int(math.Ceil(p*float64(set))) - 1
	rows, err := o.query(fmt.Sprintf("SELECT %s FROM %s WHERE %s IS NOT NULL ORDER BY %s LIMIT 1 OFFSET %d",
		column, o.window(field), column, column, rank))
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var value float64
	if !rows.Next() {
		return nil, rows.Err()
	}
	if err := rows.Scan(&value); err != nil {
		return nil, fmt.Errorf("observing %s.%s: %w", o.dt.Name, field, err)
	}
	return &value, rows.Err()
}
