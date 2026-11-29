package policy

import (
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"strconv"
	"strings"
	"time"
)

// Field kinds of the builder.
const (
	KindString = "string"
	KindInt    = "integer"
	KindBool   = "boolean"
	KindList   = "list"     // a list of objects, compared on one of their fields
	KindVar    = "variable" // an extra variable, named in the condition
	KindTime   = "time"     // the time of the decision
)

// Field is one thing a builder condition can test.
type Field struct {
	Key   string   `json:"key"`
	Label string   `json:"label"`
	Kind  string   `json:"kind"`
	Group string   `json:"group"`
	Types []string `json:"job_types"`
	// Choices are suggested values.
	Choices []string `json:"choices,omitempty"`
	// path is the document path; for a list, item is the field of each
	// element compared.
	path []string
	item string
}

var allTypes = JobTypes

// Fields are the builder's fields, in display order.
var Fields = []Field{
	{Key: "name", Label: "Job name", Kind: KindString, Group: "Job", Types: allTypes},
	{Key: "launch_type", Label: "Launch type", Kind: KindString, Group: "Job", Types: allTypes,
		Choices: []string{"manual", "relaunch", "callback", "scheduled", "dependency", "workflow", "webhook", "scm"}},
	{Key: "job_type", Label: "Job type (run or check)", Kind: KindString, Group: "Job", Types: []string{TypeJob, TypeAdHocCommand, TypeProjectUpdate, TypeSystemJob},
		Choices: []string{"run", "check"}},
	{Key: "limit", Label: "Limit", Kind: KindString, Group: "Job", Types: []string{TypeJob, TypeWorkflowJob, TypeAdHocCommand, TypeInventoryUpdate}},
	{Key: "forks", Label: "Forks", Kind: KindInt, Group: "Job", Types: []string{TypeJob, TypeAdHocCommand}},
	{Key: "verbosity", Label: "Verbosity", Kind: KindInt, Group: "Job", Types: []string{TypeJob, TypeAdHocCommand, TypeInventoryUpdate}},
	{Key: "timeout", Label: "Timeout", Kind: KindInt, Group: "Job", Types: []string{TypeJob}},
	{Key: "playbook", Label: "Playbook", Kind: KindString, Group: "Job", Types: []string{TypeJob}},
	{Key: "scm_branch", Label: "Source control branch", Kind: KindString, Group: "Job", Types: []string{TypeJob, TypeWorkflowJob, TypeProjectUpdate, TypeInventoryUpdate}},
	{Key: "job_tags", Label: "Job tags", Kind: KindString, Group: "Job", Types: []string{TypeJob, TypeWorkflowJob, TypeProjectUpdate}},
	{Key: "skip_tags", Label: "Skip tags", Kind: KindString, Group: "Job", Types: []string{TypeJob, TypeWorkflowJob}},
	{Key: "become_enabled", Label: "Privilege escalation", Kind: KindBool, Group: "Job", Types: []string{TypeJob, TypeAdHocCommand}},
	{Key: "diff_mode", Label: "Show changes", Kind: KindBool, Group: "Job", Types: []string{TypeJob, TypeAdHocCommand}},
	{Key: "module_name", Label: "Module", Kind: KindString, Group: "Job", Types: []string{TypeAdHocCommand}},
	{Key: "module_args", Label: "Module arguments", Kind: KindString, Group: "Job", Types: []string{TypeAdHocCommand}},
	{Key: "source", Label: "Inventory source type", Kind: KindString, Group: "Job", Types: []string{TypeInventoryUpdate}},
	{Key: "extra_vars", Label: "Extra variable", Kind: KindVar, Group: "Job", Types: []string{TypeJob, TypeWorkflowJob, TypeAdHocCommand, TypeSystemJob}},
	{Key: "created_by.username", Label: "Launched by (username)", Kind: KindString, Group: "User", Types: allTypes},
	{Key: "created_by.is_superuser", Label: "Launched by a system administrator", Kind: KindBool, Group: "User", Types: allTypes},
	{Key: "created_by.teams.name", Label: "Launching user's teams", Kind: KindList, Group: "User", Types: allTypes},
	{Key: "organization.name", Label: "Organization", Kind: KindString, Group: "Resources", Types: allTypes},
	{Key: "inventory.name", Label: "Inventory", Kind: KindString, Group: "Resources", Types: []string{TypeJob, TypeWorkflowJob, TypeAdHocCommand, TypeInventoryUpdate}},
	{Key: "inventory.kind", Label: "Inventory kind", Kind: KindString, Group: "Resources", Types: []string{TypeJob, TypeWorkflowJob, TypeAdHocCommand, TypeInventoryUpdate},
		Choices: []string{"", "smart", "constructed"}},
	{Key: "inventory.total_hosts", Label: "Inventory host count", Kind: KindInt, Group: "Resources", Types: []string{TypeJob, TypeWorkflowJob, TypeAdHocCommand, TypeInventoryUpdate}},
	{Key: "inventory.hosts_with_active_failures", Label: "Inventory hosts with failures", Kind: KindInt, Group: "Resources", Types: []string{TypeJob, TypeWorkflowJob, TypeAdHocCommand}},
	{Key: "inventory_source.name", Label: "Inventory source", Kind: KindString, Group: "Resources", Types: []string{TypeInventoryUpdate}},
	{Key: "project.name", Label: "Project", Kind: KindString, Group: "Resources", Types: []string{TypeJob, TypeProjectUpdate, TypeInventoryUpdate}},
	{Key: "project.scm_url", Label: "Project source control URL", Kind: KindString, Group: "Resources", Types: []string{TypeJob, TypeProjectUpdate, TypeInventoryUpdate}},
	{Key: "project.scm_type", Label: "Project source control type", Kind: KindString, Group: "Resources", Types: []string{TypeJob, TypeProjectUpdate, TypeInventoryUpdate},
		Choices: []string{"", "git", "svn", "insights", "archive"}},
	{Key: "job_template.name", Label: "Job template", Kind: KindString, Group: "Resources", Types: []string{TypeJob}},
	{Key: "workflow_job_template.name", Label: "Workflow job template", Kind: KindString, Group: "Resources", Types: []string{TypeJob, TypeWorkflowJob, TypeProjectUpdate, TypeInventoryUpdate, TypeSystemJob}},
	{Key: "system_job_template.name", Label: "Management job template", Kind: KindString, Group: "Resources", Types: []string{TypeSystemJob}},
	{Key: "schedule.name", Label: "Schedule", Kind: KindString, Group: "Resources", Types: allTypes},
	{Key: "execution_environment.name", Label: "Execution environment", Kind: KindString, Group: "Resources", Types: []string{TypeJob, TypeAdHocCommand, TypeProjectUpdate, TypeInventoryUpdate}},
	{Key: "execution_environment.image", Label: "Execution environment image", Kind: KindString, Group: "Resources", Types: []string{TypeJob, TypeAdHocCommand, TypeProjectUpdate, TypeInventoryUpdate}},
	{Key: "instance_group.name", Label: "Instance group (at start)", Kind: KindString, Group: "Resources", Types: []string{TypeJob, TypeAdHocCommand, TypeProjectUpdate, TypeInventoryUpdate, TypeSystemJob}},
	{Key: "credentials.name", Label: "Credentials (name)", Kind: KindList, Group: "Resources", Types: []string{TypeJob, TypeAdHocCommand, TypeProjectUpdate, TypeInventoryUpdate}},
	{Key: "credentials.credential_type_name", Label: "Credentials (type)", Kind: KindList, Group: "Resources", Types: []string{TypeJob, TypeAdHocCommand, TypeProjectUpdate, TypeInventoryUpdate}},
	{Key: "labels.name", Label: "Labels", Kind: KindList, Group: "Resources", Types: []string{TypeJob, TypeWorkflowJob}},
	{Key: "now", Label: "Time of launch or start", Kind: KindTime, Group: "Time", Types: allTypes},
}

func init() {
	for i := range Fields {
		f := &Fields[i]
		f.path = strings.Split(f.Key, ".")
		if f.Kind == KindList {
			f.item = f.path[len(f.path)-1]
			f.path = f.path[:len(f.path)-1]
		}
	}
}

func fieldByKey(key string) (*Field, bool) {
	for i := range Fields {
		if Fields[i].Key == key {
			return &Fields[i], true
		}
	}
	return nil, false
}

// Operator is one comparison of the builder.
type Operator struct {
	Key   string `json:"key"`
	Label string `json:"label"`
	// Value is what the operator takes: "" (nothing), "text", "list",
	// "number", "regex", "days", "hours".
	Value string `json:"value"`
}

// Operators are the comparisons each field kind offers.
var Operators = map[string][]Operator{
	KindString: {
		{"equals", "equals", "text"}, {"not_equals", "does not equal", "text"},
		{"contains", "contains", "text"}, {"not_contains", "does not contain", "text"},
		{"starts_with", "starts with", "text"}, {"ends_with", "ends with", "text"},
		{"matches", "matches regular expression", "regex"}, {"not_matches", "does not match regular expression", "regex"},
		{"in", "is one of", "list"}, {"not_in", "is not one of", "list"},
		{"empty", "is empty", ""}, {"not_empty", "is not empty", ""},
	},
	KindInt: {
		{"equals", "=", "number"}, {"not_equals", "≠", "number"},
		{"gt", ">", "number"}, {"ge", "≥", "number"}, {"lt", "<", "number"}, {"le", "≤", "number"},
	},
	KindBool: {{"is_true", "is true", ""}, {"is_false", "is false", ""}},
	KindList: {
		{"includes", "include", "text"}, {"excludes", "do not include", "text"},
		{"any_matches", "include one matching", "regex"}, {"none_match", "include none matching", "regex"},
		{"empty", "are empty", ""}, {"not_empty", "are not empty", ""},
	},
	KindVar: {
		{"defined", "is defined", ""}, {"not_defined", "is not defined", ""},
		{"equals", "equals", "text"}, {"not_equals", "does not equal", "text"},
		{"contains", "contains", "text"}, {"matches", "matches regular expression", "regex"},
	},
	KindTime: {
		{"weekday_in", "falls on", "days"}, {"weekday_not_in", "does not fall on", "days"},
		{"hour_between", "is between the hours", "hours"}, {"hour_not_between", "is not between the hours", "hours"},
	},
}

// Node is a builder condition tree: a group (op and/or with children,
// optionally negated) or a condition (field, operator, value). A
// variable condition names the variable in Var; a time condition gives
// its zone in TZ.
type Node struct {
	Op       string  `json:"op,omitempty"`
	Not      bool    `json:"not,omitempty"`
	Children []*Node `json:"children,omitempty"`
	Field    string  `json:"field,omitempty"`
	Operator string  `json:"operator,omitempty"`
	// Value has no omitempty: a condition's 0 or false is a value.
	Value any    `json:"value"`
	Var   string `json:"var,omitempty"`
	TZ    string `json:"tz,omitempty"`
}

// ParseBuilder decodes a builder tree.
func ParseBuilder(raw json.RawMessage) (*Node, error) {
	var n Node
	if err := json.Unmarshal(raw, &n); err != nil {
		return nil, fmt.Errorf("The condition tree is not valid: %v", err)
	}
	return &n, nil
}

// ToCEL renders a builder tree as the CEL expression it stands for.
func ToCEL(n *Node) (string, error) {
	s, err := nodeCEL(n, 0)
	if err != nil {
		return "", err
	}
	return s, nil
}

const maxDepth = 10

func nodeCEL(n *Node, depth int) (string, error) {
	if n == nil {
		return "", errors.New("A condition is empty.")
	}
	if depth > maxDepth {
		return "", errors.New("Conditions are nested too deeply.")
	}
	var s string
	if n.Op != "" {
		if n.Op != "and" && n.Op != "or" {
			return "", fmt.Errorf("Unknown group operator %q.", n.Op)
		}
		if len(n.Children) == 0 {
			return "", errors.New("A group needs at least one condition.")
		}
		parts := make([]string, 0, len(n.Children))
		for _, c := range n.Children {
			p, err := nodeCEL(c, depth+1)
			if err != nil {
				return "", err
			}
			parts = append(parts, p)
		}
		join := " && "
		if n.Op == "or" {
			join = " || "
		}
		s = strings.Join(parts, join)
		if len(parts) > 1 || n.Not {
			s = "(" + s + ")"
		}
	} else {
		var err error
		if s, err = conditionCEL(n); err != nil {
			return "", err
		}
	}
	if n.Not {
		s = "!" + s
	}
	return s, nil
}

// accessor reads a document path with optional selection, so a missing
// object reads as the default rather than failing.
func accessor(path []string, def string) string {
	var b strings.Builder
	b.WriteString("input")
	for _, p := range path {
		b.WriteString(".?")
		b.WriteString(p)
	}
	b.WriteString(".orValue(" + def + ")")
	return b.String()
}

func lit(s string) string { return strconv.Quote(s) }

func valueString(v any) (string, error) {
	switch t := v.(type) {
	case string:
		return t, nil
	case float64:
		return strconv.FormatFloat(t, 'f', -1, 64), nil
	case bool:
		return strconv.FormatBool(t), nil
	case nil:
		return "", errors.New("A value is required.")
	}
	return "", errors.New("The value must be text.")
}

func valueList(v any) ([]string, error) {
	switch t := v.(type) {
	case []any:
		out := make([]string, 0, len(t))
		for _, x := range t {
			s, err := valueString(x)
			if err != nil {
				return nil, err
			}
			out = append(out, s)
		}
		if len(out) == 0 {
			return nil, errors.New("At least one value is required.")
		}
		return out, nil
	case string:
		var out []string
		for _, p := range strings.Split(t, ",") {
			if p = strings.TrimSpace(p); p != "" {
				out = append(out, p)
			}
		}
		if len(out) == 0 {
			return nil, errors.New("At least one value is required.")
		}
		return out, nil
	}
	return nil, errors.New("The value must be a list.")
}

func regexLit(v any) (string, error) {
	s, err := valueString(v)
	if err != nil {
		return "", err
	}
	if _, err := regexp.Compile(s); err != nil {
		return "", fmt.Errorf("The regular expression is not valid: %v", err)
	}
	return lit(s), nil
}

func numberLit(v any) (string, error) {
	switch t := v.(type) {
	case float64:
		return strconv.FormatFloat(t, 'f', -1, 64), nil
	case string:
		f, err := strconv.ParseFloat(strings.TrimSpace(t), 64)
		if err != nil {
			return "", errors.New("A valid number is required.")
		}
		return strconv.FormatFloat(f, 'f', -1, 64), nil
	}
	return "", errors.New("A valid number is required.")
}

// plainNumber is a decimal number as CEL writes one; ParseFloat also
// takes "NaN", "Inf", hex and underscores, which CEL does not.
var plainNumber = regexp.MustCompile(`^-?[0-9]+(\.[0-9]+)?([eE][+-]?[0-9]+)?$`)

// typedLit is a variable's comparison value: a number or boolean when it
// reads as one, text otherwise.
func typedLit(v any) (string, error) {
	switch t := v.(type) {
	case float64, bool:
		return valueString(t)
	case string:
		if t == "true" || t == "false" {
			return t, nil
		}
		if plainNumber.MatchString(t) {
			return t, nil
		}
		return lit(t), nil
	}
	return "", errors.New("A value is required.")
}

func conditionCEL(n *Node) (string, error) {
	f, ok := fieldByKey(n.Field)
	if !ok {
		return "", fmt.Errorf("Unknown field %q.", n.Field)
	}
	known := false
	var takes string
	for _, o := range Operators[f.Kind] {
		if o.Key == n.Operator {
			known, takes = true, o.Value
		}
	}
	if !known {
		return "", fmt.Errorf("%s does not take the operator %q.", f.Label, n.Operator)
	}
	switch f.Kind {
	case KindString:
		x := accessor(f.path, `""`)
		switch takes {
		case "":
			if n.Operator == "empty" {
				return x + ` == ""`, nil
			}
			return x + ` != ""`, nil
		case "regex":
			re, err := regexLit(n.Value)
			if err != nil {
				return "", err
			}
			if n.Operator == "not_matches" {
				return "!" + x + ".matches(" + re + ")", nil
			}
			return x + ".matches(" + re + ")", nil
		case "list":
			vals, err := valueList(n.Value)
			if err != nil {
				return "", err
			}
			quoted := make([]string, len(vals))
			for i, v := range vals {
				quoted[i] = lit(v)
			}
			l := "[" + strings.Join(quoted, ", ") + "]"
			if n.Operator == "not_in" {
				return "!(" + x + " in " + l + ")", nil
			}
			return x + " in " + l, nil
		}
		v, err := valueString(n.Value)
		if err != nil {
			return "", err
		}
		switch n.Operator {
		case "equals":
			return x + " == " + lit(v), nil
		case "not_equals":
			return x + " != " + lit(v), nil
		case "contains":
			return x + ".contains(" + lit(v) + ")", nil
		case "not_contains":
			return "!" + x + ".contains(" + lit(v) + ")", nil
		case "starts_with":
			return x + ".startsWith(" + lit(v) + ")", nil
		case "ends_with":
			return x + ".endsWith(" + lit(v) + ")", nil
		}
	case KindInt:
		num, err := numberLit(n.Value)
		if err != nil {
			return "", err
		}
		ops := map[string]string{"equals": "==", "not_equals": "!=", "gt": ">", "ge": ">=", "lt": "<", "le": "<="}
		return accessor(f.path, "0") + " " + ops[n.Operator] + " " + num, nil
	case KindBool:
		x := accessor(f.path, "false")
		if n.Operator == "is_true" {
			return x + " == true", nil
		}
		return x + " == false", nil
	case KindList:
		l := accessor(f.path, "[]")
		item := "e.?" + f.item + `.orValue("")`
		switch n.Operator {
		case "empty":
			return "size(" + l + ") == 0", nil
		case "not_empty":
			return "size(" + l + ") > 0", nil
		case "any_matches", "none_match":
			re, err := regexLit(n.Value)
			if err != nil {
				return "", err
			}
			s := l + ".exists(e, " + item + ".matches(" + re + "))"
			if n.Operator == "none_match" {
				return "!" + s, nil
			}
			return s, nil
		}
		v, err := valueString(n.Value)
		if err != nil {
			return "", err
		}
		s := l + ".exists(e, " + item + " == " + lit(v) + ")"
		if n.Operator == "excludes" {
			return "!" + s, nil
		}
		return s, nil
	case KindVar:
		if n.Var == "" {
			return "", errors.New("Name the extra variable.")
		}
		opt := `input.?extra_vars[?` + lit(n.Var) + `]`
		switch n.Operator {
		case "defined":
			return opt + ".hasValue()", nil
		case "not_defined":
			return "!" + opt + ".hasValue()", nil
		case "equals", "not_equals":
			v, err := typedLit(n.Value)
			if err != nil {
				return "", err
			}
			cmp := "=="
			if n.Operator == "not_equals" {
				cmp = "!="
			}
			return "(" + opt + ".hasValue() && " + opt + ".value() " + cmp + " " + v + ")", nil
		case "contains":
			v, err := valueString(n.Value)
			if err != nil {
				return "", err
			}
			return `(type(` + opt + `.orValue(null)) == string && ` + opt + `.value().contains(` + lit(v) + `))`, nil
		case "matches":
			re, err := regexLit(n.Value)
			if err != nil {
				return "", err
			}
			return `(type(` + opt + `.orValue(null)) == string && ` + opt + `.value().matches(` + re + `))`, nil
		}
	case KindTime:
		tz := n.TZ
		if tz == "" {
			tz = "UTC"
		}
		if _, err := time.LoadLocation(tz); err != nil {
			return "", fmt.Errorf("Unknown time zone %q.", tz)
		}
		switch n.Operator {
		case "weekday_in", "weekday_not_in":
			days, err := dayList(n.Value)
			if err != nil {
				return "", err
			}
			s := "now.getDayOfWeek(" + lit(tz) + ") in [" + days + "]"
			if n.Operator == "weekday_not_in" {
				return "!(" + s + ")", nil
			}
			return s, nil
		case "hour_between", "hour_not_between":
			from, to, err := hourRange(n.Value)
			if err != nil {
				return "", err
			}
			h := "now.getHours(" + lit(tz) + ")"
			var s string
			if from <= to {
				s = fmt.Sprintf("(%s >= %d && %s < %d)", h, from, h, to)
			} else {
				s = fmt.Sprintf("(%s >= %d || %s < %d)", h, from, h, to)
			}
			if n.Operator == "hour_not_between" {
				return "!" + s, nil
			}
			return s, nil
		}
	}
	return "", fmt.Errorf("%s does not take the operator %q.", f.Label, n.Operator)
}

// dayList reads weekdays, 0 for Sunday to 6 for Saturday as CEL's
// getDayOfWeek counts them.
func dayList(v any) (string, error) {
	l, ok := v.([]any)
	if !ok || len(l) == 0 {
		return "", errors.New("Choose at least one day.")
	}
	out := make([]string, 0, len(l))
	for _, x := range l {
		f, ok := x.(float64)
		if !ok || f < 0 || f > 6 || f != float64(int(f)) {
			return "", errors.New("Days are numbered 0 (Sunday) to 6 (Saturday).")
		}
		out = append(out, strconv.Itoa(int(f)))
	}
	return strings.Join(out, ", "), nil
}

// hourRange reads {"from": h, "to": h}: from inclusive, to exclusive, in
// 0-24; a range whose from is after its to wraps past midnight.
func hourRange(v any) (int, int, error) {
	m, ok := v.(map[string]any)
	if !ok {
		return 0, 0, errors.New("Give the hours as from and to.")
	}
	get := func(k string) (int, error) {
		f, ok := m[k].(float64)
		if !ok || f < 0 || f > 24 || f != float64(int(f)) {
			return 0, errors.New("Hours are whole numbers from 0 to 24.")
		}
		return int(f), nil
	}
	from, err := get("from")
	if err != nil {
		return 0, 0, err
	}
	to, err := get("to")
	if err != nil {
		return 0, 0, err
	}
	if from == to {
		return 0, 0, errors.New("The hours must differ.")
	}
	return from, to, nil
}
