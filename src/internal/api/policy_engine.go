package api

import (
	"context"
	"errors"
	"log/slog"
	"net/http"
	"time"

	"github.com/ctrliq/ascender/internal/db"
	"github.com/ctrliq/ascender/internal/extlog"
	"github.com/ctrliq/ascender/internal/policy"
)

// PolicyEngine is the server's policy engine, made on first use.
func (s *Server) PolicyEngine() *policy.Engine {
	s.policyOnce.Do(func() {
		s.policy = &policy.Engine{DB: s.DB, Secret: s.Cfg.SecretKey, Log: s.Log, OnDecision: s.shipPolicyDecision}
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
	sh.Emit(extlog.ServiceRecord(ctx, time.Now(), extlog.PolicyLogger, level, msg, extra))
}

func orEmpty(l []string) []string {
	if l == nil {
		return []string{}
	}
	return l
}

type policyLaunchKey struct{}

// WithPolicyLaunchCheck marks a context whose launch a user is waiting
// for: the creators evaluate the new job before committing it and refuse
// a denied one with a 400. Launches nobody waits on (schedules, workflow
// nodes, webhooks, callbacks, dependencies) are checked when they start.
func WithPolicyLaunchCheck(ctx context.Context) context.Context {
	return context.WithValue(ctx, policyLaunchKey{}, true)
}

func policyLaunchChecked(ctx context.Context) bool {
	v, _ := ctx.Value(policyLaunchKey{}).(bool)
	return v
}

// policyLaunch marks a launch handler's requests for the launch check.
func policyLaunch(h HandlerFunc) HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) error {
		return h(w, r.WithContext(WithPolicyLaunchCheck(r.Context())))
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
// it, when the request asked for it. A denial rolls the launch back.
func (s *Server) policyLaunchCheck(ctx context.Context, tx db.Querier, jobID int64) error {
	if !policyLaunchChecked(ctx) {
		return nil
	}
	d, err := s.PolicyEngine().Evaluate(ctx, policy.Request{Stage: policy.StageLaunch, JobID: jobID, Q: tx})
	if err != nil {
		// The decision could not be made or recorded: the launch fails.
		return err
	}
	if d.Allowed() {
		return nil
	}
	return &APIError{Status: http.StatusBadRequest, Body: policyRefusal(d)}
}

// withoutPolicyLaunchCheck unmarks a context, for a creator whose job is
// checked after the request changes it further.
func withoutPolicyLaunchCheck(ctx context.Context) context.Context {
	return context.WithValue(ctx, policyLaunchKey{}, false)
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
	if _, uerr := s.DB.Pool.Exec(ctx, `UPDATE main_unifiedjob SET status = 'failed', failed = true, finished = now(), job_explanation = $2, start_args = '', modified = now()
		WHERE id = $1 AND status IN ('new', 'pending')`, jobID, expl); uerr != nil {
		return uerr
	}
	s.EmitJobStatus(ctx, jobID, "failed")
	if err != nil {
		return err
	}
	return &APIError{Status: http.StatusBadRequest, Body: policyRefusal(d)}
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
		s.LogLifecycle(ctx, jobID, "policy_allowed")
		return ""
	}
	s.LogLifecycle(ctx, jobID, "policy_denied")
	return d.Explanation()
}
