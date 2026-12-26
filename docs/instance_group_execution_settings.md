# Execution Settings of an Instance Group

Three of the **Jobs** settings shape the container a job runs in, and apply to
every job. An instance group (or container group) can carry its own value for
each, for nodes that are not all alike: execution nodes whose podman has
`pasta` but no `slirp4netns`, a part of the mesh behind another proxy, or one
that needs another CA bundle mounted.

| Field on the group      | Global setting                  | How they combine                    |
|-------------------------|---------------------------------|-------------------------------------|
| `container_run_options` | `DEFAULT_CONTAINER_RUN_OPTIONS` | the group's replaces it             |
| `isolation_show_paths`  | `ASCENDER_ISOLATION_SHOW_PATHS` | the group's replaces it             |
| `task_env`              | `ASCENDER_TASK_ENV`             | merged, the group's variables win   |

`null`, the default, follows the global setting. An empty list is a value: no
options, or no paths. A group cannot remove a global variable, only give it
another value.

```
PATCH /api/v2/instance_groups/<id>/
{"container_run_options": ["--network", "pasta"]}
```

## Which group's settings a run takes

`runTask` (`src/internal/tasks/run_base.go`) reads them when the run starts
(`executionSettingsFor` in `src/internal/tasks/execution_settings.go`), from
the group the run is placed in:

- Jobs, ad hoc commands and inventory updates take those of the group the task
  manager chose. A change to a group reaches the runs that start after it.
- Project updates always run on the control plane, so they take those of the
  control plane group (`DEFAULT_CONTROL_PLANE_QUEUE_NAME`, `controlplane`).
  That includes the sync a job or an inventory update starts before it runs:
  it is recorded in the job's group, but runs on the control node. The
  requirements cache is keyed by that same environment (see
  [Collections](./collections.md#requirements-cache)).

A run whose group's settings cannot be read ends as an error.

Credential lookups run in `ascender-task` itself, in no group: they use
`ASCENDER_TASK_ENV` alone.

They reach the container however it is started: by `ascender-task` with podman
or docker (which drops the podman-only network options, as it does the global
ones), by `ansible-runner worker` on an execution node, or in a pod.

## Container groups

A container group runs pods, not podman, so the API refuses
`container_run_options` on one, an empty list included, and points at
`pod_spec_override`. A group that has podman options cannot become a container
group until they are cleared (`register_queue` clears them itself).
`isolation_show_paths` are mounted as `hostPath` volumes, only when
`ASCENDER_MOUNT_ISOLATED_PATHS_ON_K8S` is on, as the global list is.
`task_env` applies as on any group.

## Access

The settings become podman flags, host mounts and environment on the execution
nodes, and `task_env` can hold a proxy's password. So:

- Only a superuser changes them. An administrator of the group can edit
  everything else on it.
- Only superusers and system auditors see them, as with the Jobs settings; the
  API leaves the fields out for everyone else, and the activity stream shows a
  group's changes to the same two only.
- They cannot be filtered or ordered by, from the group or through a job's
  `instance_group`, which would let anyone who sees the group find a value out.
- A user who may not see them is refused for sending them at all, even
  unchanged, so that the answer does not confirm a guess.

As with `ASCENDER_TASK_ENV`, the environment a job ran with is on the job
(`job_env`), with the values of variables that look like secrets hidden and
passwords in URLs masked.

`OPTIONS` gives a superuser the current global values as the `default` of
`container_run_options` and `isolation_show_paths`. The form's editors start
from them.

## Storage

Three nullable `jsonb` columns of `main_instancegroup`, added by migration
`0013_instancegroup_execution_settings.sql`. Every query for a group names
them, so it is a required migration: `ascender-web` and `ascender-task` apply
it when they start, before anything reads the database, rather than in the
background.
