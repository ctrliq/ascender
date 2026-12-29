package hostpattern

import (
	"encoding/json"
	"os"
	"sort"
	"testing"
)

// TestLimitsGolden checks every limit of testdata/limits.json (written by
// gen_limits.py with ansible-core) against the hosts Ansible targets, with
// the group names as they are and as TRANSFORM_INVALID_GROUP_CHARS=always
// renames them; Match gives the hosts only when the two agree. The limits
// the generator marks unevaluable must be refused.
func TestLimitsGolden(t *testing.T) {
	raw, err := os.ReadFile("testdata/limits.json")
	if err != nil {
		t.Fatal(err)
	}
	var golden struct {
		Inventory Inventory `json:"inventory"`
		Cases     []struct {
			Limit       string    `json:"limit"`
			Hosts       *[]string `json:"hosts"`
			HostsAlways *[]string `json:"hosts_always"`
		} `json:"cases"`
	}
	if err := json.Unmarshal(raw, &golden); err != nil {
		t.Fatal(err)
	}
	renamed := safeGroupNames(&golden.Inventory)
	if renamed == nil {
		t.Fatal("no group of the inventory is renamed")
	}
	sorted := func(m map[string]bool) string {
		got := []string{}
		for h := range m {
			got = append(got, h)
		}
		sort.Strings(got)
		j, _ := json.Marshal(got)
		return string(j)
	}
	differ := 0
	for _, c := range golden.Cases {
		l, ok := Parse(c.Limit)
		if c.Hosts == nil {
			if ok {
				t.Errorf("%q: evaluated, want it left to Ansible", c.Limit)
			}
			continue
		}
		if !ok {
			t.Errorf("%q: not evaluated", c.Limit)
			continue
		}
		want, _ := json.Marshal(*c.Hosts)
		wantAlways, _ := json.Marshal(*c.HostsAlways)
		for _, m := range []struct {
			name string
			inv  *Inventory
			want string
		}{{"never", &golden.Inventory, string(want)}, {"always", renamed, string(wantAlways)}} {
			matched, ok := l.match(m.inv)
			if !ok {
				t.Errorf("%q (%s): match gave up", c.Limit, m.name)
			} else if got := sorted(matched); got != m.want {
				t.Errorf("%q (%s): got %s, want %s", c.Limit, m.name, got, m.want)
			}
		}
		matched, ok := l.Match(&golden.Inventory)
		if string(want) != string(wantAlways) {
			differ++
			if ok {
				t.Errorf("%q: evaluated, but renaming groups changes its hosts", c.Limit)
			}
		} else if !ok || sorted(matched) != string(want) {
			t.Errorf("%q: Match gave %s %v, want %s", c.Limit, sorted(matched), ok, want)
		}
	}
	if differ == 0 {
		t.Error("no limit's hosts change with the group names")
	}
}

func TestSafeGroupName(t *testing.T) {
	for in, want := range map[string]string{
		"web": "web", "web-prod": "web_prod", "web.prod": "web_prod", "1st": "_st", "a1": "a1",
		"_x": "_x", "-x": "_x", "über": "über", "١x": "_x", "a b": "a_b", "x٣": "x٣", "ⅷx": "ⅷx", "x²": "x²",
	} {
		if got := safeGroupName(in); got != want {
			t.Errorf("%q: %q, want %q", in, got, want)
		}
	}
}

func TestSplitGolden(t *testing.T) {
	raw, err := os.ReadFile("testdata/limits.json")
	if err != nil {
		t.Fatal(err)
	}
	var golden struct {
		Splits []struct {
			Limit    string   `json:"limit"`
			Patterns []string `json:"patterns"`
		} `json:"splits"`
	}
	if err := json.Unmarshal(raw, &golden); err != nil {
		t.Fatal(err)
	}
	if len(golden.Splits) == 0 {
		t.Fatal("no splits in testdata/limits.json")
	}
	for _, c := range golden.Splits {
		got, err := split(c.Limit)
		if err != nil {
			t.Errorf("%q: %v", c.Limit, err)
			continue
		}
		if got == nil {
			got = []string{}
		}
		gj, _ := json.Marshal(got)
		wj, _ := json.Marshal(c.Patterns)
		if string(gj) != string(wj) {
			t.Errorf("%q: split into %s, want %s", c.Limit, gj, wj)
		}
	}
}

func TestParseEmpty(t *testing.T) {
	for _, s := range []string{"", "  ", ",", " , "} {
		if _, ok := Parse(s); ok {
			t.Errorf("%q: parsed, want no limit", s)
		}
	}
}
