package print

import (
	"encoding/json"
	"os"
	"strings"
	"testing"
	"time"
)

const slip = `name: slip
for: {record: Purchase Request}
paper: %s
text: |
  {{ center .doc.title }}
  {{ line }}
  {{ left 10 "Tea" }}{{ right 8 (num .doc.qty) }}
  {{ right 12 (money .doc.total) }}
`

func render(t *testing.T, paper string, opt Options) string {
	t.Helper()
	f, err := Load([]byte(strings.Replace(slip, "%s", paper, 1)))
	if err != nil {
		t.Fatal(err)
	}
	out, err := f.RenderText(Data{Doc: map[string]any{"title": "Shop", "qty": 1200, "total": 1250.75}, Now: time.Unix(0, 0)}, opt)
	if err != nil {
		t.Fatal(err)
	}
	return out
}

func TestGolden(t *testing.T) {
	for _, paper := range []string{"thermal_58", "thermal_80"} {
		got := render(t, paper, Options{Currency: "KES", Precision: 2})
		want, err := os.ReadFile("testdata/" + paper + ".golden")
		if err != nil {
			t.Fatal(err)
		}
		if got != string(want) {
			t.Errorf("%s mismatch:\n%q\nwant\n%q", paper, got, want)
		}
		for _, l := range strings.Split(strings.TrimRight(got, "\n"), "\n") {
			if len(l) > Columns(paper) {
				t.Errorf("line over width: %q", l)
			}
		}
	}
}

func TestMoneyPrecision(t *testing.T) {
	if got := render(t, "thermal_58", Options{Currency: "KES", Precision: 0}); !strings.Contains(got, "KES 1,251") {
		t.Errorf("0dp: %q", got)
	}
	if got := render(t, "thermal_58", Options{Currency: "KES", Precision: 2}); !strings.Contains(got, "KES 1,250.75") {
		t.Errorf("2dp: %q", got)
	}
}

func TestTruncate(t *testing.T) {
	f, _ := Load([]byte("name: a\nfor: {record: X}\npaper: thermal_58\ntext: '{{ left 5 \"abcdefgh\" }}|'\n"))
	out, _ := f.RenderText(Data{}, Options{})
	if out != "abcde|" {
		t.Errorf("got %q", out)
	}
}

func TestLoadRejects(t *testing.T) {
	cases := map[string]string{
		"unknown func": "name: a\nfor: {record: X}\npaper: a4\ntext: '{{ call .x }}'\n",
		"bad paper":    "name: a\nfor: {record: X}\npaper: letter\ntext: x\n",
		"unknown key":  "name: a\nfor: {record: X}\npaper: a4\ntext: x\nbogus: 1\n",
		"no target":    "name: a\npaper: a4\ntext: x\n",
		"bad syntax":   "name: a\nfor: {record: X}\npaper: a4\ntext: '{{ if }}'\n",
		"too large":    "name: a\nfor: {record: X}\npaper: a4\ntext: '" + strings.Repeat("x", MaxTemplateBytes+1) + "'\n",
	}
	for name, y := range cases {
		_, err := Load([]byte(y))
		if err == nil || !strings.Contains(err.Error(), ErrTemplateInvalid) {
			t.Errorf("%s: err=%v", name, err)
		}
	}
}

func TestOutputLimit(t *testing.T) {
	f, _ := Load([]byte("name: a\nfor: {record: X}\npaper: a4\ntext: '{{ range $i := .doc.n }}{{ repeat 1000 \"x\" }}{{ end }}'\n"))
	n := make([]int, 300)
	_, err := f.RenderText(Data{Doc: map[string]any{"n": n}}, Options{})
	if err == nil || !strings.Contains(err.Error(), ErrRenderFailed) {
		t.Errorf("err=%v", err)
	}
}

// TestNumericValues: decimals arriving as json.Number behave as numbers in
// printf, if, comparisons and the number helpers.
func TestNumericValues(t *testing.T) {
	doc := map[string]any{
		"zero": json.Number("0"), "qty": json.Number("8517.37"), "neg": json.Number("-1234.5"),
		"tiny": json.Number("-0.001"), "count": int64(3), "big": json.Number("12345678"),
		"rows": []map[string]any{{"v": json.Number("2.5")}}, "list": []any{json.Number("0")},
	}
	for _, tc := range []struct{ tmpl, want string }{
		{`{{ printf "%.4f" .doc.qty }}`, "8517.3700"},
		{`{{ if .doc.zero }}y{{ else }}n{{ end }}{{ if .doc.qty }}y{{ end }}`, "ny"},
		{`{{ eq .doc.zero 0 }} {{ eq .doc.zero 0.0 }} {{ eq .doc.zero "0" }} {{ ne .doc.qty 1 }}`, "true true true true"},
		{`{{ gt .doc.qty 100 }} {{ lt .doc.neg 0 }} {{ ge .doc.count 3 }} {{ le .doc.count 2.5 }}`, "true true true false"},
		{`{{ eq "a" "b" "a" }} {{ lt "a" "b" }}`, "true true"},
		{`{{ .doc.qty }} {{ .doc.big }} {{ .doc.count }}`, "8517.37 12345678 3"},
		{`{{ fixed 3 .doc.qty }}|{{ fixed 0 .doc.qty }}|{{ fixed 2 .doc.count }}|{{ fixed 3 "x" }}`, "8,517.370|8,517|3.00|x"},
		{`{{ num .doc.neg }}|{{ money .doc.neg }}|{{ fixed 1 .doc.neg }}`, "-1,234.5|KES -1,234.50|-1,234.5"},
		{`{{ money .doc.tiny }}|{{ fixed 1 .doc.tiny }}|{{ num .doc.tiny }}`, "KES 0.00|0.0|-0.001"},
		{`{{ range .doc.rows }}{{ printf "%.1f" .v }}{{ end }}{{ range .doc.list }}{{ if . }}y{{ else }}n{{ end }}{{ end }}`, "2.5n"},
	} {
		f, err := Load([]byte("name: a\nfor: {record: X}\npaper: a4\ntext: '" + tc.tmpl + "'\n"))
		if err != nil {
			t.Fatalf("%s: %v", tc.tmpl, err)
		}
		got, err := f.RenderText(Data{Doc: doc}, Options{Currency: "KES", Precision: 2})
		if err != nil || got != tc.want {
			t.Errorf("%s = %q (err %v), want %q", tc.tmpl, got, err, tc.want)
		}
	}
	if _, ok := doc["qty"].(json.Number); !ok {
		t.Error("render modified the caller's data")
	}
}

// TestCompareIncompatible: ordering a number against text is a render error,
// as with the builtin.
func TestCompareIncompatible(t *testing.T) {
	f, _ := Load([]byte("name: a\nfor: {record: X}\npaper: a4\ntext: '{{ lt .doc.x \"a\" }}'\n"))
	if _, err := f.RenderText(Data{Doc: map[string]any{"x": json.Number("1")}}, Options{}); err == nil {
		t.Fatal("want error")
	}
}
