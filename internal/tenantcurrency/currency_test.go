package tenantcurrency

import (
	"context"
	"errors"
	"testing"

	"github.com/DATA-DOG/go-sqlmock"
	kdb "github.com/asenawritescode/kora/internal/db"
)

func TestLoad(t *testing.T) {
	boom := errors.New("boom")
	tests := []struct {
		name    string
		stored  any // nil means no row
		err     error
		want    string
		wantErr error
	}{
		{name: "stored currency", stored: "UGX", want: "UGX"},
		{name: "no row takes the default", stored: nil, want: Default},
		{name: "empty value takes the default", stored: "", want: Default},
		{name: "read failure is wrapped", err: boom, wantErr: boom},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			database, mock, err := sqlmock.New()
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = database.Close() }) // test-only handle; Close errors cannot change the assertions
			query := mock.ExpectQuery("SELECT setting_value FROM _kora_site_setting WHERE site = \\? AND setting_key = \\?").
				WithArgs("s1", Key)
			switch {
			case tc.err != nil:
				query.WillReturnError(tc.err)
			case tc.stored == nil:
				query.WillReturnRows(sqlmock.NewRows([]string{"setting_value"}))
			default:
				query.WillReturnRows(sqlmock.NewRows([]string{"setting_value"}).AddRow(tc.stored))
			}
			got, err := Load(context.Background(), database, kdb.Resolve("mysql"), "s1")
			if tc.wantErr != nil {
				if !errors.Is(err, tc.wantErr) {
					t.Fatalf("Load error = %v, want %v", err, tc.wantErr)
				}
				return
			}
			if err != nil {
				t.Fatalf("Load: %v", err)
			}
			if got != tc.want {
				t.Fatalf("Load = %q, want %q", got, tc.want)
			}
			if err := mock.ExpectationsWereMet(); err != nil {
				t.Fatal(err)
			}
		})
	}
}
