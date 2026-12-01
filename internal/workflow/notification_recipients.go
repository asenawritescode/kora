package workflow

import (
	"encoding/json"
	"fmt"
	"strings"
)

// Recipient kinds accepted by the notification.send action. Each entry in its
// recipients list names exactly one of these kinds.
const (
	RecipientKindRecordCreator = "record_creator"
	RecipientKindUser          = "user"
	RecipientKindRole          = "role"
	RecipientKindField         = "field"
)

// MaxNotificationRecipients bounds recipients and recipient_fields together.
const MaxNotificationRecipients = 50

// NotificationRecipientKinds lists every recipient kind, in the order Studio shows them.
var NotificationRecipientKinds = []string{RecipientKindField, RecipientKindRecordCreator, RecipientKindUser, RecipientKindRole}

// NotificationRecipient is one entry of a notification.send recipients list.
type NotificationRecipient struct {
	Kind string `json:"kind"`
	ID   string `json:"id,omitempty"`
	Name string `json:"name,omitempty"`
}

// Validate checks the shape of one entry: the kind must be known and the
// reference it needs (user id, role or field name) must be a clean value.
func (r NotificationRecipient) Validate() error {
	switch r.Kind {
	case RecipientKindRecordCreator:
		return nil
	case RecipientKindUser:
		if strings.TrimSpace(r.ID) == "" || strings.TrimSpace(r.ID) != r.ID {
			return fmt.Errorf("user recipient needs an id")
		}
	case RecipientKindRole, RecipientKindField:
		if strings.TrimSpace(r.Name) == "" || strings.TrimSpace(r.Name) != r.Name {
			return fmt.Errorf("%s recipient needs a name", r.Kind)
		}
	default:
		return fmt.Errorf("unknown recipient kind %q", r.Kind)
	}
	return nil
}

// RecordRoleRegistry reports whether a role exists on the site. Validation uses
// it for role recipients when the schema registry can answer.
type RecordRoleRegistry interface {
	RoleExists(string) bool
}

// NotificationInput is the typed notification.send input.
type NotificationInput struct {
	Channel         string                  `json:"channel"`
	RecipientFields []string                `json:"recipient_fields"`
	Recipients      []NotificationRecipient `json:"recipients"`
	StateField      string                  `json:"state_field"`
	Subject         string                  `json:"subject"`
	Message         string                  `json:"message"`
}

// Entries returns every recipient, with recipient_fields as field entries.
func (n NotificationInput) Entries() []NotificationRecipient {
	entries := make([]NotificationRecipient, 0, len(n.Recipients)+len(n.RecipientFields))
	entries = append(entries, n.Recipients...)
	for _, name := range n.RecipientFields {
		entries = append(entries, NotificationRecipient{Kind: RecipientKindField, Name: name})
	}
	return entries
}

var notificationInputKeys = map[string]bool{"channel": true, "recipient_fields": true, "recipients": true, "state_field": true, "subject": true, "message": true}

// ValidateNotificationInput checks a notification.send input at definition
// validation and publish time.
func ValidateNotificationInput(raw json.RawMessage) error {
	if err := validateNotificationKeys(raw); err != nil {
		return err
	}
	var config NotificationInput
	if err := json.Unmarshal(raw, &config); err != nil || !config.wellFormed() {
		return fmt.Errorf("notification channel, recipients, subject, or message is invalid")
	}
	return config.validateRecipients()
}

// validateNotificationKeys rejects a non-object input and any key the action does not accept.
func validateNotificationKeys(raw json.RawMessage) error {
	var value map[string]json.RawMessage
	if err := json.Unmarshal(raw, &value); err != nil || value == nil {
		return fmt.Errorf("notification action input must be an object")
	}
	for key := range value {
		if !notificationInputKeys[key] {
			return fmt.Errorf("unsupported notification input field %q", key)
		}
	}
	return nil
}

// wellFormed checks the channel, the message text and the state field.
func (n NotificationInput) wellFormed() bool {
	channelOK := n.Channel == "in_app" || n.Channel == "email" || n.Channel == "both"
	return channelOK && len(n.Subject) <= 200 && len(n.Message) <= 8192 && strings.TrimSpace(n.StateField) != ""
}

// validateRecipients checks the recipient count and each entry.
func (n NotificationInput) validateRecipients() error {
	if count := len(n.Entries()); count == 0 || count > MaxNotificationRecipients {
		return fmt.Errorf("notification needs between 1 and %d recipients", MaxNotificationRecipients)
	}
	for _, field := range n.RecipientFields {
		if strings.TrimSpace(field) == "" || strings.TrimSpace(field) != field {
			return fmt.Errorf("notification recipient field is invalid")
		}
	}
	for j, recipient := range n.Recipients {
		if err := recipient.Validate(); err != nil {
			return fmt.Errorf("notification recipient %d: %w", j, err)
		}
	}
	return nil
}
