package api

import (
	"context"
	"fmt"

	"github.com/ctrliq/ascender/internal/db"
	"github.com/ctrliq/ascender/internal/models"
	"github.com/ctrliq/ascender/internal/policy"
)

// DefaultExecutionEnvironmentID is get_default_execution_environment, the
// last step of every resolve_execution_environment: the
// DEFAULT_EXECUTION_ENVIRONMENT setting, else the newest global unmanaged
// execution environment with an image of GLOBAL_JOB_EXECUTION_ENVIRONMENTS,
// else the newest global unmanaged one. A read-only request looks it up
// once.
func (s *Server) DefaultExecutionEnvironmentID(ctx context.Context) *int64 {
	if n := s.Settings.Int(ctx, "DEFAULT_EXECUTION_ENVIRONMENT"); n > 0 {
		return &n
	}
	return memoized(ctx, "defaultExecutionEnvironment", func() *int64 {
		var images []string
		if global, _, err := s.defaultExecutionEnvironments(ctx); err == nil {
			for _, g := range global {
				images = append(images, g[1])
			}
		}
		return models.DefaultExecutionEnvironmentID(ctx, s.Q(), images)
	})
}

// ControlPlaneExecutionEnvironmentID is
// get_control_plane_execution_environment: the newest global managed
// execution environment.
func (s *Server) ControlPlaneExecutionEnvironmentID(ctx context.Context) *int64 {
	return memoized(ctx, "controlPlaneExecutionEnvironment", func() *int64 {
		return models.ControlPlaneExecutionEnvironmentID(ctx, s.Q())
	})
}

// EffectiveExecutionEnvironmentID is the execution environment a task
// without one would run in (resolve_execution_environment, as the task
// runner applies it), read through q: for a job its template's, its
// project's default, its organization's or its inventory's
// organization's default, then the global default; for an ad hoc command
// the organizations' defaults, then the global default; for a project
// update the control plane's. Inventory updates have theirs from when
// they were created. Nil when there is none; an error when a read fails,
// so that the policy check does not take a failed read for no
// environment.
func (s *Server) EffectiveExecutionEnvironmentID(ctx context.Context, q db.Querier, jobID int64, jobType string) (*int64, error) {
	var candidates []*int64
	switch jobType {
	case policy.TypeJob:
		var tmpl, proj, org, invOrg *int64
		if err := q.QueryRow(ctx, `SELECT jt.execution_environment_id, p.default_environment_id, o.default_environment_id, io.default_environment_id
			FROM main_job j JOIN main_unifiedjob uj ON uj.id = j.unifiedjob_ptr_id
			LEFT JOIN main_unifiedjobtemplate jt ON jt.id = j.job_template_id
			LEFT JOIN main_project p ON p.unifiedjobtemplate_ptr_id = j.project_id
			LEFT JOIN main_organization o ON o.id = uj.organization_id
			LEFT JOIN main_inventory i ON i.id = j.inventory_id
			LEFT JOIN main_organization io ON io.id = i.organization_id
			WHERE j.unifiedjob_ptr_id = $1`, jobID).Scan(&tmpl, &proj, &org, &invOrg); err != nil {
			return nil, fmt.Errorf("execution environment of job %d: %w", jobID, err)
		}
		candidates = []*int64{tmpl, proj, org, invOrg}
	case policy.TypeAdHocCommand:
		var org, invOrg *int64
		if err := q.QueryRow(ctx, `SELECT o.default_environment_id, io.default_environment_id
			FROM main_adhoccommand a JOIN main_unifiedjob uj ON uj.id = a.unifiedjob_ptr_id
			LEFT JOIN main_organization o ON o.id = uj.organization_id
			LEFT JOIN main_inventory i ON i.id = a.inventory_id
			LEFT JOIN main_organization io ON io.id = i.organization_id
			WHERE a.unifiedjob_ptr_id = $1`, jobID).Scan(&org, &invOrg); err != nil {
			return nil, fmt.Errorf("execution environment of ad hoc command %d: %w", jobID, err)
		}
		candidates = []*int64{org, invOrg}
	case policy.TypeProjectUpdate:
		return models.LookupControlPlaneExecutionEnvironment(ctx, q)
	default:
		return nil, nil
	}
	for _, id := range candidates {
		if id != nil {
			return id, nil
		}
	}
	if n := s.Settings.Int(ctx, "DEFAULT_EXECUTION_ENVIRONMENT"); n > 0 {
		return &n, nil
	}
	var images []string
	if global, _, err := s.defaultExecutionEnvironments(ctx); err == nil {
		for _, g := range global {
			images = append(images, g[1])
		}
	}
	return models.LookupDefaultExecutionEnvironment(ctx, q, images)
}
