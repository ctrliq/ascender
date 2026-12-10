package api

import (
	"context"
	"testing"

	"github.com/ctrliq/ascender/internal/credplugins"
)

// A lookup learns its job from the workload scope, and from the test views
// whether it is the tested lookup (whose value is thrown away) or one for a
// field of the tested credential (whose value the tested lookup uses).
func TestLookupRun(t *testing.T) {
	job := WithWorkloadScope(context.Background(), (&Server{}).NewWorkloadScope(42, 600))
	for _, c := range []struct {
		name string
		ctx  context.Context
		want credplugins.Env
	}{
		{"nothing", context.Background(), credplugins.Env{}},
		{"job", job, credplugins.Env{JobID: 42, JobTimeout: 600}},
		{"tested lookup", context.WithValue(context.Background(), lookupTestKey{}, testLookup), credplugins.Env{Test: true, TestDiscard: true}},
		{"tested credential's input", context.WithValue(context.Background(), lookupTestKey{}, testInputs), credplugins.Env{Test: true}},
	} {
		var env credplugins.Env
		lookupRun(c.ctx, &env)
		if env.JobID != c.want.JobID || env.JobTimeout != c.want.JobTimeout || env.Test != c.want.Test || env.TestDiscard != c.want.TestDiscard {
			t.Errorf("%s: got %+v, want %+v", c.name, env, c.want)
		}
	}
}
