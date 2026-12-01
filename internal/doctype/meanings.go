package doctype

import (
	"encoding/json"
	"fmt"
	"strings"

	yamlv3 "gopkg.in/yaml.v3"
)

// StatusMeaning says what one option of a table's status field means, so features such as
// automation suggestions follow the table's own words instead of guessing from them.
type StatusMeaning string

// The meanings a status option may declare.
const (
	MeaningStart     StatusMeaning = "start"
	MeaningActive    StatusMeaning = "active"
	MeaningDone      StatusMeaning = "done"
	MeaningCancelled StatusMeaning = "cancelled"
)

func (m StatusMeaning) valid() bool {
	switch m {
	case MeaningStart, MeaningActive, MeaningDone, MeaningCancelled:
		return true
	}
	return false
}

// validateSetup checks the table-level declarations that name fields: the naming series and
// the declared status and total fields with their option meanings.
func (d *DocType) validateSetup() error {
	if err := d.validateNamingSeries(); err != nil {
		return err
	}
	if err := d.validateDeclaredField("status_field", d.StatusField, "Select"); err != nil {
		return err
	}
	if err := d.validateDeclaredField("total_field", d.TotalField, "Currency", "Float"); err != nil {
		return err
	}
	for i := range d.Fields {
		if err := d.Fields[i].validateOptionMeanings(d.StatusField); err != nil {
			return fmt.Errorf("doctype %s, field %s: %w", d.Name, d.Fields[i].Fieldname, err)
		}
	}
	return nil
}

func (d *DocType) validateDeclaredField(key, name string, types ...string) error {
	if name == "" {
		return nil
	}
	field := d.GetField(name)
	if field == nil {
		return fmt.Errorf("doctype %s: %s %q is not a field of this table", d.Name, key, name)
	}
	for _, t := range types {
		if field.Fieldtype == t {
			return nil
		}
	}
	return fmt.Errorf("doctype %s: %s %q must be a %s field, not %s", d.Name, key, name, strings.Join(types, " or "), field.Fieldtype)
}

func (f *Field) validateOptionMeanings(statusField string) error {
	if len(f.OptionMeanings) == 0 {
		return nil
	}
	if f.Fieldname != statusField {
		return fmt.Errorf("option_meanings is only valid on the table's status_field")
	}
	for option, meaning := range f.OptionMeanings {
		if !selectHasOption(f, option) {
			return fmt.Errorf("option_meanings names %q, which is not one of the field's options", option)
		}
		if !meaning.valid() {
			return fmt.Errorf("option_meanings: %q means %q; use start, active, done or cancelled", option, meaning)
		}
	}
	return nil
}

// optionMeaningsJSON is the canonical snapshot encoding of the meanings, "" when there are none.
func (f *Field) optionMeaningsJSON() string {
	if len(f.OptionMeanings) == 0 {
		return ""
	}
	encoded, _ := json.Marshal(f.OptionMeanings) // a map of strings always encodes
	return string(encoded)
}

// findMeaningUnknownKeys lists, with line numbers, the option_meanings keys of each field that
// are not among that field's options.
func findMeaningUnknownKeys(data []byte) []unknownKey {
	var root yamlv3.Node
	if yamlv3.Unmarshal(data, &root) != nil || len(root.Content) == 0 {
		return nil
	}
	fields := mappingValue(root.Content[0], "fields")
	if fields == nil || fields.Kind != yamlv3.SequenceNode {
		return nil
	}
	var unknown []unknownKey
	for _, field := range fields.Content {
		meanings := mappingValue(field, "option_meanings")
		if meanings == nil || meanings.Kind != yamlv3.MappingNode {
			continue
		}
		options := map[string]bool{}
		if node := mappingValue(field, "options"); node != nil {
			for _, choice := range (&Field{Options: node.Value}).selectChoices() {
				options[choice] = true
			}
		}
		unknown = append(unknown, unknownKeysIn(meanings, options)...)
	}
	return unknown
}

// mappingValue is the value under key in a mapping node, or nil.
func mappingValue(node *yamlv3.Node, key string) *yamlv3.Node {
	if node == nil || node.Kind != yamlv3.MappingNode {
		return nil
	}
	for i := 0; i+1 < len(node.Content); i += 2 {
		if node.Content[i].Value == key {
			return node.Content[i+1]
		}
	}
	return nil
}
