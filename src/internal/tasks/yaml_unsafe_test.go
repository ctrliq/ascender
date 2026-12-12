package tasks

import (
	"encoding/json"
	"reflect"
	"strings"
	"testing"

	"gopkg.in/yaml.v3"

	"github.com/ctrliq/ascender/internal/pyyaml"
)

// ansibleLoad reads an extra vars file as ansible-core 2.19 and later do:
// a !unsafe scalar's quoting is ignored and its type is inferred from its
// text, so it is a string only when PyYAML's implicit resolver says so.
// It fails when a !unsafe value would load as another type (or not at all).
func ansibleLoad(t *testing.T, src string) any {
	t.Helper()
	var doc yaml.Node
	if err := yaml.Unmarshal([]byte(src), &doc); err != nil {
		t.Fatalf("parse %q: %v", src, err)
	}
	var walk func(n *yaml.Node)
	walk = func(n *yaml.Node) {
		if n.Kind == yaml.ScalarNode && n.Tag == "!unsafe" {
			if tag := pyyaml.ImplicitTag(n.Value); tag != "!!str" {
				t.Fatalf("!unsafe %q would load as %s:\n%s", n.Value, tag, src)
			}
			n.Tag, n.Style = "!!str", yaml.SingleQuotedStyle
		}
		for _, c := range n.Content {
			walk(c)
		}
	}
	walk(&doc)
	b, err := yaml.Marshal(&doc)
	if err != nil {
		t.Fatal(err)
	}
	v, err := pyyaml.Load(string(b))
	if err != nil {
		t.Fatalf("load %q: %v", b, err)
	}
	return pyyaml.Plain(v)
}

// Strings whose text YAML reads as another type keep their value on
// ansible-core 2.19+: they are written untagged and quoted.
func TestSafeDumpStringsThatLookLikeOtherTypes(t *testing.T) {
	for _, v := range []string{"", "~", "null", "true", "No", "on", "123", "0123", "0x1F", "1_000", "1:30", "1.5", ".inf",
		"2026-01-01", "2026-13-45", "<<", "=", "!", "&", "*", "true\n", "\n", "\nx", " 1", "a: b"} {
		out, err := safeDump([]kv{{"a", v}, {v, []any{v, map[string]any{v: v}}}}, nil)
		if err != nil {
			t.Fatal(err)
		}
		want := map[string]any{"a": v, v: []any{v, map[string]any{v: v}}}
		if got := ansibleLoad(t, out); !reflect.DeepEqual(got, want) {
			t.Errorf("%q: got %#v from\n%s", v, got, out)
		}
	}
}

// Anything that could hold Jinja stays !unsafe.
func TestSafeDumpOtherStringsStayUnsafe(t *testing.T) {
	for _, v := range []string{"{{ 7 * 7 }}", "{% raw %}", "{# c #}", "123{{ x }}", "true\n{{ x }}", "2026-01-01 {{ x }}",
		`#jinja2: variable_start_string:"[["`, "hello"} {
		out, err := safeDump([]kv{{"a", v}}, nil)
		if err != nil {
			t.Fatal(err)
		}
		if !strings.HasPrefix(out, "!unsafe 'a': !unsafe ") {
			t.Errorf("%q not tagged:\n%s", v, out)
		}
		if got := ansibleLoad(t, out); !reflect.DeepEqual(got, map[string]any{"a": v}) {
			t.Errorf("%q: got %#v", v, got)
		}
	}
}

// The template's own vars and ALLOW_JINJA_IN_EXTRA_VARS = always are
// written untagged, quoted wherever YAML 1.1 (not yaml.v3's 1.2) would
// read the text as another type, and over several lines without the
// literal block that drops a leading line break.
func TestTrustedDumpKeepsStringsAndNumbers(t *testing.T) {
	vals := []any{"no", "on", "1:30", "0123", "1_000", "2026-13-45", "=", "<<", "!", "\nx", "\n", "a\nb\n", " x ",
		"{{ x }}", 1.5, 1e-05, -0.0001, 1e21, 2.5e-10, float64(42)}
	for _, v := range vals {
		safe, err := safeDump([]kv{{"a", v}}, map[string]any{"a": v})
		if err != nil {
			t.Fatal(err)
		}
		always, err := trustedDump([]kv{{"a", v}})
		if err != nil {
			t.Fatal(err)
		}
		// Numbers load as json.Number: 42.0 as the int 42, as before.
		want := v
		if f, ok := v.(float64); ok {
			want = json.Number(pyFloat(f))
			if f == 42 {
				want = json.Number("42")
			}
		}
		for _, out := range []string{safe, always} {
			if strings.Contains(out, "!unsafe") {
				t.Errorf("%#v tagged:\n%s", v, out)
			}
			got, err := pyyaml.Load(out)
			if err != nil {
				t.Fatalf("%#v: %v\n%s", v, err, out)
			}
			g := pyyaml.Plain(got).(map[string]any)["a"]
			if n, ok := g.(json.Number); ok && want != json.Number("42") {
				if f, err := n.Float64(); err == nil && f == v {
					g = want
				}
			}
			if !reflect.DeepEqual(g, want) {
				t.Errorf("%#v: got %#v (%T) from\n%s", v, g, g, out)
			}
		}
	}
}
