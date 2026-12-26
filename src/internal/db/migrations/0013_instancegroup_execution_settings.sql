-- ascender: required
-- What an instance group sets for the containers of its own jobs
-- (docs/instance_group_execution_settings.md). NULL follows the global
-- setting: container_run_options and isolation_show_paths replace
-- DEFAULT_CONTAINER_RUN_OPTIONS and ASCENDER_ISOLATION_SHOW_PATHS, and
-- task_env is laid over ASCENDER_TASK_ENV.
ALTER TABLE IF EXISTS main_instancegroup
    ADD COLUMN IF NOT EXISTS container_run_options jsonb,
    ADD COLUMN IF NOT EXISTS isolation_show_paths jsonb,
    ADD COLUMN IF NOT EXISTS task_env jsonb;
