package engine

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/asenawritescode/kora/internal/workflow"
)

type fakeNotificationDirectory struct {
	users []notificationUser
	err   error
	calls int
}

func (f *fakeNotificationDirectory) SiteUsers(context.Context, string) ([]notificationUser, error) {
	f.calls++
	return f.users, f.err
}

func notificationTestUsers() []notificationUser {
	return []notificationUser{
		{Name: "ana@example.test", Email: "ana@example.test", Enabled: true, Roles: []string{"Accountant"}},
		{Name: "ben@example.test", Email: "ben@example.test", Enabled: true, Roles: []string{"Accountant", "Sales"}},
		{Name: "cy@example.test", Email: "cy@example.test", Enabled: false, Roles: []string{"Accountant"}},
		{Name: "dee@example.test", Email: "", Enabled: true, Roles: []string{"Sales"}},
	}
}

func targetNames(targets []notificationTarget) string {
	names := make([]string, 0, len(targets))
	for _, target := range targets {
		names = append(names, target.inApp)
	}
	return strings.Join(names, ",")
}

func TestResolveNotificationTargets(t *testing.T) {
	data := map[string]string{"owner": "ana@example.test", "contact_email": "ben@example.test", "blank": "  "}
	tests := []struct {
		name      string
		entries   []workflow.NotificationRecipient
		email     bool
		wantInApp string
		wantEmpty string
	}{
		{
			name:      "record creator and role de-duplicated by user",
			entries:   []workflow.NotificationRecipient{{Kind: workflow.RecipientKindRole, Name: "Accountant"}, {Kind: workflow.RecipientKindRecordCreator}},
			wantInApp: "ana@example.test,ben@example.test",
			wantEmpty: "record creator",
		},
		{
			name:      "field matching a user email keeps the user target",
			entries:   []workflow.NotificationRecipient{{Kind: workflow.RecipientKindField, Name: "contact_email"}, {Kind: workflow.RecipientKindUser, ID: "ben@example.test"}},
			wantInApp: "ben@example.test",
			wantEmpty: `field "contact_email"`,
		},
		{
			name:      "disabled user and disabled role members are excluded",
			entries:   []workflow.NotificationRecipient{{Kind: workflow.RecipientKindUser, ID: "cy@example.test"}, {Kind: workflow.RecipientKindRole, Name: "Accountant"}},
			wantInApp: "ana@example.test,ben@example.test",
			wantEmpty: `user "cy@example.test"`,
		},
		{
			name:      "unknown user and blank field are reported empty",
			entries:   []workflow.NotificationRecipient{{Kind: workflow.RecipientKindUser, ID: "ghost"}, {Kind: workflow.RecipientKindField, Name: "blank"}, {Kind: workflow.RecipientKindRecordCreator}},
			wantInApp: "ana@example.test",
			wantEmpty: `user "ghost",field "blank"`,
		},
		{
			name:      "email channel skips users without an address",
			entries:   []workflow.NotificationRecipient{{Kind: workflow.RecipientKindRole, Name: "Sales"}},
			email:     true,
			wantInApp: "ben@example.test",
			wantEmpty: "",
		},
		{
			name:      "nothing resolves",
			entries:   []workflow.NotificationRecipient{{Kind: workflow.RecipientKindRole, Name: "Nobody"}, {Kind: workflow.RecipientKindField, Name: "missing"}},
			wantInApp: "",
			wantEmpty: `role "Nobody",field "missing"`,
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			directory := &fakeNotificationDirectory{users: notificationTestUsers()}
			targets, empty, err := resolveNotificationTargets(context.Background(), directory, notificationAudience{site: "shop", entries: tc.entries, data: data, email: tc.email})
			if err != nil {
				t.Fatalf("resolve error = %v", err)
			}
			if got := targetNames(targets); got != tc.wantInApp {
				t.Fatalf("targets = %q, want %q", got, tc.wantInApp)
			}
			if got := strings.Join(empty, ","); got != tc.wantEmpty {
				t.Fatalf("empty = %q, want %q", got, tc.wantEmpty)
			}
		})
	}
}

func TestResolveNotificationTargetsSkipsDirectoryForFieldOnly(t *testing.T) {
	directory := &fakeNotificationDirectory{users: notificationTestUsers()}
	entries := []workflow.NotificationRecipient{{Kind: workflow.RecipientKindField, Name: "contact_email"}}
	targets, _, err := resolveNotificationTargets(context.Background(), directory, notificationAudience{site: "shop", entries: entries, data: map[string]string{"contact_email": "x@example.test"}})
	if err != nil || len(targets) != 1 || directory.calls != 0 {
		t.Fatalf("field-only resolve: targets=%d calls=%d err=%v, want 1 target and no directory call", len(targets), directory.calls, err)
	}
}

func TestResolveNotificationTargetsReportsDirectoryFailure(t *testing.T) {
	failure := errors.New("database down")
	directory := &fakeNotificationDirectory{err: failure}
	entries := []workflow.NotificationRecipient{{Kind: workflow.RecipientKindRecordCreator}}
	if _, _, err := resolveNotificationTargets(context.Background(), directory, notificationAudience{site: "shop", entries: entries, data: map[string]string{"owner": "ana@example.test"}}); !errors.Is(err, failure) {
		t.Fatalf("resolve error = %v, want directory failure", err)
	}
}
