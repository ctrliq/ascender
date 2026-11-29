package policy

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"sync/atomic"
	"time"

	"github.com/ctrliq/ascender/internal/db"
)

// Stages.
const (
	StageLaunch = "launch"
	StageStart  = "start"
)

// Results.
const (
	ResultAllowed = "allowed"
	ResultWarned  = "warned"
	ResultDenied  = "denied"
	ResultError   = "error"
)

// Outcomes of one evaluation.
const (
	OutcomePass      = "pass"
	OutcomeViolation = "violation"
	OutcomeError     = "error"
)

// ErrNotCovered is BuildInput's answer for a unified job policies do not
// cover (a workflow approval).
var ErrNotCovered = errors.New("not covered by policies")

// Engine evaluates and records decisions.
type Engine struct {
	// DB records decisions apart from the caller's transaction, so a
	// launch refused (and rolled back) keeps its record.
	DB     *db.DB
	Secret string
	Log    *slog.Logger
	// OnDecision, when set, is told of every recorded decision (the
	// external "policy" logger).
	OnDecision func(ctx context.Context, d *Decision)
	// Now is the clock; time.Now when nil.
	Now   func() time.Time
	progs programCache
	// lastMode is the mode the settings last read gave, for when they
	// cannot be read.
	lastMode atomic.Pointer[string]
	// ResolveExecutionEnvironment, if set, gives the execution environment
	// a job without one would run in, read through q: the document shows
	// that one, as the old application resolved it before evaluating. An
	// error is a failed read, which makes the decision an error decision.
	ResolveExecutionEnvironment func(ctx context.Context, q db.Querier, jobID int64, jobType string) (*int64, error)
}

// launchOPABudget bounds the external engine at launch: the check runs in
// the launch's transaction, which holds its locks and connection until
// OPA answers. One attempt per path, within this time.
const launchOPABudget = 3 * time.Second

// startOPABudget bounds the external engine when a job starts: the
// configured timeout and retries, all paths together within this time.
// The check holds the dispatcher's claim loop or the workflow manager's
// pass, and the job is not yet running, so a slow OPA must not hold them
// for the many minutes the settings would otherwise allow.
const startOPABudget = 60 * time.Second

// loadConfig reads the settings through q and remembers the mode.
func (e *Engine) loadConfig(ctx context.Context, q db.Querier) (*Config, error) {
	cfg, err := LoadConfig(ctx, q, e.Secret)
	if err != nil {
		return nil, err
	}
	m := cfg.Mode
	e.lastMode.Store(&m)
	return cfg, nil
}

// lastSeenDisabled reports whether the last settings read gave disabled.
func (e *Engine) lastSeenDisabled() bool {
	m := e.lastMode.Load()
	return m != nil && *m != ModeInternal && *m != ModeExternal
}

func (e *Engine) now() time.Time {
	if e.Now != nil {
		return e.Now()
	}
	return time.Now()
}

// Evaluation is the outcome of one policy, or one OPA path.
type Evaluation struct {
	Source      string   `json:"source"` // policy or opa
	PolicyID    *int64   `json:"policy_id,omitempty"`
	PolicyName  string   `json:"policy_name,omitempty"`
	Version     int64    `json:"version,omitempty"`
	Enforcement string   `json:"enforcement,omitempty"`
	Path        string   `json:"path,omitempty"`
	ScopeType   string   `json:"scope_type"`
	ScopeID     *int64   `json:"scope_id,omitempty"`
	Outcome     string   `json:"outcome"`
	Messages    []string `json:"messages"`
	Error       string   `json:"error,omitempty"`
	DurationMs  float64  `json:"duration_ms"`
}

// Decision is one evaluation of a job.
type Decision struct {
	ID          int64
	Created     time.Time
	Stage       string
	Mode        string
	Result      string
	FailOpen    bool
	Subject     *Subject
	Input       map[string]any
	Evaluations []Evaluation
	Violations  []string
	Warnings    []string
	Errors      []string
	Duration    time.Duration
	// ExecutionEnvironmentID is the execution environment resolved for a
	// job that had none (Engine.ResolveExecutionEnvironment): the one the
	// document showed, for the start check to keep for the run.
	ExecutionEnvironmentID *int64
	// committed: the job is kept whatever the result (Request.Committed).
	committed bool
}

// Allowed reports whether the job may proceed. A nil decision (policy
// enforcement disabled) allows.
func (d *Decision) Allowed() bool {
	if d == nil {
		return true
	}
	switch d.Result {
	case ResultAllowed, ResultWarned:
		return true
	case ResultError:
		return d.FailOpen
	}
	return false
}

// Explanation is the text a refused job's job_explanation carries.
func (d *Decision) Explanation() string {
	var b strings.Builder
	b.WriteString("This job was refused by policy enforcement.")
	if len(d.Violations) > 0 {
		b.WriteString("\nViolations:")
		for _, v := range d.Violations {
			b.WriteString("\n- " + v)
		}
	}
	if len(d.Errors) > 0 {
		b.WriteString("\nErrors:")
		for _, v := range d.Errors {
			b.WriteString("\n- " + v)
		}
	}
	if d.ID != 0 {
		fmt.Fprintf(&b, "\nPolicy decision %d.", d.ID)
	}
	return b.String()
}

// Request asks for a decision.
type Request struct {
	Stage string
	JobID int64
	// Q reads the job: the transaction that inserted it at launch. The
	// pool when nil.
	Q db.Querier
	// Committed marks a launch check of a job already committed, which a
	// refusal fails rather than rolls back: its record keeps the job id.
	Committed bool
	// Defer leaves the decision unrecorded, for the caller to Record once
	// Q's transaction has ended: the launch check runs inside the launch's
	// transaction, and writing the decision there would take a second
	// pool connection while it holds one (concurrent launches could then
	// take every connection and wait on each other). The decision's id is
	// reserved through Q, so a refusal can name it.
	Defer bool
}

// Mode reads the current mode (disabled on error).
func (e *Engine) Mode(ctx context.Context) string {
	cfg, err := e.loadConfig(ctx, e.DB.Pool)
	if err != nil {
		if m := e.lastMode.Load(); m != nil {
			return *m
		}
		return ModeDisabled
	}
	return cfg.Mode
}

// Evaluate decides on a job and records the decision. It returns nil
// when policy enforcement is off (or the launch check is), and for jobs
// policies do not cover. When the settings cannot be read it returns nil
// if enforcement was disabled when they were last read, so a database
// error does not fail jobs where the feature is not in use, and an error
// otherwise.
func (e *Engine) Evaluate(ctx context.Context, req Request) (*Decision, error) {
	// Everything is read through Q when it is given: at launch, the
	// launch's own transaction and connection.
	q := req.Q
	if q == nil {
		q = e.DB.Pool
	}
	cfg, err := e.loadConfig(ctx, q)
	if err != nil {
		if e.lastSeenDisabled() {
			if e.Log != nil {
				e.Log.WarnContext(ctx, "policy settings could not be read; enforcement was disabled when last read", "err", err)
			}
			return nil, nil
		}
		return nil, fmt.Errorf("policy settings: %w", err)
	}
	if cfg.Mode != ModeInternal && cfg.Mode != ModeExternal {
		return nil, nil
	}
	if req.Stage == StageLaunch && !cfg.LaunchCheck {
		return nil, nil
	}
	start := e.now()
	d := &Decision{Created: start, Stage: req.Stage, Mode: cfg.Mode, Result: ResultAllowed, committed: req.Committed}
	in, sub, err := BuildInput(ctx, q, req.JobID, start)
	if err != nil {
		if errors.Is(err, ErrNotCovered) {
			return nil, nil
		}
		// The job's document could not be read: an error decision, which
		// the failure mode settles.
		d.Subject = &Subject{JobID: req.JobID}
		d.Input = map[string]any{"id": req.JobID}
		d.Errors = append(d.Errors, err.Error())
	} else {
		if sub.JobType == TypeProjectUpdate && sub.LaunchType == "sync" {
			// The copy of the project a job makes for its own run: the
			// job was decided on.
			return nil, nil
		}
		// A job without an execution environment runs in the one the
		// runner resolves; a failed read of it is an error decision, not
		// a document without one.
		var eeErr error
		if in["execution_environment"] == nil && e.ResolveExecutionEnvironment != nil {
			var id *int64
			if id, eeErr = e.ResolveExecutionEnvironment(ctx, q, req.JobID, sub.JobType); eeErr == nil && id != nil {
				b := &inputBuilder{ctx: ctx, q: q}
				in["execution_environment"] = b.executionEnvironment(id)
				if eeErr = b.err; eeErr == nil {
					d.ExecutionEnvironmentID = id
				}
			}
		}
		d.Subject, d.Input = sub, in
		if eeErr != nil {
			d.Errors = append(d.Errors, fmt.Sprintf("execution environment: %v", eeErr))
		} else if cfg.Mode == ModeInternal {
			e.evaluateInternal(ctx, q, d, start)
		} else {
			opa, octx := cfg.OPA, ctx
			budget := startOPABudget
			if req.Stage == StageLaunch {
				opa.Retries = 0
				budget = launchOPABudget
			}
			var cancel context.CancelFunc
			octx, cancel = context.WithTimeout(ctx, budget)
			defer cancel()
			e.evaluateExternal(octx, q, d, opa)
		}
	}
	d.settle(cfg.FailOpen())
	d.Duration = e.now().Sub(start)
	if req.Defer {
		if err := q.QueryRow(ctx, `SELECT nextval(pg_get_serial_sequence('ascender_policy_decision', 'id'))`).Scan(&d.ID); err != nil {
			return d, fmt.Errorf("reserve policy decision id: %w", err)
		}
		return d, nil
	}
	keepJob := d.committed || !(d.Stage == StageLaunch && !d.Allowed())
	if err := e.Record(ctx, d, keepJob); err != nil {
		return d, err
	}
	return d, nil
}

// Record writes a decision, under its reserved id when it has one, and
// tells OnDecision. keepJob says whether the decision's job exists: a
// launch refused (or rolled back for another reason) has none.
func (e *Engine) Record(ctx context.Context, d *Decision, keepJob bool) error {
	if err := e.record(ctx, d, keepJob); err != nil {
		return fmt.Errorf("record policy decision: %w", err)
	}
	if e.OnDecision != nil {
		e.OnDecision(ctx, d)
	}
	return nil
}

func (d *Decision) settle(failOpen bool) {
	switch {
	case len(d.Violations) > 0:
		d.Result = ResultDenied
	case len(d.Errors) > 0:
		d.Result = ResultError
		d.FailOpen = failOpen
	case len(d.Warnings) > 0:
		d.Result = ResultWarned
	default:
		d.Result = ResultAllowed
	}
}

func (e *Engine) evaluateInternal(ctx context.Context, q db.Querier, d *Decision, now time.Time) {
	policies, err := enabledPolicies(ctx, q)
	if err != nil {
		d.Errors = append(d.Errors, "Could not read the policies: "+err.Error())
		return
	}
	celIn := CELInput(d.Input)
	for _, p := range policies {
		if !p.AppliesTo(d.Subject) {
			continue
		}
		t0 := time.Now()
		id := p.ID
		ev := Evaluation{Source: "policy", PolicyID: &id, PolicyName: p.Name, Version: p.Version, Enforcement: p.Enforcement,
			ScopeType: p.ScopeType, ScopeID: p.ScopeID, Messages: []string{}}
		violated, err := e.evalPolicy(ctx, p, celIn, now)
		ev.DurationMs = float64(time.Since(t0).Microseconds()) / 1000
		switch {
		case err != nil:
			ev.Outcome, ev.Error = OutcomeError, err.Error()
			d.Errors = append(d.Errors, fmt.Sprintf("Policy %q could not be evaluated: %v", p.Name, err))
		case violated:
			ev.Outcome = OutcomeViolation
			msg := p.Message
			if msg == "" {
				msg = "The job violates this policy."
			}
			ev.Messages = append(ev.Messages, msg)
			line := fmt.Sprintf("%s: %s", p.Name, msg)
			switch p.Enforcement {
			case EnforceDeny:
				d.Violations = append(d.Violations, line)
			case EnforceWarn:
				d.Warnings = append(d.Warnings, line)
			}
		default:
			ev.Outcome = OutcomePass
		}
		d.Evaluations = append(d.Evaluations, ev)
	}
}

func (e *Engine) evalPolicy(ctx context.Context, p *Policy, celIn map[string]any, now time.Time) (bool, error) {
	prg, err := e.progs.get(p)
	if err != nil {
		return false, err
	}
	ctx, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	return prg.Eval(ctx, celIn, now)
}

func (e *Engine) evaluateExternal(ctx context.Context, q db.Querier, d *Decision, cfg OPAConfig) {
	var paths []labelledPath
	if cfg.DefaultPath != "" {
		paths = append(paths, labelledPath{Source: "default", ScopeType: ScopeGlobal, Path: cfg.DefaultPath})
	}
	more, err := opaPathsFor(ctx, q, d.Subject)
	if err != nil {
		d.Errors = append(d.Errors, "Could not read the OPA query paths: "+err.Error())
		return
	}
	paths = append(paths, more...)
	if len(paths) == 0 {
		return
	}
	client, err := newOPAClient(cfg)
	if err != nil {
		d.Errors = append(d.Errors, err.Error())
		return
	}
	defer client.close()
	for _, p := range paths {
		t0 := time.Now()
		ev := Evaluation{Source: "opa", Path: p.Path, ScopeType: p.ScopeType, ScopeID: p.ScopeID, Messages: []string{}}
		res, err := client.query(ctx, p.Path, d.Input)
		ev.DurationMs = float64(time.Since(t0).Microseconds()) / 1000
		switch {
		case err != nil:
			ev.Outcome, ev.Error = OutcomeError, err.Error()
			d.Errors = append(d.Errors, fmt.Sprintf("%s (%s): %v", p.Path, p.Source, err))
		case !res.Allowed:
			ev.Outcome = OutcomeViolation
			ev.Messages = res.Violations
			if len(res.Violations) == 0 {
				ev.Messages = []string{"Denied by OPA."}
			}
			for _, m := range ev.Messages {
				d.Violations = append(d.Violations, fmt.Sprintf("%s: %s", p.Path, m))
			}
		default:
			ev.Outcome = OutcomePass
		}
		d.Evaluations = append(d.Evaluations, ev)
	}
}

func jsonList(l []string) string {
	if l == nil {
		l = []string{}
	}
	b, _ := json.Marshal(l)
	return string(b)
}

// record writes the decision; it names its job only when keepJob.
func (e *Engine) record(ctx context.Context, d *Decision, keepJob bool) error {
	in, err := json.Marshal(d.Input)
	if err != nil {
		return err
	}
	evs := d.Evaluations
	if evs == nil {
		evs = []Evaluation{}
	}
	evJSON, err := json.Marshal(evs)
	if err != nil {
		return err
	}
	var jobID *int64
	if d.Subject.JobID != 0 && keepJob {
		jobID = &d.Subject.JobID
	}
	var userID *int64
	if d.Subject.CreatedByID != nil {
		userID = d.Subject.CreatedByID
	}
	jobType := d.Subject.JobType
	if jobType == "" {
		jobType = "unknown"
	}
	var reserved *int64
	if d.ID != 0 {
		reserved = &d.ID
	}
	return e.DB.Pool.QueryRow(ctx, `INSERT INTO ascender_policy_decision (id, created, stage, mode, result, fail_open, unified_job_id, job_type, job_name,
		unified_job_template_id, user_id, username, duration_ms, input, evaluations, violations, warnings, errors)
		VALUES (COALESCE($18::bigint, nextval(pg_get_serial_sequence('ascender_policy_decision', 'id'))),
		$1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11, $12, $13::jsonb, $14::jsonb, $15::jsonb, $16::jsonb, $17::jsonb) RETURNING id`,
		d.Created, d.Stage, d.Mode, d.Result, d.FailOpen, jobID, jobType, truncate(d.Subject.Name, 512), d.Subject.TemplateID, userID,
		truncate(d.Subject.Username, 150), d.Duration.Milliseconds(), string(in), string(evJSON),
		jsonList(d.Violations), jsonList(d.Warnings), jsonList(d.Errors), reserved).Scan(&d.ID)
}

// truncate keeps the first n characters (the columns' varchar limit
// counts characters), never splitting one.
func truncate(s string, n int) string {
	if len(s) <= n {
		return s
	}
	r := []rune(s)
	if len(r) <= n {
		return s
	}
	return string(r[:n])
}

// TestExpression runs an expression on a document without recording
// anything: the policy editor's "test against a job".
func TestExpression(ctx context.Context, expr string, input map[string]any, now time.Time) (bool, error) {
	prg, err := Compile(expr)
	if err != nil {
		return false, err
	}
	ctx, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	return prg.Eval(ctx, CELInput(input), now)
}

// Prune deletes decisions older than the retention setting, and returns
// how many it deleted.
func (e *Engine) Prune(ctx context.Context) (int64, error) {
	cfg, err := e.loadConfig(ctx, e.DB.Pool)
	if err != nil {
		return 0, err
	}
	if cfg.RetentionDays <= 0 {
		return 0, nil
	}
	tag, err := e.DB.Pool.Exec(ctx, `DELETE FROM ascender_policy_decision WHERE created < now() - make_interval(days => $1)`, cfg.RetentionDays)
	if err != nil {
		return 0, err
	}
	return tag.RowsAffected(), nil
}

// AuditEntry is one ascender_policy_audit row.
type AuditEntry struct {
	ActorID       *int64
	ActorUsername string
	Action        string // create, update, delete, grant, revoke
	ObjectType    string // policy, opa_path, setting, role
	ObjectID      *int64
	ObjectName    string
	Version       *int64
	Changes       map[string]any
	Snapshot      map[string]any
}

// RecordAudit writes an audit entry inside q (the change's transaction).
func RecordAudit(ctx context.Context, q db.Querier, a AuditEntry) error {
	changes := a.Changes
	if changes == nil {
		changes = map[string]any{}
	}
	cj, err := json.Marshal(changes)
	if err != nil {
		return err
	}
	var snap any
	if a.Snapshot != nil {
		b, err := json.Marshal(a.Snapshot)
		if err != nil {
			return err
		}
		snap = string(b)
	}
	_, err = q.Exec(ctx, `INSERT INTO ascender_policy_audit (created, actor_id, actor_username, action, object_type, object_id, object_name, version, changes, snapshot)
		VALUES (now(), $1, $2, $3, $4, $5, $6, $7, $8::jsonb, $9::jsonb)`,
		a.ActorID, truncate(a.ActorUsername, 150), a.Action, a.ObjectType, a.ObjectID, truncate(a.ObjectName, 512), a.Version, string(cj), snap)
	return err
}
