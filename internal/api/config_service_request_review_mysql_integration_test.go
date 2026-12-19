//go:build integration

package api

import (
	"context"
	"database/sql"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/asenawritescode/kora/contract"
	"github.com/asenawritescode/kora/internal/configstore"
	"github.com/asenawritescode/kora/internal/db"
	"github.com/asenawritescode/kora/internal/doctype"
	"github.com/asenawritescode/kora/internal/policy"
	"github.com/asenawritescode/kora/internal/site"
	"github.com/asenawritescode/kora/internal/workflow"
	"github.com/gin-gonic/gin"
	"github.com/go-sql-driver/mysql"
)

func TestMySQLServiceRequestConfigurationCanBeReviewedAndActivatedThroughEngineAPI(t *testing.T) {
	rawDSN := strings.TrimSpace(os.Getenv("KORA_CONFIG_DISPOSABLE_MYSQL_DSN"))
	if rawDSN == "" {
		t.Skip("set KORA_CONFIG_DISPOSABLE_MYSQL_DSN to a disposable loopback MySQL service")
	}
	if !strings.Contains(rawDSN, "tcp(127.0.0.1:") && !strings.Contains(rawDSN, "tcp(localhost:") {
		t.Fatalf("refusing non-loopback MySQL DSN for destructive integration test")
	}
	rootConfig, err := mysql.ParseDSN(rawDSN)
	if err != nil {
		t.Fatal("parse disposable MySQL DSN:", err)
	}
	rootConfig.DBName = ""
	root, err := sql.Open("mysql", rootConfig.FormatDSN())
	if err != nil {
		t.Fatal("open disposable MySQL server:", err)
	}
	if err := root.Ping(); err != nil {
		root.Close()
		t.Fatal("ping disposable MySQL server:", err)
	}
	databaseName := "kora_service_request_review_" + strings.ToLower(strings.ReplaceAll(contract.NewID(), "-", "")[:16])
	if _, err := root.Exec("CREATE DATABASE `" + databaseName + "` CHARACTER SET utf8mb4 COLLATE utf8mb4_unicode_ci"); err != nil {
		root.Close()
		t.Fatal("create isolated tenant database:", err)
	}
	t.Cleanup(func() {
		_, _ = root.Exec("DROP DATABASE IF EXISTS `" + databaseName + "`")
		_ = root.Close()
	})
	tenantConfig := *rootConfig
	tenantConfig.DBName = databaseName
	database, err := sql.Open("mysql", tenantConfig.FormatDSN())
	if err != nil {
		t.Fatal("open isolated tenant database:", err)
	}
	defer database.Close()
	database.SetMaxOpenConns(2)
	dialect := db.MySQL()
	if err := site.BootstrapSystemTables(database, dialect); err != nil {
		t.Fatal("bootstrap tenant configuration tables:", err)
	}

	packRoot := filepath.Join("..", "..", "config", "servicerequest")
	var files []site.PackFile
	if err := filepath.WalkDir(packRoot, func(path string, entry os.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		if entry.IsDir() {
			return nil
		}
		content, err := os.ReadFile(path)
		if err != nil {
			return err
		}
		relative, err := filepath.Rel(packRoot, path)
		if err != nil {
			return err
		}
		relative = filepath.ToSlash(relative)
		contentType, ok := contract.PackageFileType(relative)
		if !ok {
			return nil
		}
		files = append(files, site.PackFile{Path: relative, ContentType: contentType, Content: string(content)})
		return nil
	}); err != nil {
		t.Fatal("read Service Request config pack:", err)
	}
	snapshot, _, err := site.ParseConfigPack("servicerequest", files)
	if err != nil {
		t.Fatal("parse Service Request config pack:", err)
	}
	permissions := make([]*DraftPermission, 0, len(snapshot.Permissions))
	for _, permission := range snapshot.Permissions {
		permissions = append(permissions, &DraftPermission{Permission: *permission})
	}
	proposal := DraftConfigurationRequest{
		ProposalID: "service-request-onboarding",
		DocTypes:   snapshot.DocTypes, Roles: snapshot.Roles, Permissions: permissions,
		Views: snapshot.Views, WorkflowDefinitions: snapshot.WorkflowDefinitions,
	}
	body, err := json.Marshal(proposal)
	if err != nil {
		t.Fatal("encode Service Request configuration proposal:", err)
	}

	catalog := workflow.NewCatalog()
	for _, registration := range []workflow.ActionRegistration{
		{Key: workflow.ActionKey{Name: "record.update_status", Version: 1}, Class: workflow.ActionExternal,
			InputSchema: contract.SchemaRef{ID: "kora.record.update_status", Version: 1}, OutputSchema: contract.SchemaRef{ID: "kora.record.update_status.result", Version: 1},
			RequiredGrant: policy.Grant{Resource: "workflow.status", Operation: "submit"}, External: configReviewAction{}},
		{Key: workflow.ActionKey{Name: "notification.send", Version: 1}, Class: workflow.ActionExternal,
			InputSchema: contract.SchemaRef{ID: "kora.notification.send", Version: 1}, OutputSchema: contract.SchemaRef{ID: "kora.notification.send.result", Version: 1},
			RequiredGrant: policy.Grant{Resource: "workflow.notification", Operation: "submit"}, External: configReviewAction{}},
	} {
		if err := catalog.Register(registration); err != nil {
			t.Fatal("register config-review workflow action:", err)
		}
	}
	if err := catalog.Freeze(); err != nil {
		t.Fatal("freeze config-review workflow catalog:", err)
	}
	workflowRepository := &apiWorkflowDefinitionRepository{}
	definitions, err := workflow.NewService(workflowRepository, apiWorkflowAuthorizer{}, catalog, apiWorkflowSchemas{}, apiWorkflowWaits{}, time.Now)
	if err != nil {
		t.Fatal("construct config-review workflow validator:", err)
	}
	services := NewSiteRuntimeServices()
	services.Replace(databaseName, SiteRuntimeService{
		WorkflowDefinitions: definitions,
		WorkflowApprovalPoliciesByTable: map[string][]string{
			"Service Request": {"service-request-urgent-approval-v1"},
		},
	})
	registry := doctype.NewRegistry()
	handler := NewHandler(registry, nil)
	handler.RuntimeServices = services
	tenantID := contract.TenantID("tenant-" + databaseName)
	execution, err := policy.NewVerifiedExecution(tenantID, contract.ActorContext{
		PrincipalID: "reviewer", SubjectUserID: "reviewer", PrincipalType: contract.PrincipalHuman,
		Site: databaseName, Roles: []string{doctype.AdminRole}, AuthenticatedAt: time.Now().UTC(),
	})
	if err != nil {
		t.Fatal("construct verified configuration reviewer identity:", err)
	}
	invoke := func(method, path string, payload []byte, handle func(*gin.Context)) *httptest.ResponseRecorder {
		t.Helper()
		recorder := httptest.NewRecorder()
		ctx, _ := gin.CreateTestContext(recorder)
		ctx.Request = httptest.NewRequest(method, path, strings.NewReader(string(payload)))
		ctx.Request.Header.Set("Content-Type", "application/json")
		ctx.Set("site_name", databaseName)
		ctx.Set("site_id", string(tenantID))
		ctx.Set("site_db", database)
		ctx.Set("site_registry", registry)
		ctx.Set("site_db_type", "mysql")
		ctx.Set("policy_execution", execution)
		ctx.Set("user", "reviewer")
		ctx.Set("user_roles", []string{doctype.AdminRole})
		if marker := strings.Index(path, "/versions/"); marker >= 0 {
			remainder := strings.TrimPrefix(path[marker+len("/versions/"):], "/")
			versionID := strings.SplitN(remainder, "/", 2)[0]
			ctx.Params = gin.Params{{Key: "id", Value: versionID}}
		}
		handle(ctx)
		return recorder
	}
	gin.SetMode(gin.TestMode)
	validated := invoke(http.MethodPost, "/api/system/config/validate", body, handler.HandleConfigurationValidate)
	if validated.Code != http.StatusOK {
		t.Fatalf("validate Service Request configuration: HTTP %d: %s", validated.Code, validated.Body.String())
	}
	var check struct {
		Data ConfigurationCheckResult `json:"data"`
	}
	if err := json.Unmarshal(validated.Body.Bytes(), &check); err != nil || !check.Data.Valid {
		t.Fatalf("Service Request configuration validation=%+v decode_error=%v", check.Data, err)
	}
	dryRun := invoke(http.MethodPost, "/api/system/config/dry-run", body, handler.HandleConfigurationDryRun)
	if dryRun.Code != http.StatusOK {
		t.Fatalf("dry-run Service Request configuration: HTTP %d: %s", dryRun.Code, dryRun.Body.String())
	}
	var versionCount int
	if err := database.QueryRow(`SELECT COUNT(*) FROM _kora_config_version WHERE site = ?`, databaseName).Scan(&versionCount); err != nil {
		t.Fatal("check that validation and dry-run did not create versions:", err)
	}
	if versionCount != 0 {
		t.Fatalf("validation and dry-run created %d config versions, want none", versionCount)
	}
	drafted := invoke(http.MethodPost, "/api/system/config/drafts", body, handler.HandleConfigurationDraft)
	if drafted.Code != http.StatusOK {
		t.Fatalf("create Service Request config draft: HTTP %d: %s", drafted.Code, drafted.Body.String())
	}
	var draftResponse struct {
		Data contract.ConfigurationDraftResultV2 `json:"data"`
	}
	if err := json.Unmarshal(drafted.Body.Bytes(), &draftResponse); err != nil || draftResponse.Data.DraftConfigVersionID == "" {
		t.Fatalf("decode Service Request config draft=%+v error=%v", draftResponse, err)
	}
	var liveTableCount int
	if err := database.QueryRow(`SELECT COUNT(*) FROM information_schema.tables WHERE table_schema = DATABASE() AND table_name IN ('tabService Request', 'tabRequest Item')`).Scan(&liveTableCount); err != nil {
		t.Fatal("check draft did not alter live tenant schema:", err)
	}
	if liveTableCount != 0 {
		t.Fatalf("draft created %d live DocType tables before activation", liveTableCount)
	}

	preview := invoke(http.MethodGet, "/api/system/config/versions/"+draftResponse.Data.DraftConfigVersionID+"/preview", nil, handler.HandleConfigVersionPreview)
	if preview.Code != http.StatusOK {
		t.Fatalf("preview Service Request config draft: HTTP %d: %s", preview.Code, preview.Body.String())
	}
	activation := invoke(http.MethodPost, "/api/system/config/versions/"+draftResponse.Data.DraftConfigVersionID+"/activate", nil, handler.HandleConfigVersionActivate)
	if activation.Code != http.StatusOK {
		t.Fatalf("activate reviewed Service Request config: HTTP %d: %s", activation.Code, activation.Body.String())
	}
	active, activeVersion, err := configstore.NewStore(database, dialect).LoadActiveSnapshot(databaseName)
	if err != nil {
		t.Fatal("load published Service Request config snapshot:", err)
	}
	roleNames := make(map[string]bool, len(active.Roles))
	for _, role := range active.Roles {
		if role != nil {
			roleNames[role.Name] = true
		}
	}
	if len(active.DocTypes) != 2 || len(active.Roles) != 4 || len(active.Views) != 2 || len(active.WorkflowDefinitions) != 2 || activeVersion == "" ||
		!roleNames["Requester"] || !roleNames["Service Agent"] || !roleNames["Service Manager"] || !roleNames[doctype.AdminRole] {
		t.Fatalf("published Service Request snapshot version=%q has doctypes=%d roles=%d views=%d workflows=%d", activeVersion, len(active.DocTypes), len(active.Roles), len(active.Views), len(active.WorkflowDefinitions))
	}
	var requesterPermission *doctype.Permission
	for _, permission := range active.Permissions {
		if permission != nil && permission.Doctype == "Service Request" && permission.Role == "Requester" {
			requesterPermission = permission
			break
		}
	}
	if requesterPermission == nil || !requesterPermission.Read || !requesterPermission.IfOwner {
		t.Fatalf("published Service Request snapshot lost creator-scoped requester access: %+v", requesterPermission)
	}
	pageSource := doctype.DocType{
		Name: "Service Request Note", Module: "Service Desk",
		Fields: []doctype.Field{{Fieldname: "title", Fieldtype: "Data", Label: "Title", Reqd: true}},
	}
	page := doctype.PageManifest{
		APIVersion: "ui.kora.dev/v1",
		Kind:       "Page",
		Metadata: doctype.PageManifestMetadata{
			Name: "Service Request Help", Version: "1", Package: "service-desk", Status: "draft",
		},
		Spec: doctype.PageManifestSpec{
			Route: "/service-requests/help", Runtime: ">=2.0.0 <3.0.0", Offline: "read_only",
			Resources: []doctype.PageResource{{ID: "primary", Query: "document.list", Params: map[string]any{"doctype": pageSource.Name}}},
			Layout:    doctype.PageManifestLayout{Type: "table", Columns: 12, Children: []doctype.PageComponent{}},
		},
	}
	pageDraftBody, err := json.Marshal(DraftConfigurationRequest{
		ProposalID: "service-request-page", DocTypes: []*doctype.DocType{&pageSource},
		Views: []*doctype.View{page.ToView()},
	})
	if err != nil {
		t.Fatal("encode complete Service Request page draft:", err)
	}
	pageDraft := invoke(http.MethodPost, "/api/system/config/drafts", pageDraftBody, handler.HandleConfigurationDraft)
	if pageDraft.Code != http.StatusOK {
		t.Fatalf("save Service Request DocType and page as one config draft: HTTP %d: %s", pageDraft.Code, pageDraft.Body.String())
	}
	var pageDraftResponse struct {
		Data struct {
			DraftConfigVersionID string `json:"draft_config_version_id"`
			VersionNum           int    `json:"version_num"`
			Status               string `json:"status"`
		} `json:"data"`
	}
	if err := json.Unmarshal(pageDraft.Body.Bytes(), &pageDraftResponse); err != nil || pageDraftResponse.Data.DraftConfigVersionID == "" || pageDraftResponse.Data.Status != "Draft" {
		t.Fatalf("decode Service Request page config draft=%+v err=%v", pageDraftResponse.Data, err)
	}
	var livePageCount int
	if err := database.QueryRow(`SELECT COUNT(*) FROM _kora_view WHERE site = ? AND name = ?`, databaseName, page.Metadata.Name).Scan(&livePageCount); err != nil {
		t.Fatal("check pending page has not changed runtime views:", err)
	}
	if livePageCount != 0 {
		t.Fatalf("pending page draft changed %d runtime view rows before activation", livePageCount)
	}
	var pendingConfigDrafts int
	if err := database.QueryRow(`SELECT COUNT(*) FROM _kora_config_version WHERE site = ? AND status = 'Draft'`, databaseName).Scan(&pendingConfigDrafts); err != nil || pendingConfigDrafts != 1 {
		t.Fatalf("complete DocType and page proposal produced %d pending drafts, want one; err=%v", pendingConfigDrafts, err)
	}
	var pendingPageSourceTables int
	if err := database.QueryRow(`SELECT COUNT(*) FROM information_schema.tables WHERE table_schema = DATABASE() AND table_name = ?`, "tabService Request Note").Scan(&pendingPageSourceTables); err != nil || pendingPageSourceTables != 0 {
		t.Fatalf("draft page source changed %d live schema tables before activation; err=%v", pendingPageSourceTables, err)
	}
	pageActivation := invoke(http.MethodPost, "/api/system/config/versions/"+pageDraftResponse.Data.DraftConfigVersionID+"/activate", nil, handler.HandleConfigVersionActivate)
	if pageActivation.Code != http.StatusOK {
		t.Fatalf("activate reviewed Service Request page: HTTP %d: %s", pageActivation.Code, pageActivation.Body.String())
	}
	if err := database.QueryRow(`SELECT COUNT(*) FROM _kora_view WHERE site = ? AND name = ?`, databaseName, page.Metadata.Name).Scan(&livePageCount); err != nil || livePageCount != 1 {
		t.Fatalf("activated Service Request page rows=%d err=%v; want one", livePageCount, err)
	}
	active, _, err = configstore.NewStore(database, dialect).LoadActiveSnapshot(databaseName)
	if err != nil {
		t.Fatal("load config snapshot after page activation:", err)
	}
	manifestActivated := false
	for _, view := range active.Views {
		if view != nil && view.Name == page.Metadata.Name && view.PageManifest != nil {
			manifestActivated = true
			break
		}
	}
	if len(active.DocTypes) != 3 || len(active.Views) != 3 || !manifestActivated {
		viewsJSON, _ := json.Marshal(active.Views)
		t.Fatalf("page activation did not preserve the staged page source DocType and manifest in the versioned snapshot: doctypes=%d views=%s", len(active.DocTypes), viewsJSON)
	}
	if workflowRepository.importTenant != tenantID || workflowRepository.importActor != "reviewer" || len(workflowRepository.imports) != 2 || len(workflowRepository.imports[0]) != 2 || len(workflowRepository.imports[1]) != 2 {
		t.Fatalf("activated workflow definitions were not published under verified tenant/actor: tenant=%q actor=%q imports=%d", workflowRepository.importTenant, workflowRepository.importActor, len(workflowRepository.imports))
	}
	for _, tableName := range []string{"tabService Request", "tabRequest Item", "tabService Request Note", "tabService Request__items"} {
		var exists int
		if err := database.QueryRow(`SELECT COUNT(*) FROM information_schema.tables WHERE table_schema = DATABASE() AND table_name = ?`, tableName).Scan(&exists); err != nil {
			t.Fatal("verify activated Service Request table:", err)
		}
		if exists != 1 {
			t.Fatalf("activated config is missing live table %q", tableName)
		}
	}
}

type configReviewAction struct{}

func (configReviewAction) Execute(context.Context, workflow.ActionContext, workflow.ActionInput) (workflow.ActionResult, error) {
	return workflow.ActionResult{}, nil
}
