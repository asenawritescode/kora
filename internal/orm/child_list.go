package orm

import (
	"database/sql"
	"fmt"
	"strings"

	"github.com/asenawritescode/kora/internal/db"
	"github.com/asenawritescode/kora/internal/doctype"
	"github.com/asenawritescode/kora/internal/policy"
)

// childLinkColumns are the columns every child table row carries to name its parent.
var childLinkColumns = []string{"parent", "parentfield", "parenttype"}

// childListDefaultOrder keeps the rows of one parent together, in their table order.
const childListDefaultOrder = "parenttype, parent, parentfield, idx"

// ChildParent is one parent table holding rows of a child record type, read with the
// row scope of the parent records the reader may see.
type ChildParent struct {
	DocType *doctype.DocType
	Field   string
	Scope   policy.RowScope
}

// ChildListQuery lists the rows of one child record type across the given parent tables.
// Filters and OrderBy may name the child's fields, its system columns and the
// parent, parentfield and parenttype columns.
type ChildListQuery struct {
	Parents []ChildParent
	Filters string
	OrderBy string
	Limit   int
	Offset  int
}

// GetChildList returns the child rows of every parent table in q as one list. Child rows
// live in one table per parent Table field, so the query is a UNION ALL of those tables.
func (tx *TxManager) GetChildList(child *doctype.DocType, q ChildListQuery) ([]*doctype.Document, error) {
	if len(q.Parents) == 0 {
		return []*doctype.Document{}, nil
	}
	columns := childListColumns(child)
	query, args, err := tx.childListSQL(child, columns, q)
	if err != nil {
		return nil, err
	}
	rows, err := tx.queryer().QueryContext(tx.queryContext(), db.Rebind(tx.Dialect, query), args...)
	if err != nil {
		return nil, fmt.Errorf("querying child rows: %w", err)
	}
	defer rows.Close()
	docs := make([]*doctype.Document, 0)
	for rows.Next() {
		doc, scanErr := scanChildListRow(rows, child, columns)
		if scanErr != nil {
			return nil, scanErr
		}
		docs = append(docs, doc)
	}
	return docs, rows.Err()
}

// childListSQL builds the paged query over the union of the parents' child tables.
func (tx *TxManager) childListSQL(child *doctype.DocType, columns []string, q ChildListQuery) (string, []any, error) {
	valid := filterValidColumns(child)
	for _, col := range childLinkColumns {
		valid[col] = true
	}
	where, whereArgs, err := childListWhere(q.Filters, valid)
	if err != nil {
		return "", nil, err
	}
	orderBy := q.OrderBy
	if strings.TrimSpace(orderBy) == "" {
		orderBy = childListDefaultOrder
	}
	safeOrderBy, err := validateOrderBy(orderBy, valid, tx.Dialect.QuoteIdent)
	if err != nil {
		return "", nil, fmt.Errorf("invalid order_by: %w", err)
	}
	quoted := make([]string, len(columns))
	for i, col := range columns {
		quoted[i] = tx.Dialect.QuoteIdent(col)
	}
	selected := strings.Join(quoted, ", ")
	union, args, err := tx.childListUnion(selected, q.Parents)
	if err != nil {
		return "", nil, err
	}
	query := fmt.Sprintf("SELECT %s FROM (%s) %s WHERE %s ORDER BY %s LIMIT ? OFFSET ?",
		selected, union, tx.Dialect.QuoteIdent("child_rows"), where, safeOrderBy)
	return query, append(append(args, whereArgs...), q.Limit, q.Offset), nil
}

// scanChildListRow reads one row of the child list into a document.
func scanChildListRow(rows *sql.Rows, child *doctype.DocType, columns []string) (*doctype.Document, error) {
	targets := make([]any, len(columns))
	for i := range targets {
		targets[i] = new(any)
	}
	if err := rows.Scan(targets...); err != nil {
		return nil, fmt.Errorf("scanning child row: %w", err)
	}
	doc := doctype.NewDocument(child.Name)
	doc.IsNew = false
	for i, col := range columns {
		val := *(targets[i].(*any))
		switch col {
		case "name":
			doc.Name = stringVal(val)
		case "doc_status":
			doc.DocStatus = intVal(val)
		default:
			doc.Fields[col] = normalizeScannedFieldValue(child.GetField(col), val)
		}
	}
	return doc, nil
}

// childListWhere turns the filters into the outer WHERE clause over the union.
func childListWhere(filters string, valid map[string]bool) (string, []any, error) {
	fs, err := ParseFilters(filters)
	if err != nil {
		return "", nil, fmt.Errorf("parsing filters: %w", err)
	}
	if invalid := fs.validateColumns(valid); invalid != nil {
		return "", nil, fmt.Errorf("invalid filter: %w", invalid)
	}
	where, args, err := fs.ToSQL()
	if err != nil {
		return "", nil, fmt.Errorf("building filter SQL: %w", err)
	}
	return where, args, nil
}

// childListColumns are the child's data columns, its system columns and its parent link.
func childListColumns(child *doctype.DocType) []string {
	columns := []string{"name", "owner", "creation", "modified", "modified_by", "doc_status", "idx"}
	columns = append(columns, childLinkColumns...)
	for _, f := range child.NonTableDataFields() {
		if !containsString(columns, f.Fieldname) {
			columns = append(columns, f.Fieldname)
		}
	}
	return columns
}

// childListUnion selects the columns from each parent's child table, keeping only rows
// whose parent record is inside that parent's row scope.
func (tx *TxManager) childListUnion(columns string, parents []ChildParent) (string, []any, error) {
	selects := make([]string, 0, len(parents))
	var args []any
	for _, p := range parents {
		sel := fmt.Sprintf("SELECT %s FROM %s", columns, tx.childTableName(p.DocType, p.Field))
		scope, scopeArgs, err := tx.rowScopePredicate(p.DocType, p.Scope)
		if err != nil {
			return "", nil, err
		}
		if scope != "" {
			sel += fmt.Sprintf(" WHERE %s IN (SELECT %s FROM %s WHERE %s)",
				tx.Dialect.QuoteIdent("parent"), tx.Dialect.QuoteIdent("name"), tx.tableName(p.DocType), scope)
			args = append(args, scopeArgs...)
		}
		selects = append(selects, sel)
	}
	return strings.Join(selects, " UNION ALL "), args, nil
}
