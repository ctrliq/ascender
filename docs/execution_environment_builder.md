# Execution Environment Builders

An execution environment builder builds an execution environment image from
an [ansible-builder](https://ansible.readthedocs.io/projects/builder/)
definition file in a project, and pushes it to a container registry. Each
launch of a builder is a **build**, a unified job of its own type: it is
listed with the other jobs, its output streams like theirs, and it can be
canceled, relaunched and deleted like them.

A builder has:

| Field                        | What it is                                                                                    |
|------------------------------|-----------------------------------------------------------------------------------------------|
| `organization`               | Who manages it and who reads it (below). Required; deleting the organization deletes it.      |
| `project`                    | The project holding the definition. Required; a builder whose project was deleted can't build. |
| `execution_environment_file` | The definition, relative to the project root: a version 3 `execution-environment.yml`.        |
| `image`                      | The image to tag and push, registry included, without a tag or digest (`quay.io/my-org/my-ee`); one with either is refused. |
| `tag`                        | The tag to give it, `latest` by default.                                                      |
| `credential`                 | A Container Registry credential to push with, optional. Deleting it leaves the builder.       |

## The API

| Path                                                       | What it does                                         |
|------------------------------------------------------------|------------------------------------------------------|
| `/api/v2/execution_environment_builders/`                  | List and create builders                             |
| `/api/v2/execution_environment_builders/<id>/`             | Show, change and delete a builder                    |
| `/api/v2/execution_environment_builders/<id>/launch/`      | `POST` starts a build (`201`, the build)             |
| `/api/v2/execution_environment_builders/<id>/builds/`      | The builder's builds                                 |
| `/api/v2/execution_environment_builders/<id>/copy/`        | Copy a builder                                       |
| `/api/v2/execution_environment_builders/<id>/instance_groups/` | Where its builds run, in order; `POST` `{"id": n}` adds a group, with `"disassociate": true` removes it |
| `/api/v2/execution_environment_builders/<id>/access_list/` | Who has a role on it; `object_roles/` lists its roles |
| `/api/v2/organizations/<id>/execution_environment_builders/` | An organization's builders                         |
| `/api/v2/projects/<id>/execution_environment_files/`       | The definition files the project offers a builder    |
| `/api/v2/builds/`                                          | Every build the user can see                         |
| `/api/v2/builds/<id>/`                                     | Show and delete a build                              |
| `/api/v2/builds/<id>/cancel/`, `relaunch/`                 | Cancel or rebuild                                    |
| `/api/v2/builds/<id>/stdout/`, `events/`                   | Its output                                           |

The builder list takes `?role_level=<role>` (`admin_role`, `read_role`), as
any list of a model with roles does: the builders on whose role of that
name the user holds one.

A build's filters follow its builder into the builder's own fields
(`?execution_environment_builder__name__icontains=`, or through the unified
job list `?executionenvironmentbuilderbuild__execution_environment_builder__name=`),
as the builder list's follow its project and organization.

Builds are also in `/api/v2/unified_jobs/` (type
`execution_environment_builder_build`), and their events reach the websocket
group `execution_environment_builder_build_events`. A build's events carry
their `parent_uuid`, as a job's do (a project update's have none), so the
output collapses a play or a task. There, as everywhere, a build is visible
only to those who may read its builder: unlike a job, it is not also visible
to the admins and auditors of the organization it was launched in, which
the builder may since have left.

The definition file must be one the project offers: a source control project
lists the files named `execution-environment.yml` or `execution-environment.yaml`
that its last check update found (stored in `main_project.execution_environment_files`,
as `playbook_files` holds its playbooks); a manual project's directory is read
when asked. A source control project that has not been updated since this
feature arrived offers none until its next update. The image name follows the
execution environment image rule, and the tag `^[\w][\w.-]{0,127}$`.

The code is `src/internal/api/execution_environment_builders.go` and
`src/internal/models/execution_environment_builder.go`.

## Access

| Role on the builder | Held by                                                                       | Allows                               |
|---------------------|-------------------------------------------------------------------------------|--------------------------------------|
| `admin_role`        | the organization's execution environment admins, system administrators        | change, delete, copy, build, cancel  |
| `read_role`         | the organization's auditors, system auditors, and everyone with `admin_role` | see it and its builds                |

Creating a builder, or changing its organization, project or credential, also
takes `use_role` on the project and the credential sent. Adding an instance
group to a builder, or removing one, takes `admin_role` on the builder and
`use_role` on the group. Whoever started a
build can cancel it too.

## Running a build

A build is claimed like the other tasks (see
[Task manager](./task_manager_system.md)): another build of the same builder
blocks it, and its task impact is 1. Where it runs depends on the builder's
instance groups (`/api/v2/execution_environment_builders/<id>/instance_groups/`,
an ordered list kept like a job template's, and copied with the builder):

* **None** (a new builder's): on the controller that claims it, in the
  control plane instance group, using control capacity, as a project update.
* **Some**: launching records them, in order, as the build's
  `preferred_instance_groups_cache`, and the build is placed in the first with
  room, as a job is: on an execution or hybrid node over the mesh, or in a
  pod of a container group. The controller still syncs and copies the
  project, and sends the private data directory to the worker.

Wherever it runs, it uses the control plane execution environment, which
carries `ansible-builder` and `buildah`. `src/internal/tasks/ee_build.go`:

1. When the project updates on launch, runs a check update of it first
   unless one finished within its cache timeout, as a job does; a failed
   update fails the build ("Previous Task Failed"). The update it depends
   on, run or reused, is the build's `source_project_update`.
2. Syncs the project if it needs it and copies it into the private data
   directory, as a job does (a project update it runs replaces the build's
   `source_project_update`; the revision is its `scm_revision`).
3. Checks that the build stays within the project, since the copy sits in
   the private data directory beside the extra vars that hold the registry
   credential: no link in the project may lead out of it (an absolute link
   counts as inside when it points under `/runner/project`), and the
   definition, its `galaxy`, `python` and `system` requirement files and its
   `additional_build_files` sources must be relative paths inside it. Each
   path is followed a component at a time, every link on the way included,
   as the execution environment would follow it (`resolveInProject`), so a
   `..` after a link counts from where the link leads; a `..` after a glob
   in a build file's `src` is refused. The definition is read as
   ansible-builder reads it, with PyYAML's rules (`internal/pyyaml`: a
   repeated key keeps its last value), and one that cannot be read fails
   the build, since what it names could not be checked. Nothing of the
   project's may already be at the two names the build writes beside the
   definition (`.ascender_galaxy.cfg` and
   `.ascender-execution-environment.yml`): a link from the definition to one
   of them would otherwise read the Galaxy tokens. An absolute link under
   `/runner/project` leads somewhere only in the execution environment, so
   the controller reads the definition, and looks for those two names, where
   the links on its path lead within the copy (`definitionPaths`).
   Otherwise the build fails, saying which link or file is outside, before
   anything reads them (`checkBuildSources`).
4. Writes `build_ee.yml` (`src/internal/tasks/eebuild/build_ee.yml`) into the
   copy as `.ascender_build_ee.yml`.
5. When the builder's organization has Galaxy credentials, writes a copy of
   the definition beside it (in the directory its path's links lead to, the
   copy then being what the build is given), `.ascender-execution-environment.yml`, that adds
   an `ansible.cfg` naming those servers (`.ascender_galaxy.cfg`) to its build
   files and points `ANSIBLE_CONFIG` at it in the `prepend_galaxy` step. The
   collections and roles are installed inside the image build, which never
   sees the run's environment; only the intermediate galaxy stage holds the
   file. The definition is read as ansible-builder reads it (PyYAML's rules,
   `internal/pyyaml`: aliases and merge keys followed, a repeated key's last
   value kept), so the additions land where ansible-builder looks and keep
   the build files and steps it already had, and the copy is written as JSON,
   which reads back the same as YAML, in the definition's order
   (`galaxyDefinition`). A `prepend_galaxy` that is neither a string nor a
   list leaves the definition as it is.
6. Runs the playbook against `localhost`, with the image, tag, definition and
   the registry credential's host, username, password and `verify_ssl` as
   extra vars, all marked `!unsafe`.

The playbook checks the definition is version 3 (reading it with its
output hidden, so its content never reaches the build's events), installs `ansible-builder`
and `buildah` when the execution environment lacks them, runs
`ansible-builder create`, `buildah bud` and `buildah push` (with the
`vfs` storage driver and host networking), and logs in with the credential
when there is one. Its auth file and `registries.conf` are the build's own,
in `containers/` of its private data directory, beside the project copy
(outside it, so no definition can name them, and gone with the directory):
under Kubernetes builds run side by side in the receptor's container and
share its HOME. buildah is given the auth file with `--authfile` and the
`registries.conf` in `CONTAINERS_REGISTRIES_CONF`, so one build's settings
never reach another's. Its images, too, are its own: a build that runs in a
container of its own (a job's, a pod's, an execution node's worker's) leaves
them in that container's storage, which goes with it, and a build that runs
as local work of the receptor under Kubernetes, beside other builds, is
given `execution_environment_private_storage`, so buildah keeps them in
`containers/storage` and `containers/run` of its private data directory and
removes them (`buildah rmi --all`) when the build and push are done or have
failed. Another build of the same image and tag can then never retag the
image between this build's `bud` and its push. A credential without **Verify SSL** marks only its own
registry insecure, in the build's `registries.conf` (plain HTTP, or a
certificate that is not checked): the base image and anything else the
build pulls from other registries is still verified. buildah is given no
`--tls-verify`, which would override that. The credential's host may be
given with a scheme or a trailing slash; both are dropped.

buildah needs more of the kernel than a job does: the container runs with
`--privileged`, after the group's run options, on the controller and on an
execution node alike. The **Jobs** setting
`EXECUTION_ENVIRONMENT_BUILDER_CONTAINER_OPTIONS` replaces that with other
options where the runtime and kernel allow, for instance
`["--cap-add=SYS_ADMIN", "--cap-add=MKNOD", "--device=/dev/fuse", "--security-opt=seccomp=unconfined"]`.
A pod takes no podman options: in a container group, the group's pod
specification must allow what buildah needs (a privileged container, for
instance). On Kubernetes a build without instance groups runs as `local` work
of the control node's receptor, as a project update does, in the pod as it
is, which must allow it too.

A build on the control plane's own container runtime that a shutdown stops
is run again from the start, as an inventory update is. A build on an
execution node or in a container group is left running and resumed like a
job: another task reads the rest of its output (see `job_monitor_lease.md`).
If its output cannot be read again, because its controller was lost with
the work unit, it is run again from the start. `cleanup_jobs`
removes old builds with the other jobs, and their event partitions.

## The UI

The Execution Environments screen has two tabs: **Execution Environments**
(`/execution_environments`) and **Builders** (`/execution_environment_builders`).
A builder's page has **Details**, with **Build**, and **Builds**; a build
opens as a job at `/jobs/build/<id>`. The builder form's definition file
select lists what the chosen project offers, and its **Instance Groups**
lookup sets the builder's groups in the order chosen (drag to reorder). The
lookup offers only the groups the user may use (`role_level=use_role`): the
builder is saved before its groups are attached, so a group the API refused
would leave it saved and the form's retry refused as a duplicate name. Its **Registry credential** lookup likewise offers only the registry
credentials the user may use, which saving a builder with one requires.
