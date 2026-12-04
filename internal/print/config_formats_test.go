package print

import (
	"encoding/json"
	"flag"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

var updateGolden = flag.Bool("update", false, "rewrite golden files")

// configFormatData mirrors what the print endpoint passes: decimals arrive as
// json.Number, including zero and negative values.
func configFormatData() Data {
	n := func(s string) json.Number { return json.Number(s) }
	line := map[string]any{"item_title": "Tea", "product": "TEA-1", "quantity": n("2"), "amount": n("240.5"), "line_total": n("240.5")}
	free := map[string]any{"item_title": "Sample", "product": "SMP-1", "quantity": n("1"), "amount": n("0"), "line_total": n("0")}
	pay := func(method, account, verification, count, total string) map[string]any {
		return map[string]any{"method": method, "payment_account": account, "verification": verification, "payment_count": n(count), "total": n(total)}
	}
	return Data{
		Tenant: map[string]any{"name": "Corner Shop"},
		Now:    time.Date(2026, 12, 3, 9, 30, 0, 0, time.UTC),
		Doc: map[string]any{
			"name": "DOC-0001", "total": n("1240.5"),
			"items":         []map[string]any{line, free},
			"payments":      []map[string]any{{"method": "Cash", "amount": n("1000")}, {"method": "Card", "amount": n("240.5")}},
			"opening_float": n("500"), "expected_cash": n("12345.678"), "closing_count": n("12300"), "variance": n("-45.678"),
			"z_number": "Z-0007", "register": "REG-1", "cashier": "Wanjiru", "creation": "2026-12-03 06:00:00", "closed_at": "2026-12-03 09:29:00",
			"difference_reason": "Wrong change given", "left_in_drawer": n("2000"), "taken_out": n("10300"),
		},
		Queries: map[string][]map[string]any{
			"by_method":  {pay("Cash", "", "", "3", "1500"), pay("Card", "", "", "1", "240.5")},
			"refunds":    {pay("Cash", "", "", "1", "-20")},
			"sales":      {{"sale_count": n("4"), "gross": n("1740.5")}},
			"payouts":    {{"reason": "Transport", "payout_count": n("2"), "total": n("300")}},
			"by_account": {pay("Mobile", "Till 1", "manually_recorded", "2", "0"), pay("Card", "Bank", "verified", "1", "99.99")},
		},
	}
}

// TestConfigFormatsGolden renders every print format shipped under config/
// (parked packs aside) as text and html; the output must not change unless a format does.
func TestConfigFormatsGolden(t *testing.T) {
	var paths []string
	walkErr := filepath.WalkDir("../../config", func(p string, d fs.DirEntry, err error) error {
		if err == nil && d.IsDir() && d.Name() == "_parked" {
			return filepath.SkipDir
		}
		if err == nil && !d.IsDir() && filepath.Base(filepath.Dir(p)) == "print_formats" && strings.HasSuffix(p, ".yaml") {
			paths = append(paths, p)
		}
		return err
	})
	if walkErr != nil || len(paths) == 0 {
		t.Fatalf("no config print formats (err=%v)", walkErr)
	}
	var b strings.Builder
	for _, p := range paths {
		raw, err := os.ReadFile(p)
		if err != nil {
			t.Fatal(err)
		}
		f, err := Load(raw)
		if err != nil {
			t.Fatalf("%s: %v", p, err)
		}
		opt := Options{Currency: "KES", Precision: 2}
		txt, err := f.RenderText(configFormatData(), opt)
		if err != nil {
			t.Fatalf("%s text: %v", p, err)
		}
		html, err := f.RenderHTML(configFormatData(), opt)
		if err != nil {
			t.Fatalf("%s html: %v", p, err)
		}
		b.WriteString("=== " + filepath.ToSlash(p) + " (text)\n" + txt + "=== (html)\n" + html + "\n")
	}
	golden := "testdata/config_formats.golden"
	if *updateGolden {
		if writeErr := os.WriteFile(golden, []byte(b.String()), 0o600); writeErr != nil {
			t.Fatal(writeErr)
		}
	}
	want, err := os.ReadFile(golden)
	if err != nil {
		t.Fatal(err)
	}
	if b.String() != string(want) {
		t.Errorf("config formats render changed:\n%s", b.String())
	}
}
