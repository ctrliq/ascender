package tasks

import (
	"context"
	"time"

	"github.com/jackc/pgx/v5"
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
		if err == nil {
			return true, nil
		}
	}
	d.Log.ErrorContext(ctx, "fail policy-refused job", "id", id, "err", err)
	return true, err
}

// failPolicy fails a task refused by policy before it ran: its status,
// explanation and template, and the failed status everywhere a status
// goes (websocket, webhook, notifications).
func (d *Dispatcher) failPolicy(ctx context.Context, id int64, explanation string) error {
	err := d.DB.Tx(ctx, func(tx pgx.Tx) error {
		var ujt *int64
		if err := tx.QueryRow(ctx, `UPDATE main_unifiedjob SET status = 'failed', failed = true, finished = now(), job_explanation = $2, start_args = '', modified = now()
			WHERE id = $1 RETURNING unified_job_template_id`, id, explanation).Scan(&ujt); err != nil {
			return err
		}
		if ujt != nil {
			return d.templateFinished(ctx, tx, *ujt, "failed", id, true, time.Now())
		}
		return nil
	})
	if err != nil {
		return err
	}
	d.notify(id, "failed")
	return nil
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
