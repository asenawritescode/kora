package api

import (
	"context"
	"crypto/tls"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/asenawritescode/kora/contract"
	"github.com/asenawritescode/kora/internal/doctype"
	"github.com/asenawritescode/kora/internal/kernel"
	"github.com/asenawritescode/kora/internal/netguard"
	"github.com/asenawritescode/kora/internal/orm"
	"github.com/asenawritescode/kora/internal/policy"
	"github.com/asenawritescode/kora/internal/script"
	"github.com/asenawritescode/kora/internal/secret"
)

// scriptProvider bridges the JS runtime to Kigae's canonical query and command APIs.
type scriptProvider struct {
	tx          *orm.TxManager
	registry    *doctype.Registry
	site        string
	secretStore *secret.Store

	// HTTP allowlist controls which domains scripts can call.
	HTTPAllowlist []string

	httpClient       *http.Client
	activeHooks      []string
	mutationExecutor script.MutationExecutor
	// ctx is the script execution's context (see WithContext); nil until bound.
	ctx             context.Context
	externalJournal script.ExternalEffectJournal
}

// maxScriptRedirects bounds how many redirect hops a script HTTP request may
// follow; each hop is re-validated against the allowlist.
const maxScriptRedirects = 5

// NewScriptProvider creates a provider with a scoped HTTP client.
func NewScriptProvider(tx *orm.TxManager, registry *doctype.Registry, site string, secretStore *secret.Store, httpAllowlist []string) script.KoraProvider {
	transport := &http.Transport{
		// PublicDialer refuses to connect to any private, loopback or
		// link-local IP at connect time, which closes DNS-rebinding and the
		// userinfo trick regardless of the hostname string check.
		DialContext: netguard.PublicDialer(10*time.Second, 30*time.Second).DialContext,
		TLSClientConfig: &tls.Config{
			MinVersion: tls.VersionTLS12,
		},
		MaxIdleConns:    10,
		IdleConnTimeout: 60 * time.Second,
	}
	p := &scriptProvider{
		tx:            tx,
		registry:      registry,
		site:          site,
		secretStore:   secretStore,
		HTTPAllowlist: httpAllowlist,
	}
	p.httpClient = &http.Client{
		Transport: transport,
		Timeout:   10 * time.Second,
		// Re-validate every redirect hop against the allowlist. The dialer
		// already blocks private IPs, but the allowlist must still hold on
		// each hop so a public allowlisted host cannot bounce the request to
		// an unlisted destination.
		CheckRedirect: func(req *http.Request, via []*http.Request) error {
			if len(via) >= maxScriptRedirects {
				return fmt.Errorf("http: stopped after %d redirects", maxScriptRedirects)
			}
			return p.checkHTTPAllowlist(req.URL.String())
		},
	}
	return p
}

// ScriptProviderFactory creates a provider bound to the TxManager supplied by
// each kernel operation. The provider's HTTP client and transport are shared
// safely across scoped copies for the owning tenant/request lifetime.
func ScriptProviderFactory(registry *doctype.Registry, site string, secretStore *secret.Store, httpAllowlist []string) func(*orm.TxManager) script.KoraProvider {
	base := NewScriptProvider(nil, registry, site, secretStore, httpAllowlist).(*scriptProvider)
	return func(tx *orm.TxManager) script.KoraProvider {
		return base.WithTxManager(tx)
	}
}

// GetDoc fetches a single document by doctype and name.
func (p *scriptProvider) GetDoc(doctypeName, name string) (map[string]any, error) {
	dt := p.registry.Get(doctypeName)
	if dt == nil {
		return nil, fmt.Errorf("doctype %q not found", doctypeName)
	}
	scope, err := p.authorizeRead(dt)
	if err != nil {
		return nil, err
	}
	doc, err := p.tx.GetDocWithScope(dt, name, scope)
	if errors.Is(err, orm.ErrNotFound) {
		// Typed so a script can tell "no such visible record" from an infrastructure failure.
		return nil, contract.NewError(contract.CodeNotFound, err.Error())
	}
	if err != nil {
		return nil, err
	}
	if doc == nil {
		return nil, nil
	}
	return projectScriptReadDocument(dt, p.registry, doc.ToMap()), nil
}

// SiteCurrency returns the tenant shop currency, for kora.siteCurrency().
func (p *scriptProvider) SiteCurrency() (string, error) {
	return p.tx.SiteCurrency()
}

// HasDocType reports whether the record type is installed in the tenant registry.
// It needs no permission: it reveals only that the type name exists.
func (p *scriptProvider) HasDocType(name string) bool {
	return p.registry.Get(name) != nil
}

// GetList fetches documents with optional filters, ordering, and pagination.
func (p *scriptProvider) GetList(doctypeName string, filters map[string]any, orderBy string, limit, offset int) ([]map[string]any, error) {
	dt := p.registry.Get(doctypeName)
	if dt == nil {
		return nil, fmt.Errorf("doctype %q not found", doctypeName)
	}
	if limit <= 0 {
		limit = 50
	}
	if limit > 500 {
		limit = 500 // cap to prevent memory exhaustion
	}
	// Convert map filters to JSON filter string (Kigae ORM format).
	filterStr, err := mapToFilterString(filters)
	if err != nil {
		return nil, err
	}
	if dt.IsChildTable {
		return p.getChildList(dt, orm.ChildListQuery{Filters: filterStr, OrderBy: orderBy, Limit: limit, Offset: offset})
	}
	scope, err := p.authorizeRead(dt)
	if err != nil {
		return nil, err
	}

	docs, _, err := p.tx.GetListWithScope(dt, filterStr, orderBy, limit, offset, scope, nil, "")
	if err != nil {
		return nil, err
	}

	result := make([]map[string]any, len(docs))
	for i, doc := range docs {
		result[i] = projectScriptReadDocument(dt, p.registry, doc.ToMap())
	}
	return result, nil
}

// getChildList reads the rows of a child record type from every parent the reader may read.
// A child row is visible exactly when its parent record is; parents the reader cannot read
// are left out, and when none is readable the last refusal is returned.
func (p *scriptProvider) getChildList(child *doctype.DocType, q orm.ChildListQuery) ([]map[string]any, error) {
	parents, err := childListParents(p.registry, child, p.authorizeRead)
	if err != nil {
		return nil, err
	}
	q.Parents = parents
	docs, _, err := p.tx.GetChildList(child, q)
	if err != nil {
		return nil, err
	}
	result := make([]map[string]any, len(docs))
	for i, doc := range docs {
		raw := doc.ToMap()
		row := projectScriptReadDocument(child, p.registry, raw)
		for _, key := range childLinkKeys {
			row[key] = raw[key]
		}
		result[i] = row
	}
	return result, nil
}

func projectScriptReadDocument(dt *doctype.DocType, registry *doctype.Registry, raw map[string]any) map[string]any {
	projected := make(map[string]any, len(raw))
	for _, key := range []string{"name", "owner", "creation", "modified", "modified_by", "doc_status", "revision"} {
		if value, ok := raw[key]; ok {
			projected[key] = value
		}
	}
	if dt == nil {
		return projected
	}
	for _, field := range dt.DataFields() {
		if field.Hidden || field.Fieldtype == "Password" {
			continue
		}
		value, exists := raw[field.Fieldname]
		if !exists {
			continue
		}
		if field.Fieldtype == "Table" {
			if registry == nil {
				continue
			}
			child := registry.Get(field.Options)
			if child == nil {
				continue
			}
			var rows []any
			switch typed := value.(type) {
			case []any:
				rows = typed
			case []map[string]any:
				rows = make([]any, len(typed))
				for index := range typed {
					rows[index] = typed[index]
				}
			default:
				continue
			}
			visibleRows := make([]any, 0, len(rows))
			for _, row := range rows {
				if rowMap, ok := row.(map[string]any); ok {
					visibleRows = append(visibleRows, projectScriptReadDocument(child, registry, rowMap))
				}
			}
			projected[field.Fieldname] = visibleRows
			continue
		}
		projected[field.Fieldname] = value
	}
	return projected
}

// mapToFilterString converts a map of field→value pairs to JSON filter format.
// Example: {customer: "CUST-0001", status: "Open"} → [["customer","=","CUST-0001"],["status","=","Open"]]
func mapToFilterString(filters map[string]any) (string, error) {
	if len(filters) == 0 {
		return "", nil
	}
	conditions := make([][]any, 0, len(filters))
	for k, v := range filters {
		// Support operators via special map keys: {"status": ["!=", "Completed"]}
		op := "="
		val := v
		if arr, ok := v.([]any); ok && len(arr) == 2 {
			if opStr, ok2 := arr[0].(string); ok2 {
				op = opStr
			}
			val = arr[1]
		}
		conditions = append(conditions, []any{k, op, val})
	}
	encoded, err := json.Marshal(conditions)
	if err != nil {
		return "", fmt.Errorf("encode script filters: %w", err)
	}
	return string(encoded), nil
}

// authorizeRead decides which rows a script read may see. Inside a document-event
// (lifecycle) script the read belongs to the save the person is allowed to make, so
// their role permissions and owner row scope do not filter it: a Clerk's Sale save
// may read Accounts the Clerk cannot list. Module-owned types stay refused, entity-
// owned business scope keeps its decision, and API-method and scheduled scripts (no
// active hook) keep the person's permissions and row scope.
func (p *scriptProvider) authorizeRead(dt *doctype.DocType) (policy.RowScope, error) {
	if p == nil || p.tx == nil || p.registry == nil || dt == nil || !p.tx.Execution.Valid() {
		return policy.RowScope{}, contract.NewError(contract.CodeUnauthenticated, "script record read requires verified execution identity")
	}
	if dt.ModuleOwnerID != "" {
		return policy.RowScope{}, contract.NewError(contract.CodePermissionDenied, "module-owned records are available only through owner-published queries")
	}
	actor := p.tx.Execution.Actor()
	if actor.Site != p.site {
		return policy.RowScope{}, contract.NewError(contract.CodePermissionDenied, "script provider tenant does not match verified execution")
	}
	if len(p.activeHooks) > 0 && dt.BusinessScopePolicy != contract.ScopeEntityOwned {
		return policy.RowScope{Business: p.tx.BusinessScope}, nil
	}
	decision, err := policy.DecideForBusinessScope(p.tx.Execution, p.registry, dt.Name, "read", p.tx.BusinessScope, dt.BusinessScopePolicy == contract.ScopeEntityOwned)
	if err != nil {
		return policy.RowScope{}, err
	}
	if !decision.OwnerOnly && len(decision.AssignedFields) == 0 {
		return policy.RowScope{Business: p.tx.BusinessScope}, nil
	}
	owner := actor.SubjectUserID
	if owner == "" {
		owner = actor.PrincipalID
	}
	if strings.TrimSpace(owner) == "" {
		return policy.RowScope{}, contract.NewError(contract.CodePermissionDenied, "row-scoped script read requires an actor subject")
	}
	return policy.RowScope{UserID: owner, Owner: decision.OwnerOnly, AssignedFields: append([]string(nil), decision.AssignedFields...), Business: p.tx.BusinessScope}, nil
}

// SaveDoc updates an existing document.
// The modifiedBy argument is required by script.KoraProvider but ignored: the acting user is the
// verified execution identity.
func (p *scriptProvider) SaveDoc(doctypeName string, doc map[string]any, _ string) error {
	dt := p.registry.Get(doctypeName)
	if dt == nil {
		return fmt.Errorf("doctype %q not found", doctypeName)
	}
	name, ok := doc["name"].(string)
	if !ok || name == "" {
		return fmt.Errorf("document must have a 'name' field")
	}

	data, err := scriptMutationFields(dt, p.registry, doc)
	if err != nil {
		return err
	}
	_, err = p.executeRecordMutation(kernel.CommandRecordUpdate, dt.Name, name, data)
	return err
}

// CreateDoc creates a new document.
// The owner and modifiedBy arguments are required by script.KoraProvider but ignored: a created
// document is owned by, and attributed to, the verified execution identity.
func (p *scriptProvider) CreateDoc(doctypeName string, doc map[string]any, _, _ string) (map[string]any, error) {
	dt := p.registry.Get(doctypeName)
	if dt == nil {
		return nil, fmt.Errorf("doctype %q not found", doctypeName)
	}

	data, err := scriptMutationFields(dt, p.registry, doc)
	if err != nil {
		return nil, err
	}
	result, err := p.executeRecordMutation(kernel.CommandRecordCreate, dt.Name, "", data)
	if err != nil {
		return nil, err
	}
	// KoraProvider historically echoes unknown input keys in the immediate
	// create result, although the ORM never persists them. Keep that behavior
	// at this adapter boundary; kernel and stored documents remain schema-only.
	for key, value := range doc {
		if dt.GetField(key) == nil && !isScriptSystemField(key) {
			result[key] = value
		}
	}
	return result, nil
}

// DeleteDoc deletes a document by doctype and name.
func (p *scriptProvider) DeleteDoc(doctypeName, name string) error {
	dt := p.registry.Get(doctypeName)
	if dt == nil {
		return fmt.Errorf("doctype %q not found", doctypeName)
	}
	_, err := p.executeRecordMutation(kernel.CommandRecordDelete, dt.Name, name, nil)
	return err
}

func (p *scriptProvider) WithLifecycleHook(_ string, _ script.Event, scriptName string) script.KoraProvider {
	copyProvider := *p
	copyProvider.activeHooks = append(append([]string(nil), p.activeHooks...), scriptName)
	return &copyProvider
}

func (p *scriptProvider) WithTxManager(tx *orm.TxManager) *scriptProvider {
	copyProvider := *p
	copyProvider.tx = tx
	return &copyProvider
}

// WithContext binds the provider to one script execution's context.
func (p *scriptProvider) WithContext(ctx context.Context) script.KoraProvider {
	copyProvider := *p
	copyProvider.ctx = ctx
	return &copyProvider
}

// context is the execution's context when bound, else the operation's.
func (p *scriptProvider) context() context.Context {
	switch {
	case p.ctx != nil:
		return p.ctx
	case p.tx != nil && p.tx.Context != nil:
		return p.tx.Context
	default:
		return context.Background()
	}
}

func (p *scriptProvider) WithMutationExecutor(executor script.MutationExecutor) script.KoraProvider {
	copyProvider := *p
	copyProvider.mutationExecutor = executor
	return &copyProvider
}

func (p *scriptProvider) WithExternalEffectJournal(journal script.ExternalEffectJournal) script.KoraProvider {
	copyProvider := *p
	copyProvider.externalJournal = journal
	return &copyProvider
}

func (p *scriptProvider) Close() {
	if p == nil || p.httpClient == nil {
		return
	}
	if transport, ok := p.httpClient.Transport.(*http.Transport); ok {
		transport.CloseIdleConnections()
	}
}

// executeRecordMutation runs one record command through the kernel as the verified execution
// identity. Acting user and document owner are never caller input: the user is the verified
// actor and a created document is owned by that user, so internal callers cannot assign another
// principal.
func (p *scriptProvider) executeRecordMutation(command, doctypeName, name string, fields json.RawMessage) (map[string]any, error) {
	if p.tx == nil || p.tx.DB == nil || p.registry == nil {
		return nil, fmt.Errorf("script provider is not bound to a site database")
	}
	execution := p.tx.Execution
	if !execution.Valid() {
		return nil, contract.NewError(contract.CodeUnauthenticated, "script record mutation requires verified execution identity")
	}
	verifiedActor := execution.Actor()
	if verifiedActor.Site != p.site {
		return nil, contract.NewError(contract.CodePermissionDenied, "script provider tenant does not match verified execution")
	}
	roles := verifiedActor.Roles
	user := verifiedActor.SubjectUserID
	if user == "" {
		user = verifiedActor.PrincipalID
	}
	userRole := ""
	if len(roles) > 0 {
		userRole = roles[0]
	}

	rawPayload, err := json.Marshal(struct {
		Doctype string          `json:"doctype"`
		Name    string          `json:"name,omitempty"`
		Data    json.RawMessage `json:"data,omitempty"`
	}{Doctype: doctypeName, Name: name, Data: fields})
	if err != nil {
		return nil, fmt.Errorf("encode script record payload: %w", err)
	}

	actor := verifiedActor
	owner := ""
	if command == kernel.CommandRecordCreate {
		owner = user
	}
	ctx := p.context()
	mutation := script.MutationRequest{
		Command: command, Payload: rawPayload, Site: p.site, User: user, Owner: owner,
		PrincipalID: actor.PrincipalID, PrincipalType: string(actor.PrincipalType),
		SubjectUserID: actor.SubjectUserID, UserRole: userRole, Roles: roles,
		SkipHookScripts: append([]string(nil), p.activeHooks...), AllowReadOnly: true,
		Lifecycle: len(p.activeHooks) > 0,
	}
	var resultData json.RawMessage
	if p.mutationExecutor != nil {
		resultData, err = p.mutationExecutor.Execute(ctx, mutation)
	} else {
		k := kernel.New(p.tx.Dialect, p.tx.Outbox)
		k.TxManager = p.tx
		var result contract.CommandResult
		result, cerr := k.Execute(ctx, p.tx.DB, p.registry, kernel.Operation{
			Context: kernel.OperationContext{
				Site: p.site, TenantID: execution.Tenant(), Execution: execution, Actor: actor, User: user, Owner: owner,
				BusinessScope: p.tx.BusinessScope, BusinessReferenceValidator: p.tx.BusinessReferenceValidator,
				UserRole: userRole, Roles: roles,
				SkipHookScripts:     append([]string(nil), p.activeHooks...),
				AllowReadOnlyFields: true, Source: kernel.SourceIntegration,
			},
			Command: command, Payload: rawPayload,
		})
		if cerr != nil {
			return nil, cerr
		}
		resultData = result.Data
	}
	if err != nil {
		return nil, err
	}
	var operation kernel.ResultData
	if err := json.Unmarshal(resultData, &operation); err != nil {
		return nil, fmt.Errorf("decode script record result: %w", err)
	}
	return operation.Document, nil
}

func scriptMutationFields(dt *doctype.DocType, registry *doctype.Registry, fields map[string]any) (json.RawMessage, error) {
	normalized := normalizeScriptDocumentInput(dt, registry, fields)
	allowed := make(map[string]any, len(normalized))
	for key, value := range normalized {
		field := dt.GetField(key)
		if field == nil || isScriptSystemField(key) {
			continue
		}
		if children, ok := value.([]*doctype.Document); ok {
			rows := make([]any, 0, len(children))
			childDT := registry.Get(field.Options)
			for _, child := range children {
				rows = append(rows, scriptChildRow(child, childDT))
			}
			allowed[key] = rows
			continue
		}
		allowed[key] = value
	}
	encoded, err := json.Marshal(allowed)
	if err != nil {
		return nil, fmt.Errorf("encode script fields: %w", err)
	}
	return encoded, nil
}

func isScriptSystemField(name string) bool {
	switch name {
	case "name", "creation", "modified", "modified_by", "owner", "doc_status", "revision":
		return true
	default:
		return false
	}
}

// GetSecret returns the decrypted value of a secret from _kora_secret.
func (p *scriptProvider) GetSecret(key string) (string, error) {
	if p.secretStore == nil {
		return "", fmt.Errorf("secret store not available")
	}
	return p.secretStore.Get(p.site, key)
}

// DoHTTP executes an external HTTP request with domain allowlist enforcement.
func (p *scriptProvider) DoHTTP(req *script.HTTPRequest) (*script.HTTPResponse, error) {
	if req == nil {
		return nil, fmt.Errorf("http: request is required")
	}
	if err := p.checkHTTPAllowlist(req.URL); err != nil {
		return nil, err
	}

	method := req.Method
	if method == "" {
		method = "GET"
	}

	var body io.Reader
	if req.Body != "" {
		body = strings.NewReader(req.Body)
	}

	ctx := p.context()
	httpReq, err := http.NewRequestWithContext(ctx, method, req.URL, body)
	if err != nil {
		return nil, fmt.Errorf("http: %w", err)
	}

	for k, v := range req.Headers {
		httpReq.Header.Set(k, v)
	}
	if httpReq.Header.Get("Content-Type") == "" && req.Body != "" {
		httpReq.Header.Set("Content-Type", "application/json")
	}
	if p.externalJournal != nil {
		if err := p.externalJournal.BeforeExternalEffect(ctx); err != nil {
			return nil, fmt.Errorf("http: durable effect marker failed: %w", err)
		}
	}

	resp, err := p.httpClient.Do(httpReq)
	if err != nil {
		return nil, fmt.Errorf("http: %w", err)
	}
	defer resp.Body.Close()

	respBody, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20)) // 1MB max
	if err != nil {
		return nil, fmt.Errorf("http: reading response: %w", err)
	}

	respHeaders := make(map[string]string)
	for k := range resp.Header {
		respHeaders[k] = resp.Header.Get(k)
	}

	return &script.HTTPResponse{
		Status:     resp.StatusCode,
		StatusText: resp.Status,
		Headers:    respHeaders,
		Body:       respBody,
	}, nil
}

// checkHTTPAllowlist validates that the URL's host is in the domain allowlist.
func (p *scriptProvider) checkHTTPAllowlist(urlStr string) error {
	if len(p.HTTPAllowlist) == 0 {
		return fmt.Errorf("http: external requests are disabled (no domain allowlist configured)")
	}

	// Parse the URL so userinfo, port and path cannot fool the host check:
	// a value like http://allowed.example.com@127.0.0.1/ has host 127.0.0.1,
	// not allowed.example.com.
	parsed, err := url.Parse(urlStr)
	if err != nil {
		return fmt.Errorf("http: invalid URL: %w", err)
	}
	host := strings.ToLower(parsed.Hostname())
	if host == "" {
		return fmt.Errorf("http: URL must include a host")
	}

	// Block private IPs.
	if netguard.IsPrivateHost(host) {
		return fmt.Errorf("http: requests to private/internal hosts are not allowed")
	}

	// Check against allowlist.
	for _, allowed := range p.HTTPAllowlist {
		allowed = strings.ToLower(strings.TrimSpace(allowed))
		if allowed == "*" {
			return nil
		}
		// Exact match.
		if host == allowed {
			return nil
		}
		// Wildcard: *.safaricom.co.ke matches api.safaricom.co.ke.
		if strings.HasPrefix(allowed, "*.") {
			suffix := allowed[1:] // .safaricom.co.ke
			if strings.HasSuffix(host, suffix) {
				return nil
			}
		}
	}

	return fmt.Errorf("http: domain %q is not in the allowed list", host)
}

func normalizeScriptDocumentInput(dt *doctype.DocType, registry *doctype.Registry, fields map[string]any) map[string]any {
	if dt == nil || fields == nil {
		return fields
	}
	out := make(map[string]any, len(fields))
	for key, value := range fields {
		out[key] = value
	}
	for _, field := range dt.TableFields() {
		value, ok := out[field.Fieldname]
		if !ok || value == nil {
			continue
		}
		childDT := registry.Get(field.Options)
		if childDT == nil {
			continue
		}
		children, ok := scriptValueToChildDocuments(value, childDT, registry)
		if ok {
			out[field.Fieldname] = children
		}
	}
	return out
}

func scriptValueToChildDocuments(value any, childDT *doctype.DocType, registry *doctype.Registry) ([]*doctype.Document, bool) {
	switch rows := value.(type) {
	case []*doctype.Document:
		return rows, true
	case []map[string]any:
		children := make([]*doctype.Document, 0, len(rows))
		for _, row := range rows {
			children = append(children, scriptMapToDocument(row, childDT))
		}
		return children, true
	case []any:
		children := make([]*doctype.Document, 0, len(rows))
		for _, item := range rows {
			row, ok := item.(map[string]any)
			if !ok {
				continue
			}
			children = append(children, scriptMapToDocument(row, childDT))
		}
		return children, true
	default:
		return nil, false
	}
}

func scriptMapToDocument(row map[string]any, dt *doctype.DocType) *doctype.Document {
	child := doctype.NewDocument(dt.Name)
	if name, ok := row["name"].(string); ok {
		child.Name = name
		child.IsNew = name == ""
	}
	if status, ok := row["doc_status"]; ok {
		child.DocStatus = intFromScriptValue(status)
	}
	for key, value := range row {
		if key == "name" || key == "doc_status" || key == "owner" || key == "creation" || key == "modified" || key == "modified_by" {
			continue
		}
		child.Set(key, value)
	}
	return child
}

func intFromScriptValue(value any) int {
	switch v := value.(type) {
	case int:
		return v
	case int64:
		return int(v)
	case json.Number:
		f, _ := v.Float64()
		return int(f)
	case float64:
		return int(v)
	default:
		return 0
	}
}

// scriptChildRow is the script's view of one child row: its data fields plus its name,
// so the ORM updates the row in place.
func scriptChildRow(child *doctype.Document, childDT *doctype.DocType) map[string]any {
	row := make(map[string]any, len(child.Fields)+1)
	for childField, childValue := range child.Fields {
		if childDT == nil || childDT.GetField(childField) != nil {
			row[childField] = childValue
		}
	}
	if child.Name != "" {
		row["name"] = child.Name
	}
	return row
}
