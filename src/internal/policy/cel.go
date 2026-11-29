package policy

import (
	"context"
	"errors"
	"fmt"
	"math"
	"sync"
	"time"
	_ "time/tzdata" // CEL's getHours("America/Chicago") on hosts without zoneinfo

	"github.com/google/cel-go/cel"
	"github.com/google/cel-go/ext"
)

// costLimit bounds one evaluation: a policy that loops over a large list
// is stopped rather than holding the job.
const costLimit = 1_000_000

var (
	envOnce sync.Once
	celEnv  *cel.Env
	envErr  error
)

// Env is the CEL environment policies are compiled in: input, the job's
// document with its null values left out (so input.?inventory.?name
// reads as absent rather than failing), and now, the time of the decision.
func Env() (*cel.Env, error) {
	envOnce.Do(func() {
		celEnv, envErr = cel.NewEnv(
			cel.Variable("input", cel.MapType(cel.StringType, cel.DynType)),
			cel.Variable("now", cel.TimestampType),
			cel.OptionalTypes(),
			cel.CrossTypeNumericComparisons(true),
			ext.Strings(),
			ext.Lists(),
			ext.Sets(),
		)
	})
	return celEnv, envErr
}

// Program is a compiled policy expression.
type Program struct {
	prg cel.Program
}

// Compile checks an expression and prepares it. The expression must give
// true or false.
func Compile(expr string) (*Program, error) {
	env, err := Env()
	if err != nil {
		return nil, err
	}
	if expr == "" {
		return nil, errors.New("An expression is required.")
	}
	ast, iss := env.Compile(expr)
	if iss != nil && iss.Err() != nil {
		return nil, errors.New(iss.Err().Error())
	}
	if t := ast.OutputType(); !t.IsExactType(cel.BoolType) && !t.IsExactType(cel.DynType) {
		return nil, fmt.Errorf("The expression must give true or false, not %s.", t)
	}
	prg, err := env.Program(ast, cel.CostLimit(costLimit), cel.InterruptCheckFrequency(100), cel.EvalOptions(cel.OptOptimize))
	if err != nil {
		return nil, err
	}
	return &Program{prg: prg}, nil
}

// Eval runs the expression on a CELInput document: true means the job
// violates the policy.
func (p *Program) Eval(ctx context.Context, input map[string]any, now time.Time) (bool, error) {
	out, _, err := p.prg.ContextEval(ctx, map[string]any{"input": input, "now": now})
	if err != nil {
		return false, err
	}
	b, ok := out.Value().(bool)
	if !ok {
		return false, fmt.Errorf("the expression gave %v, not true or false", out.Value())
	}
	return b, nil
}

// CELInput is the document as expressions see it: null fields dropped
// (so has() and optional access read them as absent; list elements keep
// their nulls and positions), and
// whole numbers as integers, whether they came from the database or from
// JSON, so input.forks > 5 and input.extra_vars.count == 3 behave alike
// in either.
func CELInput(in map[string]any) map[string]any {
	out, _ := celValue(in).(map[string]any)
	if out == nil {
		out = map[string]any{}
	}
	return out
}

func celValue(v any) any {
	switch t := v.(type) {
	case map[string]any:
		m := make(map[string]any, len(t))
		for k, x := range t {
			if x == nil {
				continue
			}
			m[k] = celValue(x)
		}
		return m
	case []any:
		l := make([]any, 0, len(t))
		for _, x := range t {
			l = append(l, celValue(x))
		}
		return l
	case float64:
		if t == math.Trunc(t) && math.Abs(t) < 1<<53 {
			return int64(t)
		}
		return t
	case int:
		return int64(t)
	case int32:
		return int64(t)
	}
	return v
}

// programCache keeps compiled policies by id and version.
type programCache struct {
	mu sync.Mutex
	m  map[[2]int64]*Program
}

func (c *programCache) get(p *Policy) (*Program, error) {
	key := [2]int64{p.ID, p.Version}
	c.mu.Lock()
	prg, ok := c.m[key]
	c.mu.Unlock()
	if ok {
		return prg, nil
	}
	prg, err := Compile(p.Expression)
	if err != nil {
		return nil, err
	}
	c.mu.Lock()
	if c.m == nil || len(c.m) > 1000 {
		c.m = map[[2]int64]*Program{}
	}
	c.m[key] = prg
	c.mu.Unlock()
	return prg, nil
}
