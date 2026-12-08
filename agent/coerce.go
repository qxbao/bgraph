package agent

import (
	"bytes"
	"encoding/json"
	"fmt"
	"strconv"
	"strings"
)

// StringList is a forgiving string-slice type that unmarshals either a JSON array of strings (["a.go","b.go"])
// or a comma-separated JSON string ("a.go,b.go").
type StringList []string

func (s *StringList) UnmarshalJSON(data []byte) error {
	trimmed := bytes.TrimSpace(data)
	if bytes.Equal(trimmed, []byte("null")) {
		*s = nil
		return nil
	}
	if len(trimmed) > 0 && trimmed[0] == '"' {
		var raw string
		if err := json.Unmarshal(trimmed, &raw); err != nil {
			return err
		}
		*s = splitCommaList(raw)
		return nil
	}
	var arr []string
	if err := json.Unmarshal(trimmed, &arr); err != nil {
		return err
	}
	*s = arr
	return nil
}

// FlexInt is a forgiving integer type that unmarshals either a JSON integer (50) or a quoted integer string ("50").
type FlexInt int

func (fi *FlexInt) UnmarshalJSON(data []byte) error {
	trimmed := bytes.TrimSpace(data)
	if len(trimmed) > 0 && trimmed[0] == '"' {
		var raw string
		if err := json.Unmarshal(trimmed, &raw); err != nil {
			return err
		}
		v, err := strconv.Atoi(strings.TrimSpace(raw))
		if err != nil {
			return fmt.Errorf("invalid integer %q: %w", raw, err)
		}
		*fi = FlexInt(v)
		return nil
	}
	var v int
	if err := json.Unmarshal(trimmed, &v); err != nil {
		return err
	}
	*fi = FlexInt(v)
	return nil
}

func splitCommaList(raw string) []string {
	if strings.TrimSpace(raw) == "" {
		return []string{}
	}
	parts := strings.Split(raw, ",")
	out := make([]string, 0, len(parts))
	for _, p := range parts {
		if t := strings.TrimSpace(p); t != "" {
			out = append(out, t)
		}
	}
	return out
}

var (
	stringListArgFields = map[string]bool{
		"files":             true,
		"previously_failed": true,
		"exclude":           true,
	}
	intArgFields = map[string]bool{
		"limit":         true,
		"budget_tokens": true,
		"max_hubs":      true,
	}
	floatArgFields = map[string]bool{
		"full_threshold": true,
	}
	boolArgFields = map[string]bool{
		"compact":        true,
		"text_only":      true,
		"dynamic":        true,
		"no_runner_args": true,
	}
)

// coerceToolArgs normalizes forgiving string-encoded scalar/list fields in a JSON tool-call object
// (e.g. `"files": "a.go,b.go"`, `"limit": "50"`, `"compact": "true"`) while leaving unknown keys and
// malformed payloads untouched so strict DisallowUnknownFields validation continues to catch errors.
func coerceToolArgs(raw json.RawMessage) json.RawMessage {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 || trimmed[0] != '{' {
		return raw
	}
	var obj map[string]json.RawMessage
	if err := json.Unmarshal(trimmed, &obj); err != nil {
		return raw
	}
	changed := false
	for k, v := range obj {
		vt := bytes.TrimSpace(v)
		if len(vt) == 0 || vt[0] != '"' {
			continue
		}
		var s string
		if err := json.Unmarshal(vt, &s); err != nil {
			continue
		}
		switch {
		case stringListArgFields[k]:
			b, _ := json.Marshal(splitCommaList(s))
			obj[k] = b
			changed = true
		case intArgFields[k]:
			if n, err := strconv.Atoi(strings.TrimSpace(s)); err == nil {
				b, _ := json.Marshal(n)
				obj[k] = b
				changed = true
			}
		case floatArgFields[k]:
			if f, err := strconv.ParseFloat(strings.TrimSpace(s), 64); err == nil {
				b, _ := json.Marshal(f)
				obj[k] = b
				changed = true
			}
		case boolArgFields[k]:
			if bv, err := strconv.ParseBool(strings.TrimSpace(s)); err == nil {
				b, _ := json.Marshal(bv)
				obj[k] = b
				changed = true
			}
		}
	}
	if !changed {
		return raw
	}
	out, err := json.Marshal(obj)
	if err != nil {
		return raw
	}
	return out
}
