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
		wctx, cancel := policyWriteContext(ctx)
		err = d.failPolicy(wctx, id, expl)
		cancel()
		if err == nil || errors.Is(err, api.ErrNotRefusable) {
			return true, nil
		}
	}
	d.Log.ErrorContext(ctx, "fail policy-refused job", "id", id, "err", err)
	return true, err
}

// claimPolicyRefused is policyRefused for a task the dispatcher has just
// claimed, except a playbook job: as the old application evaluated it
// (after pre_run_hook), its run checks it once the inventory syncs and
// project update it depends on, and its own project sync, are done, so
// that the policies see the inventory and revision it runs with.
func (d *Dispatcher) claimPolicyRefused(ctx context.Context, id, ctype int64) (bool, error) {
	if ctype == d.CT.ID("main.job") {
		return false, nil
	}
	return d.policyRefused(ctx, id)
}

// policyWriteContext is the context a refusal is written in: detached
// from the run's (a refusal is written even when the run is canceled or
// the process is stopping) but bounded, so a blocked connection or row
// lock cannot hold the dispatcher or the workflow manager.
func policyWriteContext(ctx context.Context) (context.Context, context.CancelFunc) {
	return context.WithTimeout(context.WithoutCancel(ctx), 10*time.Second)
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
