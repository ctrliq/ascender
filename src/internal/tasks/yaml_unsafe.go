package tasks

import (
	"bytes"
	"fmt"
	"math"
	"reflect"
	"sort"
	"strconv"
	"strings"

	"gopkg.in/yaml.v3"

	"github.com/ctrliq/ascender/internal/pyyaml"
)

// kv is one top-level extra var, kept in insertion order like the dict
// the old code dumped.
type kv struct {
	Key   string
	Value any
}

// safeDump serialises extra vars the way main.utils.safe_yaml.safe_dump
// did: every string scalar is tagged !unsafe so Ansible never templates
// it, except the top-level entries that also appear unchanged in safeDict
// (the template's own extra vars, set by a privileged user), and except a
// string whose text YAML would read as another type (see scalarNode).
func safeDump(vars []kv, safeDict map[string]any) (string, error) {
	var out bytes.Buffer
	for _, e := range vars {
		safe := false
		if sv, ok := safeDict[e.Key]; ok && reflect.DeepEqual(sv, e.Value) {
			safe = true
		}
		doc := &yaml.Node{Kind: yaml.MappingNode, Tag: "!!map"}
		doc.Content = append(doc.Content, scalarNode(e.Key, !safe), valueNode(e.Value, !safe))
		enc := yaml.NewEncoder(&out)
		enc.SetIndent(2)
		if err := enc.Encode(doc); err != nil {
			return "", err
		}
		enc.Close()
	}
	return out.String(), nil
}

func scalarNode(s string, unsafe bool) *yaml.Node {
	n := &yaml.Node{Kind: yaml.ScalarNode, Value: s, Tag: "!!str"}
	// ansible-core 2.19 and later ignore the quoting under !unsafe and read
	// the text as if it were plain, so '' would load as None, '123' as an
	// int and '=' fail the job. Text that YAML reads as another type (null,
	// bool, int, float, timestamp, <<, =, a lone !, & or *) has no room for
	// Jinja, so it is left untagged and quoted, and loads as a string.
	if unsafe && pyyaml.ImplicitTag(s) == "!!str" {
		n.Tag = "!unsafe"
		n.Style = yaml.SingleQuotedStyle
	} else if yamlNeedsQuotes(s) || strings.Contains(s, "\n") {
		// PyYAML quotes a string over several lines; yaml.v3 would write a
		// literal block, which drops a leading line break.
		n.Style = yaml.SingleQuotedStyle
	}
	return n
}

// yamlNeedsQuotes is when PyYAML quotes a string: when Ansible's YAML 1.1
// resolver would read it plain as another type, or when it does not read
// back as a string at all.
func yamlNeedsQuotes(s string) bool {
	if pyyaml.ImplicitTag(s) != "!!str" {
		return true
	}
	var v any
	if err := yaml.Unmarshal([]byte(s), &v); err != nil {
		return true
	}
	_, isStr := v.(string)
	return !isStr
}

// pyFloat writes a float as PyYAML's represent_float did: Python's repr
// (exponent form below 1e-4 and from 1e16), with ".0" added to a bare
// exponent so YAML 1.1 reads it as a float and not a string.
func pyFloat(f float64) string {
	switch {
	case math.IsNaN(f):
		return ".nan"
	case math.IsInf(f, 1):
		return ".inf"
	case math.IsInf(f, -1):
		return "-.inf"
	}
	a := math.Abs(f)
	var s string
	if a != 0 && (a < 1e-4 || a >= 1e16) {
		s = strconv.FormatFloat(f, 'e', -1, 64)
		if !strings.Contains(s, ".") {
			s = strings.Replace(s, "e", ".0e", 1)
		}
	} else {
		s = strconv.FormatFloat(f, 'f', -1, 64)
		if !strings.Contains(s, ".") {
			s += ".0"
		}
	}
	return s
}

// trustedDump is yaml.safe_dump of the vars as one mapping, keys sorted,
// as ALLOW_JINJA_IN_EXTRA_VARS = always wrote them: nothing tagged, strings
// quoted where Ansible's YAML 1.1 loader would read them as another type.
func trustedDump(vars []kv) (string, error) {
	m := make(map[string]any, len(vars))
	for _, e := range vars {
		m[e.Key] = e.Value
	}
	var out bytes.Buffer
	enc := yaml.NewEncoder(&out)
	enc.SetIndent(2)
	if err := enc.Encode(valueNode(m, false)); err != nil {
		return "", err
	}
	enc.Close()
	return out.String(), nil
}

func valueNode(v any, unsafe bool) *yaml.Node {
	switch t := v.(type) {
	case nil:
		return &yaml.Node{Kind: yaml.ScalarNode, Tag: "!!null", Value: "null"}
	case string:
		return scalarNode(t, unsafe)
	case bool:
		return &yaml.Node{Kind: yaml.ScalarNode, Tag: "!!bool", Value: fmt.Sprint(t)}
	case int, int64, int32:
		return &yaml.Node{Kind: yaml.ScalarNode, Tag: "!!int", Value: fmt.Sprint(t)}
	case float64:
		if math.Abs(t) < 1<<63 && t == math.Trunc(t) {
			return &yaml.Node{Kind: yaml.ScalarNode, Tag: "!!int", Value: fmt.Sprint(int64(t))}
		}
		return &yaml.Node{Kind: yaml.ScalarNode, Tag: "!!float", Value: pyFloat(t)}
	case []any:
		n := &yaml.Node{Kind: yaml.SequenceNode, Tag: "!!seq"}
		for _, it := range t {
			n.Content = append(n.Content, valueNode(it, unsafe))
		}
		return n
	case map[string]any:
		n := &yaml.Node{Kind: yaml.MappingNode, Tag: "!!map"}
		keys := make([]string, 0, len(t))
		for k := range t {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		for _, k := range keys {
			n.Content = append(n.Content, scalarNode(k, unsafe), valueNode(t[k], unsafe))
		}
		return n
	default:
		return scalarNode(fmt.Sprint(v), unsafe)
	}
}
