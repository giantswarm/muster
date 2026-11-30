package expr

import (
	"bytes"
	"encoding/json"
	"fmt"
	"strings"

	"github.com/google/cel-go/common/types"
	"github.com/google/cel-go/common/types/ref"
	"github.com/google/cel-go/common/types/traits"
)

// toGo converts a CEL value to plain Go: nil, bool, int64, uint64, float64,
// string, []byte, []any or map[string]any, with fresh maps and slices.
// Timestamps and durations become their CEL text, an optional its value or
// nil.
func toGo(v ref.Val) (any, error) {
	if types.IsUnknown(v) {
		return nil, unknownError(v)
	}
	switch v := v.(type) {
	case types.Null:
		return nil, nil
	case types.Bool:
		return bool(v), nil
	case types.Int:
		return int64(v), nil
	case types.Uint:
		return uint64(v), nil
	case types.Double:
		return float64(v), nil
	case types.String:
		return string(v), nil
	case types.Bytes:
		return bytes.Clone(v), nil
	case *types.Optional:
		if !v.HasValue() {
			return nil, nil
		}
		return toGo(v.GetValue())
	case signalMap:
		return mapToGo(v.values)
	case traits.Mapper:
		return mapToGo(v)
	case traits.Lister:
		return listToGo(v)
	}
	if s, ok := v.ConvertToType(types.StringType).(types.String); ok {
		return string(s), nil
	}
	return nil, fmt.Errorf("a value of type %s has no JSON form", v.Type().TypeName())
}

func mapToGo(m traits.Mapper) (map[string]any, error) {
	out := map[string]any{}
	for it := m.Iterator(); it.HasNext() == types.True; {
		k := it.Next()
		key, ok := k.(types.String)
		if !ok {
			return nil, fmt.Errorf("map key %v is %s, not string", k.Value(), k.Type().TypeName())
		}
		val, err := toGo(m.Get(k))
		if err != nil {
			return nil, fmt.Errorf("key %q: %w", string(key), err)
		}
		out[string(key)] = val
	}
	return out, nil
}

func listToGo(l traits.Lister) ([]any, error) {
	out := []any{}
	for it := l.Iterator(); it.HasNext() == types.True; {
		val, err := toGo(it.Next())
		if err != nil {
			return nil, fmt.Errorf("element %d: %w", len(out), err)
		}
		out = append(out, val)
	}
	return out, nil
}

// formatText writes a value into the text of a string: a string as it is,
// null as nothing and everything else as JSON.
func formatText(v any) (string, error) {
	switch v := v.(type) {
	case nil:
		return "", nil
	case string:
		return v, nil
	}
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(v); err != nil {
		return "", fmt.Errorf("format as JSON: %w", err)
	}
	return strings.TrimSuffix(buf.String(), "\n"), nil
}
