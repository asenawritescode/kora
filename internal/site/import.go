package site

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/asenawritescode/kora/internal/query"
	"github.com/goccy/go-yaml"

	"github.com/asenawritescode/kora/contract"
	"github.com/asenawritescode/kora/internal/configstore"
	sqlDialect "github.com/asenawritescode/kora/internal/db"
	"github.com/asenawritescode/kora/internal/doctype"
	"github.com/asenawritescode/kora/internal/kernel"
	"github.com/asenawritescode/kora/internal/metrics"
	"github.com/asenawritescode/kora/internal/policy"
	"github.com/asenawritescode/kora/internal/print"
	"github.com/asenawritescode/kora/internal/schema"
	"github.com/asenawritescode/kora/internal/script"
	flow "github.com/asenawritescode/kora/internal/workflow"
	workflowsql "github.com/asenawritescode/kora/internal/workflow/sqlstore"
)

// ImportConfig parses YAML config from a directory, saves it to the database,
// builds the registry, and runs schema migration. This is a separate composable
// step called only when a YAML config directory is provided (CLI setup path).
// Console-created sites skip this — users configure doctypes via AI or admin UI.
func ImportConfig(db *sql.DB, registry *doctype.Registry, dbName, siteName, configPath string, dialect sqlDialect.Dialect) error {
	return ImportConfigForTenant(db, registry, dbName, siteName, siteName, configPath, dialect)
}

func ImportConfigForTenant(db *sql.DB, registry *doctype.Registry, dbName, siteName, tenantID, configPath string, dialect sqlDialect.Dialect) error {
	dirs, err := ResolvePackTree(configPath)
	if err != nil {
		return err
	}
	merged := &doctype.ConfigSnapshot{}
	names := map[string]bool{}
	scripts := newDirScripts()
	for _, dir := range dirs {
		snapshot, err := parsePackSnapshot(dir)
		if err != nil {
			return err
		}
		if err := mergePackSnapshot(merged, snapshot, names); err != nil {
			return err
		}
		if err := scripts.add(dir, snapshot.DocTypes); err != nil {
			return err
		}
	}
	if err := scripts.check(); err != nil {
		return err
	}
	merged.Scripts = scripts.scripts
	if err := resolvePrintOperations(merged); err != nil {
		return err
	}
	return ImportConfigFromSnapshotForTenant(db, registry, dbName, siteName, tenantID, fmt.Sprintf("Config import from %s", configPath), merged, dialect, scripts.bodies)
}

func parsePackSnapshot(configPath string) (*doctype.ConfigSnapshot, error) {
	// Step 1: Parse DocType config files.
	doctypes, err := doctype.ParseConfigTree(configPath)
	if err != nil {
		return nil, fmt.Errorf("parsing config: %w", err)
	}

	// Step 2: Parse roles and permissions.
	roles, permissions, err := doctype.ParseRolesDirectory(configPath)
	if err != nil {
		return nil, fmt.Errorf("parsing roles: %w", err)
	}

	// Load unified Engine v2 definitions from the pack's workflows directory.
	workflowDefinitions, err := ParseWorkflowDefinitionsDirectory(filepath.Join(configPath, "workflows"))
	if err != nil {
		return nil, fmt.Errorf("parsing Engine v2 workflow definitions: %w", err)
	}

	// Views live in the pack's dedicated views/ directory.
	views, err := doctype.ParseViewsDirectory(configPath + "/views")
	if err != nil {
		return nil, fmt.Errorf("parsing views: %w", err)
	}
	metricsRaw, dashboardsRaw, err := LoadPackMetricsAndDashboards(configPath, doctypes)
	if err != nil {
		return nil, err
	}

	snapshot := &doctype.ConfigSnapshot{
		DocTypes:            doctypes,
		Roles:               roles,
		Permissions:         permissions,
		WorkflowDefinitions: workflowDefinitions,
		Views:               views,
		Metrics:             metricsRaw,
		Dashboards:          dashboardsRaw,
	}
	if err := addPackOperations(configPath, snapshot); err != nil {
		return nil, err
	}
	return snapshot, nil
}

// AddConfigDirOperations reads dir's commands/, queries/ and print_formats/ into
// snapshot with the package path's rules, adds the modules of dir's pack.yaml,
// and resolves each print format's operation. A directory without them adds none.
func AddConfigDirOperations(dir string, snapshot *doctype.ConfigSnapshot) error {
	if err := addPackOperations(dir, snapshot); err != nil {
		return err
	}
	return resolvePrintOperations(snapshot)
}

// addPackOperations reads a pack directory's commands, queries and print formats
// into snapshot and, when it has a pack.yaml, the modules it generates and their
// ownership of snapshot's DocTypes.
func addPackOperations(configPath string, snapshot *doctype.ConfigSnapshot) error {
	commandDefinitions, err := kernel.ParseCommandDir(filepath.Join(configPath, "commands"))
	if err != nil {
		return fmt.Errorf("parsing commands: %w", err)
	}
	if snapshot.Commands, err = kernel.EncodeCommandResources(commandDefinitions); err != nil {
		return fmt.Errorf("encoding commands: %w", err)
	}
	queryDefs, err := query.LoadDir(filepath.Join(configPath, "queries"), registryOf(snapshot.DocTypes))
	if err != nil {
		return fmt.Errorf("parsing queries: %w", err)
	}
	if snapshot.Queries, err = query.Encode(queryDefs); err != nil {
		return err
	}
	known := map[string]bool{}
	for _, d := range queryDefs {
		known[d.ModuleOwnerID+"/"+d.Name] = true
	}
	if snapshot.PrintFormats, err = loadPrintFormats(filepath.Join(configPath, "print_formats"), snapshot.DocTypes, known); err != nil {
		return err
	}
	manifest, ok, err := ParsePackFile(configPath)
	if err != nil {
		return err
	}
	if !ok {
		if len(snapshot.Queries) > 0 || hasOwnerTaggedCommand(snapshot.Commands) {
			return fmt.Errorf("pack.manifest_required: %s has queries or module-owned commands but no %s", configPath, packFileName)
		}
		return nil
	}
	if snapshot.Modules, err = GeneratePackModules(manifest, snapshot); err != nil {
		return err
	}
	applyPackOwnership(snapshot, snapshot.Modules)
	return nil
}

func hasOwnerTaggedCommand(commands []json.RawMessage) bool {
	for _, raw := range commands {
		var head struct {
			Owner string `json:"module_owner_id"`
		}
		if json.Unmarshal(raw, &head) == nil && head.Owner != "" {
			return true
		}
	}
	return false
}

// afterModuleRevisionRead is a test seam for the module CAS race window.
var afterModuleRevisionRead func()

func registryOf(dts []*doctype.DocType) *doctype.Registry {
	reg := doctype.NewRegistry()
	for _, dt := range dts {
		reg.Register(dt)
	}
	return reg
}

func ParseWorkflowDefinitionsDirectory(directory string) ([]contract.WorkflowDefinition, error) {
	entries, err := os.ReadDir(directory)
	if err != nil {
		if os.IsNotExist(err) {
			return nil, nil
		}
		return nil, err
	}
	definitions := make([]contract.WorkflowDefinition, 0, len(entries))
	for _, entry := range entries {
		if entry.IsDir() || strings.ToLower(filepath.Ext(entry.Name())) != ".json" {
			continue
		}
		body, err := os.ReadFile(filepath.Join(directory, entry.Name()))
		if err != nil {
			return nil, fmt.Errorf("read %s: %w", entry.Name(), err)
		}
		definition, err := flow.DecodeWorkflowDefinition(body)
		if err != nil {
			return nil, fmt.Errorf("parse %s: %w", entry.Name(), err)
		}
		definitions = append(definitions, definition)
	}
	return definitions, nil
}

// ImportConfigFromSnapshot imports a full ConfigSnapshot into a site's database
// and runs schema migration. Unlike ImportConfig, it takes an in-memory snapshot
// instead of parsing YAML files from disk.
//
// This is the dynamic template path: templates store their ConfigSnapshot as
// JSON in the kora-content DB. When a user onboards with a template, the config
// is read from the DB and applied here — no filesystem dependency.
func ImportConfigFromSnapshot(db *sql.DB, registry *doctype.Registry, dbName, siteName, label string, snapshot *doctype.ConfigSnapshot, dialect sqlDialect.Dialect, scriptBodyByHash map[string]string) error {
	return ImportConfigFromSnapshotForTenant(db, registry, dbName, siteName, siteName, label, snapshot, dialect, scriptBodyByHash)
}

// ValidateWorkflowDefinitions checks Engine v2 definitions against the package
// action catalog and the doctypes loaded in registry. Package activation and
// config import both gate publication on it.
func ValidateWorkflowDefinitions(definitions []contract.WorkflowDefinition, registry *doctype.Registry) error {
	catalog := flow.NewCatalog()
	input := contract.SchemaRef{ID: "kora.notification.send", Version: 1}
	output := contract.SchemaRef{ID: "kora.notification.send.result", Version: 1}
	if err := catalog.Register(flow.ActionRegistration{Key: flow.ActionKey{Name: "notification.send", Version: 1}, Class: flow.ActionExternal, InputSchema: input, OutputSchema: output, RequiredGrant: policy.Grant{Resource: "workflow.notification", Operation: "submit"}, External: importedNotificationAction{}}); err != nil {
		return err
	}
	statusInput := contract.SchemaRef{ID: "kora.record.update_status", Version: 1}
	statusOutput := contract.SchemaRef{ID: "kora.record.update_status.result", Version: 1}
	if err := catalog.Register(flow.ActionRegistration{Key: flow.ActionKey{Name: "record.update_status", Version: 1}, Class: flow.ActionLocal, InputSchema: statusInput, OutputSchema: statusOutput, RequiredGrant: policy.Grant{Resource: "workflow.status", Operation: "submit"}, Local: importedRecordStatusAction{}}); err != nil {
		return err
	}
	if err := catalog.Freeze(); err != nil {
		return err
	}
	schemas := importedWorkflowSchemas{registry: registry}
	for _, definition := range definitions {
		if err := validateImportedWorkflow(definition, catalog, schemas); err != nil {
			return err
		}
	}
	return nil
}

// validateImportedWorkflow reports the first issue that makes a definition unpublishable.
func validateImportedWorkflow(definition contract.WorkflowDefinition, catalog *flow.Catalog, schemas importedWorkflowSchemas) error {
	validation := flow.ValidateDefinition(definition, catalog, schemas, nil)
	issues := validation.Issues
	issues = append(issues, flow.ValidateRecordTriggerSchema(definition.Trigger, schemas)...)
	issues = append(issues, flow.ValidateRecordActionFields(definition, schemas)...)
	if definition.Trigger != nil {
		for j, step := range definition.Steps {
			if step.Condition != nil && step.Condition.Field != nil && !schemas.RecordFieldExists(definition.Trigger.Table, step.Condition.Field.Field) {
				issues = append(issues, contract.ValidationIssue{Path: fmt.Sprintf("steps[%d].condition.field", j), Code: "unknown_field", Detail: "condition field does not exist on the selected table"})
			}
		}
	}
	if len(issues) > 0 {
		return fmt.Errorf("definition %s issue %s: %s", definition.ID, issues[0].Path, issues[0].Detail)
	}
	return nil
}

func publishImportedWorkflows(ctx context.Context, database *sql.DB, dialect sqlDialect.Dialect, tenant contract.TenantID, definitions []contract.WorkflowDefinition, registry *doctype.Registry) error {
	if err := ValidateWorkflowDefinitions(definitions, registry); err != nil {
		return err
	}
	store, err := workflowsql.NewDefinitionStore(database, dialect)
	if err != nil {
		return err
	}
	if err := store.Ensure(ctx); err != nil {
		return err
	}
	actor, err := contract.ParsePrincipalID("system-config-import")
	if err != nil {
		return err
	}
	return store.PublishImportedBatch(ctx, tenant, actor, definitions, time.Now().UTC())
}

func configImportOperationID(siteName string, snapshot []byte) string {
	input := make([]byte, 0, len(siteName)+1+len(snapshot))
	input = append(input, siteName...)
	input = append(input, 0)
	input = append(input, snapshot...)
	digest := sha256.Sum256(input)
	return hex.EncodeToString(digest[:18])
}

type importedNotificationAction struct{}

func (importedNotificationAction) Execute(context.Context, flow.ActionContext, flow.ActionInput) (flow.ActionResult, error) {
	return flow.ActionResult{}, fmt.Errorf("import validation action cannot execute")
}

type importedRecordStatusAction struct{}

func (importedRecordStatusAction) ExecuteLocal(context.Context, flow.Claim, flow.ActionContext, flow.ActionKey, flow.ActionInput, contract.StepID) (flow.ActionResult, error) {
	return flow.ActionResult{}, fmt.Errorf("import validation action cannot execute")
}

type importedWorkflowSchemas struct{ registry *doctype.Registry }

func (s importedWorkflowSchemas) Registered(ref contract.SchemaRef) bool {
	return ref == (contract.SchemaRef{ID: "kora.notification.send", Version: 1}) || ref == (contract.SchemaRef{ID: "kora.notification.send.result", Version: 1}) || ref == (contract.SchemaRef{ID: "kora.record.update_status", Version: 1}) || ref == (contract.SchemaRef{ID: "kora.record.update_status.result", Version: 1})
}
func (s importedWorkflowSchemas) Validate(ref contract.SchemaRef, raw json.RawMessage) error {
	var value map[string]json.RawMessage
	if err := json.Unmarshal(raw, &value); err != nil || value == nil {
		return fmt.Errorf("workflow action data must be an object")
	}
	if ref == (contract.SchemaRef{ID: "kora.record.update_status", Version: 1}) {
		var config flow.StatusActionConfig
		if err := json.Unmarshal(raw, &config); err != nil {
			return fmt.Errorf("status action input is invalid")
		}
		if strings.TrimSpace(config.StateField) == "" || strings.TrimSpace(config.InitialState) == "" {
			return fmt.Errorf("status field and initial value are required")
		}
		if issues := flow.ValidateStatusTransition(config.StatusTransition); len(issues) > 0 {
			return fmt.Errorf("%s", issues[0].Detail)
		}
		return nil
	}
	if ref == (contract.SchemaRef{ID: "kora.record.update_status.result", Version: 1}) {
		return nil
	}
	if ref == (contract.SchemaRef{ID: "kora.notification.send", Version: 1}) {
		return flow.ValidateNotificationInput(raw)
	}
	if ref == (contract.SchemaRef{ID: "kora.notification.send.result", Version: 1}) {
		var delivered int
		if len(value) != 1 || json.Unmarshal(value["delivered"], &delivered) != nil || delivered < 1 {
			return fmt.Errorf("notification action result is invalid")
		}
		return nil
	}
	return fmt.Errorf("notification action schema is not registered")
}
func (s importedWorkflowSchemas) RoleExists(role string) bool {
	return s.registry != nil && s.registry.Permissions.GetRole(role) != nil
}
func (s importedWorkflowSchemas) RecordTableExists(table string) bool {
	return s.registry != nil && s.registry.Get(table) != nil
}
func (s importedWorkflowSchemas) RecordFieldExists(table, field string) bool {
	if s.registry == nil {
		return false
	}
	dt := s.registry.Get(table)
	return dt != nil && dt.GetField(field) != nil
}
func (s importedWorkflowSchemas) RecordFieldType(table, field string) (string, bool) {
	if s.registry == nil {
		return "", false
	}
	dt := s.registry.Get(table)
	if dt == nil {
		return "", false
	}
	f := dt.GetField(field)
	if f == nil {
		return "", false
	}
	if strings.EqualFold(f.Fieldtype, "Data") && strings.EqualFold(strings.TrimSpace(f.Options), "Email") {
		return "Email", true
	}
	return f.Fieldtype, true
}
func (s importedWorkflowSchemas) RecordFieldOptions(table, field string) (string, bool) {
	if s.registry == nil {
		return "", false
	}
	dt := s.registry.Get(table)
	if dt == nil {
		return "", false
	}
	definition := dt.GetField(field)
	if definition == nil {
		return "", false
	}
	return definition.Options, true
}

func ImportConfigFromSnapshotForTenant(db *sql.DB, registry *doctype.Registry, dbName, siteName, tenantID, label string, snapshot *doctype.ConfigSnapshot, dialect sqlDialect.Dialect, scriptBodyByHash map[string]string) error {
	return ImportConfigFromSnapshotContext(context.Background(), db, registry, dbName, siteName, tenantID, label, snapshot, dialect, scriptBodyByHash)
}

// ImportConfigFromSnapshotContext activates a complete config snapshot through
// the same journaled, revision-fenced transaction used by CLI setup/import.
func ImportConfigFromSnapshotContext(ctx context.Context, database *sql.DB, registry *doctype.Registry, dbName, siteName, tenantID, label string, snapshot *doctype.ConfigSnapshot, dialect sqlDialect.Dialect, scriptBodyByHash map[string]string) (returnErr error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if database == nil || registry == nil || dialect == nil || dbName == "" || siteName == "" || label == "" {
		return fmt.Errorf("config activation requires database, registry, dialect, database name, site, and label")
	}
	if snapshot == nil {
		return fmt.Errorf("snapshot is required")
	}
	tenant, err := contract.ParseTenantID(tenantID)
	if err != nil {
		return fmt.Errorf("invalid workflow tenant ID: %w", err)
	}
	err = validateSnapshotDefinitions(snapshot)
	if err != nil {
		return err
	}
	workflowDefinitions := append([]contract.WorkflowDefinition(nil), snapshot.WorkflowDefinitions...)
	store := configstore.NewStore(database, dialect)
	liveDocTypes, err := store.LoadAll(siteName)
	if err != nil {
		return fmt.Errorf("loading existing doctypes for reference validation: %w", err)
	}
	liveRegistry := doctype.NewRegistry()
	if registry != nil {
		liveRegistry.LoadFull(registry.All(), nil, nil)
		if registry.Views != nil {
			liveRegistry.Views.LoadFromDB(registry.Views.All())
		}
	}
	liveRegistry.LoadFull(liveDocTypes, nil, nil)
	if refErr := checkSnapshotReferences(snapshot, liveRegistry); refErr != nil {
		return refErr
	}
	snapshotCopy := withScriptBodies(*snapshot, scriptBodyByHash)
	snapshotCopy.WorkflowDefinitions = workflowDefinitions
	snapshotBytes, err := json.Marshal(&snapshotCopy)
	if err != nil {
		return fmt.Errorf("encoding config activation snapshot: %w", err)
	}
	err = configstore.CheckSnapshotScripts(database, dialect, tenant, snapshotCopy.Scripts)
	if err != nil {
		return err
	}
	expectedRevision, err := configstore.CurrentConfigRevision(ctx, database, dialect)
	if err != nil {
		return fmt.Errorf("reading config revision for activation preflight: %w", err)
	}
	// MySQL DDL commits implicitly, so module tables exist before BeginTx.
	moduleStore := configstore.NewModuleStore(database, dialect)
	var moduleRevision uint64
	var moduleDigest string
	commitModules := false
	if len(snapshotCopy.Modules) > 0 {
		if err := moduleStore.EnsureSchema(); err != nil {
			return fmt.Errorf("ensuring module snapshot schema: %w", err)
		}
		current, err := moduleStore.Load(tenant)
		if err != nil {
			return fmt.Errorf("loading module snapshot: %w", err)
		}
		moduleRevision = current.Revision
		modulesJSON, err := json.Marshal(snapshotCopy.Modules)
		if err != nil {
			return fmt.Errorf("encoding module descriptors: %w", err)
		}
		sum := sha256.Sum256(modulesJSON)
		moduleDigest = hex.EncodeToString(sum[:])
		installed := map[contract.ModuleID]string{}
		for _, in := range current.Installations {
			installed[in.ModuleID] = in.ArtifactDigest
		}
		for _, m := range snapshotCopy.Modules {
			if installed[m.ID] != moduleDigest {
				commitModules = true
			}
		}
		if afterModuleRevisionRead != nil {
			afterModuleRevisionRead()
		}
	}
	operationID := configImportOperationID(siteName, snapshotBytes)
	operation, err := importOperation{database: database, dialect: dialect, site: siteName, id: operationID}.start(ctx, &snapshotCopy)
	if err != nil {
		return err
	}
	unchanged := operation.Phase == configstore.ActivationCompleted
	journalPhase := operation.Phase
	defer func() {
		if returnErr == nil || journalPhase == configstore.ActivationCompleted {
			return
		}
		if err := configstore.UpdateActivationOperation(database, dialect, siteName, operationID, "import", journalPhase, operation.DDLPlan, operation.RecoveryPlan, returnErr.Error()); err != nil {
			returnErr = errors.Join(returnErr, fmt.Errorf("recording config activation failure: %w", err))
		}
	}()

	versionID := strings.TrimSpace(operation.RecoveryPlan)
	if operation.Phase != configstore.ActivationValidated && operation.Phase != configstore.ActivationCompleted {
		tx, err := database.BeginTx(ctx, nil)
		if err != nil {
			return fmt.Errorf("begin config activation transaction: %w", err)
		}
		defer tx.Rollback()
		if err := store.ActivateSnapshotAtConfigRevision(tx, &snapshotCopy, siteName, dialect, expectedRevision); err != nil {
			return fmt.Errorf("activating config snapshot at expected revision %d: %w", expectedRevision, err)
		}
		if commitModules {
			if err := store.CommitModulesTx(ctx, tx, dialect, tenant, snapshotCopy.Modules, moduleDigest, moduleRevision, nil, nil); err != nil {
				return fmt.Errorf("committing pack modules: %w", err)
			}
		}
		var version int
		versionID, version, err = store.CreateConfigVersionTx(tx, siteName, "system", label, "Active", &snapshotCopy, "")
		if err != nil {
			return fmt.Errorf("creating config version: %w", err)
		}
		if err := configstore.UpdateActivationOperationPhaseTx(tx, dialect, siteName, operationID, "import", configstore.ActivationApplying, configstore.ActivationValidated, versionID); err != nil {
			return err
		}
		if err := tx.Commit(); err != nil {
			return fmt.Errorf("committing config activation: %w", err)
		}
		journalPhase = configstore.ActivationValidated
		operation.RecoveryPlan = versionID
		fmt.Printf("Activated config version %d (%s)\n", version, versionID)
	} else if versionID == "" {
		return fmt.Errorf("config activation operation %s is missing its committed version reference", operationID)
	}

	registry.LoadFull(snapshotCopy.DocTypes, snapshotCopy.Roles, snapshotCopy.Permissions)
	registry.Views.LoadFromDB(snapshotCopy.Views)
	if err := schema.MigrateSiteFromRegistry(database, dbName, registry, dialect); err != nil {
		return fmt.Errorf("migrating schema: %w", err)
	}
	if len(workflowDefinitions) > 0 {
		if err := publishImportedWorkflows(ctx, database, dialect, tenant, workflowDefinitions, registry); err != nil {
			return fmt.Errorf("publishing Engine v2 workflows: %w", err)
		}
	}
	if err := configstore.UpdateActivationOperation(database, dialect, siteName, operationID, "import", configstore.ActivationCompleted, operation.DDLPlan, versionID, ""); err != nil {
		return fmt.Errorf("finalizing config activation operation: %w", err)
	}
	journalPhase = configstore.ActivationCompleted
	if !unchanged {
		printImportChangelog(ctx, database, dialect, versionID)
	}
	return nil
}

// importOperation is the journal entry of one config import, keyed by the
// site and the imported content.
type importOperation struct {
	database *sql.DB
	dialect  sqlDialect.Dialect
	site, id string
}

// start loads or creates the entry. An entry that completed earlier counts as
// done only while its version is still the Active one: once another version
// replaced it, the entry is restarted so importing that earlier content
// activates it again as a new version.
func (op importOperation) start(ctx context.Context, snapshot *doctype.ConfigSnapshot) (*configstore.ActivationOperation, error) {
	database, dialect, siteName, operationID := op.database, op.dialect, op.site, op.id
	operation, err := configstore.EnsureActivationOperation(database, dialect, siteName, operationID, "import", snapshot)
	if err != nil {
		return nil, fmt.Errorf("recording config activation operation: %w", err)
	}
	switch operation.Phase {
	case configstore.ActivationActivated:
		return nil, fmt.Errorf("config activation operation %s has an invalid activated phase", operationID)
	case configstore.ActivationValidated:
		return operation, nil
	case configstore.ActivationCompleted:
		activeID, activeVersion, err := activeConfigVersion(ctx, database, dialect, siteName)
		if err != nil {
			return nil, err
		}
		if activeID == strings.TrimSpace(operation.RecoveryPlan) {
			fmt.Printf("Unchanged: matches active config version %d\n", activeVersion)
			return operation, nil
		}
		if err := configstore.RestartActivationOperation(database, dialect, siteName, operationID, "import"); err != nil {
			return nil, err
		}
		operation.RecoveryPlan = ""
	}
	if err := configstore.UpdateActivationOperation(database, dialect, siteName, operationID, "import", configstore.ActivationApplying, operation.DDLPlan, "resume-from-live-schema", ""); err != nil {
		return nil, fmt.Errorf("starting config activation operation: %w", err)
	}
	operation.Phase = configstore.ActivationApplying
	return operation, nil
}

// activeConfigVersion returns the id and number of the site's Active config
// version, or an empty id when the site has none.
func activeConfigVersion(ctx context.Context, database *sql.DB, dialect sqlDialect.Dialect, siteName string) (string, int, error) {
	var id string
	var version int
	err := database.QueryRowContext(ctx, sqlDialect.Rebind(dialect, "SELECT id, version FROM _kora_config_version WHERE site = ? AND status = 'Active' ORDER BY version DESC LIMIT 1"), siteName).Scan(&id, &version)
	if errors.Is(err, sql.ErrNoRows) {
		return "", 0, nil
	}
	if err != nil {
		return "", 0, fmt.Errorf("reading active config version: %w", err)
	}
	return id, version, nil
}

// printImportChangelog prints the change summary of the imported version.
func printImportChangelog(ctx context.Context, database *sql.DB, dialect sqlDialect.Dialect, versionID string) {
	changelogStr, err := readChangelog(ctx, database, dialect, versionID)
	if err != nil {
		fmt.Printf("Warning: config was imported, but its changelog summary could not be read: %v\n", err)
		return
	}
	var diff doctype.ConfigDiff
	if changelogStr == "" || json.Unmarshal([]byte(changelogStr), &diff) != nil {
		return
	}
	if diff.IsBreaking {
		fmt.Printf("  ⚠️  Warning: %d breaking changes!\n", len(diff.BreakingChanges()))
		for _, c := range diff.BreakingChanges() {
			fmt.Printf("     - %s\n", c.Message)
		}
	}
	fmt.Printf("  ✓ %s\n", diff.Summary())
}

// withScriptBodies returns snapshot with each script that carries no Source given its
// verified body, by hash. Activation persists ScriptSnapshot.Source, so a script left
// without it is stored with an empty body and its hook runs as a no-op. The management
// package path binds the same way.
func withScriptBodies(snapshot doctype.ConfigSnapshot, bodyByHash map[string]string) doctype.ConfigSnapshot {
	for _, ss := range snapshot.Scripts {
		if ss == nil || ss.Source != "" {
			continue
		}
		if body, ok := bodyByHash[ss.ScriptHash]; ok {
			ss.Source = body
		}
	}
	return snapshot
}

// readChangelog returns a version's changelog as text. NULL is scanned rather
// than COALESCEd to ” because JSON/JSONB columns reject an empty-string literal.
func readChangelog(ctx context.Context, database *sql.DB, dialect sqlDialect.Dialect, versionID string) (string, error) {
	var changelog sql.NullString
	err := database.QueryRowContext(ctx, sqlDialect.Rebind(dialect, "SELECT changelog FROM _kora_config_version WHERE id = ?"), versionID).Scan(&changelog)
	return changelog.String, err
}

// PackFile preserves the legacy site-package name for the versioned contract.
type PackFile = contract.PackFile

// ParseConfigPack validates and parses a template pack without making database
// or process-local registry changes. Callers can persist the returned snapshot
// through the durable configuration activation path.
func ParseConfigPack(packName string, files []PackFile) (*doctype.ConfigSnapshot, map[string]string, error) {
	parts := map[string][]PackFile{}
	for _, f := range files {
		ns := contract.PackFileComponent(strings.TrimSpace(f.Path))
		parts[ns] = append(parts[ns], f)
	}
	if len(parts) == 0 {
		parts[""] = nil // parseConfigPack reports the empty pack
	}
	namespaces := make([]string, 0, len(parts))
	for ns := range parts {
		namespaces = append(namespaces, ns)
	}
	sort.Strings(namespaces) // root ("") first, then components by ns

	merged := &doctype.ConfigSnapshot{}
	names := map[string]bool{}
	scripts := map[string]string{}
	packNames := map[string]bool{}
	rule := newPackScriptRule()
	for _, ns := range namespaces {
		part := parts[ns]
		name, err := packPartName(packName, ns, part, packNames)
		if err != nil {
			return nil, nil, err
		}
		snapshot, partScripts, err := parsePackPart(name, part)
		if err != nil {
			return nil, nil, err
		}
		found := false
		var requires []contract.ManifestPackRef
		for _, f := range part {
			if !isPackManifestPath(strings.TrimSpace(f.Path)) {
				continue
			}
			found = true
			manifest, _, err := parsePackManifest([]byte(f.Content), name)
			if err != nil {
				return nil, nil, err
			}
			requires = append(requires, manifest.Requires...)
			if snapshot.Modules, err = GeneratePackModules(manifest, snapshot); err != nil {
				return nil, nil, err
			}
			applyPackOwnership(snapshot, snapshot.Modules)
		}
		if !found && (len(snapshot.Queries) > 0 || hasOwnerTaggedCommand(snapshot.Commands)) {
			return nil, nil, fmt.Errorf("pack.manifest_required: component %q has queries or module-owned commands but no %s", ns, packFileName)
		}
		rule.addPack(name, snapshot.DocTypes, requires)
		if err := mergePackSnapshot(merged, snapshot, names); err != nil {
			return nil, nil, err
		}
		merged.Scripts = append(merged.Scripts, snapshot.Scripts...)
		for h, body := range partScripts {
			scripts[h] = body
		}
	}
	if err := rule.check(merged.Scripts); err != nil {
		return nil, nil, err
	}
	if err := resolvePrintOperations(merged); err != nil {
		return nil, nil, err
	}
	return merged, scripts, nil
}

// packPartName is the pack that owns one namespace's files: the manifest name of
// a component, or packName for the root and for a component without a manifest.
func packPartName(packName, ns string, part []PackFile, seen map[string]bool) (string, error) {
	if ns == "" {
		return packName, nil
	}
	for _, f := range part {
		if !isPackManifestPath(strings.TrimSpace(f.Path)) {
			continue
		}
		var head struct {
			Name string `yaml:"name"`
		}
		if err := yaml.Unmarshal([]byte(f.Content), &head); err != nil {
			return "", fmt.Errorf("parse %s: %w", f.Path, err)
		}
		if seen[head.Name] {
			return "", fmt.Errorf("pack.resource_conflict: pack %q defined in more than one component", head.Name)
		}
		seen[head.Name] = true
		return head.Name, nil
	}
	return packName, nil
}

// isPackManifestPath reports whether p is the root or a component pack.yaml.
func isPackManifestPath(p string) bool {
	t, ok := contract.PackageFileType(p)
	return ok && t == "pack"
}

// ImportConfigFromPack imports a template pack from in-memory YAML files.
// This is the CMS-backed template path: pack files are stored as child rows
// in the kora-cms Template Pack doctype. No filesystem dependency.
//
// Security gates enforced here:
//   - Rejects path traversal ("..", absolute paths)
//   - Only .yaml/.yml extensions allowed
//   - extension must agree with content_type (e.g., doctypes/*.yaml → "doctype")
//   - individual file size cap (256 KB)
//   - total pack size cap (2 MB)
//   - blocks content_types that don't belong in packs (scripts, webhooks)
func ImportConfigFromPack(db *sql.DB, registry *doctype.Registry, dbName, siteName, packName string, files []PackFile, dialect sqlDialect.Dialect) error {
	return ImportConfigFromPackForTenant(db, registry, dbName, siteName, siteName, packName, files, dialect)
}

func ImportConfigFromPackForTenant(db *sql.DB, registry *doctype.Registry, dbName, siteName, tenantID, packName string, files []PackFile, dialect sqlDialect.Dialect) error {
	snapshot, scriptBodyByHash, err := parsePackPart(packName, files)
	if err != nil {
		return err
	}
	return ImportConfigFromSnapshotForTenant(db, registry, dbName, siteName, tenantID,
		fmt.Sprintf("Template pack %q import", packName), snapshot, dialect, scriptBodyByHash)
}

// packFileLabel is the display label of the pack whose files these are, from its root pack.yaml; empty when it has none.
func packFileLabel(files []PackFile) (string, error) {
	for _, f := range files {
		if f.Path == packFileName {
			return metrics.PackLabel([]byte(f.Content))
		}
	}
	return "", nil
}

// reportFilesIgnored logs once per process that a release still ships retired reports/ files.
var reportFilesIgnored sync.Once

// withoutRetiredReports drops reports/ files from a release published before analytics moved to metrics/ and dashboards/.
// Such releases still install; the dropped files are logged once per process.
func withoutRetiredReports(packName string, files []PackFile) []PackFile {
	kept := make([]PackFile, 0, len(files))
	for _, f := range files {
		if f.ContentType == "report" {
			reportFilesIgnored.Do(func() {
				slog.Info("pack reports/ files ignored; analytics comes from metrics/ and dashboards/", "pack", packName)
			})
			continue
		}
		kept = append(kept, f)
	}
	return kept
}

// parsePackPart parses one pack's files and adds its metric and dashboard definitions to the snapshot.
func parsePackPart(packName string, files []PackFile) (*doctype.ConfigSnapshot, map[string]string, error) {
	files = withoutRetiredReports(packName, files)
	snapshot, scripts, err := parseConfigPack(packName, files)
	if err != nil {
		return nil, nil, err
	}
	snapshot.Metrics, snapshot.Dashboards, err = parsePackDefinitions(files, snapshot.DocTypes)
	if err != nil {
		return nil, nil, err
	}
	snapshot.RetiredViews, err = packRetiredViews(files)
	if err != nil {
		return nil, nil, err
	}
	return snapshot, scripts, nil
}

// packRetiredViews collects the views named in the pack.yaml files of one pack part.
func packRetiredViews(files []PackFile) ([]string, error) {
	var names []string
	for _, f := range files {
		if !isPackManifestPath(strings.TrimSpace(f.Path)) {
			continue
		}
		retired, err := parsePackRetiredViews([]byte(f.Content))
		if err != nil {
			return nil, err
		}
		names = append(names, retired...)
	}
	return names, nil
}

func parseConfigPack(packName string, files []PackFile) (*doctype.ConfigSnapshot, map[string]string, error) {
	if len(files) == 0 {
		return nil, nil, fmt.Errorf("pack has no files")
	}

	const maxFileSize = 256 * 1024       // 256 KB per file
	const maxTotalSize = 2 * 1024 * 1024 // 2 MB total pack

	var doctypes []*doctype.DocType
	var roles []*doctype.Role
	var permissions []*doctype.Permission
	var workflowDefinitions []contract.WorkflowDefinition
	var views []*doctype.View
	var commandDefs []*kernel.CommandResource
	var commandPaths []string
	var queryFiles, printFiles []PackFile
	var scripts []*doctype.ScriptSnapshot
	scriptBodyByHash := make(map[string]string)
	var totalSize int

	for _, f := range files {
		f.Path = strings.TrimSpace(f.Path)
		f.ContentType = strings.TrimSpace(f.ContentType)
		if isPackManifestPath(f.Path) {
			continue // manifest, consumed by ParseConfigPack
		}

		// ── Path security ──────────────────────────────────────────
		if f.Path == "" {
			return nil, nil, fmt.Errorf("pack file has empty path")
		}
		if filepath.IsAbs(f.Path) || strings.Contains(f.Path, "..") {
			return nil, nil, fmt.Errorf("pack file %q: path traversal or absolute path rejected", f.Path)
		}

		// ── Extension validation ───────────────────────────────────
		ext := strings.ToLower(filepath.Ext(f.Path))
		if f.ContentType == "script" {
			if ext != ".js" {
				return nil, nil, fmt.Errorf("pack file %q: script files must be .js, got %q", f.Path, ext)
			}
		} else if f.ContentType == "workflow_definition" {
			if ext != ".json" {
				return nil, nil, fmt.Errorf("pack file %q: workflow_definition files must be .json, got %q", f.Path, ext)
			}
		} else if ext != ".yaml" && ext != ".yml" {
			return nil, nil, fmt.Errorf("pack file %q: only .yaml/.yml allowed for %q content, got %q", f.Path, f.ContentType, ext)
		}
		if ext == ".yml" && f.ContentType == "doctype" && !strings.HasPrefix(f.Path, "doctypes/") {
			return nil, nil, fmt.Errorf("pack file %q: doctype files must be under doctypes/", f.Path)
		}

		// ── Content_type ↔ path agreement ──────────────────────────
		switch f.ContentType {
		case "doctype":
			if !strings.HasPrefix(f.Path, "doctypes/") {
				return nil, nil, fmt.Errorf("pack file %q: content_type doctype requires path under doctypes/", f.Path)
			}
		case "roles":
			if f.Path != "roles.yaml" && !(strings.HasPrefix(f.Path, "components/") && filepath.Base(f.Path) == "roles.yaml") {
				return nil, nil, fmt.Errorf("pack file %q: content_type roles requires roles.yaml at package root or under components/", f.Path)
			}
		case "permissions":
			if f.Path != "permissions.yaml" && !(strings.HasPrefix(f.Path, "components/") && filepath.Base(f.Path) == "permissions.yaml") {
				return nil, nil, fmt.Errorf("pack file %q: content_type permissions requires permissions.yaml at package root or under components/", f.Path)
			}
		case "workflow_definition":
			if !strings.HasPrefix(f.Path, "workflows/") {
				return nil, nil, fmt.Errorf("pack file %q: content_type workflow_definition requires path under workflows/", f.Path)
			}
		case "view":
			if !strings.HasPrefix(f.Path, "views/") {
				return nil, nil, fmt.Errorf("pack file %q: content_type view requires path under views/", f.Path)
			}
		case "query", "command", "print_format", "metric", "dashboard":
			if dir := map[string]string{"query": "queries/", "command": "commands/", "print_format": "print_formats/", "metric": "metrics/", "dashboard": "dashboards/"}[f.ContentType]; !strings.HasPrefix(f.Path, dir) {
				return nil, nil, fmt.Errorf("pack file %q: content_type %s requires path under %s", f.Path, f.ContentType, dir)
			}
		case "script":
			if !strings.HasPrefix(f.Path, "scripts/") {
				return nil, nil, fmt.Errorf("pack file %q: content_type script requires path under scripts/", f.Path)
			}
			ext := strings.ToLower(filepath.Ext(f.Path))
			if ext != ".js" {
				return nil, nil, fmt.Errorf("pack file %q: script files must be .js, got %q", f.Path, ext)
			}
		default:
			return nil, nil, fmt.Errorf("pack file %q: unknown content_type %q (allowed: doctype, roles, permissions, workflow_definition, view, metric, dashboard, query, command, print_format, script)", f.Path, f.ContentType)
		}

		// ── Size limits ────────────────────────────────────────────
		fileSize := len(f.Content)
		if fileSize > maxFileSize {
			return nil, nil, fmt.Errorf("pack file %q: size %d exceeds max %d bytes", f.Path, fileSize, maxFileSize)
		}
		totalSize += fileSize
		if totalSize > maxTotalSize {
			return nil, nil, fmt.Errorf("pack total size %d exceeds max %d bytes", totalSize, maxTotalSize)
		}

		// ── Parse ──────────────────────────────────────────────────
		data := []byte(f.Content)
		switch f.ContentType {
		case "doctype":
			dt, err := doctype.ParseYAML(data, f.Path)
			if err != nil {
				return nil, nil, fmt.Errorf("pack file %q: %w", f.Path, err)
			}
			doctypes = append(doctypes, dt)

		case "roles":
			r, err := doctype.ParseRolesYAML(data)
			if err != nil {
				return nil, nil, fmt.Errorf("pack file %q: %w", f.Path, err)
			}
			roles = append(roles, r...)

		case "permissions":
			p, err := doctype.ParsePermissionsYAML(data)
			if err != nil {
				return nil, nil, fmt.Errorf("pack file %q: %w", f.Path, err)
			}
			permissions = append(permissions, p...)

		case "workflow_definition":
			definition, err := flow.DecodeWorkflowDefinition(data)
			if err != nil {
				return nil, nil, fmt.Errorf("pack file %q: parse Engine v2 workflow definition: %w", f.Path, err)
			}
			workflowDefinitions = append(workflowDefinitions, definition)

		case "view":
			v, err := doctype.ParseViewYAML(data)
			if err != nil {
				return nil, nil, fmt.Errorf("pack file %q: %w", f.Path, err)
			}
			views = append(views, v)

		case "command":
			def, err := kernel.ParseCommandResource(data)
			if err != nil {
				return nil, nil, fmt.Errorf("pack file %q: %w", f.Path, err)
			}
			commandDefs = append(commandDefs, def)
			commandPaths = append(commandPaths, f.Path)

		case "query":
			queryFiles = append(queryFiles, f)

		case "print_format":
			printFiles = append(printFiles, f)

		case "script":
			sc := packScriptSnapshot(packName, f.Path, data)
			scripts = append(scripts, sc)
			scriptBodyByHash[sc.ScriptHash] = f.Content
		}
	}

	commands, queries, printFormats, err := parsePackTail(doctypes, commandDefs, commandPaths, queryFiles, printFiles)
	if err != nil {
		return nil, nil, err
	}
	return &doctype.ConfigSnapshot{
		DocTypes:            doctypes,
		Roles:               roles,
		Permissions:         permissions,
		WorkflowDefinitions: workflowDefinitions,
		Views:               views,
		Commands:            commands,
		Queries:             queries,
		PrintFormats:        printFormats,
		Scripts:             scripts,
	}, scriptBodyByHash, nil
}

// packScriptSnapshot describes one script file of pack. scripts/lib/<name>.js is a
// library, named lib_<name> so global functions keep a stable name, and owned by
// pack. scripts/<DocType>/<event>.js is a document-event script bound to that
// doctype and event; any other file is an unbound document-event script. Document-
// event rows are named <pack>__<base> so two packs never overwrite each other.
func packScriptSnapshot(pack, path string, data []byte) *doctype.ScriptSnapshot {
	h := sha256.Sum256(data)
	hash := hex.EncodeToString(h[:])
	if libraryName, ok := packLibraryName(path); ok {
		return &doctype.ScriptSnapshot{
			Name: packLibraryRowName(libraryName), ScriptType: string(script.TypeLibrary),
			IsActive: true, Priority: 10, TimeoutMs: 5000, ScriptHash: hash, OwnerPack: pack,
		}
	}
	doctypeName, eventName := packScriptBinding(path)
	base := strings.TrimSuffix(filepath.Base(path), ".js")
	if doctypeName != "" {
		base = strings.ReplaceAll(doctypeName, " ", "_") + "_" + eventName
	}
	return &doctype.ScriptSnapshot{
		Name:       packScriptRowName(pack, base),
		ScriptType: "doc_event",
		DocType:    doctypeName,
		Event:      eventName,
		IsActive:   true,
		Priority:   10,
		TimeoutMs:  5000,
		ScriptHash: hash,
		OwnerPack:  pack,
	}
}

// packLibraryDir is the scripts/ subdirectory whose files are library scripts.
const packLibraryDir = "lib"

// packScriptPath is a script file path inside a pack, as the pack stores it.
type packScriptPath string

// flat drops the components/<ns>/ segment that Cloud inserts into a composed
// template's scripts, so a component file parses like scripts/<DocType>/<event>.js.
// Any other shape is returned unchanged.
func (p packScriptPath) flat() string {
	parts := strings.Split(filepath.ToSlash(string(p)), "/")
	if len(parts) < 4 || parts[0] != "scripts" || parts[1] != "components" || parts[2] == "" {
		return string(p)
	}
	return strings.Join(append([]string{"scripts"}, parts[3:]...), "/")
}

// packLibraryName reports whether path is scripts/lib/<name>.js and returns <name>.
func packLibraryName(path string) (string, bool) {
	parts := strings.Split(filepath.ToSlash(packScriptPath(path).flat()), "/")
	if len(parts) != 3 || parts[0] != "scripts" || parts[1] != packLibraryDir || !strings.HasSuffix(parts[2], ".js") {
		return "", false
	}
	return strings.TrimSuffix(parts[2], ".js"), true
}

// packLibraryRowName is the _kora_script name of a library file.
func packLibraryRowName(name string) string {
	return "lib_" + name
}

// packScriptBinding supports an explicit scripts/<DocType>/<event>.js path, also
// inside a composed template's scripts/components/<ns>/ tree.
// Flat scripts/<name>.js packages keep their historic unbound metadata, and
// scripts/lib/ holds libraries, which are never bound to a doctype.
func packScriptBinding(path string) (doctypeName, eventName string) {
	parts := strings.Split(filepath.ToSlash(packScriptPath(path).flat()), "/")
	if len(parts) != 3 || parts[0] != "scripts" || parts[1] == "" || parts[1] == packLibraryDir {
		return "", ""
	}
	eventName = strings.TrimSuffix(parts[2], ".js")
	switch eventName {
	case "before_insert", "after_insert", "before_save", "after_save", "before_delete", "after_delete", "before_submit", "after_submit", "before_cancel", "after_cancel", "validate", "computed", "payment":
		return parts[1], eventName
	default:
		return "", ""
	}
}

// parsePackTail encodes package commands, queries and print formats the way
// parsePackSnapshot does for a config tree, sorted by path like import sorts
// by file name. Queries and print formats are checked against the DocTypes.
func parsePackTail(doctypes []*doctype.DocType, cmds []*kernel.CommandResource, cmdPaths []string, queryFiles, printFiles []PackFile) (commands, queries, printFormats []json.RawMessage, err error) {
	idx := make([]int, len(cmds))
	for i := range idx {
		idx[i] = i
	}
	sort.Slice(idx, func(a, b int) bool { return cmdPaths[idx[a]] < cmdPaths[idx[b]] })
	sorted := make([]*kernel.CommandResource, 0, len(cmds))
	for _, i := range idx {
		sorted = append(sorted, cmds[i])
	}
	if commands, err = kernel.EncodeCommandResources(sorted); err != nil {
		return nil, nil, nil, fmt.Errorf("encoding commands: %w", err)
	}
	sort.Slice(queryFiles, func(a, b int) bool { return queryFiles[a].Path < queryFiles[b].Path })
	reg := registryOf(doctypes)
	var defs []*query.Definition
	known := map[string]bool{}
	for _, f := range queryFiles {
		d, err := query.Parse([]byte(f.Content), reg)
		if err != nil {
			return nil, nil, nil, fmt.Errorf("pack file %q: %w", f.Path, err)
		}
		defs = append(defs, d)
		known[d.ModuleOwnerID+"/"+d.Name] = true
	}
	if queries, err = query.Encode(defs); err != nil {
		return nil, nil, nil, err
	}
	sort.Slice(printFiles, func(a, b int) bool { return printFiles[a].Path < printFiles[b].Path })
	if printFormats, err = encodePrintFormats(printFiles, doctypes, known); err != nil {
		return nil, nil, nil, err
	}
	return commands, queries, printFormats, nil
}

// parsePackDefinitions decodes the metric and dashboard files of a package and checks them together against its record types.
func parsePackDefinitions(files []PackFile, doctypes []*doctype.DocType) ([]json.RawMessage, []json.RawMessage, error) {
	var defs []metrics.Metric
	var dashboards []metrics.Dashboard
	label, err := packFileLabel(files)
	if err != nil {
		return nil, nil, err
	}
	for _, f := range files {
		switch f.ContentType {
		case "metric":
			m, err := metrics.ParseYAML([]byte(f.Content), f.Path)
			if err != nil {
				return nil, nil, err
			}
			defs = append(defs, m)
		case "dashboard":
			d, err := metrics.ParseDashboardYAML([]byte(f.Content), f.Path)
			if err != nil {
				return nil, nil, err
			}
			d.Pack = label
			dashboards = append(dashboards, d)
		}
	}
	return metrics.EncodePack(defs, dashboards, doctypes)
}

// validateSnapshotDefinitions decodes the snapshot's command, print format, and query
// definitions so an invalid one is refused before any row is written.
func validateSnapshotDefinitions(snapshot *doctype.ConfigSnapshot) error {
	if _, err := kernel.DecodeCommandResources(snapshot.Commands); err != nil {
		return fmt.Errorf("invalid command definitions: %w", err)
	}
	for _, raw := range snapshot.PrintFormats {
		if _, err := print.Decode(raw); err != nil {
			return fmt.Errorf("invalid print format: %w", err)
		}
	}
	if _, err := query.Decode(snapshot.Queries, registryOf(snapshot.DocTypes)); err != nil {
		return fmt.Errorf("invalid query definitions: %w", err)
	}
	return nil
}
