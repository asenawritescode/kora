package kernel

import "testing"

func TestOptionalForEachRunsNoTimesWhenListOmitted(t *testing.T) {
	const head = "name: pos.test_optional\nversion: 1\ninput:\n  record: Sale\ntransaction:\n  - for_each: $input.items\n"
	items := []any{map[string]any{"quantity": "1"}, map[string]any{"quantity": "2"}}
	const tail = "    update:\n      record: Stock Entry\n      where: {remarks: $item.quantity}\n      message: No entry for that quantity\n      values:\n        quantity: $item.quantity\n"
	tests := []struct {
		name     string
		optional string
		input    map[string]any
		want     int
		required bool
		runErr   bool
	}{
		{name: "optional and omitted", optional: "    optional: true\n", input: map[string]any{}, want: 0},
		{name: "optional and given", optional: "    optional: true\n", input: map[string]any{"items": items}, want: 2},
		{name: "not optional is required", input: map[string]any{}, required: true, runErr: true},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			def, err := ParseCommandResource([]byte(head + tc.optional + tail))
			if err != nil {
				t.Fatal(err)
			}
			if got := len(def.RequiredInputs()) > 0; got != tc.required {
				t.Fatalf("required inputs = %v, want required=%v", def.RequiredInputs(), tc.required)
			}
			instances, err := expandCommandSteps(def.Steps, refEnv{input: tc.input}, nil)
			if (err != nil) != tc.runErr {
				t.Fatalf("expand error = %v, want error=%v", err, tc.runErr)
			}
			if len(instances) != tc.want {
				t.Fatalf("instances = %d, want %d", len(instances), tc.want)
			}
		})
	}
}

func TestOptionalNeedsAnInputForEach(t *testing.T) {
	const src = "name: pos.test_optional\nversion: 1\ninput:\n  record: Sale\ntransaction:\n  - optional: true\n    create:\n      record: Stock Entry\n      values: {quantity: \"1\"}\n"
	if _, err := ParseCommandResource([]byte(src)); err == nil {
		t.Fatal("optional without a for_each over $input was accepted")
	}
}
