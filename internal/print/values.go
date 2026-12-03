package print

import (
	"encoding/json"
	"fmt"
	"reflect"
	"strconv"
)

// Number is a decimal record value as templates see it: a float, so printf
// verbs, if (zero is false) and comparisons work, that prints as plain decimal
// text (1250.5, never 1.2505e+03).
type Number float64

func (n Number) String() string { return strconv.FormatFloat(float64(n), 'f', -1, 64) }

// templateValue returns v with every json.Number, at any depth of maps and
// slices, replaced by a Number. v itself is not modified.
func templateValue(v any) any {
	switch x := v.(type) {
	case json.Number:
		if f, err := x.Float64(); err == nil {
			return Number(f)
		}
		return x
	case map[string]any:
		out := make(map[string]any, len(x))
		for k, e := range x {
			out[k] = templateValue(e)
		}
		return out
	case []map[string]any:
		out := make([]map[string]any, len(x))
		for i, e := range x {
			out[i], _ = templateValue(e).(map[string]any) // a map stays a map
		}
		return out
	case []any:
		out := make([]any, len(x))
		for i, e := range x {
			out[i] = templateValue(e)
		}
		return out
	}
	return v
}

// asFloat reports v as a float64 when it is a number of any Go kind.
func asFloat(v any) (float64, bool) {
	if n, ok := v.(json.Number); ok {
		f, err := n.Float64()
		return f, err == nil
	}
	r := reflect.ValueOf(v)
	switch r.Kind() {
	case reflect.Int, reflect.Int8, reflect.Int16, reflect.Int32, reflect.Int64:
		return float64(r.Int()), true
	case reflect.Uint, reflect.Uint8, reflect.Uint16, reflect.Uint32, reflect.Uint64, reflect.Uintptr:
		return float64(r.Uint()), true
	case reflect.Float32, reflect.Float64:
		return r.Float(), true
	default:
		return 0, false
	}
}

// compare orders a and b: numerically when both are numbers (so 0 and 0.0
// compare equal), as text when both are strings.
func compare(a, b any) (int, error) {
	if x, ok := asFloat(a); ok {
		if y, ok := asFloat(b); ok {
			switch {
			case x < y:
				return -1, nil
			case x > y:
				return 1, nil
			}
			return 0, nil
		}
	}
	ra, rb := reflect.ValueOf(a), reflect.ValueOf(b)
	if ra.Kind() == reflect.String && rb.Kind() == reflect.String {
		sa, sb := ra.String(), rb.String()
		switch {
		case sa < sb:
			return -1, nil
		case sa > sb:
			return 1, nil
		}
		return 0, nil
	}
	return 0, fmt.Errorf("incompatible types for comparison: %T and %T", a, b)
}

// equal is eq for one pair: numbers by value, anything else by its printed
// text, so a template written against text (eq .qty "0") keeps working.
func equal(a, b any) bool {
	if c, err := compare(a, b); err == nil {
		return c == 0
	}
	return fmt.Sprint(a) == fmt.Sprint(b)
}

// comparisonFuncs replace the template builtins eq, ne, lt, le, gt and ge.
func comparisonFuncs() map[string]any {
	ordered := func(ok func(int) bool) func(a, b any) (bool, error) {
		return func(a, b any) (bool, error) {
			c, err := compare(a, b)
			return err == nil && ok(c), err
		}
	}
	return map[string]any{
		"eq": func(a any, bs ...any) bool {
			for _, b := range bs {
				if equal(a, b) {
					return true
				}
			}
			return false
		},
		"ne": func(a, b any) bool { return !equal(a, b) },
		"lt": ordered(func(c int) bool { return c < 0 }),
		"le": ordered(func(c int) bool { return c <= 0 }),
		"gt": ordered(func(c int) bool { return c > 0 }),
		"ge": ordered(func(c int) bool { return c >= 0 }),
	}
}
