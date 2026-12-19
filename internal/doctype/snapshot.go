package doctype

import (
	"encoding/json"
	"fmt"
	"io"
	"reflect"
	"sort"
	"strings"

	"github.com/asenawritescode/kora/contract"
)

// ScriptSnapshot is the versioned representation of a script, stored in config snapshots.
// It captures enough information to identify and restore the script without storing the full body
// (the full body is in _kora_script and can be looked up by name+hash).
type ScriptSnapshot struct {
	Name       string `json:"name"`
	ScriptType string `json:"script_type"`
	DocType    string `json:"doctype,omitempty"`
	Event      string `json:"event,omitempty"`
	MethodPath string `json:"method_path,omitempty"`
	Schedule   string `json:"schedule,omitempty"`
	Priority   int    `json:"priority"`
	IsActive   bool   `json:"is_active"`
	RunAs      string `json:"run_as,omitempty"`
	TimeoutMs  int    `json:"timeout_ms"`
	ScriptHash string `json:"script_hash"` // SHA-256 of script body
	Source     string `json:"source,omitempty"`
	// OwnerPack is the pack that shipped the script. Empty for scripts not shipped by a pack.
	OwnerPack string `json:"owner_pack,omitempty"`
	// ReplacesLegacy names the pre-namespacing row (<DocType>_<event>) this owned hook supersedes; it is retired at activation only while unowned.
	ReplacesLegacy string `json:"replaces_legacy,omitempty"`
	// PendingBinding marks a binding whose DocType is defined by a pack the owner
	// requires but that is not in the artifact; activation resolves it against the
	// installed packs named in OwnerRequires.
	PendingBinding bool     `json:"pending_binding,omitempty"`
	OwnerRequires  []string `json:"owner_requires,omitempty"`
}

// ConfigSnapshot is the complete configuration state stored in _kora_config_version.config.
// It replaces the doctypes-only JSON array with a versioned snapshot of every config entity.
type ConfigSnapshot struct {
	DocTypes            []*DocType                             `json:"doctypes"`
	Roles               []*Role                                `json:"roles"`
	Permissions         []*Permission                          `json:"permissions"`
	AccessConfigPresent bool                                   `json:"access_config_present,omitempty"`
	WorkflowDefinitions []contract.WorkflowDefinition          `json:"workflow_definitions,omitempty"`
	Views               []*View                                `json:"views,omitempty"`
	RetiredViews        []string                               `json:"retired_views,omitempty"` // views pack.yaml retires; read only by the upgrade merge
	Metrics             []json.RawMessage                      `json:"metrics,omitempty"`
	Dashboards          []json.RawMessage                      `json:"dashboards,omitempty"`
	Commands            []json.RawMessage                      `json:"commands,omitempty"`
	PrintFormats        []json.RawMessage                      `json:"print_formats,omitempty"`
	Queries             []json.RawMessage                      `json:"queries,omitempty"`
	Scripts             []*ScriptSnapshot                      `json:"scripts,omitempty"`
	ScheduledJobs       []contract.ScheduledJobDefinition      `json:"scheduled_jobs,omitempty"`
	Modules             []contract.ModuleDescriptor            `json:"modules,omitempty"`
	PublishedBindings   []contract.ConfigurationSurfaceBinding `json:"published_bindings,omitempty"`
	MinKoraVersion      string                                 `json:"min_kora_version,omitempty"`
}

// ModuleDescriptors returns a defensive copy of installed module contracts.
func (s ConfigSnapshot) ModuleDescriptors() []contract.ModuleDescriptor {
	return append([]contract.ModuleDescriptor(nil), s.Modules...)
}

// ParseSnapshot parses a config snapshot from stored JSON, handling both:
//   - Old format: [...] (JSON array of doctypes only)
//   - New format: {"doctypes":[...], "roles":[...], ...}
func ParseSnapshot(configJSON string) (*ConfigSnapshot, error) {
	trimmed := strings.TrimSpace(configJSON)
	if strings.HasPrefix(trimmed, "[") {
		// Old format: array of doctypes only.
		var doctypes []*DocType
		if err := json.Unmarshal([]byte(configJSON), &doctypes); err != nil {
			return nil, err
		}
		return &ConfigSnapshot{DocTypes: doctypes}, nil
	}

	// New format: full ConfigSnapshot. Reject unsupported keys so a removed
	// configuration section cannot be silently discarded during an import.
	var snapshot ConfigSnapshot
	decoder := json.NewDecoder(strings.NewReader(configJSON))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&snapshot); err != nil {
		return nil, err
	}
	if err := decoder.Decode(new(any)); err != io.EOF {
		if err == nil {
			return nil, fmt.Errorf("configuration snapshot contains multiple JSON values")
		}
		return nil, err
	}
	return &snapshot, nil
}

// IsJSONConfig returns true if the config string appears to be JSON (old format).
func IsJSONConfig(config string) bool {
	trimmed := strings.TrimSpace(config)
	return strings.HasPrefix(trimmed, "{") || strings.HasPrefix(trimmed, "[")
}

// IsSExprConfig returns true if the config string appears to be an s-expression.
func IsSExprConfig(config string) bool {
	trimmed := strings.TrimSpace(config)
	return strings.HasPrefix(trimmed, "(")
}

// ParseConfig parses a config snapshot from either JSON or s-expression format.
// Handles all three formats:
//   - JSON array: [...] (old format, doctypes only)
//   - JSON object: {"doctypes":[...], ...} (intermediate format)
//   - s-expression: (config ...) (canonical format)
func ParseConfig(config string) (*ConfigSnapshot, error) {
	trimmed := strings.TrimSpace(config)
	if trimmed == "" {
		return &ConfigSnapshot{}, nil
	}

	if IsSExprConfig(trimmed) {
		return FromSExpr(trimmed)
	}

	return ParseStoredConfigSnapshot(trimmed)
}

// ParseStoredConfigSnapshot reads historical JSON snapshots while
// ignoring unrelated top-level metadata unknown to the current ConfigSnapshot
// contract. Call ParseSnapshot for new external snapshots, where unknown keys
// must be rejected. Nested known structures remain strict in both paths.
func ParseStoredConfigSnapshot(config string) (*ConfigSnapshot, error) {
	trimmed := strings.TrimSpace(config)
	if IsSExprConfig(trimmed) {
		return FromSExpr(trimmed)
	}
	if strings.HasPrefix(trimmed, "[") {
		return ParseSnapshot(trimmed)
	}
	if !strings.HasPrefix(trimmed, "{") {
		return nil, fmt.Errorf("stored config snapshot must be a JSON object or array")
	}
	var fields map[string]json.RawMessage
	if err := json.Unmarshal([]byte(trimmed), &fields); err != nil {
		return nil, err
	}
	if _, exists := fields["workflows"]; exists {
		return nil, fmt.Errorf("stored config field %q is no longer supported", "workflows")
	}
	known := make(map[string]struct{})
	typeOfSnapshot := reflect.TypeOf(ConfigSnapshot{})
	for i := 0; i < typeOfSnapshot.NumField(); i++ {
		name := strings.Split(typeOfSnapshot.Field(i).Tag.Get("json"), ",")[0]
		if name != "" && name != "-" {
			known[name] = struct{}{}
		}
	}
	knownFields := make(map[string]json.RawMessage, len(known))
	for name, value := range fields {
		if _, ok := known[name]; ok {
			knownFields[name] = value
		}
	}
	filtered, err := json.Marshal(knownFields)
	if err != nil {
		return nil, err
	}
	return ParseSnapshot(string(filtered))
}

// UpsertSnapshotDocType inserts or replaces a doctype in a config snapshot and
// keeps the doctypes sorted for deterministic output.
func UpsertSnapshotDocType(snapshot *ConfigSnapshot, dt *DocType) {
	for i, existing := range snapshot.DocTypes {
		if existing != nil && existing.Name == dt.Name {
			snapshot.DocTypes[i] = dt
			sort.Slice(snapshot.DocTypes, func(i, j int) bool {
				return snapshot.DocTypes[i].Name < snapshot.DocTypes[j].Name
			})
			return
		}
	}
	snapshot.DocTypes = append(snapshot.DocTypes, dt)
	sort.Slice(snapshot.DocTypes, func(i, j int) bool {
		return snapshot.DocTypes[i].Name < snapshot.DocTypes[j].Name
	})
}

// UpsertSnapshotRole inserts or replaces a role in a configuration snapshot.
func UpsertSnapshotRole(snapshot *ConfigSnapshot, role *Role) {
	for i, existing := range snapshot.Roles {
		if existing != nil && existing.Name == role.Name {
			snapshot.Roles[i] = role
			sort.Slice(snapshot.Roles, func(i, j int) bool { return snapshot.Roles[i].Name < snapshot.Roles[j].Name })
			return
		}
	}
	snapshot.Roles = append(snapshot.Roles, role)
	sort.Slice(snapshot.Roles, func(i, j int) bool { return snapshot.Roles[i].Name < snapshot.Roles[j].Name })
}

// RemoveSnapshotRole removes a role and its permission rows from a snapshot.
func RemoveSnapshotRole(snapshot *ConfigSnapshot, name string) {
	roles := snapshot.Roles[:0]
	for _, role := range snapshot.Roles {
		if role == nil || role.Name != name {
			roles = append(roles, role)
		}
	}
	snapshot.Roles = roles
	permissions := snapshot.Permissions[:0]
	for _, permission := range snapshot.Permissions {
		if permission == nil || permission.Role != name {
			permissions = append(permissions, permission)
		}
	}
	snapshot.Permissions = permissions
}
