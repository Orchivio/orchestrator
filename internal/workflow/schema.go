package workflow

import (
	"fmt"
	"math"
	"slices"
	"strings"

	"cel.dev/cel-go/cel"
)

// Schema types only built-ins use; files cannot name them.
const (
	typeObject = "object"
	typeAny    = "any"
	typeTexts  = "texts" // mapping of text to text
)

// CELType returns the type for expressions and registers the object types it
// needs in objs under name. The names are joined with a character that no
// field can contain, so they never clash.
func (s *Schema) CELType(name string, objs Objects) *cel.Type {
	switch s.Type {
	case "string", "repo":
		return cel.StringType
	case "integer":
		return cel.IntType
	case "number":
		return cel.DoubleType
	case "boolean":
		return cel.BoolType
	case typeTexts:
		return cel.MapType(cel.StringType, cel.StringType)
	case "array":
		if s.Items == nil {
			return cel.ListType(cel.DynType)
		}
		return cel.ListType(s.Items.CELType(name+"/item", objs))
	case typeObject:
		fields := make(map[string]*cel.Type, len(s.Fields))
		for f, fs := range s.Fields {
			fields[f] = fs.CELType(name+"/"+f, objs)
		}
		objs[name] = fields
		return cel.ObjectType(name)
	}
	return cel.DynType
}

// Normalize checks v and returns it with the number types expressions expect.
// The error names the path of the first wrong value.
func (s *Schema) Normalize(v any) (any, error) {
	return s.normalize("", v)
}

func (s *Schema) normalize(at string, v any) (any, error) {
	fail := func(want string) (any, error) {
		if at == "" {
			return nil, fmt.Errorf("want %s", want)
		}
		return nil, fmt.Errorf("%s: want %s", at, want)
	}
	switch s.Type {
	case typeAny:
		return normalize(v), nil
	case "string", "repo":
		str, ok := v.(string)
		if !ok {
			return fail("string")
		}
		if len(s.Enum) > 0 && !slices.Contains(s.Enum, str) {
			return fail("one of " + strings.Join(s.Enum, ", "))
		}
		return str, nil
	case "boolean":
		if _, ok := v.(bool); !ok {
			return fail("boolean")
		}
		return v, nil
	case "integer":
		switch n := normalize(v).(type) {
		case int64:
			return n, nil
		case float64:
			if n == math.Trunc(n) && math.Abs(n) < 1<<53 {
				return int64(n), nil
			}
		}
		return fail("integer")
	case "number":
		switch n := normalize(v).(type) {
		case int64:
			return float64(n), nil
		case float64:
			return n, nil
		}
		return fail("number")
	case "array":
		list, ok := v.([]any)
		if !ok {
			return fail("array")
		}
		out := make([]any, len(list))
		for i, e := range list {
			n, err := s.item().normalize(fmt.Sprintf("%s[%d]", at, i), e)
			if err != nil {
				return nil, err
			}
			out[i] = n
		}
		return out, nil
	case typeTexts:
		m, ok := v.(map[string]any)
		if !ok {
			return fail("mapping of texts")
		}
		for k, e := range m {
			if _, ok := e.(string); !ok {
				return nil, fmt.Errorf("%s: want string", join(at, k))
			}
		}
		return m, nil
	case typeObject:
		m, ok := v.(map[string]any)
		if !ok {
			return fail("mapping")
		}
		return s.normalizeFields(at, m)
	}
	return fail("known type")
}

func (s *Schema) normalizeFields(at string, m map[string]any) (any, error) {
	for _, k := range sortedKeys(m) {
		if s.Fields[k] == nil {
			return nil, fmt.Errorf("unknown field %q, known: %s", join(at, k), strings.Join(sortedKeys(s.Fields), ", "))
		}
	}
	out := make(map[string]any, len(s.Fields))
	for _, k := range sortedKeys(s.Fields) {
		f := s.Fields[k]
		v, ok := m[k]
		if !ok {
			if f.Required {
				return nil, fmt.Errorf("%s: missing", join(at, k))
			}
			out[k] = f.Zero()
			continue
		}
		n, err := f.normalize(join(at, k), v)
		if err != nil {
			return nil, err
		}
		out[k] = n
	}
	return out, nil
}

// Zero is the value of a field nobody set: the default, else empty.
func (s *Schema) Zero() any {
	if s.Default != nil {
		return s.Default
	}
	switch s.Type {
	case "string", "repo":
		return ""
	case "integer":
		return int64(0)
	case "number":
		return 0.0
	case "boolean":
		return false
	case "array":
		return []any{}
	case typeTexts:
		return map[string]any{}
	case typeObject:
		m := make(map[string]any, len(s.Fields))
		for k, f := range s.Fields {
			m[k] = f.Zero()
		}
		return m
	}
	return nil
}

func (s *Schema) item() *Schema {
	if s.Items == nil {
		return &Schema{Type: typeAny}
	}
	return s.Items
}

func join(at, field string) string {
	if at == "" {
		return field
	}
	return at + "." + field
}

func sortedKeys[V any](m map[string]V) []string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	slices.Sort(keys)
	return keys
}
