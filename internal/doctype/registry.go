package doctype

import (
	"fmt"
	"sort"
	"sync"

	"github.com/asenawritescode/kora/contract"
)

// ComputedHookFunc is called to evaluate a script-based computed field.
// It receives the doctype name, field name, and document, and returns the computed value.
type ComputedHookFunc func(doctypeName, fieldName string, doc *Document) (any, error)

// Registry holds all DocType definitions and permissions.
// It is rebuilt from the active config version on startup and after config
// changes. This is the current application model: DocType-centric with views
// and page manifests projected on top. It is not yet the RFC's full generic
// resource registry.
type Registry struct {
	mu            sync.RWMutex
	doctypes      map[string]*DocType // keyed by doctype name
	aliases       map[string]string   // resource-safe aliases → primary doctype name
	Permissions   *PermissionMatrix
	Views         *ViewRegistry
	ComputedHooks ComputedHookFunc  // optional — runs script-based computed fields
	querySources  map[string]string // published query resource → source DocType
}

// NewRegistry creates an empty registry with a blank permission matrix.
func NewRegistry() *Registry {
	return &Registry{
		doctypes:    make(map[string]*DocType),
		aliases:     make(map[string]string),
		Permissions: NewPermissionMatrix(),
		Views:       NewViewRegistry(),
	}
}

// Register adds or replaces a DocType in the registry.
func (r *Registry) Register(dt *DocType) {
	r.mu.Lock()
	defer r.mu.Unlock()
	dt.NormalizePublicAccess()
	dt.RebuildDerivedMetadata()
	dt.refreshGeneratedFacts()
	dt.ResourceName = normalizeResourceName(dt.ResourceName, dt.Name)
	r.doctypes[dt.Name] = dt
	r.aliases[dt.ResourceName] = dt.Name
	r.aliases[apiResourceAlias(dt.Name)] = dt.Name
}

// Get returns a DocType by name, or nil if not found.
func (r *Registry) Get(name string) *DocType {
	r.mu.RLock()
	defer r.mu.RUnlock()
	if dt, ok := r.doctypes[name]; ok {
		return dt
	}
	if primary, ok := r.aliases[name]; ok {
		return r.doctypes[primary]
	}
	return nil
}

// Has returns true if the DocType exists in the registry.
func (r *Registry) Has(name string) bool {
	r.mu.RLock()
	defer r.mu.RUnlock()
	_, ok := r.doctypes[name]
	if ok {
		return true
	}
	_, ok = r.aliases[name]
	return ok
}

// IsPrivateModuleResource reports module-owned resources that are not
// published. Private (or unset) access is query-only; published resources are
// readable through the normal permission matrix.
func (r *Registry) IsPrivateModuleResource(name string) bool {
	if r == nil {
		return false
	}
	dt := r.Get(name)
	return dt != nil && dt.ModuleOwnerID != "" && dt.ModuleAccess != contract.ModulePublished
}

// Unregister removes a DocType from the registry. Safe to call if the doctype
// doesn't exist (no-op). Used to clean up temporary registrations.
func (r *Registry) Unregister(name string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if dt, ok := r.doctypes[name]; ok {
		delete(r.doctypes, dt.Name)
		delete(r.aliases, dt.ResourceName)
		delete(r.aliases, apiResourceAlias(dt.Name))
		return
	}
	if primary, ok := r.aliases[name]; ok {
		if dt, ok := r.doctypes[primary]; ok {
			delete(r.doctypes, dt.Name)
			delete(r.aliases, dt.ResourceName)
			delete(r.aliases, apiResourceAlias(dt.Name))
		}
		delete(r.aliases, name)
		return
	}
	delete(r.doctypes, name)
}

// All returns all registered DocTypes.
func (r *Registry) All() []*DocType {
	r.mu.RLock()
	defer r.mu.RUnlock()
	result := make([]*DocType, 0, len(r.doctypes))
	for _, dt := range r.doctypes {
		result = append(result, dt)
	}
	return result
}

// Names returns the names of all registered DocTypes.
func (r *Registry) Names() []string {
	r.mu.RLock()
	defer r.mu.RUnlock()
	names := make([]string, 0, len(r.doctypes))
	for name := range r.doctypes {
		names = append(names, name)
	}
	return names
}

// ResolveLink resolves a Link field's target DocType.
func (r *Registry) ResolveLink(targetName string) (*DocType, error) {
	r.mu.RLock()
	defer r.mu.RUnlock()
	dt, ok := r.doctypes[targetName]
	if !ok {
		return nil, fmt.Errorf("link target doctype %q not found in registry", targetName)
	}
	return dt, nil
}

// Len returns the number of registered DocTypes.
func (r *Registry) Len() int {
	r.mu.RLock()
	defer r.mu.RUnlock()
	return len(r.doctypes)
}

// LoadFromDB loads the registry from parsed config data.
func (r *Registry) LoadFromDB(doctypes []*DocType) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.doctypes = make(map[string]*DocType, len(doctypes))
	r.aliases = make(map[string]string, len(doctypes))
	for _, dt := range doctypes {
		dt.NormalizePublicAccess()
		dt.RebuildDerivedMetadata()
		dt.ResourceName = normalizeResourceName(dt.ResourceName, dt.Name)
		r.doctypes[dt.Name] = dt
		r.aliases[dt.ResourceName] = dt.Name
		r.aliases[apiResourceAlias(dt.Name)] = dt.Name
	}
}

// LoadFull loads doctypes, roles, and permissions into the registry.
func (r *Registry) LoadFull(doctypes []*DocType, roles []*Role, permissions []*Permission) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.doctypes = make(map[string]*DocType, len(doctypes))
	r.aliases = make(map[string]string, len(doctypes))
	for _, dt := range doctypes {
		dt.NormalizePublicAccess()
		dt.RebuildDerivedMetadata()
		dt.refreshGeneratedFacts()
		dt.ResourceName = normalizeResourceName(dt.ResourceName, dt.Name)
		r.doctypes[dt.Name] = dt
		r.aliases[dt.ResourceName] = dt.Name
		r.aliases[apiResourceAlias(dt.Name)] = dt.Name
	}
	r.Permissions.LoadPermissionsFromDB(roles, permissions)
}

// GetChildDocType returns the child DocType for a Table field.
func (r *Registry) GetChildDocType(parent *DocType, fieldName string) (*DocType, error) {
	field := parent.GetField(fieldName)
	if field == nil {
		return nil, fmt.Errorf("field %q not found on doctype %s", fieldName, parent.Name)
	}
	if field.Fieldtype != "Table" {
		return nil, fmt.Errorf("field %q on doctype %s is not a Table field", fieldName, parent.Name)
	}
	return r.ResolveLink(field.Options)
}

// ChildTableUse is one Table field of a parent record type that holds rows of a child type.
type ChildTableUse struct {
	Parent *DocType
	Field  string
}

// ChildTableUses lists every Table field of a non-child record type whose rows are of
// the named child type, sorted by parent name and field.
func (r *Registry) ChildTableUses(child string) []ChildTableUse {
	var uses []ChildTableUse
	for _, parent := range r.All() {
		if parent.IsChildTable {
			continue
		}
		for _, field := range parent.TableFields() {
			if field.Options == child {
				uses = append(uses, ChildTableUse{Parent: parent, Field: field.Fieldname})
			}
		}
	}
	sort.Slice(uses, func(i, j int) bool {
		if uses[i].Parent.Name != uses[j].Parent.Name {
			return uses[i].Parent.Name < uses[j].Parent.Name
		}
		return uses[i].Field < uses[j].Field
	})
	return uses
}

// Remove removes a DocType from the registry.
func (r *Registry) Remove(name string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	delete(r.doctypes, name)
}

// CanUser checks permission for a user with given roles.
func (r *Registry) CanUser(userRoles []string, doctype, operation string) (allowed bool, ownerOnly bool) {
	return r.Permissions.UserCan(userRoles, doctype, operation)
}

// InsightsAllowed reports whether any of userRoles grants Insights in the tenant permission matrix. A nil
// registry grants nothing.
func (r *Registry) InsightsAllowed(userRoles []string) bool {
	if r == nil {
		return false
	}
	return r.Permissions.InsightsAllowed(userRoles)
}

// RowScopeFor returns operation-specific row restrictions from the current
// tenant permission matrix.
func (r *Registry) RowScopeFor(userRoles []string, doctype, operation string) (bool, []string) {
	if r == nil || r.Permissions == nil {
		return false, nil
	}
	return r.Permissions.RowScopeFor(userRoles, doctype, operation)
}

// CanUserInBusinessScope resolves only a permission row explicitly assigned
// to one legal entity.
func (r *Registry) CanUserInBusinessScope(userRoles []string, doctype, operation string, scope contract.BusinessScope) (bool, bool, []string) {
	if r == nil || r.Permissions == nil {
		return false, false, nil
	}
	return r.Permissions.CanUserInBusinessScope(userRoles, doctype, operation, scope)
}

// SetQuerySource records the DocType a published query reads so callers can
// require read permission on it through the normal permission matrix.
func (r *Registry) SetQuerySource(resource, source string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.querySources == nil {
		r.querySources = map[string]string{}
	}
	r.querySources[resource] = source
}

// QuerySource returns the source DocType of a published query resource.
func (r *Registry) QuerySource(resource string) (string, bool) {
	if r == nil {
		return "", false
	}
	r.mu.RLock()
	defer r.mu.RUnlock()
	s, ok := r.querySources[resource]
	return s, ok
}
