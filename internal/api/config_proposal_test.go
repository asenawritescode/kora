package api

import (
	"database/sql/driver"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/DATA-DOG/go-sqlmock"

	"github.com/asenawritescode/kora/contract"
	"github.com/asenawritescode/kora/internal/doctype"
	"github.com/asenawritescode/kora/internal/workflow"
	"github.com/gin-gonic/gin"
)

type configSnapshotArgument struct {
	check func(*doctype.ConfigSnapshot) bool
}

func (a configSnapshotArgument) Match(value driver.Value) bool {
	raw, ok := value.(string)
	if !ok {
		return false
	}
	snapshot, err := doctype.FromSExpr(raw)
	return err == nil && a.check(snapshot)
}

func TestOrderDraftDocTypesChildBeforeParent(t *testing.T) {
	parent := &doctype.DocType{Name: "Purchase Request", Fields: []doctype.Field{{Fieldname: "items", Fieldtype: "Table", Options: "Purchase Request Item"}}}
	child := &doctype.DocType{Name: "Purchase Request Item", IsChildTable: true}
	ordered, err := orderDraftDocTypes([]*doctype.DocType{parent, child})
	if err != nil {
		t.Fatal(err)
	}
	if ordered[0].Name != child.Name || ordered[1].Name != parent.Name {
		t.Fatalf("order = %v, want child before parent", orderedDocTypeNames(ordered))
	}
}

func TestUpsertWorkflowDefinitionReplacesByStableID(t *testing.T) {
	snapshot := &doctype.ConfigSnapshot{WorkflowDefinitions: []contract.WorkflowDefinition{{
		ID: "record-notify", Version: 1, Entry: "finish",
		Steps: []contract.StepDefinition{{ID: "finish", Kind: contract.StepEnd, End: &contract.EndSpec{Outcome: "complete"}}},
	}}}
	updated := contract.WorkflowDefinition{
		ID: "record-notify", Version: 2, Entry: "finish",
		Steps: []contract.StepDefinition{{ID: "finish", Kind: contract.StepEnd, End: &contract.EndSpec{Outcome: "updated"}}},
	}
	upsertWorkflowDefinition(snapshot, updated)
	if len(snapshot.WorkflowDefinitions) != 1 || snapshot.WorkflowDefinitions[0].Version != 2 || snapshot.WorkflowDefinitions[0].Steps[0].End.Outcome != "updated" {
		t.Fatalf("workflow definition was not replaced by stable ID: %#v", snapshot.WorkflowDefinitions)
	}
	updated.ID = "another-workflow"
	upsertWorkflowDefinition(snapshot, updated)
	if len(snapshot.WorkflowDefinitions) != 2 {
		t.Fatalf("new workflow definition was not appended: %#v", snapshot.WorkflowDefinitions)
	}
}

func TestOrderDraftDocTypesRejectsNormalizedDuplicate(t *testing.T) {
	_, err := orderDraftDocTypes([]*doctype.DocType{{Name: "Supplier"}, {Name: " supplier "}})
	if err == nil {
		t.Fatal("expected normalized name conflict")
	}
}

func TestOrderDraftDocTypesRejectsCycle(t *testing.T) {
	a := &doctype.DocType{Name: "A", Fields: []doctype.Field{{Fieldname: "b", Fieldtype: "Link", Options: "B"}}}
	b := &doctype.DocType{Name: "B", Fields: []doctype.Field{{Fieldname: "a", Fieldtype: "Link", Options: "A"}}}
	if _, err := orderDraftDocTypes([]*doctype.DocType{a, b}); err == nil {
		t.Fatal("expected dependency cycle")
	}
}

func TestConfigurationDraftLabelUsesWorkspaceContextInsteadOfProposalID(t *testing.T) {
	label := configurationDraftLabel(DraftConfigurationRequest{
		ProposalID:        "setup-opaque-123456",
		InterviewSnapshot: map[string]any{"industry": "  Neighbourhood   coffee shop  "},
	})
	if label != "Neighbourhood coffee shop setup draft" {
		t.Fatalf("draft label = %q", label)
	}
	if got := configurationDraftLabel(DraftConfigurationRequest{ProposalID: "opaque-id"}); got != "Workspace setup draft" {
		t.Fatalf("fallback label = %q", got)
	}
}

func TestConfigurationDraftPersistsDocTypeAndWorkflowInSameVersionedSnapshot(t *testing.T) {
	handler, reg, mock, database := setupTestHandler(t)
	defer database.Close()

	catalog := workflow.NewCatalog()
	if err := catalog.Freeze(); err != nil {
		t.Fatal(err)
	}
	definitions, err := workflow.NewService(&apiWorkflowDefinitionRepository{}, apiWorkflowAuthorizer{}, catalog, apiWorkflowSchemas{}, apiWorkflowWaits{}, time.Now)
	if err != nil {
		t.Fatal(err)
	}
	handler.RuntimeServices = NewSiteRuntimeServices()
	handler.RuntimeServices.Replace("test.local", SiteRuntimeService{WorkflowDefinitions: definitions})

	base := doctype.ToSExpr(&doctype.ConfigSnapshot{Roles: []*doctype.Role{{Name: doctype.AdminRole}}, AccessConfigPresent: true})
	mock.ExpectQuery(`SELECT id, config, status, COALESCE\(base_version_id, ''\)`).
		WithArgs("test.local").WillReturnRows(sqlmock.NewRows([]string{"id", "config", "status", "base_version_id"}).AddRow("cv-base", base, "Active", ""))
	mock.ExpectBegin()
	mock.ExpectQuery(`SELECT COALESCE\(MAX\(version\), 0\) FROM _kora_config_version WHERE site = \?`).
		WithArgs("test.local").WillReturnRows(sqlmock.NewRows([]string{"version"}).AddRow(1))
	mock.ExpectQuery(`SELECT config, version FROM _kora_config_version WHERE site = \? AND id = \?`).
		WithArgs("test.local", "cv-base").WillReturnRows(sqlmock.NewRows([]string{"config", "version"}).AddRow(base, 1))
	mock.ExpectExec(`INSERT INTO _kora_config_version`).WithArgs(
		sqlmock.AnyArg(), "test.local", 2, "admin", "Workspace setup draft", sqlmock.AnyArg(), "Draft", false,
		configSnapshotArgument{check: func(snapshot *doctype.ConfigSnapshot) bool {
			if len(snapshot.DocTypes) != 1 || snapshot.DocTypes[0].Name != "Task" || len(snapshot.WorkflowDefinitions) != 1 || len(snapshot.Views) != 1 || snapshot.Views[0].PageManifest == nil {
				return false
			}
			definition := snapshot.WorkflowDefinitions[0]
			return definition.ID == "task-created" && definition.Version == 1 && definition.Trigger != nil && definition.Trigger.Table == "Task" && snapshot.Views[0].PageManifest.Metadata.Name == "task-list" && snapshot.AccessConfigPresent && len(snapshot.Roles) == 1 && snapshot.Roles[0].Name == doctype.AdminRole
		}},
		sqlmock.AnyArg(), sqlmock.AnyArg(), "cv-base", sqlmock.AnyArg(),
	).WillReturnResult(sqlmock.NewResult(1, 1))
	mock.ExpectCommit()

	body := `{"proposal_id":"task-app","doctypes":[{"name":"Task","module":"Operations","fields":[{"fieldname":"title","fieldtype":"Data","label":"Title"}]}],"views":[{"name":"task-list","route":"/tasks","type":"collection","layout":"single","label":"Tasks","module":"tenant.operations","source_doctype":"Task","resources":[{"id":"primary","query":"document.list","params":{"doctype":"Task"}}],"components":[],"page_manifest":{"apiVersion":"ui.kora.dev/v1","kind":"Page","metadata":{"name":"task-list","version":"1","package":"tenant.operations","status":"draft"},"spec":{"route":"/tasks","runtime":">=2.0.0 <3.0.0","offline":"read_only","resources":[{"id":"primary","query":"document.list","params":{"doctype":"Task"}}],"layout":{"type":"single","columns":12,"children":[]}}}}],"workflow_definitions":[{"id":"task-created","version":1,"entry":"finish","trigger":{"kind":"record.created","table":"Task"},"steps":[{"id":"finish","kind":"end","end":{"outcome":"complete"}}]}]}`
	recorder := httptest.NewRecorder()
	ctx, _ := gin.CreateTestContext(recorder)
	ctx.Request = httptest.NewRequest(http.MethodPost, "/api/system/config/drafts", strings.NewReader(body))
	ctx.Request.Header.Set("Content-Type", "application/json")
	injectContext(ctx)
	injectDB(ctx, database, reg)
	handler.HandleConfigurationDraft(ctx)

	if recorder.Code != http.StatusOK {
		t.Fatalf("configuration draft was not created: HTTP %d: %s", recorder.Code, recorder.Body.String())
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatalf("versioned snapshot persistence expectations: %v", err)
	}
}

func TestConfigurationDraftCanUpdateWorkflowWithoutReplacingWorkspaceConfig(t *testing.T) {
	handler, reg, mock, database := setupTestHandler(t)
	defer database.Close()
	reg.Register(&doctype.DocType{Name: "Task", Fields: []doctype.Field{{Fieldname: "title", Fieldtype: "Data"}}})
	catalog := workflow.NewCatalog()
	if err := catalog.Freeze(); err != nil {
		t.Fatal(err)
	}
	definitions, err := workflow.NewService(&apiWorkflowDefinitionRepository{}, apiWorkflowAuthorizer{}, catalog, apiWorkflowSchemas{}, apiWorkflowWaits{}, time.Now)
	if err != nil {
		t.Fatal(err)
	}
	handler.RuntimeServices = NewSiteRuntimeServices()
	handler.RuntimeServices.Replace("test.local", SiteRuntimeService{WorkflowDefinitions: definitions})
	base := doctype.ToSExpr(&doctype.ConfigSnapshot{
		DocTypes:            []*doctype.DocType{{Name: "Task", Fields: []doctype.Field{{Fieldname: "title", Fieldtype: "Data"}}}},
		Roles:               []*doctype.Role{{Name: doctype.AdminRole}},
		Permissions:         []*doctype.Permission{{Doctype: "Task", Role: doctype.AdminRole, Read: true}},
		WorkflowDefinitions: []contract.WorkflowDefinition{{ID: "existing", Version: 1, Entry: "finish", Steps: []contract.StepDefinition{{ID: "finish", Kind: contract.StepEnd, End: &contract.EndSpec{Outcome: "existing"}}}}},
		AccessConfigPresent: true,
	})
	mock.ExpectQuery(`SELECT id, config, status, COALESCE\(base_version_id, ''\) FROM _kora_config_version`).WithArgs("test.local").
		WillReturnRows(sqlmock.NewRows([]string{"id", "config", "status", "base_version_id"}).AddRow("cv-active", base, "Active", ""))
	mock.ExpectBegin()
	mock.ExpectQuery(`SELECT COALESCE\(MAX\(version\), 0\) FROM _kora_config_version WHERE site = \?`).WithArgs("test.local").
		WillReturnRows(sqlmock.NewRows([]string{"version"}).AddRow(1))
	mock.ExpectQuery(`SELECT config, version FROM _kora_config_version WHERE site = \? AND id = \?`).WithArgs("test.local", "cv-active").
		WillReturnRows(sqlmock.NewRows([]string{"config", "version"}).AddRow(base, 1))
	mock.ExpectExec(`INSERT INTO _kora_config_version`).WithArgs(
		sqlmock.AnyArg(), "test.local", 2, "admin", "Workspace setup draft", sqlmock.AnyArg(), "Draft", false,
		configSnapshotArgument{check: func(snapshot *doctype.ConfigSnapshot) bool {
			if !snapshot.AccessConfigPresent || len(snapshot.DocTypes) != 1 || snapshot.DocTypes[0].Name != "Task" || len(snapshot.Roles) != 1 || snapshot.Roles[0].Name != doctype.AdminRole || len(snapshot.Permissions) != 1 || len(snapshot.WorkflowDefinitions) != 2 {
				return false
			}
			for _, definition := range snapshot.WorkflowDefinitions {
				if definition.ID == "task-updated" && definition.Version == 1 {
					return true
				}
			}
			return false
		}},
		sqlmock.AnyArg(), sqlmock.AnyArg(), "cv-active", sqlmock.AnyArg(),
	).WillReturnResult(sqlmock.NewResult(1, 1))
	mock.ExpectCommit()

	body := `{"proposal_id":"task-workflow","workflow_definitions":[{"id":"task-updated","version":1,"entry":"finish","trigger":{"kind":"record.created","table":"Task"},"steps":[{"id":"finish","kind":"end","end":{"outcome":"complete"}}]}]}`
	recorder := httptest.NewRecorder()
	ctx, _ := gin.CreateTestContext(recorder)
	ctx.Request = httptest.NewRequest(http.MethodPost, "/api/system/config/drafts", strings.NewReader(body))
	ctx.Request.Header.Set("Content-Type", "application/json")
	injectContext(ctx)
	injectDB(ctx, database, reg)
	handler.HandleConfigurationDraft(ctx)
	if recorder.Code != http.StatusOK {
		t.Fatalf("workflow-only configuration draft returned HTTP %d: %s", recorder.Code, recorder.Body.String())
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatal("unmet SQL expectations:", err)
	}
}

func TestConfigurationDraftEditKeepsActiveBaseLineage(t *testing.T) {
	handler, reg, mock, database := setupTestHandler(t)
	defer database.Close()
	reg.Register(&doctype.DocType{Name: "Task", Fields: []doctype.Field{{Fieldname: "title", Fieldtype: "Data"}}})
	catalog := workflow.NewCatalog()
	if err := catalog.Freeze(); err != nil {
		t.Fatal(err)
	}
	definitions, err := workflow.NewService(&apiWorkflowDefinitionRepository{}, apiWorkflowAuthorizer{}, catalog, apiWorkflowSchemas{}, apiWorkflowWaits{}, time.Now)
	if err != nil {
		t.Fatal(err)
	}
	handler.RuntimeServices = NewSiteRuntimeServices()
	handler.RuntimeServices.Replace("test.local", SiteRuntimeService{WorkflowDefinitions: definitions})
	active := doctype.ToSExpr(&doctype.ConfigSnapshot{
		DocTypes: []*doctype.DocType{{Name: "Task", Fields: []doctype.Field{{Fieldname: "title", Fieldtype: "Data"}}}},
		Roles:    []*doctype.Role{{Name: doctype.AdminRole}}, AccessConfigPresent: true,
	})
	draft := doctype.ToSExpr(&doctype.ConfigSnapshot{
		DocTypes: []*doctype.DocType{{Name: "Task", Fields: []doctype.Field{{Fieldname: "title", Fieldtype: "Data"}}}},
		Roles:    []*doctype.Role{{Name: doctype.AdminRole}, {Name: "Manager"}}, AccessConfigPresent: true,
	})
	mock.ExpectQuery(`SELECT id, config, status, COALESCE\(base_version_id, ''\) FROM _kora_config_version`).WithArgs("test.local").
		WillReturnRows(sqlmock.NewRows([]string{"id", "config", "status", "base_version_id"}).AddRow("draft-2", draft, "Draft", "active-1"))
	mock.ExpectBegin()
	mock.ExpectQuery(`SELECT version, status FROM _kora_config_version WHERE site = \? AND id = \?`).
		WithArgs("test.local", "draft-2").WillReturnRows(sqlmock.NewRows([]string{"version", "status"}).AddRow(2, "Draft"))
	mock.ExpectQuery(`SELECT config, version FROM _kora_config_version WHERE site = \? AND id = \?`).
		WithArgs("test.local", "active-1").WillReturnRows(sqlmock.NewRows([]string{"config", "version"}).AddRow(active, 1))
	mock.ExpectExec(`UPDATE _kora_config_version`).WillReturnResult(sqlmock.NewResult(0, 1))
	mock.ExpectCommit()

	body := `{"proposal_id":"task-workflow-edit","draft_config_version_id":"draft-2","base_config_version_id":"active-1","roles":[{"name":"Manager","workspace_access":true}]}`
	recorder := httptest.NewRecorder()
	ctx, _ := gin.CreateTestContext(recorder)
	ctx.Request = httptest.NewRequest(http.MethodPost, "/api/system/config/drafts", strings.NewReader(body))
	ctx.Request.Header.Set("Content-Type", "application/json")
	injectContext(ctx)
	injectDB(ctx, database, reg)
	handler.HandleConfigurationDraft(ctx)
	if recorder.Code != http.StatusOK {
		t.Fatalf("draft update returned HTTP %d: %s", recorder.Code, recorder.Body.String())
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatal("unmet SQL expectations:", err)
	}
}

func TestConfigurationDraftAcceptsExplicitDoctypeUpdateAndViewWithoutLiveMutation(t *testing.T) {
	handler, reg, mock, database := setupTestHandler(t)
	defer database.Close()
	existing := reg.Get("TestDoc")
	existing.Module = "Tests"
	existing.ModuleOwnerID = "system.records"
	existing.ModuleOwnershipMode = "private"
	active := doctype.ToSExpr(&doctype.ConfigSnapshot{DocTypes: []*doctype.DocType{existing}, Views: []*doctype.View{{Name: "TestDoc form", Route: "/test-doc"}}, Roles: []*doctype.Role{{Name: doctype.AdminRole}}, AccessConfigPresent: true})
	mock.ExpectQuery(`SELECT id, config, status, COALESCE\(base_version_id, ''\) FROM _kora_config_version`).WithArgs("test.local").
		WillReturnRows(sqlmock.NewRows([]string{"id", "config", "status", "base_version_id"}).AddRow("active-1", active, "Active", ""))
	mock.ExpectBegin()
	mock.ExpectQuery(`SELECT COALESCE\(MAX\(version\), 0\) FROM _kora_config_version WHERE site = \?`).WithArgs("test.local").
		WillReturnRows(sqlmock.NewRows([]string{"version"}).AddRow(1))
	mock.ExpectQuery(`SELECT config, version FROM _kora_config_version WHERE site = \? AND id = \?`).WithArgs("test.local", "active-1").
		WillReturnRows(sqlmock.NewRows([]string{"config", "version"}).AddRow(active, 1))
	mock.ExpectExec(`INSERT INTO _kora_config_version`).WithArgs(
		sqlmock.AnyArg(), "test.local", 2, "admin", "Workspace setup draft", sqlmock.AnyArg(), "Draft", false,
		configSnapshotArgument{check: func(snapshot *doctype.ConfigSnapshot) bool {
			if len(snapshot.DocTypes) != 1 || len(snapshot.DocTypes[0].Fields) != 2 || snapshot.DocTypes[0].ModuleOwnerID != "system.records" || len(snapshot.Views) != 1 || snapshot.Views[0].Name != "TestDoc form" || snapshot.Views[0].Route != "/test-doc" {
				return false
			}
			fields := map[string]bool{}
			for _, field := range snapshot.DocTypes[0].Fields {
				fields[field.Fieldname] = true
			}
			return fields["title"] && fields["description"]
		}},
		sqlmock.AnyArg(), sqlmock.AnyArg(), "active-1", sqlmock.AnyArg(),
	).WillReturnResult(sqlmock.NewResult(1, 1))
	mock.ExpectCommit()

	body := `{"proposal_id":"doctype-edit","updated_doctypes":[{"name":"TestDoc","module":"Tests","module_owner_id":"attacker.module","fields":[{"fieldname":"title","fieldtype":"Data","label":"Title"},{"fieldname":"description","fieldtype":"Data","label":"Description"}]}],"views":[{"name":"TestDoc form","route":"/test-doc","type":"form","layout":"single","label":"TestDoc","module":"tenant.test","source_doctype":"TestDoc","resources":[],"components":[]}]}`
	recorder := httptest.NewRecorder()
	ctx, _ := gin.CreateTestContext(recorder)
	ctx.Request = httptest.NewRequest(http.MethodPost, "/api/system/config/drafts", strings.NewReader(body))
	ctx.Request.Header.Set("Content-Type", "application/json")
	injectContext(ctx)
	injectDB(ctx, database, reg)
	handler.HandleConfigurationDraft(ctx)
	if recorder.Code != http.StatusOK {
		t.Fatalf("explicit DocType update draft returned HTTP %d: %s", recorder.Code, recorder.Body.String())
	}
	if len(reg.Get("TestDoc").Fields) != 1 || reg.Get("TestDoc").ModuleOwnerID != "system.records" {
		t.Fatal("creating a draft mutated the live DocType registry")
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatal("unmet SQL expectations:", err)
	}
}

func TestConfigurationDraftKeepsCreateAndUpdateInputsDistinct(t *testing.T) {
	t.Run("changed create definition remains rejected", func(t *testing.T) {
		handler, reg, mock, database := setupTestHandler(t)
		defer database.Close()
		body := `{"proposal_id":"not-an-update","doctypes":[{"name":"TestDoc","module":"Tests","fields":[{"fieldname":"title","fieldtype":"Data","label":"Title"},{"fieldname":"extra","fieldtype":"Data","label":"Extra"}]}]}`
		recorder := httptest.NewRecorder()
		ctx, _ := gin.CreateTestContext(recorder)
		ctx.Request = httptest.NewRequest(http.MethodPost, "/api/system/config/drafts", strings.NewReader(body))
		ctx.Request.Header.Set("Content-Type", "application/json")
		injectContext(ctx)
		injectDB(ctx, database, reg)
		handler.HandleConfigurationDraft(ctx)
		if recorder.Code != http.StatusConflict || !strings.Contains(recorder.Body.String(), "already_exists") {
			t.Fatalf("changed DocType in doctypes was not rejected: HTTP %d %s", recorder.Code, recorder.Body.String())
		}
		if err := mock.ExpectationsWereMet(); err != nil {
			t.Fatal(err)
		}
	})
	t.Run("update must target an existing definition", func(t *testing.T) {
		handler, reg, mock, database := setupTestHandler(t)
		defer database.Close()
		body := `{"proposal_id":"missing-update-target","updated_doctypes":[{"name":"Missing","module":"Tests","fields":[{"fieldname":"title","fieldtype":"Data"}]}]}`
		recorder := httptest.NewRecorder()
		ctx, _ := gin.CreateTestContext(recorder)
		ctx.Request = httptest.NewRequest(http.MethodPost, "/api/system/config/drafts", strings.NewReader(body))
		ctx.Request.Header.Set("Content-Type", "application/json")
		injectContext(ctx)
		injectDB(ctx, database, reg)
		handler.HandleConfigurationDraft(ctx)
		if recorder.Code != http.StatusConflict || !strings.Contains(recorder.Body.String(), "update_target_missing") {
			t.Fatalf("missing update target was not rejected: HTTP %d %s", recorder.Code, recorder.Body.String())
		}
		if err := mock.ExpectationsWereMet(); err != nil {
			t.Fatal(err)
		}
	})
}

func TestConfigurationDraftRejectsStaleBaseAndDraftIDsForExplicitUpdates(t *testing.T) {
	for _, tc := range []struct {
		name, baseID, draftID, status, returnedBase, want string
	}{
		{name: "stale base", baseID: "old-active", status: "Active", returnedBase: "", want: "stale configuration"},
		{name: "stale draft", baseID: "active-1", draftID: "old-draft", status: "Draft", returnedBase: "active-1", want: "draft version changed"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			handler, reg, mock, database := setupTestHandler(t)
			defer database.Close()
			active := doctype.ToSExpr(&doctype.ConfigSnapshot{DocTypes: []*doctype.DocType{reg.Get("TestDoc")}, Roles: []*doctype.Role{{Name: doctype.AdminRole}}, AccessConfigPresent: true})
			mock.ExpectQuery(`SELECT id, config, status, COALESCE\(base_version_id, ''\) FROM _kora_config_version`).WithArgs("test.local").
				WillReturnRows(sqlmock.NewRows([]string{"id", "config", "status", "base_version_id"}).AddRow("current-head", active, tc.status, tc.returnedBase))
			body := `{"proposal_id":"stale-update","base_config_version_id":"` + tc.baseID + `","draft_config_version_id":"` + tc.draftID + `","updated_doctypes":[{"name":"TestDoc","module":"Tests","fields":[{"fieldname":"title","fieldtype":"Data","label":"Title"}]}]}`
			recorder := httptest.NewRecorder()
			ctx, _ := gin.CreateTestContext(recorder)
			ctx.Request = httptest.NewRequest(http.MethodPost, "/api/system/config/drafts", strings.NewReader(body))
			ctx.Request.Header.Set("Content-Type", "application/json")
			injectContext(ctx)
			injectDB(ctx, database, reg)
			handler.HandleConfigurationDraft(ctx)
			if recorder.Code != http.StatusConflict || !strings.Contains(recorder.Body.String(), tc.want) {
				t.Fatalf("stale explicit update was not rejected: HTTP %d %s", recorder.Code, recorder.Body.String())
			}
			if err := mock.ExpectationsWereMet(); err != nil {
				t.Fatal(err)
			}
		})
	}
}

func TestConfigurationDraftDoesNotFallbackToLiveSnapshotOnStoreFailure(t *testing.T) {
	handler, reg, mock, database := setupTestHandler(t)
	defer database.Close()
	mock.ExpectQuery(`SELECT id, config, status, COALESCE\(base_version_id, ''\) FROM _kora_config_version`).
		WithArgs("test.local").WillReturnError(errors.New("config version store unavailable"))

	recorder := httptest.NewRecorder()
	ctx, _ := gin.CreateTestContext(recorder)
	ctx.Request = httptest.NewRequest(http.MethodPost, "/api/system/config/drafts", strings.NewReader(`{"proposal_id":"draft-on-error","doctypes":[{"name":"Task","module":"Test","fields":[{"fieldname":"title","fieldtype":"Data"}]}]}`))
	ctx.Request.Header.Set("Content-Type", "application/json")
	injectContext(ctx)
	injectDB(ctx, database, reg)
	handler.HandleConfigurationDraft(ctx)
	if recorder.Code != http.StatusInternalServerError {
		t.Fatalf("draft store failure returned HTTP %d, want 500: %s", recorder.Code, recorder.Body.String())
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatal("unmet SQL expectations:", err)
	}
}

func TestClassifyCandidateDocTypeReusesIdenticalLiveDefinition(t *testing.T) {
	reg := doctype.NewRegistry()
	existing := &doctype.DocType{Name: "Table", Module: "Restaurant", Fields: []doctype.Field{{Fieldname: "seats", Fieldtype: "Int"}}}
	reg.Register(existing)

	action, safe, conflict := classifyCandidateDocType(reg, &doctype.DocType{Name: "Table", Module: "Restaurant", Fields: []doctype.Field{{Fieldname: "seats", Fieldtype: "Int"}}})
	if action != "reuse" || !safe || conflict != nil {
		t.Fatalf("classification = action %q safe %v conflict %#v, want reuse/true/nil", action, safe, conflict)
	}
}

func TestClassifyCandidateDocTypeBlocksChangedLiveDefinition(t *testing.T) {
	reg := doctype.NewRegistry()
	reg.Register(&doctype.DocType{Name: "Table", Module: "Restaurant", Fields: []doctype.Field{{Fieldname: "seats", Fieldtype: "Int"}}})

	action, safe, conflict := classifyCandidateDocType(reg, &doctype.DocType{Name: "Table", Module: "Restaurant", Fields: []doctype.Field{{Fieldname: "status", Fieldtype: "Select", Options: "Available\nSeated"}}})
	if action != "update" || conflict == nil {
		t.Fatalf("classification = action %q safe %v conflict %#v, want update with conflict", action, safe, conflict)
	}
}

func TestValidateScriptCandidatesRequiresSafeAPIContract(t *testing.T) {
	valid := &ScriptCandidate{Name: "send_invoice", ScriptType: "api_method", MethodPath: "/send-invoice", Source: "return { success: true };"}
	if err := validateScriptCandidates(&Handler{}, []*ScriptCandidate{valid}); err != nil {
		t.Fatalf("valid script rejected: %v", err)
	}
	cases := []*ScriptCandidate{
		{Name: "missing-source", ScriptType: "api_method", MethodPath: "/send"},
		{Name: "missing-path", ScriptType: "api_method", Source: "return {};"},
		{Name: "unsafe", ScriptType: "api_method", MethodPath: "/unsafe", Source: "const api_key = 'hidden';"},
	}
	for _, candidate := range cases {
		if err := validateScriptCandidates(&Handler{}, []*ScriptCandidate{candidate}); err == nil {
			t.Errorf("expected script %q to be rejected", candidate.Name)
		}
	}
}
