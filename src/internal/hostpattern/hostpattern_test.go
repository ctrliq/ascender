package hostpattern

import (
	"encoding/json"
	"maps"
	"os"
	"slices"
	"sort"
	"strings"
	"testing"
	"time"

	"github.com/ctrliq/ascender/internal/pyre"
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

// A pattern that names a host is that host only in the slices that hold
// it; in the others Ansible matches it as a group or a name pattern. A
// limit is unevaluable when that would target other hosts.
func TestPatternNamingHostAndMore(t *testing.T) {
	for _, c := range []struct {
		inv   Inventory
		limit string
		want  []string // nil: unevaluable
	}{
		// Renamed under force_valid_group_names=always: in a slice without
		// host web_prod, Ansible runs b.
		{Inventory{Hosts: []string{"a", "b", "c", "web_prod", "z"}, Groups: map[string][]string{"web-prod": {"b"}}}, "web_prod,z", nil},
		{Inventory{Hosts: []string{"all", "b", "c"}}, "all,b", nil},
		{Inventory{Hosts: []string{"ungrouped", "b"}}, "ungrouped", nil},
		{Inventory{Hosts: []string{"web*", "web1"}}, "web*", nil},
		// In a slice without host &ghost, &ghost intersects with nothing.
		{Inventory{Hosts: []string{"&ghost", "a", "b", "c"}}, "a,b,&ghost", nil},
		// A host named !x: a play on hosts: '!x' would differ by slice
		// (TestHostNamedLikePattern).
		{Inventory{Hosts: []string{"!x", "a", "b"}}, "a,b,!x", nil},
		// Only the host itself: evaluated.
		{Inventory{Hosts: []string{"a", "b", "c"}, Groups: map[string][]string{"g": {"b"}}}, "a,g", []string{"a", "b"}},
		// A host named web* matches only itself here, but a play on
		// hosts: web* would not (TestHostNamedLikePattern).
		{Inventory{Hosts: []string{"web*", "x"}}, "web*", nil},
		{Inventory{Hosts: []string{"a", "b", "c"}}, "all:&a", []string{"a"}},
	} {
		checkMatch(t, c.inv, c.limit, c.want)
	}
}

// TestHostNamedLikePattern: the play's pattern (hosts: all) is a host of
// that name in the slice that holds it (checked with ansible-core: limit
// a,b on hosts a, all, b and c, all in group g, runs nothing), so a
// limit on such an inventory is left to Ansible, whatever it names.
func TestHostNamedLikePattern(t *testing.T) {
	for _, c := range []struct {
		inv  Inventory
		want []string // nil: unevaluable
	}{
		{Inventory{Hosts: []string{"a", "all", "b", "c"}, Groups: map[string][]string{"g": {"all"}}}, nil},
		{Inventory{Hosts: []string{"a", "ungrouped", "b"}, Groups: map[string][]string{"g": {"ungrouped"}}}, nil},
		{Inventory{Hosts: []string{"a", "web", "b"}, Groups: map[string][]string{"web": {"a"}, "h": {"web"}}}, nil},
		// web_prod once force_valid_group_names renames web-prod.
		{Inventory{Hosts: []string{"a", "web_prod", "b"}, Groups: map[string][]string{"web-prod": {"a"}}}, nil},
		// hosts: web* is the host web* in the slice that holds it
		// (checked with ansible-core: limit web1,web3 there runs nothing).
		{Inventory{Hosts: []string{"a", "b", "web*", "web1"}}, nil},
		{Inventory{Hosts: []string{"a", "b", "web?"}}, nil},
		{Inventory{Hosts: []string{"a", "b", "web[1]"}}, nil},
		{Inventory{Hosts: []string{"a", "b", "~w.*"}}, nil},
		// hosts: '!x' is the host !x in the slice that holds it, and all
		// hosts but x in the others.
		{Inventory{Hosts: []string{"!x", "a", "b", "x", "z"}}, nil},
		{Inventory{Hosts: []string{"&x", "a", "b"}}, nil},
		{Inventory{Hosts: []string{"a", "web1", "b"}, Groups: map[string][]string{"web": {"web1"}}}, []string{"a", "b"}},
	} {
		checkMatch(t, c.inv, "a,b", c.want)
	}
}

// TestUngroupedWithParent: reconcile_inventory takes b out of ungrouped,
// as it is in other, and top loses it too (checked with ansible-core:
// top,a,d targets a and d, top alone nothing), which the flattened
// groups do not show, so the limit is left to Ansible.
func TestUngroupedWithParent(t *testing.T) {
	inv := Inventory{
		Hosts:    []string{"a", "b", "c", "d"},
		Groups:   map[string][]string{"top": {"b"}, "ungrouped": {"b"}, "other": {"a", "b", "c", "d"}},
		Children: map[string][]string{"top": {"ungrouped"}},
	}
	checkMatch(t, inv, "top,a,d", nil)
	checkMatch(t, inv, "a", nil)
	// ungrouped without a parent other than all is evaluated.
	inv.Children = map[string][]string{"all": {"ungrouped"}}
	checkMatch(t, inv, "ungrouped,a,d", []string{"a", "d"})
}

// TestLocalhostFallback: a localhost name that matches nothing is the
// inventory's localhost-like host (checked with ansible-core: all:!localhost
// runs a and b on hosts 127.0.0.1, a, b, and nothing on 127.0.0.1 alone).
func TestLocalhostFallback(t *testing.T) {
	for _, c := range []struct {
		inv   Inventory
		limit string
		want  []string // nil: unevaluable
	}{
		{Inventory{Hosts: []string{"127.0.0.1", "a", "b"}}, "all:!localhost", []string{"a", "b"}},
		{Inventory{Hosts: []string{"::1", "a"}}, "all,!localhost,!127.0.0.1", []string{"a"}},
		{Inventory{Hosts: []string{"127.0.0.1", "a", "b"}}, "localhost", []string{"127.0.0.1"}},
		{Inventory{Hosts: []string{"127.0.0.1", "a"}, Groups: map[string][]string{"g": {"a"}}}, "g,localhost", []string{"127.0.0.1", "a"}},
		{Inventory{Hosts: []string{"a", "b"}}, "all:!localhost", []string{"a", "b"}},
		{Inventory{Hosts: []string{"a", "b"}}, "localhost", []string{}},
		// A host or group of that name is matched as such, but a slice
		// without its hosts falls back to a localhost-like host there
		// (checked with ansible-core: a,b,localhost on the slice
		// 127.0.0.1, a of hosts 127.0.0.1, a, b, c, d with group
		// localhost={c} runs 127.0.0.1, which the whole inventory does not).
		{Inventory{Hosts: []string{"localhost", "127.0.0.1", "a"}}, "all:!localhost", nil},
		{Inventory{Hosts: []string{"localhost", "127.0.0.1", "a"}}, "a,localhost", nil},
		{Inventory{Hosts: []string{"127.0.0.1", "a"}, Groups: map[string][]string{"localhost": {"a"}}}, "all:!localhost", nil},
		{Inventory{Hosts: []string{"127.0.0.1", "a", "b", "c", "d"}, Groups: map[string][]string{"localhost": {"c"}}}, "a,b,localhost", nil},
		// It holds every localhost-like host: a slice without them has
		// none to fall back to.
		{Inventory{Hosts: []string{"localhost", "a"}}, "all:!localhost", []string{"a"}},
		// A group named localhost holding every localhost-like host
		// agrees too, but a play on hosts: localhost would not
		// (TestLocalhostPlay).
		{Inventory{Hosts: []string{"127.0.0.1", "a", "c"}, Groups: map[string][]string{"localhost": {"127.0.0.1", "c"}}}, "a,localhost", nil},
		{Inventory{Hosts: []string{"a", "b"}, Groups: map[string][]string{"localhost": {"a"}}}, "localhost", nil},
		// Two localhost-like hosts: Ansible takes the first one added,
		// which differs from slice to slice.
		{Inventory{Hosts: []string{"127.0.0.1", "::1", "a"}}, "all:!localhost", nil},
	} {
		checkMatch(t, c.inv, c.limit, c.want)
	}
}

// TestLocalhostPlay: a play on a localhost name falls back to a
// localhost-like host in a slice where the name matches nothing (checked
// with ansible-core: hosts: 127.0.0.1 with limit a,localhost on hosts a,
// b, localhost and z, group 127.0.0.1={b}, runs nothing, but runs
// localhost in the slice a, localhost; and hosts: localhost on hosts
// 127.0.0.1, ::1 and a runs 127.0.0.1, but ::1 in the slice ::1, a).
// Such an inventory is left to Ansible, whatever the limit names.
func TestLocalhostPlay(t *testing.T) {
	for _, c := range []struct {
		inv  Inventory
		want []string // nil: unevaluable
	}{
		{Inventory{Hosts: []string{"a", "b", "localhost", "z"}, Groups: map[string][]string{"127.0.0.1": {"b"}}}, nil},
		{Inventory{Hosts: []string{"a", "b"}, Groups: map[string][]string{"::1": {"b"}}}, nil},
		{Inventory{Hosts: []string{"127.0.0.1", "::1", "a"}}, nil},
		{Inventory{Hosts: []string{"a", "localhost", "127.0.0.1"}}, nil},
		// One localhost-like host and no such group: a play on a
		// localhost name selects it in its slice, and the implicit
		// localhost in the others, however the hosts are sliced.
		{Inventory{Hosts: []string{"a", "127.0.0.1", "z"}}, []string{"a"}},
	} {
		checkMatch(t, c.inv, "a", c.want)
	}
}

// TestRegexTimeout: a regex that gives up on one name leaves the whole
// limit to Ansible, even after it or an earlier pattern matched other
// hosts, rather than counting only the hosts matched before it gave up.
func TestRegexTimeout(t *testing.T) {
	saved := pyre.MatchTimeout
	pyre.MatchTimeout = 20 * time.Millisecond
	t.Cleanup(func() { pyre.MatchTimeout = saved })
	// (a+)+$ backtracks exponentially on a run of a's that ends otherwise.
	bomb := strings.Repeat("a", 40) + "!"
	for _, c := range []struct {
		inv   Inventory
		limit string
		want  []string // nil: unevaluable
	}{
		{Inventory{Hosts: []string{"aa", "b"}}, "~(a+)+$", []string{"aa"}},
		// The regex matches aa, then gives up on the next host.
		{Inventory{Hosts: []string{"aa", bomb, "b"}}, "~(a+)+$", nil},
		// An earlier pattern matched b.
		{Inventory{Hosts: []string{"b", bomb}}, "b,~(a+)+$", nil},
		{Inventory{Hosts: []string{"aa", "b", bomb}}, "all:!~(a+)+$", nil},
		{Inventory{Hosts: []string{"aa", "b", bomb}}, "all:&~(a+)+$", nil},
		// It gives up on a group's name.
		{Inventory{Hosts: []string{"aa", "b"}, Groups: map[string][]string{"g": {"b"}, bomb: {"aa"}}}, "b,~(a+)+$", nil},
	} {
		checkMatch(t, c.inv, c.limit, c.want)
	}
}

// checkMatch checks the hosts limit matches in inv; want nil means the
// limit must be left to Ansible.
func checkMatch(t *testing.T, inv Inventory, limit string, want []string) {
	t.Helper()
	l, ok := Parse(limit)
	if !ok {
		t.Fatalf("%q: not parsed", limit)
	}
	matched, ok := l.Match(&inv)
	if want == nil {
		if ok {
			t.Errorf("%q on %v: evaluated %v, want it left to Ansible", limit, inv.Hosts, matched)
		}
		return
	}
	got := []string{}
	for h := range matched {
		got = append(got, h)
	}
	sort.Strings(got)
	if !ok || !slices.Equal(got, want) {
		t.Errorf("%q on %v: %v %v, want %v", limit, inv.Hosts, got, ok, want)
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

// A literal pattern is looked up by name: the same hosts as its fnmatch
// regex finds, for every name of the golden inventory, as it is and with
// its groups renamed.
func TestLiteralLookup(t *testing.T) {
	raw, err := os.ReadFile("testdata/limits.json")
	if err != nil {
		t.Fatal(err)
	}
	var golden struct {
		Inventory Inventory `json:"inventory"`
	}
	if err := json.Unmarshal(raw, &golden); err != nil {
		t.Fatal(err)
	}
	names := []string{"all", "ungrouped", "nohost", "DB1", "web_prod"}
	names = append(names, golden.Inventory.Hosts...)
	for g := range golden.Inventory.Groups {
		names = append(names, g)
	}
	for _, inv := range []*Inventory{&golden.Inventory, safeGroupNames(&golden.Inventory)} {
		hostSet := map[string]bool{}
		for _, h := range inv.Hosts {
			hostSet[h] = true
		}
		groups := map[string][]string{"all": inv.Hosts, "ungrouped": nil}
		for g, m := range inv.Groups {
			groups[g] = m
		}
		for _, name := range names {
			l, ok := Parse(name)
			if !ok {
				continue
			}
			p := l.patterns[0]
			if p.literal != name {
				t.Errorf("%q: literal %q", name, p.literal)
				continue
			}
			fast, _ := enumerate(p, inv.Hosts, hostSet, groups)
			p.literal = ""
			slow, err := enumerate(p, inv.Hosts, hostSet, groups)
			if err != nil {
				t.Fatal(err)
			}
			if !maps.Equal(fast, slow) {
				t.Errorf("%q: lookup %v, regex %v", name, fast, slow)
			}
		}
	}
}
