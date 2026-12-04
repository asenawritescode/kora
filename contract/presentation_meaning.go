package contract

import (
	"encoding/json"
	"fmt"
	"maps"
	"regexp"
	"slices"
	"strings"
)

// Stable codes for rejected presentation meanings.
const (
	ErrMeaningInvalid   = "catalog.meaning_invalid"
	ErrMeaningDuplicate = "catalog.meaning_duplicate"
)

const (
	maxMeaningLength = 80
	maxMeaningPaths  = 16
	maxMeaningValues = 64
)

var meaningTokenPattern = regexp.MustCompile(`^[a-z][a-z0-9_]*(\.[a-z][a-z0-9_]*)*$`)

// meaningToken is pack vocabulary: opaque to the Engine, never compared with a
// list of known values.
type meaningToken string

func (t meaningToken) validate() error {
	if len(t) > maxMeaningLength || !meaningTokenPattern.MatchString(string(t)) {
		return fmt.Errorf("%s: %q is not a dotted lower-case token of at most %d characters", ErrMeaningInvalid, string(t), maxMeaningLength)
	}
	return nil
}

// validateMeanings checks the meaning token and the shape of value_meanings.
// It does not know the input schema; see checkValueMeanings.
func (p SurfacePresentation) validateMeanings() error {
	if p.Meaning != "" {
		if err := meaningToken(p.Meaning).validate(); err != nil {
			return err
		}
	}
	if len(p.ValueMeanings) > maxMeaningPaths {
		return fmt.Errorf("%s: value_meanings names more than %d inputs", ErrMeaningInvalid, maxMeaningPaths)
	}
	for _, path := range slices.Sorted(maps.Keys(p.ValueMeanings)) {
		if err := validateMeaningPath(path, p.ValueMeanings[path]); err != nil {
			return err
		}
	}
	return nil
}

func validateMeaningPath(path string, values map[string]string) error {
	segments := strings.Split(path, ".")
	if len(segments) > 2 || !validModuleName(segments[0]) || len(segments) == 2 && !validModuleName(segments[1]) {
		return fmt.Errorf("%s: value_meanings path %q is not an input or list.field", ErrMeaningInvalid, path)
	}
	if len(values) == 0 || len(values) > maxMeaningValues {
		return fmt.Errorf("%s: value_meanings %q needs 1 to %d values", ErrMeaningInvalid, path, maxMeaningValues)
	}
	byToken := map[string]string{}
	for _, value := range slices.Sorted(maps.Keys(values)) {
		token := values[value]
		if err := meaningToken(token).validate(); err != nil {
			return fmt.Errorf("value_meanings %q value %q: %w", path, value, err)
		}
		if first, dup := byToken[token]; dup {
			return fmt.Errorf("%s: value_meanings %q gives token %q to both %q and %q", ErrMeaningInvalid, path, token, first, value)
		}
		byToken[token] = value
	}
	return nil
}

// enumNode is the part of a JSON Schema that value_meanings paths walk.
type enumNode struct {
	Enum       []any               `json:"enum"`
	Properties map[string]enumNode `json:"properties"`
	Items      *enumNode           `json:"items"`
}

// checkValueMeanings requires every path to be an enum input of the schema and
// every value to be one of that enum's values.
func (p SurfacePresentation) checkValueMeanings(inputSchema json.RawMessage) error {
	var root enumNode
	if len(p.ValueMeanings) > 0 && json.Unmarshal(inputSchema, &root) != nil {
		return fmt.Errorf("%s: input schema is not an object", ErrMeaningInvalid)
	}
	for _, path := range slices.Sorted(maps.Keys(p.ValueMeanings)) {
		head, field, isList := strings.Cut(path, ".")
		node := root.Properties[head]
		if isList {
			if node.Items == nil {
				return fmt.Errorf("%s: value_meanings %q is not a list input", ErrMeaningInvalid, path)
			}
			node = node.Items.Properties[field]
		}
		if len(node.Enum) == 0 {
			return fmt.Errorf("%s: value_meanings %q is not an enum input", ErrMeaningInvalid, path)
		}
		for _, value := range slices.Sorted(maps.Keys(p.ValueMeanings[path])) {
			if !slices.Contains(node.Enum, any(value)) {
				return fmt.Errorf("%s: value_meanings %q value %q is not one of its values", ErrMeaningInvalid, path, value)
			}
		}
	}
	return nil
}

// meaningClaims records which published item of one module holds each meaning.
type meaningClaims map[string]string

func (c meaningClaims) claim(owner ModuleID, kind, name, token string) error {
	if token == "" {
		return nil
	}
	key := string(owner) + "\x00" + kind + "\x00" + token
	if first, taken := c[key]; taken {
		return fmt.Errorf("%s: module %q %s %q and %q both declare meaning %q", ErrMeaningDuplicate, owner, kind, first, name, token)
	}
	c[key] = name
	return nil
}

// ValidateMeanings applies the presentation meaning rules to the module's
// published queries and operations: token shape, one holder per meaning, and
// value_meanings against the operation's input schema.
func (m ModuleDescriptor) ValidateMeanings() error {
	claims := meaningClaims{}
	if err := m.validateQueryMeanings(claims); err != nil {
		return err
	}
	return m.validateOperationMeanings(claims)
}

func (m ModuleDescriptor) validateQueryMeanings(claims meaningClaims) error {
	for _, q := range m.Queries {
		if err := q.Presentation.validateMeanings(); err != nil {
			return fmt.Errorf("module %q query %q: %w", m.ID, q.Name, err)
		}
		if len(q.Presentation.ValueMeanings) > 0 {
			return fmt.Errorf("%s: module %q query %q declares value_meanings, which only commands take", ErrMeaningInvalid, m.ID, q.Name)
		}
		if err := claims.claim(m.ID, "query", q.Name, q.Presentation.Meaning); err != nil {
			return err
		}
	}
	return nil
}

func (m ModuleDescriptor) validateOperationMeanings(claims meaningClaims) error {
	schemas := make(map[SchemaRef]json.RawMessage, len(m.Schemas))
	for _, s := range m.Schemas {
		schemas[s.Ref] = s.Schema
	}
	inputs := map[string]SchemaRef{}
	for _, offer := range m.Provides {
		for _, op := range offer.Operations {
			inputs[string(offer.Name)+"/"+op.Name] = op.Input
		}
	}
	for _, op := range m.PublishedOperations {
		err := op.Presentation.validateMeanings()
		if err == nil {
			err = op.Presentation.checkValueMeanings(schemas[inputs[string(op.Capability)+"/"+op.Operation]])
		}
		if err != nil {
			return fmt.Errorf("module %q operation %q: %w", m.ID, op.Name, err)
		}
		if err := claims.claim(m.ID, "operation", op.Name, op.Presentation.Meaning); err != nil {
			return err
		}
	}
	return nil
}

// validateMeanings applies the token and one-holder rules to the catalogue.
func (c ApplicationCatalog) validateMeanings() error {
	claims := meaningClaims{}
	for _, q := range c.PublishedQueries {
		if err := claims.claim(q.OwnerModuleID, "query", q.Name, q.Presentation.Meaning); err != nil {
			return err
		}
	}
	for _, op := range c.PublishedOperations {
		if err := claims.claim(op.OwnerModuleID, "operation", op.Operation, op.Presentation.Meaning); err != nil {
			return err
		}
	}
	return nil
}
