package facts

import (
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/shopspring/decimal"

	"github.com/asenawritescode/kora/internal/doctype"
	"github.com/asenawritescode/kora/internal/numeric"
	"github.com/asenawritescode/kora/internal/tenanttime"
)

// Change is one decoded record event; the caller fills Owner and Created (not in the payload).
// A delete has Deleted set and carries the deleted record in Data or OldData.
type Change struct {
	RecordID   string
	Owner      string
	Created    time.Time
	Sequence   int64
	OccurredAt time.Time
	Deleted    bool
	Data       map[string]any
	OldData    map[string]any
}

// source is the record state a change maps from. A delete carries the deleted record in Data (the orm's
// payload) or OldData; any other change maps Data, falling back to OldData.
func (ev Change) source() map[string]any {
	if ev.Deleted && ev.OldData != nil || ev.Data == nil {
		return ev.OldData
	}
	return ev.Data
}

// Row is one fact row with a value for every column. Measures and Dimensions are keyed
// by column name.
type Row struct {
	RecordID       string
	LineID         string
	LegalEntity    string
	Owner          string
	BusinessDate   tenanttime.Date
	OccurredAt     time.Time
	Status         string
	SourceSequence int64
	Deleted        bool
	LineTable      string // the Table field of a line row's child table, when it is not the one Lines names
	Measures       map[string]decimal.Decimal
	Dimensions     map[string]string
}

// Map turns a change into its header row and, if Lines is set, one row per child line.
// Dropped lines and every line of a delete are tombstones. A bad axis value maps to the zero Date.
// A line without a name is an error: no line row is written under an empty id.
func Map(dt *doctype.DocType, ev Change, clock tenanttime.Clock) (Row, []Row, error) {
	f := dt.Facts
	src := ev.source()
	// A record in an excluded status is tombstoned like a delete, so it has no live facts.
	deleted := ev.Deleted || excluded(dt, src)
	head := newRow(dt, ev, src, clock)
	head.Deleted = deleted
	head.Measures = measureValues(f.Measures, src, childLine{})
	head.Dimensions = dimensionValues(f.Dimensions, src, childLine{})
	if f.Lines == "" {
		return head, nil, nil
	}
	rows, err := lineRows(dt, head, ev, src, deleted)
	if err != nil {
		return head, nil, err
	}
	return head, rows, nil
}

// lineRows maps the lines of every line table of the new row, then the lines of the old row that the new
// one dropped.
func lineRows(dt *doctype.DocType, head Row, ev Change, src map[string]any, deleted bool) ([]Row, error) {
	var rows []Row
	for _, field := range dt.Facts.LineFields() {
		tableRows, err := tableLineRows(dt, head, ev, src, childLines{field: field, deleted: deleted})
		if err != nil {
			return nil, err
		}
		rows = append(rows, tableRows...)
	}
	return rows, nil
}

// childLines names one line table of a change and whether its live lines are tombstones.
type childLines struct {
	field   string
	deleted bool
}

// tableLineRows maps the lines of one line table of the new row, then its lines the new row dropped.
func tableLineRows(dt *doctype.DocType, head Row, ev Change, src map[string]any, t childLines) ([]Row, error) {
	f := dt.Facts
	var rows []Row
	seen := map[string]bool{}
	for _, child := range childRows(src, t.field) {
		id, err := lineID(dt, ev, child)
		if err != nil {
			return nil, err
		}
		seen[id] = true
		rows = append(rows, withLineID(lineRow(head, f, src, childLine{t.field, child}, t.deleted), id))
	}
	if ev.Deleted {
		return rows, nil
	}
	for _, child := range childRows(ev.OldData, t.field) {
		id, err := lineID(dt, ev, child)
		if err != nil {
			return nil, err
		}
		if !seen[id] {
			rows = append(rows, withLineID(lineRow(head, f, src, childLine{t.field, child}, true), id))
		}
	}
	return rows, nil
}

// errLineWithoutID is returned for a child line whose event payload has no name. Such a line has no
// key of its own, so writing it would collide with every other line of the record.
var errLineWithoutID = errors.New("facts: line without an id")

// lineID is the stored name of a child line. A line without one is an error, never an empty id.
func lineID(dt *doctype.DocType, ev Change, child map[string]any) (string, error) {
	id := text(child["name"])
	if id == "" {
		return "", fmt.Errorf("%w: %s %s", errLineWithoutID, dt.Name, ev.RecordID)
	}
	return id, nil
}

// lineRow fills a copy of the header with one child line; header measures stay on the header.
func lineRow(head Row, f *doctype.FactModel, rec map[string]any, child childLine, deleted bool) Row {
	head.Deleted = deleted
	if child.field != f.Lines {
		head.LineTable = child.field
	}
	head.Measures = measureValues(f.Measures, nil, child)
	head.Dimensions = dimensionValues(f.Dimensions, rec, child)
	return head
}

// withLineID sets the id of a line row.
func withLineID(row Row, id string) Row {
	row.LineID = id
	return row
}

// newRow fills the columns every row shares.
func newRow(dt *doctype.DocType, ev Change, src map[string]any, clock tenanttime.Clock) Row {
	status := ""
	if dt.Facts.StatusField != "" {
		status = text(src[dt.Facts.StatusField])
	}
	return Row{
		RecordID:       ev.RecordID,
		LegalEntity:    legalEntity(dt, src),
		Owner:          ev.Owner,
		BusinessDate:   businessDate(dt, ev, src, clock),
		OccurredAt:     ev.OccurredAt.UTC(),
		Status:         status,
		SourceSequence: ev.Sequence,
		Deleted:        ev.Deleted,
	}
}

// legalEntity is the record's own entity field for an entity-owned doctype. A tenant-scoped doctype
// has none. The event's business scope is the request's context, so it never supplies this value.
func legalEntity(dt *doctype.DocType, src map[string]any) string {
	if dt.BusinessScopeField == "" {
		return ""
	}
	return text(src[dt.BusinessScopeField])
}

// excluded reports whether the record's status is one the fact model leaves out.
func excluded(dt *doctype.DocType, src map[string]any) bool {
	f := dt.Facts
	if f.StatusField == "" || len(f.ExcludeStatus) == 0 {
		return false
	}
	return slices.Contains(f.ExcludeStatus, text(src[f.StatusField]))
}

// businessDate reads the time axis: creation, a Date day as stored, or a Datetime through the clock.
// A missing or unparseable axis value is the zero Date, which the consumer rejects.
func businessDate(dt *doctype.DocType, ev Change, src map[string]any, clock tenanttime.Clock) tenanttime.Date {
	f := dt.Facts
	t := ev.Created
	if f.Time != "creation" {
		t = instant(src[f.Time])
		if fld := dt.GetField(f.Time); fld != nil && fld.Fieldtype == "Date" && !t.IsZero() {
			return tenanttime.Date{Year: t.Year(), Month: t.Month(), Day: t.Day()}
		}
	}
	if t.IsZero() {
		return tenanttime.Date{}
	}
	return clock.BusinessDate(t)
}

// instant parses a stored Date or Datetime; naive values are UTC.
func instant(v any) time.Time {
	if t, ok := v.(time.Time); ok {
		return t
	}
	if b, ok := v.([]byte); ok {
		v = string(b)
	}
	s, _ := v.(string)
	for _, layout := range []string{time.RFC3339Nano, "2006-01-02 15:04:05.999999999", "2006-01-02T15:04:05.999999999", "2006-01-02"} {
		if t, err := time.Parse(layout, s); err == nil {
			return t
		}
	}
	return time.Time{}
}

// childLine is one child row and the Table field it belongs to. The zero value is no line: a header row.
type childLine struct {
	field string
	row   map[string]any
}

// measureValues reads each measure from rec or line; an absent value is zero.
func measureValues(ms []doctype.FactMeasure, rec map[string]any, line childLine) map[string]decimal.Decimal {
	out := make(map[string]decimal.Decimal, len(ms))
	for _, m := range ms {
		d, _ := numeric.Parse(valueAt(m.Field, rec, line))
		out[m.ColumnName()] = d
	}
	return out
}

// dimensionValues reads each dimension the same way measureValues reads measures.
func dimensionValues(ds []doctype.FactDimension, rec map[string]any, line childLine) map[string]string {
	out := make(map[string]string, len(ds))
	for _, d := range ds {
		out[d.ColumnName()] = text(valueAt(d.Field, rec, line))
	}
	return out
}

// valueAt resolves a record path against the record, or a "table.name" path against the line when the
// line belongs to that table. A path on another table has no value on this line.
func valueAt(path string, rec map[string]any, line childLine) any {
	if table, leaf, dotted := strings.Cut(path, "."); dotted {
		if table != line.field {
			return nil
		}
		return line.row[leaf]
	}
	return rec[path]
}

// text renders a dimension value; an absent value is the empty string.
func text(v any) string {
	if v == nil {
		return ""
	}
	if b, ok := v.([]byte); ok {
		return string(b)
	}
	if s, ok := v.(string); ok {
		return s
	}
	return fmt.Sprint(v)
}

// childRows returns the child rows under field, from decoded JSON or Go maps.
func childRows(m map[string]any, field string) []map[string]any {
	switch v := m[field].(type) {
	case []map[string]any:
		return v
	case []any:
		var rows []map[string]any
		for _, item := range v {
			if row, ok := item.(map[string]any); ok {
				rows = append(rows, row)
			}
		}
		return rows
	}
	return nil
}
