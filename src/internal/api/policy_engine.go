package api

import (
	"context"
	"errors"
	"log/slog"
	"net/http"
	"sync"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/ctrliq/ascender/internal/db"
	"github.com/ctrliq/ascender/internal/extlog"
	"github.com/ctrliq/ascender/internal/policy"
)

// PolicyEngine is the server's policy engine, made on first use.
func (s *Server) PolicyEngine() *policy.Engine {
	s.policyOnce.Do(func() {
		s.policy = &policy.Engine{DB: s.DB, Secret: s.Cfg.SecretKey, Log: s.Log, OnDecision: s.shipPolicyDecision,
			ResolveExecutionEnvironment: s.EffectiveExecutionEnvironmentID}
	})
	return s.policy
}

// shipPolicyDecision sends a decision to the external loggers that take
// the "policy" logger, and logs refusals and errors to the console.
func (s *Server) shipPolicyDecision(ctx context.Context, d *policy.Decision) {
	if s.Log != nil && d.Result != policy.ResultAllowed {
		s.Log.LogAttrs(ctx, slog.LevelInfo, "policy decision", slog.Int64("decision", d.ID), slog.String("stage", d.Stage),
			slog.String("result", d.Result), slog.Bool("fail_open", d.FailOpen), slog.Int64("job", d.Subject.JobID), slog.String("job_type", d.Subject.JobType))
	}
	sh := extlog.Default()
	level := "INFO"
	if d.Result == policy.ResultDenied || d.Result == policy.ResultError {
		level = "WARNING"
	}
	if !sh.Wants(extlog.PolicyLogger, level) {
		return
	}
	var jobID any
	if d.Subject.JobID != 0 {
		jobID = d.Subject.JobID
	}
	extra := []extlog.Field{
		{Key: "decision_id", Value: d.ID}, {Key: "stage", Value: d.Stage}, {Key: "mode", Value: d.Mode}, {Key: "result", Value: d.Result},
		{Key: "fail_open", Value: d.FailOpen}, {Key: "unified_job_id", Value: jobID}, {Key: "job_type", Value: d.Subject.JobType},
		{Key: "job_name", Value: d.Subject.Name}, {Key: "username", Value: d.Subject.Username},
		{Key: "violations", Value: orEmpty(d.Violations)}, {Key: "warnings", Value: orEmpty(d.Warnings)}, {Key: "errors", Value: orEmpty(d.Errors)},
		{Key: "evaluations", Value: d.Evaluations}, {Key: "duration_ms", Value: d.Duration.Milliseconds()},
	}
	msg := "Policy decision " + d.Result + " for " + d.Subject.JobType + " " + d.Subject.Name
	rec := extlog.ServiceRecord(ctx, time.Now(), extlog.PolicyLogger, level, msg, extra)
	// An analytics logger's record carries its own data; without it the
	// formatter keeps only the lifecycle fields.
	rec.Data = rec.Extra
	sh.Emit(rec)
}

func orEmpty(l []string) []string {
	if l == nil {
		return []string{}
	}
	return l
}

type policyLaunchKey struct{}

// policyLaunchState collects a launch request's decisions, recorded once
// its transactions have ended (policyLaunch).
type policyLaunchState struct {
	mu        sync.Mutex
	decisions []*policy.Decision
}

func (st *policyLaunchState) add(d *policy.Decision) {
	st.mu.Lock()
	st.decisions = append(st.decisions, d)
	st.mu.Unlock()
}

// WithPolicyLaunchCheck marks a context whose launch a user is waiting
// for: the creators evaluate the new job before committing it and refuse
// a denied one with a 400. Launches nobody waits on (schedules, workflow
// nodes, webhooks, callbacks, dependencies) are checked when they start.
// The decisions are recorded by RecordPolicyLaunchDecisions.
func WithPolicyLaunchCheck(ctx context.Context) context.Context {
	return context.WithValue(ctx, policyLaunchKey{}, &policyLaunchState{})
}

func policyLaunchStateOf(ctx context.Context) *policyLaunchState {
	st, _ := ctx.Value(policyLaunchKey{}).(*policyLaunchState)
	return st
}

func policyLaunchChecked(ctx context.Context) bool {
	return policyLaunchStateOf(ctx) != nil
}

// RecordPolicyLaunchDecisions writes the decisions a launch request made,
// once its transactions have ended. A decision names its job only when the
// job was kept: a refused launch, or one rolled back for another reason,
// left none. A record that cannot be written is logged, and the decision
// still goes to the external log (it stood: the launch went its way);
// the job is evaluated, and recorded, again when it starts, and cannot
// start unless that record is written.
func (s *Server) RecordPolicyLaunchDecisions(ctx context.Context) {
	st := policyLaunchStateOf(ctx)
	if st == nil {
		return
	}
	st.mu.Lock()
	decisions := st.decisions
	st.decisions = nil
	st.mu.Unlock()
	ctx = context.WithoutCancel(ctx)
	for _, d := range decisions {
		keep := false
		if d.Subject != nil && d.Subject.JobID != 0 {
			_ = s.DB.Pool.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM main_unifiedjob WHERE id = $1)`, d.Subject.JobID).Scan(&keep)
		}
		e := s.PolicyEngine()
		if err := e.Record(ctx, d, keep); err != nil {
			if s.Log != nil {
				s.Log.ErrorContext(ctx, "record policy launch decision", "decision", d.ID, "err", err)
			}
			if e.OnDecision != nil {
				e.OnDecision(ctx, d)
			}
		}
	}
}

// policyLaunch marks a launch handler's requests for the launch check,
// and records the decisions once the handler, and so its transactions,
// are done.
func (s *Server) policyLaunch(h HandlerFunc) HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) error {
		r = r.WithContext(WithPolicyLaunchCheck(r.Context()))
		defer s.RecordPolicyLaunchDecisions(r.Context())
		return h(w, r)
	}
}

// policyRefusalOf returns the body of a launch refused by policy, or nil
// for any other error.
func policyRefusalOf(err error) map[string]any {
	var ae *APIError
	if !errors.As(err, &ae) {
		return nil
	}
	if m, ok := ae.Body.(map[string]any); ok {
		if _, ok := m["policy_decision"]; ok {
			return m
		}
	}
	return nil
}

// policyLaunchCheck evaluates a job inside the transaction that inserted
// it, when the request asked for it, reading only through that
// transaction. A denial rolls the launch back. The decision is recorded
// when the request is done (RecordPolicyLaunchDecisions).
func (s *Server) policyLaunchCheck(ctx context.Context, tx db.Querier, jobID int64) error {
	st := policyLaunchStateOf(ctx)
	if st == nil {
		return nil
	}
	d, err := s.PolicyEngine().Evaluate(ctx, policy.Request{Stage: policy.StageLaunch, JobID: jobID, Q: tx, Defer: true})
	if d != nil && d.ID != 0 {
		st.add(d)
	}
	if err != nil {
		// The decision could not be made: the launch fails.
		return err
	}
	if d.Allowed() {
		return nil
	}
	return &APIError{Status: http.StatusBadRequest, Body: policyRefusal(d)}
}

type heldCreationKey struct{}

// withHeldCreation has the workflow job creators save the run with status
// new, which the workflow manager does not start, rather than pending: a
// workflow relaunch with variables releases it only once they are written
// and the policies have seen them.
func withHeldCreation(ctx context.Context) context.Context {
	return context.WithValue(ctx, heldCreationKey{}, true)
}

// createdStatus is the status a workflow job is created with: pending,
// or new when the context holds the creation.
func createdStatus(ctx context.Context) string {
	if held, _ := ctx.Value(heldCreationKey{}).(bool); held {
		return "new"
	}
	return "pending"
}

// withoutPolicyLaunchCheck unmarks a context, for a creator whose job is
// checked after the request changes it further.
func withoutPolicyLaunchCheck(ctx context.Context) context.Context {
	return context.WithValue(ctx, policyLaunchKey{}, (*policyLaunchState)(nil))
}

// policyLaunchCheckCommitted is the launch check of a job already
// committed (a workflow relaunch, checked once its relaunch variables are
// written): a denial fails the job where it stands, as the start check
// would, and refuses the request with the same 400.
func (s *Server) policyLaunchCheckCommitted(ctx context.Context, jobID int64) error {
	d, err := s.PolicyEngine().Evaluate(ctx, policy.Request{Stage: policy.StageLaunch, JobID: jobID, Committed: true})
	if err == nil && d.Allowed() {
		return nil
	}
	expl := "This job was refused by policy enforcement: the policy decision could not be made."
	if d != nil && err == nil {
		expl = d.Explanation()
	}
	// Detached from the request, so a client that goes away does not
	// leave the run held, but bounded.
	fctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), refusalTimeout)
	defer cancel()
	if ferr := s.FailRefusedJob(fctx, jobID, expl); ferr != nil {
		return ferr
	}
	if err != nil {
		return err
	}
	return &APIError{Status: http.StatusBadRequest, Body: policyRefusal(d)}
}

// refusalTimeout bounds the refusal of a job committed at launch.
const refusalTimeout = 30 * time.Second

// ErrNotRefusable is FailRefusedJob's answer for a job no longer waiting
// to start (canceled, or started, meanwhile): there is nothing to refuse.
var ErrNotRefusable = errors.New("job is no longer waiting to start")

// FailRefusedJob completes a refusal: a job refused by policy before it
// ran is failed with the explanation, and its template shows it as its
// last job (as a finished job's _update_parent_instance did), in one
// transaction; once that commits, the policy_denied lifecycle record, the
// failed status on the websocket, the webhook status and the failure
// notifications go out. It is the one refusal path, for the launch check
// of a committed job and for the task process's start checks. A job no
// longer new, pending or waiting is left alone (ErrNotRefusable).
//
// ctx is used as given, its deadline included: the callers pass one
// detached from what they serve (so a refusal is written even when that
// ends) and bounded (so a blocked connection or row lock cannot hold the
// dispatcher or the workflow manager), and retry on their terms.
func (s *Server) FailRefusedJob(ctx context.Context, jobID int64, explanation string) error {
	err := s.DB.Tx(ctx, func(tx pgx.Tx) error {
		var ujt *int64
		err := tx.QueryRow(ctx, `UPDATE main_unifiedjob SET status = 'failed', failed = true, finished = now(), job_explanation = $2, start_args = '', modified = now()
			WHERE id = $1 AND status IN ('new', 'pending', 'waiting') RETURNING unified_job_template_id`, jobID, explanation).Scan(&ujt)
		if db.IsNoRows(err) {
			return ErrNotRefusable
		}
		if err != nil || ujt == nil {
			return err
		}
		// The project update a run makes for itself leaves its template
		// alone, as templateFinished does.
		_, err = tx.Exec(ctx, `UPDATE main_unifiedjobtemplate t SET status = 'failed', last_job_id = $2, last_job_failed = true, last_job_run = now(),
			current_job_id = CASE WHEN t.current_job_id = $2 THEN NULL ELSE t.current_job_id END, modified = now() WHERE t.id = $1
			AND (NOT EXISTS (SELECT 1 FROM main_projectupdate pu WHERE pu.unifiedjob_ptr_id = $2 AND pu.job_type = 'run') OR t.current_job_id = $2)`, *ujt, jobID)
		return err
	})
	if err != nil {
		return err
	}
	s.LogLifecycle(ctx, jobID, "policy_denied")
	s.EmitJobStatus(ctx, jobID, "failed")
	s.Background(func(ctx context.Context) {
		s.SendWebhookStatus(ctx, jobID, "failed")
		s.SendJobNotifications(ctx, jobID, "failed")
	})
	return nil
}

// policyRefusal is the body of a launch refused by policy.
func policyRefusal(d *policy.Decision) map[string]any {
	return map[string]any{
		"detail":            "This launch was refused by policy enforcement.",
		"policy_violations": orEmpty(d.Violations),
		"policy_errors":     orEmpty(d.Errors),
		"policy_decision":   d.ID,
	}
}

// PolicyStartCheck evaluates a job as it is about to start, for the task
// process. It returns the explanation to fail the job with, or "" when the
// job may run. An error reading the settings (while enforcement is on) or
// recording the decision fails closed.
func (s *Server) PolicyStartCheck(ctx context.Context, jobID int64) string {
	d, err := s.PolicyEngine().Evaluate(ctx, policy.Request{Stage: policy.StageStart, JobID: jobID})
	if err != nil {
		if s.Log != nil {
			s.Log.ErrorContext(ctx, "policy evaluation", "job", jobID, "err", err)
		}
		return "This job was refused by policy enforcement: the policy decision could not be made or recorded (" + err.Error() + ")."
	}
	if d == nil {
		return ""
	}
	if d.Allowed() {
		// The run keeps the execution environment the policies saw (as
		// the old application saved it before evaluating); one set since
		// is left alone.
		if d.ExecutionEnvironmentID != nil {
			if _, err := s.DB.Pool.Exec(ctx, `UPDATE main_unifiedjob SET execution_environment_id = $2 WHERE id = $1 AND execution_environment_id IS NULL`,
				jobID, *d.ExecutionEnvironmentID); err != nil && s.Log != nil {
				s.Log.ErrorContext(ctx, "keep the resolved execution environment", "job", jobID, "err", err)
			}
		}
		s.LogLifecycle(ctx, jobID, "policy_allowed")
		return ""
	}
	return d.Explanation()
}
