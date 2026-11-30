package script

import (
	"context"
	"errors"
	"strings"
	"testing"
)

// currencyProvider answers SiteCurrency with a fixed code or error.
type currencyProvider struct {
	NoopProvider
	code string
	err  error
}

func (p currencyProvider) SiteCurrency() (string, error) { return p.code, p.err }

func TestKoraSiteCurrency(t *testing.T) {
	boom := errors.New("boom")
	tests := []struct {
		name     string
		provider KoraProvider
		want     any
		wantErr  string
	}{
		{name: "stored shop currency", provider: currencyProvider{code: "UGX"}, want: "UGX"},
		{name: "provider without currency reader", provider: plainProvider{}, want: "KES"},
		{name: "no provider", provider: nil, want: "KES"},
		{name: "read failure throws", provider: currencyProvider{err: boom}, wantErr: "kora.siteCurrency() failed: boom"},
	}
	runner := NewEmbeddedRunner(DefaultEmbeddedConfig())
	t.Cleanup(func() { _ = runner.Close() }) // test-only runner; Close errors cannot change the assertions
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			result, err := runner.Execute(context.Background(), ExecuteRequest{
				Script:   `return {result: kora.siteCurrency()};`,
				Provider: tc.provider,
			})
			if tc.wantErr != "" {
				if err == nil || !strings.Contains(err.Error(), tc.wantErr) {
					t.Fatalf("kora.siteCurrency() error = %v, want %q", err, tc.wantErr)
				}
				return
			}
			if err != nil {
				t.Fatalf("Execute: %v", err)
			}
			if result.Result != tc.want {
				t.Fatalf("kora.siteCurrency() = %v, want %v", result.Result, tc.want)
			}
		})
	}
}
