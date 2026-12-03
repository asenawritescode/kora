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
// parent, parentfield and parenttype columns. Search is the quick search of GetListWithScope.
type ChildListQuery struct {
	Parents []ChildParent
	Filters string
	Search  string
	OrderBy string
	Limit   int
	Offset  int
}

// GetChildList returns one page of the child rows of every parent table in q, and the
// number of rows on all pages. Child rows live in one table per parent Table field, so
// the query is a UNION ALL of those tables.
func (tx *TxManager) GetChildList(child *doctype.DocType, q ChildListQuery) ([]*doctype.Document, int, error) {
	if len(q.Parents) == 0 {
		return []*doctype.Document{}, 0, nil
	}
	columns := childListColumns(child)
	countQuery, query, args, err := tx.childListSQL(child, columns, q)
	if err != nil {
		return nil, 0, err
	}
	var total int
	if err = tx.queryer().QueryRowContext(tx.queryContext(), db.Rebind(tx.Dialect, countQuery), args...).Scan(&total); err != nil {
		return nil, 0, fmt.Errorf("counting child rows: %w", err)
	}
	rows, err := tx.queryer().QueryContext(tx.queryContext(), db.Rebind(tx.Dialect, query), append(args, q.Limit, q.Offset)...)
	if err != nil {
		return nil, 0, fmt.Errorf("querying child rows: %w", err)
	}
	defer rows.Close()
	docs := make([]*doctype.Document, 0)
	for rows.Next() {
		doc, scanErr := scanChildListRow(rows, child, columns)
		if scanErr != nil {
			return nil, 0, scanErr
		}
		docs = append(docs, doc)
	}
	return docs, total, rows.Err()
}

// childListSQL builds the count query and the paged query over the union of the parents'
// child tables. Both take the returned args; the paged query then takes limit and offset.
func (tx *TxManager) childListSQL(child *doctype.DocType, columns []string, q ChildListQuery) (string, string, []any, error) {
	valid := filterValidColumns(child)
	for _, col := range childLinkColumns {
		valid[col] = true
	}
	where, whereArgs, err := childListWhere(q.Filters, valid, tx.Dialect.QuoteIdent)
	if err != nil {
		return "", "", nil, err
	}
	if search, searchArgs := tx.searchPredicate(child, q.Search); search != "" {
		where += " AND " + search
		whereArgs = append(whereArgs, searchArgs...)
	}
	orderBy := q.OrderBy
	if strings.TrimSpace(orderBy) == "" {
		orderBy = childListDefaultOrder
	}
	safeOrderBy, err := validateOrderBy(orderBy, valid, tx.Dialect.QuoteIdent)
	if err != nil {
		return "", "", nil, fmt.Errorf("invalid order_by: %w", err)
	}
	quoted := make([]string, len(columns))
	for i, col := range columns {
		quoted[i] = tx.Dialect.QuoteIdent(col)
	}
	selected := strings.Join(quoted, ", ")
	filter := childBranchFilter{where: where, args: whereArgs}
	countUnion, args, err := tx.childListUnion(selected, q.Parents, filter, "")
	if err != nil {
		return "", "", nil, err
	}
	pageUnion, _, err := tx.childListUnion(selected, q.Parents, filter, childBranchPage(safeOrderBy, q))
	if err != nil {
		return "", "", nil, err
	}
	alias := tx.Dialect.QuoteIdent("child_rows")
	count := fmt.Sprintf("SELECT COUNT(*) FROM (%s) %s", countUnion, alias)
	query := fmt.Sprintf("SELECT %s FROM (%s) %s ORDER BY %s LIMIT ? OFFSET ?", selected, pageUnion, alias, safeOrderBy)
	return count, query, args, nil
}

// childBranchFilter is the WHERE clause, over child columns only, that every
// branch of the union applies to its own table.
type childBranchFilter struct {
	where string
	args  []any
}

// childBranchPage orders and cuts one branch of the union to the rows the page could
// take from it: the first offset+limit rows of the union, in the same order, are
// among the first offset+limit rows of the branches together.
func childBranchPage(orderBy string, q ChildListQuery) string {
	if q.Limit <= 0 || q.Offset < 0 {
		return ""
	}
	return fmt.Sprintf(" ORDER BY %s LIMIT %d", orderBy, q.Offset+q.Limit)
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

// childListWhere turns the filters into the WHERE clause of each branch of the union.
func childListWhere(filters string, valid map[string]bool, quote func(string) string) (string, []any, error) {
	fs, err := ParseFilters(filters)
	if err != nil {
		return "", nil, fmt.Errorf("parsing filters: %w", err)
	}
	if invalid := fs.validateColumns(valid); invalid != nil {
		return "", nil, fmt.Errorf("invalid filter: %w", invalid)
	}
	where, args, err := fs.ToSQL(quote)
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
// that match the filter and whose parent record is inside that parent's row scope.
// Each branch applies the filter itself, so it can use the table's indexes, and
// ends with page (an ORDER BY and LIMIT, or nothing).
func (tx *TxManager) childListUnion(columns string, parents []ChildParent, filter childBranchFilter, page string) (string, []any, error) {
	selects := make([]string, 0, len(parents))
	var args []any
	for _, p := range parents {
		sel := fmt.Sprintf("SELECT %s FROM %s WHERE (%s)", columns, tx.childTableName(p.DocType, p.Field), filter.where)
		args = append(args, filter.args...)
		scope, scopeArgs, err := tx.rowScopePredicate(p.DocType, p.Scope)
		if err != nil {
			return "", nil, err
		}
		if scope != "" {
			sel += fmt.Sprintf(" AND %s IN (SELECT %s FROM %s WHERE %s)",
				tx.Dialect.QuoteIdent("parent"), tx.Dialect.QuoteIdent("name"), tx.tableName(p.DocType), scope)
			args = append(args, scopeArgs...)
		}
		sel += page
		if page != "" && len(parents) > 1 {
			sel = "(" + sel + ")"
		}
		selects = append(selects, sel)
	}
	return strings.Join(selects, " UNION ALL "), args, nil
}
