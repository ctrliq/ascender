package tasks

import (
	"context"
	"errors"
	"time"

	"github.com/ctrliq/ascender/internal/api"
)

// policyRefused evaluates a task that is about to start against the
// policies (docs/policies.md) and, when they refuse it, fails it with
// their explanation. It reports whether the task was refused, and an
// error when failing it did not work, even after retrying: the task is
// then not run, but still waiting.
func (d *Dispatcher) policyRefused(ctx context.Context, id int64) (bool, error) {
	if d.API == nil {
		return false, nil
	}
	expl := d.API.PolicyStartCheck(ctx, id)
	if expl == "" {
		return false, nil
	}
	d.Log.WarnContext(ctx, "job refused by policy enforcement", "id", id)
	var err error
	for attempt := 0; attempt < 3; attempt++ {
		if attempt > 0 {
			time.Sleep(time.Duration(attempt) * time.Second)
		}
		// Not the run's context: a refusal is written even when the run
		// is being canceled or the process is stopping.
		wctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 10*time.Second)
		err = d.failPolicy(wctx, id, expl)
		cancel()
		if err == nil || errors.Is(err, api.ErrNotRefusable) {
			return true, nil
		}
	}
	d.Log.ErrorContext(ctx, "fail policy-refused job", "id", id, "err", err)
	return true, err
}

// failPolicy fails a task refused by policy before it ran, through the
// API's one refusal path (api.Server.FailRefusedJob).
func (d *Dispatcher) failPolicy(ctx context.Context, id int64, explanation string) error {
	return d.API.FailRefusedJob(ctx, id, explanation)
}

// runPolicyPrune deletes policy decisions older than
// POLICY_DECISION_RETENTION_DAYS, shortly after start and every six hours.
// The delete is by age, so every task process running it is harmless.
func (d *Dispatcher) runPolicyPrune(ctx context.Context) {
	if d.API == nil {
		return
	}
	first := time.NewTimer(2 * time.Minute)
	every := time.NewTicker(6 * time.Hour)
	defer first.Stop()
	defer every.Stop()
	prune := func() {
		n, err := d.API.PolicyEngine().Prune(ctx)
		if err != nil {
			d.Log.ErrorContext(ctx, "prune policy decisions", "err", err)
		} else if n > 0 {
			d.Log.InfoContext(ctx, "pruned policy decisions", "deleted", n)
		}
	}
	for {
		select {
		case <-ctx.Done():
			return
		case <-first.C:
			d.safely("policy decision prune", prune)
		case <-every.C:
			d.safely("policy decision prune", prune)
		}
	}
}
