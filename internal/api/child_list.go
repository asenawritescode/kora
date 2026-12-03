package api

import (
	"errors"
	"net/http"
	"slices"

	"github.com/asenawritescode/kora/internal/doctype"
	"github.com/asenawritescode/kora/internal/orm"
	"github.com/asenawritescode/kora/internal/policy"
	"github.com/gin-gonic/gin"
)

// childLinkKeys are the columns of a child row that place it in its parent.
var childLinkKeys = []string{"idx", "parent", "parentfield", "parenttype"}

// childListParents returns every parent table of child whose records the reader may read,
// each with the reader's row scope there. A child row is visible exactly when its parent
// record is. When no parent is readable, the last refusal is returned.
func childListParents(registry *doctype.Registry, child *doctype.DocType, authorizeRead func(*doctype.DocType) (policy.RowScope, error)) ([]orm.ChildParent, error) {
	var parents []orm.ChildParent
	var denied error
	for _, use := range registry.ChildTableUses(child.Name) {
		scope, err := authorizeRead(use.Parent)
		if err != nil {
			denied = err
			continue
		}
		parents = append(parents, orm.ChildParent{DocType: use.Parent, Field: use.Field, Scope: scope})
	}
	if len(parents) == 0 && denied != nil {
		return nil, denied
	}
	return parents, nil
}

// listScope is the row scope of a list request. A child type has none of its own: its
// rows are read under each parent's permission by listChildRows.
func listScope(c *gin.Context, registry *doctype.Registry, dt *doctype.DocType) (policy.RowScope, bool) {
	if dt.IsChildTable {
		return policy.RowScope{}, false
	}
	return checkPerm(c, registry, dt.Name, "read")
}

// listChildRows answers a list request for a child type with its rows from every parent
// the reader may read, each row carrying its parent link and position.
func (h *Handler) listChildRows(c *gin.Context, registry *doctype.Registry, child *doctype.DocType, q orm.ChildListQuery, requestedFields []string) {
	var err error
	q.Parents, err = childListParents(registry, child, func(parent *doctype.DocType) (policy.RowScope, error) {
		scope, denial := permScope(c, registry, parent.Name, "read")
		if denial != nil {
			return scope, denial
		}
		return scope, nil
	})
	var denial *permDenial
	if errors.As(err, &denial) {
		c.JSON(denial.status, ErrorResponse{Error: map[string]string{"message": denial.message}})
		return
	}
	docs, total, err := h.siteTx(c).GetChildList(child, q)
	if err != nil {
		internalError(c, "list query failed", err)
		return
	}
	result := make([]map[string]any, 0, len(docs))
	for _, doc := range docs {
		row := docToMap(doc, child, registry, requestedFields)
		for _, key := range childLinkKeys {
			if len(requestedFields) == 0 || slices.Contains(requestedFields, key) {
				row[key] = doc.Get(key)
			}
		}
		result = append(result, row)
	}
	c.JSON(http.StatusOK, Response{Data: result, Meta: &Meta{DocType: c.Param("doctype"), Total: total}})
}
