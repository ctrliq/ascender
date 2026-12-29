package hostpattern

import (
	"encoding/json"
	"os"
	"sort"
	"testing"
)

// TestLimitsGolden checks every limit of testdata/limits.json (written by
// gen_limits.py with ansible-core) against the hosts Ansible targets, and
// that the limits the generator marks unevaluable are refused.
func TestLimitsGolden(t *testing.T) {
	raw, err := os.ReadFile("testdata/limits.json")
	if err != nil {
		t.Fatal(err)
	}
	var golden struct {
		Inventory Inventory `json:"inventory"`
		Cases     []struct {
			Limit string    `json:"limit"`
			Hosts *[]string `json:"hosts"`
		} `json:"cases"`
	}
	if err := json.Unmarshal(raw, &golden); err != nil {
		t.Fatal(err)
	}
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
		matched, ok := l.Match(&golden.Inventory)
		if !ok {
			t.Errorf("%q: match gave up", c.Limit)
			continue
		}
		got := []string{}
		for h := range matched {
			got = append(got, h)
		}
		sort.Strings(got)
		want := *c.Hosts
		gj, _ := json.Marshal(got)
		wj, _ := json.Marshal(want)
		if string(gj) != string(wj) {
			t.Errorf("%q: got %s, want %s", c.Limit, gj, wj)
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
