package engine

import (
	"context"
	"database/sql"
	"fmt"
	"strings"

	"github.com/asenawritescode/kora/internal/db"
	"github.com/asenawritescode/kora/internal/workflow"
)

// notificationUser is one _kora_user row as notification delivery reads it.
type notificationUser struct {
	Name    string
	Email   string
	Enabled bool
	Roles   []string
}

// notificationDirectory lists the users of one site. The notification action
// resolves recipients through it; tests supply a fake.
type notificationDirectory interface {
	SiteUsers(ctx context.Context, site string) ([]notificationUser, error)
}

type siteUserDirectory struct {
	database *sql.DB
	dialect  db.Dialect
}

func (d siteUserDirectory) SiteUsers(ctx context.Context, site string) ([]notificationUser, error) {
	rows, err := d.database.QueryContext(ctx, db.Rebind(d.dialect, `SELECT name, email, enabled, COALESCE(roles, '') FROM _kora_user WHERE site = ? ORDER BY name`), site)
	if err != nil {
		return nil, fmt.Errorf("load site users for notification: %w", err)
	}
	defer rows.Close()
	var users []notificationUser
	for rows.Next() {
		var user notificationUser
		var roles string
		if err := rows.Scan(&user.Name, &user.Email, &user.Enabled, &roles); err != nil {
			return nil, fmt.Errorf("read site user for notification: %w", err)
		}
		user.Roles = splitNotificationRoles(roles)
		users = append(users, user)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterate site users for notification: %w", err)
	}
	return users, nil
}

func splitNotificationRoles(raw string) []string {
	return strings.FieldsFunc(raw, func(r rune) bool { return r == ',' || r == '\n' })
}

// notificationTarget is one person a notification reaches. inApp is the
// in-app recipient value; address is the email address for the email channel.
type notificationTarget struct {
	inApp   string
	address string
}

// notificationResolver turns a recipients list into de-duplicated targets.
// Named entries (user, record creator, role) resolve before field entries, so
// a user reached both ways is kept under the user name.
type notificationResolver struct {
	email   bool
	fields  map[string]string
	creator string
	users   []notificationUser
	byName  map[string]notificationUser
	seen    map[string]bool
	targets []notificationTarget
	// empty names each entry that added no new target, for the recipient.empty message.
	empty []string
}

// notificationAudience is who a notification may reach and the record it is about.
type notificationAudience struct {
	site    string
	entries []workflow.NotificationRecipient
	data    map[string]string
	email   bool
}

func resolveNotificationTargets(ctx context.Context, directory notificationDirectory, audience notificationAudience) ([]notificationTarget, []string, error) {
	entries := audience.entries
	resolver := &notificationResolver{email: audience.email, fields: audience.data, creator: audience.data["owner"], byName: map[string]notificationUser{}, seen: map[string]bool{}}
	if needsNotificationUsers(entries) {
		if directory == nil {
			return nil, nil, fmt.Errorf("notification user directory is unavailable")
		}
		users, err := directory.SiteUsers(ctx, audience.site)
		if err != nil {
			return nil, nil, err
		}
		resolver.users = users
		for _, user := range users {
			resolver.byName[user.Name] = user
		}
	}
	for _, entry := range entries {
		if entry.Kind != workflow.RecipientKindField {
			resolver.addEntry(entry)
		}
	}
	for _, entry := range entries {
		if entry.Kind == workflow.RecipientKindField {
			resolver.addEntry(entry)
		}
	}
	return resolver.targets, resolver.empty, nil
}

func needsNotificationUsers(entries []workflow.NotificationRecipient) bool {
	for _, entry := range entries {
		if entry.Kind != workflow.RecipientKindField {
			return true
		}
	}
	return false
}

func (r *notificationResolver) addEntry(entry workflow.NotificationRecipient) {
	before := len(r.targets)
	switch entry.Kind {
	case workflow.RecipientKindUser:
		r.addNamed(entry.ID)
	case workflow.RecipientKindRecordCreator:
		r.addNamed(r.creator)
	case workflow.RecipientKindRole:
		for _, user := range r.users {
			if user.Enabled && hasNotificationRole(user, entry.Name) {
				r.addUser(user)
			}
		}
	case workflow.RecipientKindField:
		r.addField(r.fields[entry.Name])
	}
	if len(r.targets) == before {
		r.empty = append(r.empty, describeNotificationEntry(entry))
	}
}

func (r *notificationResolver) addNamed(name string) {
	if user, ok := r.byName[name]; ok && user.Enabled {
		r.addUser(user)
	}
}

func (r *notificationResolver) addUser(user notificationUser) {
	address := strings.ToLower(strings.TrimSpace(user.Email))
	key := "user:" + user.Name
	if r.seen[key] || (address != "" && r.seen[address]) {
		return
	}
	if r.email && address == "" {
		return
	}
	r.seen[key] = true
	if address != "" {
		r.seen[address] = true
	}
	r.targets = append(r.targets, notificationTarget{inApp: user.Name, address: strings.TrimSpace(user.Email)})
}

func (r *notificationResolver) addField(value string) {
	value = strings.TrimSpace(value)
	key := strings.ToLower(value)
	if value == "" || r.seen[key] {
		return
	}
	r.seen[key] = true
	r.targets = append(r.targets, notificationTarget{inApp: value, address: value})
}

func hasNotificationRole(user notificationUser, role string) bool {
	for _, held := range user.Roles {
		if held == role {
			return true
		}
	}
	return false
}

func describeNotificationEntry(entry workflow.NotificationRecipient) string {
	switch entry.Kind {
	case workflow.RecipientKindUser:
		return fmt.Sprintf("user %q", entry.ID)
	case workflow.RecipientKindRole, workflow.RecipientKindField:
		return fmt.Sprintf("%s %q", entry.Kind, entry.Name)
	default:
		return "record creator"
	}
}
