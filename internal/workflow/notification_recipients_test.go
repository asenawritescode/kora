package workflow

import (
	"encoding/json"
	"fmt"
	"strings"
	"testing"

	"github.com/asenawritescode/kora/contract"
)

func TestNotificationRecipientValidate(t *testing.T) {
	tests := []struct {
		name      string
		recipient NotificationRecipient
		wantErr   string
	}{
		{"record creator needs nothing", NotificationRecipient{Kind: RecipientKindRecordCreator}, ""},
		{"user with id", NotificationRecipient{Kind: RecipientKindUser, ID: "ana@example.test"}, ""},
		{"user without id", NotificationRecipient{Kind: RecipientKindUser}, "user recipient needs an id"},
		{"role with name", NotificationRecipient{Kind: RecipientKindRole, Name: "Accountant"}, ""},
		{"role blank name", NotificationRecipient{Kind: RecipientKindRole, Name: "  "}, "role recipient needs a name"},
		{"field padded name", NotificationRecipient{Kind: RecipientKindField, Name: " email "}, "field recipient needs a name"},
		{"unknown kind", NotificationRecipient{Kind: "group", Name: "x"}, `unknown recipient kind "group"`},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			err := tc.recipient.Validate()
			if tc.wantErr == "" && err != nil {
				t.Fatalf("Validate() = %v, want nil", err)
			}
			if tc.wantErr != "" && (err == nil || err.Error() != tc.wantErr) {
				t.Fatalf("Validate() = %v, want %q", err, tc.wantErr)
			}
		})
	}
}

func TestValidateNotificationInput(t *testing.T) {
	manyFields := make([]string, MaxNotificationRecipients+1)
	for i := range manyFields {
		manyFields[i] = fmt.Sprintf("email_%d", i)
	}
	tests := []struct {
		name    string
		input   string
		wantErr string
	}{
		{"recipients only", `{"channel":"in_app","state_field":"status","recipients":[{"kind":"record_creator"},{"kind":"role","name":"Accountant"}]}`, ""},
		{"fields only", `{"channel":"email","state_field":"status","recipient_fields":["contact_email"]}`, ""},
		{"union", `{"channel":"both","state_field":"status","recipient_fields":["contact_email"],"recipients":[{"kind":"user","id":"ana"}]}`, ""},
		{"empty union", `{"channel":"in_app","state_field":"status"}`, "notification needs between 1 and 50 recipients"},
		{"unknown kind names entry", `{"channel":"in_app","state_field":"status","recipients":[{"kind":"record_creator"},{"kind":"team","name":"x"}]}`, `notification recipient 1: unknown recipient kind "team"`},
		{"role without name", `{"channel":"in_app","state_field":"status","recipients":[{"kind":"role"}]}`, "notification recipient 0: role recipient needs a name"},
		{"padded recipient field", `{"channel":"in_app","state_field":"status","recipient_fields":[" email"]}`, "notification recipient field is invalid"},
		{"over the limit", `{"channel":"in_app","state_field":"status","recipient_fields":` + mustJSON(t, manyFields) + `}`, "notification needs between 1 and 50 recipients"},
		{"unsupported key", `{"channel":"in_app","state_field":"status","recipient_fields":["a"],"extra":1}`, `unsupported notification input field "extra"`},
		{"bad channel", `{"channel":"sms","state_field":"status","recipient_fields":["a"]}`, "notification channel, recipients, subject, or message is invalid"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			err := ValidateNotificationInput(json.RawMessage(tc.input))
			if tc.wantErr == "" && err != nil {
				t.Fatalf("ValidateNotificationInput() = %v, want nil", err)
			}
			if tc.wantErr != "" && (err == nil || err.Error() != tc.wantErr) {
				t.Fatalf("ValidateNotificationInput() = %v, want %q", err, tc.wantErr)
			}
		})
	}
}

func mustJSON(t *testing.T, value any) string {
	t.Helper()
	raw, err := json.Marshal(value)
	if err != nil {
		t.Fatal(err)
	}
	return string(raw)
}

// recipientSchemas answers field and role lookups for the notification tests.
type recipientSchemas struct {
	fields map[string]string
	roles  map[string]bool
}

func (s recipientSchemas) RecordFieldType(_, field string) (string, bool) {
	fieldType, ok := s.fields[field]
	return fieldType, ok
}

func (s recipientSchemas) RecordFieldExists(_, field string) bool {
	_, ok := s.fields[field]
	return ok
}

func (s recipientSchemas) RoleExists(role string) bool { return s.roles[role] }

func TestValidateRecordActionFieldsChecksRecipientFieldsAndRoles(t *testing.T) {
	schemas := recipientSchemas{fields: map[string]string{"contact_email": "Email", "title": "Data"}, roles: map[string]bool{"Accountant": true}}
	tests := []struct {
		name      string
		input     string
		wantCodes []string
		wantPaths []string
	}{
		{"valid role and email field", `{"channel":"email","state_field":"status","recipients":[{"kind":"role","name":"Accountant"},{"kind":"field","name":"contact_email"}]}`, nil, nil},
		{"unknown role", `{"channel":"in_app","state_field":"status","recipients":[{"kind":"role","name":"Ghost"}]}`, []string{"unknown_role"}, []string{"steps[0].action.input.recipients[0].name"}},
		{"field recipient is not email", `{"channel":"email","state_field":"status","recipients":[{"kind":"field","name":"title"}]}`, []string{"not_email"}, []string{"steps[0].action.input.recipients[0].name"}},
		{"record creator needs no field", `{"channel":"email","state_field":"status","recipients":[{"kind":"record_creator"}]}`, nil, nil},
		{"unknown recipient field", `{"channel":"in_app","state_field":"status","recipient_fields":["missing"]}`, []string{"unknown_field"}, []string{"steps[0].action.input.recipient_fields[0]"}},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			definition := contract.WorkflowDefinition{
				Trigger: &contract.RecordTrigger{Kind: "record.created", Table: "Task"},
				Steps:   []contract.StepDefinition{{ID: "notify", Action: &contract.ActionSpec{Name: "notification.send", Version: 1, Input: json.RawMessage(tc.input)}}},
			}
			issues := ValidateRecordActionFields(definition, schemas)
			var codes, paths []string
			for _, issue := range issues {
				codes = append(codes, issue.Code)
				paths = append(paths, issue.Path)
			}
			if strings.Join(codes, ",") != strings.Join(tc.wantCodes, ",") || strings.Join(paths, ",") != strings.Join(tc.wantPaths, ",") {
				t.Fatalf("issues = %v at %v, want %v at %v", codes, paths, tc.wantCodes, tc.wantPaths)
			}
		})
	}
}
