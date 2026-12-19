package engine

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"net/mail"
	"strconv"
	"strings"
	"time"

	"github.com/asenawritescode/kora/contract"
	"github.com/asenawritescode/kora/internal/db"
	"github.com/asenawritescode/kora/internal/doctype"
	"github.com/asenawritescode/kora/internal/email"
	"github.com/asenawritescode/kora/internal/eventstream"
	"github.com/asenawritescode/kora/internal/kernel"
	"github.com/asenawritescode/kora/internal/policy"
	"github.com/asenawritescode/kora/internal/workflow"
)

var errUnrecognizedWorkflowSchema = errors.New("workflow schema is not a built-in schema")

var (
	emailWorkflowInputSchema         = contract.SchemaRef{ID: "kora.email.send", Version: 1}
	emailWorkflowOutputSchema        = contract.SchemaRef{ID: "kora.email.send.result", Version: 1}
	statusWorkflowInputSchema        = contract.SchemaRef{ID: "kora.record.update_status", Version: 1}
	statusWorkflowOutputSchema       = contract.SchemaRef{ID: "kora.record.update_status.result", Version: 1}
	notificationWorkflowInputSchema  = contract.SchemaRef{ID: "kora.notification.send", Version: 1}
	notificationWorkflowOutputSchema = contract.SchemaRef{ID: "kora.notification.send.result", Version: 1}
)

func builtinWorkflowSchema(ref contract.SchemaRef) bool {
	return ref == emailWorkflowInputSchema || ref == emailWorkflowOutputSchema || ref == statusWorkflowInputSchema || ref == statusWorkflowOutputSchema || ref == notificationWorkflowInputSchema || ref == notificationWorkflowOutputSchema
}

// builtinWorkflowSchemaDocument provides the UI with the same bounded shape
// the built-in validator accepts. Semantic checks such as field membership,
// channel availability, and status transitions remain server-side validation.
func builtinWorkflowSchemaDocument(ref contract.SchemaRef) json.RawMessage {
	switch ref {
	case emailWorkflowInputSchema:
		return json.RawMessage(`{"type":"object","additionalProperties":false,"required":["recipient_field","subject","message"],"properties":{"recipient_field":{"type":"string"},"subject":{"type":"string","maxLength":200},"message":{"type":"string","maxLength":8192}}}`)
	case emailWorkflowOutputSchema:
		return json.RawMessage(`{"type":"object","additionalProperties":false,"required":["sent"],"properties":{"sent":{"type":"boolean"}}}`)
	case statusWorkflowInputSchema:
		return json.RawMessage(`{"type":"object","additionalProperties":false,"required":["state_field","initial_state","transition_action","from","to"],"properties":{"state_field":{"type":"string"},"initial_state":{"type":"string"},"transition_action":{"type":"string"},"from":{"type":"string"},"to":{"type":"string"},"allowed_roles":{"type":"array","items":{"type":"string"}},"required_fields":{"type":"array","items":{"type":"string"}},"condition":{"type":"string"},"doc_status":{"type":"integer"}}}`)
	case statusWorkflowOutputSchema:
		return json.RawMessage(`{"type":"object","additionalProperties":false,"required":["doctype","name","document","operation_id"],"properties":{"doctype":{"type":"string"},"name":{"type":"string"},"document":{"type":"object"},"operation_id":{"type":"string"}}}`)
	case notificationWorkflowInputSchema:
		return json.RawMessage(`{"type":"object","additionalProperties":false,"required":["channel","recipient_fields","state_field","subject","message"],"properties":{"channel":{"type":"string","enum":["in_app","email","both"]},"recipient_fields":{"type":"array","minItems":1,"items":{"type":"string"}},"state_field":{"type":"string"},"subject":{"type":"string","maxLength":200},"message":{"type":"string","maxLength":8192}}}`)
	case notificationWorkflowOutputSchema:
		return json.RawMessage(`{"type":"object","additionalProperties":false,"required":["delivered"],"properties":{"delivered":{"type":"integer","minimum":1}}}`)
	default:
		return nil
	}
}

func isWorkflowEmailField(field *doctype.Field) bool {
	return field != nil && (field.Fieldtype == "Email" || (strings.EqualFold(field.Fieldtype, "Data") && strings.EqualFold(strings.TrimSpace(field.Options), "Email")))
}

func validateBuiltinWorkflowSchema(ref contract.SchemaRef, raw json.RawMessage) error {
	if !builtinWorkflowSchema(ref) {
		return errUnrecognizedWorkflowSchema
	}
	var value map[string]json.RawMessage
	if err := json.Unmarshal(raw, &value); err != nil || value == nil {
		return fmt.Errorf("workflow action input must be an object")
	}
	if ref == emailWorkflowOutputSchema {
		var sent bool
		if len(value) != 1 || json.Unmarshal(value["sent"], &sent) != nil {
			return fmt.Errorf("email result must contain a sent boolean")
		}
		return nil
	}
	if ref == statusWorkflowOutputSchema {
		var result struct {
			Doctype   string         `json:"doctype"`
			Name      string         `json:"name"`
			Document  map[string]any `json:"document"`
			Operation string         `json:"operation_id"`
		}
		if json.Unmarshal(raw, &result) != nil || result.Doctype == "" || result.Name == "" || result.Document == nil || result.Operation == "" {
			return fmt.Errorf("status result must identify the updated record")
		}
		return nil
	}
	if ref == notificationWorkflowOutputSchema {
		var result struct {
			Delivered int `json:"delivered"`
		}
		if json.Unmarshal(raw, &result) != nil || result.Delivered < 1 || len(value) != 1 {
			return fmt.Errorf("notification result must contain a positive delivered count")
		}
		return nil
	}
	if ref == notificationWorkflowInputSchema {
		return workflow.ValidateNotificationInput(raw)
	}
	if ref == statusWorkflowInputSchema {
		var config workflow.StatusActionConfig
		if json.Unmarshal(raw, &config) != nil || strings.TrimSpace(config.StateField) == "" || strings.TrimSpace(config.StateField) != config.StateField || len(config.StateField) > 160 || strings.TrimSpace(config.InitialState) == "" || strings.TrimSpace(config.InitialState) != config.InitialState || len(config.InitialState) > 160 {
			return fmt.Errorf("choose a status field and its initial value")
		}
		if issues := workflow.ValidateStatusTransition(config.StatusTransition); len(issues) > 0 {
			return fmt.Errorf("%s", issues[0].Detail)
		}
		var fields map[string]json.RawMessage
		if json.Unmarshal(raw, &fields) != nil {
			return fmt.Errorf("status action input must be an object")
		}
		for key := range fields {
			if key != "state_field" && key != "initial_state" && key != "transition_action" && key != "from" && key != "to" && key != "allowed_roles" && key != "required_fields" && key != "condition" && key != "doc_status" {
				return fmt.Errorf("unsupported status action input field %q", key)
			}
		}
		return nil
	}
	var recipientField, subject, message string
	if json.Unmarshal(value["recipient_field"], &recipientField) != nil || strings.TrimSpace(recipientField) == "" {
		return fmt.Errorf("choose an email field for the recipient")
	}
	if json.Unmarshal(value["subject"], &subject) != nil || strings.TrimSpace(subject) == "" || len(subject) > 200 {
		return fmt.Errorf("email subject is required and must be at most 200 characters")
	}
	if json.Unmarshal(value["message"], &message) != nil || strings.TrimSpace(message) == "" || len(message) > 8192 {
		return fmt.Errorf("email message is required and must be at most 8 KiB")
	}
	for key := range value {
		if key != "recipient_field" && key != "subject" && key != "message" {
			return fmt.Errorf("unsupported email action input field %q", key)
		}
	}
	return nil
}

func notificationWorkflowRegistration(sender *email.Sender, database *sql.DB, registry *doctype.Registry, dialect db.Dialect, bus eventstream.Bus) workflow.ActionRegistration {
	return workflow.ActionRegistration{
		Key: workflow.ActionKey{Name: "notification.send", Version: 1}, Class: workflow.ActionExternal,
		InputSchema: notificationWorkflowInputSchema, OutputSchema: notificationWorkflowOutputSchema,
		RequiredGrant: policy.Grant{Resource: "workflow.notification", Operation: "submit"},
		External:      recordNotificationWorkflowAction{sender: sender, database: database, registry: registry, dialect: dialect, bus: bus, directory: siteUserDirectory{database: database, dialect: dialect}},
	}
}

type recordNotificationWorkflowAction struct {
	sender    *email.Sender
	database  *sql.DB
	registry  *doctype.Registry
	dialect   db.Dialect
	bus       eventstream.Bus
	directory notificationDirectory
}

func (a recordNotificationWorkflowAction) Execute(ctx context.Context, action workflow.ActionContext, input workflow.ActionInput) (workflow.ActionResult, error) {
	if ctx == nil || a.database == nil || a.registry == nil || a.dialect == nil || action.Subject.ID == "" {
		return workflow.ActionResult{}, fmt.Errorf("notification action is missing its tenant record context")
	}
	if err := validateBuiltinWorkflowSchema(notificationWorkflowInputSchema, input.Data); err != nil {
		return workflow.ActionResult{}, err
	}
	var config workflow.NotificationInput
	if err := json.Unmarshal(input.Data, &config); err != nil {
		return workflow.ActionResult{}, err
	}
	dt := a.registry.Get(action.Subject.Kind)
	if dt == nil || dt.Name != action.Subject.Kind || dt.IsChildTable {
		return workflow.ActionResult{}, contract.NewError(contract.CodeValidationFailed, "notification subject is not a supported table record")
	}
	email := config.Channel == "email" || config.Channel == "both"
	if err := checkNotificationFields(dt, config.Entries(), email); err != nil {
		return workflow.ActionResult{}, err
	}
	data, err := a.loadNotificationRecord(ctx, workflow.NewSubjectRead(action.Subject), dt, action.Subject.ID)
	if err != nil {
		return workflow.ActionResult{}, err
	}
	actor := action.Execution.Actor()
	targets, empty, err := resolveNotificationTargets(ctx, a.directory, notificationAudience{site: actor.Site, entries: config.Entries(), data: data, email: email})
	if err != nil {
		return workflow.ActionResult{}, err
	}
	if len(targets) == 0 {
		return workflow.ActionResult{}, contract.NewError(contract.CodeRecipientEmpty, "No one to notify: "+strings.Join(empty, ", "))
	}
	content := notificationContent{channel: config.Channel, doctype: dt.Name, name: action.Subject.ID, data: data}
	content.state = data[config.StateField]
	data["state"] = content.state
	content.subject = strings.TrimSpace(config.Subject)
	if content.subject == "" {
		content.subject = fmt.Sprintf("%s %s updated", dt.Name, action.Subject.ID)
	}
	content.message = strings.TrimSpace(config.Message)
	if content.message == "" {
		content.message = fmt.Sprintf("%s %s moved to %s", dt.Name, action.Subject.ID, content.state)
	}
	delivered := 0
	for _, target := range targets {
		count, err := a.deliverNotification(ctx, actor, target, content)
		if err != nil {
			return workflow.ActionResult{}, err
		}
		delivered += count
	}
	result, _ := json.Marshal(map[string]int{"delivered": delivered})
	return workflow.ActionResult{Schema: notificationWorkflowOutputSchema, Data: result}, nil
}

// notificationContent is what one notification says, shared by every target.
type notificationContent struct {
	channel string
	doctype string
	name    string
	state   string
	subject string
	message string
	data    map[string]string
}

// checkNotificationFields verifies that every field recipient exists and, for
// email delivery, is an Email field.
func checkNotificationFields(dt *doctype.DocType, entries []workflow.NotificationRecipient, email bool) error {
	for _, entry := range entries {
		if entry.Kind != workflow.RecipientKindField {
			continue
		}
		field := dt.GetField(entry.Name)
		if field == nil || (email && !isWorkflowEmailField(field)) {
			return contract.NewError(contract.CodeValidationFailed, "notification recipient must be an available Email field for email delivery")
		}
	}
	return nil
}

// loadNotificationRecord reads the subject row as string values keyed by
// column. read must allow the record: a workflow reads its own subject only.
func (a recordNotificationWorkflowAction) loadNotificationRecord(ctx context.Context, read workflow.SubjectRead, dt *doctype.DocType, id string) (map[string]string, error) {
	if err := read.Authorize(dt.Name, id); err != nil {
		return nil, err
	}
	rows, err := a.database.QueryContext(ctx, db.Rebind(a.dialect, "SELECT * FROM "+a.dialect.QuoteIdent(dt.RawTableName())+" WHERE "+a.dialect.QuoteIdent("name")+" = ?"), id)
	if err != nil {
		return nil, fmt.Errorf("load notification record: %w", err)
	}
	defer rows.Close()
	columns, err := rows.Columns()
	if err != nil {
		return nil, fmt.Errorf("read notification record columns: %w", err)
	}
	if !rows.Next() {
		if err := rows.Err(); err != nil {
			return nil, err
		}
		return nil, contract.NewError(contract.CodeNotFound, "notification record was not found")
	}
	values := make([]any, len(columns))
	destinations := make([]any, len(columns))
	for i := range values {
		destinations[i] = &values[i]
	}
	if err := rows.Scan(destinations...); err != nil {
		return nil, fmt.Errorf("scan notification record: %w", err)
	}
	data := map[string]string{"name": id, "doctype": dt.Name}
	for index, column := range columns {
		value := values[index]
		if raw, ok := value.([]byte); ok {
			value = string(raw)
		}
		if value != nil {
			data[column] = fmt.Sprint(value)
		}
	}
	return data, nil
}

// deliverNotification sends one target its in-app and/or email notification
// and returns how many channel deliveries it made.
func (a recordNotificationWorkflowAction) deliverNotification(ctx context.Context, actor contract.ActorContext, target notificationTarget, content notificationContent) (int, error) {
	delivered := 0
	if content.channel == "in_app" || content.channel == "both" {
		if a.bus == nil {
			return 0, contract.NewError(contract.CodeDependencyUnavailable, "in-app notification service is unavailable")
		}
		event := eventstream.ChangeEvent{Site: actor.Site, Doctype: content.doctype, DocName: content.name, Operation: eventstream.EventNotification, Timestamp: time.Now().UTC(), ModifiedBy: actor.PrincipalID, Data: map[string]any{"recipient": target.inApp, "title": content.subject, "message": content.message, "state": content.state, "source": "workflow"}}
		if err := a.bus.Publish(event); err != nil {
			return 0, fmt.Errorf("publish in-app workflow notification: %w", err)
		}
		delivered++
	}
	if content.channel == "email" || content.channel == "both" {
		address, err := mail.ParseAddress(target.address)
		if err != nil || address.Address != target.address {
			return 0, contract.NewError(contract.CodeValidationFailed, "workflow notification Email field is not a valid address")
		}
		if a.sender == nil {
			return 0, contract.NewError(contract.CodeDependencyUnavailable, "email delivery service is unavailable")
		}
		if err := a.sender.SendTemplateContext(ctx, []string{target.address}, content.subject, content.message, content.data); err != nil {
			return 0, err
		}
		delivered++
	}
	return delivered, nil
}

func statusWorkflowRegistration() workflow.ActionRegistration {
	return workflow.ActionRegistration{Key: workflow.ActionKey{Name: "record.update_status", Version: 1}, Class: workflow.ActionLocal,
		InputSchema: statusWorkflowInputSchema, OutputSchema: statusWorkflowOutputSchema,
		RequiredGrant: policy.Grant{Resource: "workflow.status", Operation: "submit"}, AdvancesSubjectRevision: true}
}

func statusWorkflowOperation(_ context.Context, action workflow.ActionContext, input workflow.ActionInput) (kernel.Operation, error) {
	if err := validateBuiltinWorkflowSchema(statusWorkflowInputSchema, input.Data); err != nil {
		return kernel.Operation{}, contract.NewError(contract.CodeValidationFailed, err.Error())
	}
	var config struct {
		TransitionAction string `json:"transition_action"`
	}
	if err := json.Unmarshal(input.Data, &config); err != nil {
		return kernel.Operation{}, err
	}
	revision, err := strconv.ParseUint(string(action.Subject.Revision), 10, 64)
	if err != nil || revision == 0 {
		return kernel.Operation{}, contract.NewError(contract.CodeConflict, "record revision is unavailable for a status transition")
	}
	payload, err := json.Marshal(kernel.WorkflowStatusTransitionPayload{Doctype: action.Subject.Kind, Name: action.Subject.ID, Action: config.TransitionAction, ExpectedRevision: revision})
	if err != nil {
		return kernel.Operation{}, contract.NewError(contract.CodeInternal, "could not encode status transition")
	}
	return kernel.Operation{Command: kernel.CommandWorkflowStatusTransition, Payload: payload}, nil
}

func emailWorkflowRegistration(sender *email.Sender, database *sql.DB, registry *doctype.Registry, dialect db.Dialect) workflow.ActionRegistration {
	return workflow.ActionRegistration{
		Key: workflow.ActionKey{Name: "email.send", Version: 1}, Class: workflow.ActionExternal,
		InputSchema: emailWorkflowInputSchema, OutputSchema: emailWorkflowOutputSchema,
		RequiredGrant: policy.Grant{Resource: "workflow.email", Operation: "submit"},
		External:      recordEmailWorkflowAction{sender: sender, database: database, registry: registry, dialect: dialect},
	}
}

type recordEmailWorkflowAction struct {
	sender   *email.Sender
	database *sql.DB
	registry *doctype.Registry
	dialect  db.Dialect
}

func (a recordEmailWorkflowAction) Execute(ctx context.Context, actionContext workflow.ActionContext, input workflow.ActionInput) (workflow.ActionResult, error) {
	if ctx == nil || actionContext.Subject.Kind == "" || actionContext.Subject.ID == "" || a.sender == nil || a.database == nil || a.registry == nil || a.dialect == nil {
		return workflow.ActionResult{}, fmt.Errorf("email action is missing its tenant record context")
	}
	if err := validateBuiltinWorkflowSchema(emailWorkflowInputSchema, input.Data); err != nil {
		return workflow.ActionResult{}, err
	}
	var config struct {
		RecipientField string `json:"recipient_field"`
		Subject        string `json:"subject"`
		Message        string `json:"message"`
	}
	if err := json.Unmarshal(input.Data, &config); err != nil {
		return workflow.ActionResult{}, err
	}
	dt := a.registry.Get(actionContext.Subject.Kind)
	if dt == nil || dt.Name != actionContext.Subject.Kind || dt.IsChildTable {
		return workflow.ActionResult{}, contract.NewError(contract.CodeValidationFailed, "workflow subject is not a supported table record")
	}
	field := dt.GetField(config.RecipientField)
	if !isWorkflowEmailField(field) {
		return workflow.ActionResult{}, contract.NewError(contract.CodeValidationFailed, "recipient must be an Email field on the workflow table")
	}
	recipient, err := a.loadRecipient(ctx, workflow.NewSubjectRead(actionContext.Subject), dt, field, actionContext.Subject.ID)
	if err != nil {
		return workflow.ActionResult{}, err
	}
	address, err := mail.ParseAddress(strings.TrimSpace(recipient))
	if err != nil || address.Address != strings.TrimSpace(recipient) {
		return workflow.ActionResult{}, contract.NewError(contract.CodeValidationFailed, "record email field does not contain one valid email address")
	}
	if err := a.sender.SendContext(ctx, &email.Message{To: []string{address.Address}, Subject: config.Subject, Body: config.Message}); err != nil {
		// A transport error may arrive after SMTP accepted the message. The
		// workflow runner therefore records an unknown outcome and never
		// automatically retries this delivery.
		return workflow.ActionResult{}, err
	}
	result, _ := json.Marshal(map[string]bool{"sent": true})
	return workflow.ActionResult{Schema: emailWorkflowOutputSchema, Data: result}, nil
}

// loadRecipient reads the email field of record id. read must allow the
// record: a workflow reads its own subject only.
func (a recordEmailWorkflowAction) loadRecipient(ctx context.Context, read workflow.SubjectRead, dt *doctype.DocType, field *doctype.Field, id string) (string, error) {
	if err := read.Authorize(dt.Name, id); err != nil {
		return "", err
	}
	query := "SELECT " + a.dialect.QuoteIdent(field.Fieldname) + " FROM " + a.dialect.QuoteIdent(dt.RawTableName()) + " WHERE " + a.dialect.QuoteIdent("name") + " = ?"
	var recipient string
	if err := a.database.QueryRowContext(ctx, db.Rebind(a.dialect, query), id).Scan(&recipient); err != nil {
		return "", fmt.Errorf("load email recipient from workflow record: %w", err)
	}
	return recipient, nil
}
