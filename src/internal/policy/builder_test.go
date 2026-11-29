package policy

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
	"time"
)

func doc() map[string]any {
	return map[string]any{
		"name": "deploy", "launch_type": "manual", "limit": "", "forks": int64(10), "job_type_name": "job",
		"inventory":    map[string]any{"name": "prod-east", "total_hosts": int64(120)},
		"project":      nil,
		"created_by":   map[string]any{"username": "alice", "is_superuser": false, "teams": []any{map[string]any{"id": int64(1), "name": "ops"}}},
		"credentials":  []any{map[string]any{"name": "machine", "credential_type_name": "Machine"}},
		"extra_vars":   map[string]any{"env": "prod", "count": float64(3)},
		"labels":       []any{},
		"workflow_job": nil,
	}
}

func eval(t *testing.T, tree string, now time.Time) bool {
	t.Helper()
	n, err := ParseBuilder(json.RawMessage(tree))
	if err != nil {
		t.Fatal(err)
	}
	expr, err := ToCEL(n)
	if err != nil {
		t.Fatalf("ToCEL(%s): %v", tree, err)
	}
	got, err := TestExpression(context.Background(), expr, doc(), now)
	if err != nil {
		t.Fatalf("eval %s: %v", expr, err)
	}
	return got
}

func TestBuilderConditions(t *testing.T) {
	// A Wednesday, 14:30 UTC.
	now := time.Date(2026, 11, 25, 14, 30, 0, 0, time.UTC)
	cases := []struct {
		tree string
		want bool
	}{
		{`{"field":"inventory.name","operator":"starts_with","value":"prod"}`, true},
		{`{"field":"inventory.name","operator":"matches","value":"^dev-"}`, false},
		{`{"field":"limit","operator":"empty"}`, true},
		{`{"field":"project.name","operator":"equals","value":""}`, true}, // null reads as absent
		{`{"field":"inventory.total_hosts","operator":"gt","value":"50"}`, true},
		{`{"field":"forks","operator":"le","value":5}`, false},
		{`{"field":"created_by.is_superuser","operator":"is_false"}`, true},
		{`{"field":"created_by.teams.name","operator":"includes","value":"ops"}`, true},
		{`{"field":"created_by.teams.name","operator":"excludes","value":"ops"}`, false},
		{`{"field":"credentials.credential_type_name","operator":"any_matches","value":"(?i)^machine$"}`, true},
		{`{"field":"labels.name","operator":"empty"}`, true},
		{`{"field":"launch_type","operator":"in","value":["manual","relaunch"]}`, true},
		{`{"field":"extra_vars","var":"env","operator":"equals","value":"prod"}`, true},
		{`{"field":"extra_vars","var":"count","operator":"equals","value":"3"}`, true},
		{`{"field":"extra_vars","var":"missing","operator":"defined"}`, false},
		{`{"field":"extra_vars","var":"count","operator":"contains","value":"3"}`, false}, // not text
		{`{"field":"now","operator":"weekday_in","value":[3],"tz":"UTC"}`, true},
		{`{"field":"now","operator":"weekday_in","value":[0,6],"tz":"UTC"}`, false},
		{`{"field":"now","operator":"hour_between","value":{"from":9,"to":17},"tz":"UTC"}`, true},
		{`{"field":"now","operator":"hour_between","value":{"from":9,"to":17},"tz":"Asia/Tokyo"}`, false}, // 23:30 there
		{`{"field":"now","operator":"hour_between","value":{"from":22,"to":6},"tz":"Asia/Tokyo"}`, true},
		{`{"op":"and","children":[{"field":"inventory.name","operator":"contains","value":"prod"},{"field":"limit","operator":"empty"}]}`, true},
		{`{"op":"or","not":true,"children":[{"field":"inventory.name","operator":"contains","value":"prod"},{"field":"forks","operator":"gt","value":100}]}`, false},
	}
	for _, c := range cases {
		if got := eval(t, c.tree, now); got != c.want {
			t.Errorf("%s: got %v, want %v", c.tree, got, c.want)
		}
	}
}

func TestBuilderRejects(t *testing.T) {
	for _, tree := range []string{
		`{"field":"nope","operator":"equals","value":"x"}`,
		`{"field":"limit","operator":"gt","value":"x"}`,
		`{"field":"limit","operator":"matches","value":"("}`,
		`{"field":"now","operator":"weekday_in","value":[7]}`,
		`{"field":"now","operator":"hour_between","value":{"from":1,"to":1}}`,
		`{"field":"now","operator":"weekday_in","value":[1],"tz":"Mars/Base"}`,
		`{"op":"and","children":[]}`,
		`{"field":"extra_vars","operator":"defined"}`,
	} {
		n, err := ParseBuilder(json.RawMessage(tree))
		if err != nil {
			continue
		}
		if expr, err := ToCEL(n); err == nil {
			t.Errorf("%s: accepted as %s", tree, expr)
		}
	}
}

func TestCompile(t *testing.T) {
	if _, err := Compile(`input.?name.orValue("") == "x"`); err != nil {
		t.Fatal(err)
	}
	if _, err := Compile(`"text"`); err == nil || !strings.Contains(err.Error(), "true or false") {
		t.Fatalf("non-bool accepted: %v", err)
	}
	if _, err := Compile(`input.name ==`); err == nil {
		t.Fatal("syntax error accepted")
	}
	// A string literal's escapes survive quoting.
	n := &Node{Field: "name", Operator: "equals", Value: "a\"b\\c\n"}
	expr, err := ToCEL(n)
	if err != nil {
		t.Fatal(err)
	}
	got, err := TestExpression(context.Background(), expr, map[string]any{"name": "a\"b\\c\n"}, time.Now())
	if err != nil || !got {
		t.Fatalf("%s: %v %v", expr, got, err)
	}
}

func TestPolicyAppliesTo(t *testing.T) {
	inv, wf := int64(7), int64(9)
	s := &Subject{JobType: TypeJob, InventoryID: &inv, WorkflowTemplateIDs: []int64{wf}}
	cases := []struct {
		p    Policy
		want bool
	}{
		{Policy{ScopeType: ScopeGlobal}, true},
		{Policy{ScopeType: ScopeGlobal, JobTypes: []string{TypeAdHocCommand}}, false},
		{Policy{ScopeType: ScopeInventory, ScopeID: &inv}, true},
		{Policy{ScopeType: ScopeInventory, ScopeID: &wf}, false},
		{Policy{ScopeType: ScopeWorkflowJobTemplate, ScopeID: &wf}, true},
		{Policy{ScopeType: ScopeProject, ScopeID: &inv}, false},
		{Policy{ScopeType: ScopeInventory}, false},
	}
	for i, c := range cases {
		if got := c.p.AppliesTo(s); got != c.want {
			t.Errorf("%d: got %v, want %v", i, got, c.want)
		}
	}
}

func TestDecisionSettle(t *testing.T) {
	d := &Decision{Errors: []string{"x"}}
	d.settle(false)
	if d.Allowed() || d.Result != ResultError {
		t.Fatalf("fail closed: %+v", d)
	}
	d.settle(true)
	if !d.Allowed() || !d.FailOpen {
		t.Fatalf("fail open: %+v", d)
	}
	d = &Decision{Errors: []string{"x"}, Violations: []string{"v"}}
	d.settle(true)
	if d.Allowed() || d.Result != ResultDenied {
		t.Fatalf("violation with fail open: %+v", d)
	}
	d = &Decision{Warnings: []string{"w"}}
	d.settle(false)
	if !d.Allowed() || d.Result != ResultWarned {
		t.Fatalf("warn: %+v", d)
	}
	var none *Decision
	if !none.Allowed() {
		t.Fatal("nil decision refuses")
	}
}

// A condition's 0 or false survives the stored tree, which is the tree
// marshalled again (the policy form's edit reads it back).
func TestBuilderKeepsZeroValues(t *testing.T) {
	n, err := ParseBuilder(json.RawMessage(`{"op":"and","children":[{"field":"verbosity","operator":"gt","value":0}]}`))
	if err != nil {
		t.Fatal(err)
	}
	stored, _ := json.Marshal(n)
	back, err := ParseBuilder(stored)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := ToCEL(back); err != nil {
		t.Fatalf("stored tree %s no longer compiles: %v", stored, err)
	}
}

// A variable compared with text that ParseFloat would read as a number
// stays text.
func TestBuilderVariableLiterals(t *testing.T) {
	for v, want := range map[string]string{"3": "3", "-2.5": "-2.5", "1e3": "1e3", "NaN": `"NaN"`, "Infinity": `"Infinity"`, "0x1p3": `"0x1p3"`, "1_000": `"1_000"`, "true": "true"} {
		expr, err := ToCEL(&Node{Field: "extra_vars", Var: "x", Operator: "equals", Value: v})
		if err != nil {
			t.Fatalf("%s: %v", v, err)
		}
		if !strings.HasSuffix(expr, " == "+want+")") {
			t.Errorf("%s: %s", v, expr)
		}
		if _, err := Compile(expr); err != nil {
			t.Errorf("%s: %v", v, err)
		}
	}
}

func TestEngineLastSeenDisabled(t *testing.T) {
	e := &Engine{}
	if e.lastSeenDisabled() {
		t.Fatal("unknown mode read as disabled")
	}
	for mode, want := range map[string]bool{ModeDisabled: true, "": true, ModeInternal: false, ModeExternal: false} {
		m := mode
		e.lastMode.Store(&m)
		if got := e.lastSeenDisabled(); got != want {
			t.Errorf("%q: %v", mode, got)
		}
	}
}

// Nulls inside lists keep their positions: the expression sees the list
// the job will run with.
func TestCELInputKeepsListNulls(t *testing.T) {
	in := CELInput(map[string]any{"extra_vars": map[string]any{"targets": []any{nil, "prod"}, "gone": nil}})
	ok, err := TestExpression(context.Background(), `size(input.extra_vars.targets) == 2 && input.extra_vars.targets[1] == "prod" && input.extra_vars.targets[0] == null && !has(input.extra_vars.gone)`, in, time.Now())
	if err != nil || !ok {
		t.Fatalf("got %v, %v", ok, err)
	}
}

func TestTruncateByCharacters(t *testing.T) {
	name := strings.Repeat("名", 200)
	if got := truncate(name, 512); got != name {
		t.Fatalf("cut a name that fits: %d bytes", len(got))
	}
	if got := truncate(name, 3); got != "名名名" {
		t.Fatalf("got %q", got)
	}
}
