// Package print defines print-format templates and renders them to text.
//
// Templates read .doc, .receipt, .tenant, .now and .queries. Decimal values
// are numbers: printf "%.3f" works, a zero is false in if, and eq, ne, lt,
// le, gt and ge compare numbers by value (eq .qty 0 and eq .qty 0.0 agree).
// Helpers, beside the allowed builtins:
//
//	left N v / right N v   pad or cut v to N characters
//	center v, line         centre on the paper width; a full-width rule
//	upper v, repeat N s    upper case; s repeated N times
//	num v                  thousands separators, natural decimals: 8,517.37
//	fixed N v              thousands separators, exactly N decimals (0-10):
//	                       fixed 3 8517.37 = 8,517.370
//	money v                fixed at the tenant's precision, currency prefix
//	date v                 2006-01-02 15:04
//
// num, fixed and money print negatives with a leading minus (-1,234.50)
// and never print a negative zero.
package print

import (
	"encoding/json"
	"fmt"
	"strings"
	"text/template"
	"text/template/parse"

	"gopkg.in/yaml.v3"
)

// Limits from spec D3.
const (
	MaxTemplateBytes = 32 * 1024
	MaxOutputBytes   = 256 * 1024
)

// ErrTemplateInvalid is the load-time error code.
const ErrTemplateInvalid = "print.template_invalid"

// ErrRenderFailed is the render-time error code.
const ErrRenderFailed = "print.render_failed"

// Target says what a format prints: a record or an operation receipt.
type Target struct {
	Record    string `yaml:"record,omitempty" json:"record,omitempty"`
	Operation string `yaml:"operation,omitempty" json:"operation,omitempty"`
	// Doc names the DocType of the record in receipt.output.reference.
	Doc string `yaml:"doc,omitempty" json:"doc,omitempty"`
}

// Format is one print_formats/*.yaml document.
type Format struct {
	Name  string `yaml:"name" json:"name"`
	For   Target `yaml:"for" json:"for"`
	Paper string `yaml:"paper" json:"paper"`
	Text  string `yaml:"text" json:"text"`
	HTML  string `yaml:"html,omitempty" json:"html,omitempty"`
	// Queries run published queries under the viewer's permissions; templates
	// read the rows as .queries.<key>.
	Queries map[string]QuerySpec `yaml:"queries,omitempty" json:"queries,omitempty"`

	tmpl *template.Template
}

// Columns returns the text width for a paper value (0 for a4/unknown).
func Columns(paper string) int {
	switch paper {
	case "thermal_58":
		return 32
	case "thermal_80":
		return 48
	case "a4":
		return 80
	}
	return 0
}

// Load parses strict YAML and validates the format.
func Load(data []byte) (*Format, error) {
	var f Format
	dec := yaml.NewDecoder(strings.NewReader(string(data)))
	dec.KnownFields(true)
	if err := dec.Decode(&f); err != nil {
		return nil, invalid("yaml: %v", err)
	}
	if f.Name == "" {
		return nil, invalid("name required")
	}
	if (f.For.Record == "") == (f.For.Operation == "") {
		return nil, invalid("for needs exactly one of record or operation")
	}
	if f.For.Doc != "" && f.For.Operation == "" {
		return nil, invalid("for.doc requires operation")
	}
	if err := validateQueries(f.Queries); err != nil {
		return nil, err
	}
	if Columns(f.Paper) == 0 {
		return nil, invalid("unknown paper %q", f.Paper)
	}
	if len(f.Text) > MaxTemplateBytes || len(f.HTML) > MaxTemplateBytes {
		return nil, invalid("template exceeds %d bytes", MaxTemplateBytes)
	}
	t, err := template.New(f.Name).Funcs(funcMap(Columns(f.Paper), Options{})).Parse(f.Text)
	if err != nil {
		return nil, invalid("%v", err)
	}
	if name := forbiddenIdent(t); name != "" {
		return nil, invalid("function %q not allowed", name)
	}
	f.tmpl = t
	return &f, nil
}

// Encode serialises a format for a config snapshot.
func Encode(f *Format) (json.RawMessage, error) {
	return json.Marshal(f)
}

// Decode parses a snapshot entry; JSON is valid YAML, so it reuses Load.
func Decode(raw json.RawMessage) (*Format, error) {
	return Load(raw)
}

func invalid(format string, a ...any) error {
	return fmt.Errorf("%s: %w", ErrTemplateInvalid, fmt.Errorf(format, a...))
}

// allowedBuiltins are the text/template builtins kept; call, html, js,
// urlquery and slice are rejected.
var allowedBuiltins = map[string]bool{
	"and": true, "or": true, "not": true, "eq": true, "ne": true, "lt": true,
	"le": true, "gt": true, "ge": true, "len": true, "index": true,
	"print": true, "printf": true, "println": true,
}

func forbiddenIdent(t *template.Template) string {
	for _, tt := range t.Templates() {
		if tt.Tree == nil {
			continue
		}
		if n := walkIdent(tt.Tree.Root, funcMap(1, Options{})); n != "" {
			return n
		}
	}
	return ""
}

func walkIdent(n parse.Node, own template.FuncMap) string {
	var bad string
	var visit func(parse.Node)
	visit = func(n parse.Node) {
		if n == nil || bad != "" {
			return
		}
		switch v := n.(type) {
		case *parse.ListNode:
			if v == nil {
				return
			}
			for _, c := range v.Nodes {
				visit(c)
			}
		case *parse.ActionNode:
			visit(v.Pipe)
		case *parse.PipeNode:
			if v == nil {
				return
			}
			for _, c := range v.Cmds {
				visit(c)
			}
		case *parse.CommandNode:
			for _, a := range v.Args {
				visit(a)
			}
		case *parse.IdentifierNode:
			if _, ok := own[v.Ident]; !ok && !allowedBuiltins[v.Ident] {
				bad = v.Ident
			}
		case *parse.IfNode:
			visit(v.Pipe)
			visit(v.List)
			visit(v.ElseList)
		case *parse.RangeNode:
			visit(v.Pipe)
			visit(v.List)
			visit(v.ElseList)
		case *parse.WithNode:
			visit(v.Pipe)
			visit(v.List)
			visit(v.ElseList)
		}
	}
	visit(n)
	return bad
}
