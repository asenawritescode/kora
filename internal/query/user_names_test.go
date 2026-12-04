package query

import (
	"context"
	"database/sql"
	"strings"
	"testing"

	"github.com/asenawritescode/kora/internal/db"
	"github.com/asenawritescode/kora/internal/doctype"
	_ "github.com/mattn/go-sqlite3"
)

func userNamesReg() *doctype.Registry {
	reg := doctype.NewRegistry()
	reg.Register(&doctype.DocType{Name: "Till Session", Fields: []doctype.Field{
		{Fieldname: "cashier", Fieldtype: "User"},
		{Fieldname: "approver", Fieldtype: "Link", Options: "User"},
		{Fieldname: "register", Fieldtype: "Link", Options: "Register"},
		{Fieldname: "cashier_name", Fieldtype: "Data"},
		{Fieldname: "status", Fieldtype: "Select"},
	}})
	return reg
}

const userNamesYAML = `
name: my_session
module_owner_id: pos.core
capability: pos.till
operation: my_session
source: Till Session
permission: read
scope: tenant
fields: [name, cashier, status]
user_names: [cashier]
`

func TestParseUserNames(t *testing.T) {
	tests := []struct {
		name, yaml, wantErr string
	}{
		{"valid", userNamesYAML, ""},
		{"owner column", strings.Replace(strings.Replace(userNamesYAML, "[name, cashier, status]", "[name, owner]", 1), "[cashier]", "[owner]", 1), ""},
		{"modified_by column", strings.Replace(strings.Replace(userNamesYAML, "[name, cashier, status]", "[name, modified_by]", 1), "[cashier]", "[modified_by]", 1), ""},
		{"link to User", strings.Replace(strings.Replace(userNamesYAML, "cashier, status", "approver", 1), "[cashier]", "[approver]", 1), ""},
		{"field not selected", strings.Replace(userNamesYAML, "[cashier]", "[approver]", 1), "not in fields"},
		{"not a user field", strings.Replace(strings.Replace(userNamesYAML, "cashier, status", "register", 1), "[cashier]", "[register]", 1), "not a User field"},
		{"name key collides", strings.Replace(userNamesYAML, "cashier, status", "cashier, cashier_name", 1), "collides"},
		{"listed twice", strings.Replace(userNamesYAML, "[cashier]", "[cashier, cashier]", 1), "collides"},
		{"with aggregates", strings.Replace(userNamesYAML, "fields: [name, cashier, status]", "group_by: [cashier]\naggregates: [{name: n, fn: count}]", 1), "group_by or aggregates"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			d, err := Parse([]byte(tc.yaml), userNamesReg())
			if tc.wantErr == "" {
				if err != nil {
					t.Fatal(err)
				}
				if got := d.OutputFields(); got[len(got)-1] != d.UserNames[len(d.UserNames)-1]+"_name" {
					t.Fatalf("output fields %v lack the name key", got)
				}
				return
			}
			if err == nil || !strings.Contains(err.Error(), tc.wantErr) || !strings.Contains(err.Error(), ErrInvalidDefinition) {
				t.Fatalf("err = %v, want %q", err, tc.wantErr)
			}
		})
	}
}

func TestBuildUserNames(t *testing.T) {
	plain := &Definition{Source: "Till Session", Fields: []string{"name", "cashier"}, Limit: 2, OwnerField: "cashier"}
	named := &Definition{Source: "Till Session", Fields: []string{"name", "cashier", "approver"}, UserNames: []string{"cashier", "approver"}, Limit: 2, OwnerField: "cashier",
		Sort: []Sort{{Field: "creation", Dir: "desc"}}}
	tests := []struct {
		name string
		d    *Definition
		dl   db.Dialect
		want string
	}{
		{"no user_names is unchanged", plain, db.MySQL(),
			"SELECT `name`, `cashier`, `name` FROM `tabTill Session` WHERE `cashier` = ? ORDER BY `name` ASC LIMIT 3"},
		{"no user_names is unchanged on postgres", plain, db.Resolve("postgres"),
			`SELECT "name", "cashier", "name" FROM "tabTill Session" WHERE "cashier" = $1 ORDER BY "name" ASC LIMIT 3`},
		{"mysql", named, db.MySQL(),
			"SELECT `s`.`name`, `s`.`cashier`, `s`.`approver`, `s`.`creation`, `s`.`name`, NULLIF(`u0`.`full_name`, ''), NULLIF(`u1`.`full_name`, '') " +
				"FROM `tabTill Session` `s` LEFT JOIN `_kora_user` `u0` ON `u0`.`name` = `s`.`cashier` LEFT JOIN `_kora_user` `u1` ON `u1`.`name` = `s`.`approver` " +
				"WHERE `s`.`cashier` = ? ORDER BY `s`.`creation` DESC, `s`.`name` ASC LIMIT 3"},
		{"postgres", named, db.Resolve("postgres"),
			`SELECT "s"."name", "s"."cashier", "s"."approver", "s"."creation", "s"."name", NULLIF("u0"."full_name", ''), NULLIF("u1"."full_name", '') ` +
				`FROM "tabTill Session" "s" LEFT JOIN "_kora_user" "u0" ON "u0"."name" = "s"."cashier" LEFT JOIN "_kora_user" "u1" ON "u1"."name" = "s"."approver" ` +
				`WHERE "s"."cashier" = $1 ORDER BY "s"."creation" DESC, "s"."name" ASC LIMIT 3`},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			q, _, _, err := Build(tc.d, tc.dl, Request{Actor: "a"})
			if err != nil {
				t.Fatal(err)
			}
			if q != tc.want {
				t.Fatalf("got  %s\nwant %s", q, tc.want)
			}
		})
	}
}

func TestRunUserNames(t *testing.T) {
	conn, err := sql.Open("sqlite3", ":memory:")
	if err != nil {
		t.Skip(err)
	}
	defer conn.Close()
	conn.SetMaxOpenConns(1)
	for _, s := range []string{
		"CREATE TABLE `tabTill Session` (name TEXT, cashier TEXT, approver TEXT, creation TEXT)",
		"CREATE TABLE `_kora_user` (name TEXT PRIMARY KEY, full_name TEXT NOT NULL DEFAULT '')",
		"INSERT INTO `_kora_user` VALUES ('joseph', 'Joseph K.'), ('blank', ''), ('amina', 'Amina W.')",
		"INSERT INTO `tabTill Session` VALUES ('T1','joseph','amina','2026-01-01'),('T2','blank','gone','2026-01-02'),('T3','nobody',NULL,'2026-01-03')",
	} {
		if _, err := conn.Exec(s); err != nil {
			t.Fatal(err)
		}
	}
	d := &Definition{Source: "Till Session", Fields: []string{"name", "cashier", "approver"}, UserNames: []string{"cashier", "approver"}, Limit: 2,
		Sort: []Sort{{Field: "creation"}}}
	req := Request{FullRead: true}
	var rows []map[string]any
	for range 3 {
		p, err := Run(context.Background(), conn, db.Resolve("libsql"), d, req)
		if err != nil {
			t.Fatal(err)
		}
		rows = append(rows, p.Rows...)
		if p.Next == nil {
			break
		}
		req.Cursor = p.Next
	}
	want := []map[string]any{
		{"name": "T1", "cashier": "joseph", "approver": "amina", "cashier_name": "Joseph K.", "approver_name": "Amina W."},
		{"name": "T2", "cashier": "blank", "approver": "gone", "cashier_name": nil, "approver_name": nil},
		{"name": "T3", "cashier": "nobody", "approver": nil, "cashier_name": nil, "approver_name": nil},
	}
	if len(rows) != len(want) {
		t.Fatalf("rows = %v", rows)
	}
	for i, w := range want {
		for k, v := range w {
			if rows[i][k] != v {
				t.Errorf("row %d %s = %v, want %v", i, k, rows[i][k], v)
			}
		}
		if len(rows[i]) != len(w) {
			t.Errorf("row %d has keys %v", i, rows[i])
		}
	}
}
