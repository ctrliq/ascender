---
title: Policy Enforcement
description: Check every job against your rules before it runs, with policies defined in Ascender or an Open Policy Agent server.
weight: 24
---

Policy enforcement checks each job against your rules before it runs, and refuses a job that breaks one. Use it for guardrails such as change freezes, approved execution environments and source control servers, limits on the hosts a production job may target, or who may run what.

It covers every kind of job: playbook runs, workflow jobs, source control updates, inventory syncs, ad hoc commands and management jobs.

Policies can come from one of two places:

- **Internal policies** are defined in Ascender, with a condition builder or as expressions in CEL (Common Expression Language).
- **External** policies live in an Open Policy Agent (OPA) server, written in Rego. Ascender sends OPA a description of each job and acts on its answer. Policies written for Ansible AWX's policy-as-code feature work unchanged.

Every decision is recorded, and every change to policies, settings and policy roles is kept in an audit log.

## Who manages policies

Two roles control policy enforcement:

- **Policy Administrator** manages policies, OPA query paths and policy settings.
- **Policy Auditor** can view policies, settings, decisions and the audit log, but change nothing.

These roles are separate from **System Administrator**. A system administrator cannot see or change policies until someone grants them Policy Administrator. This keeps the people who define the guardrails apart from the people they apply to, and every grant is recorded.

To grant a policy role:

1. In the Access menu from the left navigation bar, click **Users** and open the user.
2. Click the **Roles** tab.
3. Under **Policy enforcement roles**, click **Grant** next to the role.

A system administrator can grant and revoke both roles, including to themselves. A policy administrator can grant and revoke Policy Auditor. Policy roles cannot be given to teams.

## Turning it on

Policy enforcement is off by default. As a policy administrator:

1. In the Policies menu from the left navigation bar, click **Settings**.
2. Click **Edit**.
3. Set **Policy enforcement** to **Internal policies** or **External (Open Policy Agent)**.
4. Click **Save**.

The page shows only the settings the chosen mode uses: none besides the mode itself while it is disabled, and the Open Policy Agent settings only for **External**. Settings hidden this way keep their values.

The other settings on this page:

| Setting | What it does |
| --- | --- |
| When a decision cannot be made | **Fail closed** (the default) refuses a job when a policy fails to evaluate or the OPA server cannot be reached. **Fail open** lets the job run and records the error. |
| Check at launch | Also checks a job when a user launches it, so a launch that breaks a policy is refused at once with the reasons. On by default. Jobs are always checked again when they start, because conditions such as the time may have changed. |
| Days to keep decisions | Decisions older than this are deleted. The default is 365. 0 keeps them forever. |

## When jobs are checked

A job is checked when it is about to start, after it has been placed on an instance group. A playbook job is checked once the project update and inventory syncs it starts for itself are done, so a policy sees the hosts and source control revision the playbook runs against. A job that breaks a deny policy fails without running, and its **Explanation** lists the violations.

When **Check at launch** is on, a job a user launches is also checked when they launch it. A refused launch shows the violations straight away, and no job is created. Jobs that schedules, workflows, webhooks and callbacks start are checked when they start.

Project updates and inventory syncs that a job starts for itself, because its project or inventory source updates on launch, are checked too. When one is refused, the job fails.

## Internal policies

With **Internal policies** selected, the Policies menu shows **Policies**. To add one, click **Policies**, then **Add**.

| Field | Description |
| --- | --- |
| Name | A unique name. It is shown with each violation. |
| Enforcement | **Deny** refuses a job that violates the policy. **Warn** lets the job run and records the violation. **Audit only** records the violation and nothing more, which lets you try a policy on real jobs before enforcing it. |
| Applies to | **Global** applies to every job. Otherwise, choose one organization, inventory, project, job template, workflow job template or inventory source, and the policy applies only to its jobs. A workflow job template covers the workflow and the jobs it runs. |
| Enabled | A disabled policy is not evaluated. |
| Job types | The kinds of job the policy checks. Leave all unchecked to check every kind. |
| Violation message | The message shown, and recorded, when a job violates the policy. |
| Condition | Which jobs violate the policy. |

<Hint type="note">
The condition describes the jobs that **break** the policy. A job that matches it is a violation.
</Hint>

### The condition builder

The builder puts the condition together from rows of field, operator and value. A group combines its rows with **All of these are true** or **Any of these is true**, and **Not** reverses it. Groups can be nested.

The fields include:

- The job: name, launch type, limit, forks, playbook, branch, tags, privilege escalation, module (for commands) and extra variables.
- The user who launched it: username, whether they are a system administrator, and their teams.
- Its resources: organization, inventory and its host count, project and its source control URL, job template, workflow job template, execution environment image, instance group, credentials and labels.
- The time: the day of the week, or a range of hours, in a time zone you choose.

Under the builder, **Generated expression** shows the CEL expression the builder makes.

**Test against a job** runs the condition on an existing job, by its ID, without saving anything. It says whether that job would violate the policy and shows the description of the job the condition saw.

### Writing an expression

Click **Expression (CEL)** to write the condition yourself. The expression has two variables:

- `input`, the description of the job, described in [What a policy sees](#what-a-policy-sees).
- `now`, the time of the decision.

Read fields that may be missing with `.?` and `orValue`, so that a job without an inventory does not cause an error:

```text
input.?inventory.?name.orValue("").startsWith("prod") && input.?limit.orValue("") == ""
```

Some more examples:

```text
// Weekends, in Chicago time
now.getDayOfWeek("America/Chicago") in [0, 6]

// An execution environment from outside the company registry
!input.?execution_environment.?image.orValue("").startsWith("registry.example.com/")

// A launch by someone outside the Operations team
!input.?created_by.?teams.orValue([]).exists(t, t.name == "Operations")
```

A policy saved with a hand-written expression no longer has a builder condition.

### Versions and decisions

Each save of a policy is a new version. The policy's **Versions** tab shows who changed what and when. Its **Decisions** tab lists the decisions that evaluated it.

If the object a policy applies to is deleted, the policy applies to nothing, and its details say so.

## External policies (Open Policy Agent)

With **External (Open Policy Agent)** selected, Ascender asks an OPA server about each job. Set up the connection under **Policies**, **Settings**, **Edit**, **Open Policy Agent**:

| Setting | Description |
| --- | --- |
| OPA server hostname | The host name only, without `http://` or `https://`. |
| OPA server port | 8181 by default. |
| Use TLS | Connect with HTTPS. |
| Default query path | The package and rule queried for every job, written as `package/rule`. Leave it empty to query only the paths set on objects. |
| Authentication type | **None**, **Token** (sent as a bearer token), or **Certificate** (mutual TLS, which needs **Use TLS**). |
| Authentication token | The token, for **Token**. |
| Client certificate and key | PEM certificate and key, for **Certificate**. |
| CA certificate | The certificate authority the server's certificate is checked against. Empty uses the system's. |
| Custom headers | Headers sent with every request, as a JSON object. They are stored encrypted and their values show as `$encrypted$`; leave a value as `$encrypted$` to keep it. |
| Request timeout | Seconds to wait for the server. 1.5 by default. |
| Request retries | Times to retry a request that could not connect, timed out or got a server error. 2 by default. When a job starts, all attempts on all paths together get at most 60 seconds; at launch, each path gets one attempt, within 3 seconds in all. |

Click **Test connection** to check the settings before saving them.

Besides the default path, you can give an organization, inventory, project, job template, workflow job template or inventory source a query path of its own. Its jobs then query that path too. In the Policies menu, click **Settings**, then the **OPA Query Paths** tab, then **Add**.

Each rule must return an object with `allowed` (true or false) and `violations` (a list of messages):

```rego
package aap_policy_examples

import rego.v1

default allowed := {"allowed": true, "violations": []}

allowed := {"allowed": false, "violations": [msg]} if {
	contains(input.inventory.name, "prod")
	input.limit == ""
	msg := "Production jobs must set a limit."
}
```

With this policy, the query path is `aap_policy_examples/allowed`. A rule that answers anything else, or a path OPA does not know, is an error, and **When a decision cannot be made** decides what happens to the job.

## What a policy sees

Both engines see the same description of the job, recorded with each decision. For playbook runs it has the same fields as in AWX. The main fields:

- `id`, `name`, `job_type_name` (`job`, `workflow_job`, `project_update`, `inventory_update`, `ad_hoc_command` or `system_job`) and `launch_type` (`manual`, `relaunch`, `scheduled`, `workflow` and so on).
- `created_by`: the user who launched the job, with `username`, `is_superuser` and `teams`. It is empty for jobs started by schedules and dependencies.
- `organization`, `inventory` (with `total_hosts` and its sources), `project` (with `scm_url` and `scm_branch`), `job_template`, `workflow_job_template` and `schedule`.
- `execution_environment` (with `image`; when the job names none, the one it will run in: its template's, its project's or organization's default, or the global default), `instance_group` (when the job starts), `credentials` (names and types, never secrets) and `labels`.
- `extra_vars`, `limit`, `forks`, `playbook`, `job_tags`, `skip_tags` and `scm_branch` for playbook runs; `module_name` and `module_args` for commands; `source` and `inventory_source` for inventory syncs.

Survey passwords and encrypted values in `extra_vars` appear as `$encrypted$`.

To see the exact description of a job, open one of its decisions, or use **Test against a job** on a policy.

## Decisions and the audit log

**Decisions** in the Policies menu lists every decision: the result (**Allowed**, **Warned**, **Denied** or **Error**), the job, who launched it, and whether it was checked at launch or at start. A decision's page shows each policy or query path that was evaluated, its outcome and messages, and the description of the job.

The details of a job list its decisions to policy administrators and auditors.

The **Audit Log** tab under **Policies**, **Settings** records every change: policies created, changed or deleted, query paths, settings, and policy roles granted or revoked, with who made each change and what changed.

To send decisions to your log aggregator, add `policy` to **Loggers Sending Data to Log Aggregator Form** in the [logging settings](../logging). Denied and error decisions are sent at level WARNING, the others at INFO.

## The API

The same is available through the API, to the same roles:

- `/api/v2/policies/`: internal policies. `/api/v2/policies/validate/` checks a condition and `/api/v2/policies/test/` tests one against a job.
- `/api/v2/policy_opa_paths/`: OPA query paths.
- `/api/v2/policy_settings/`: the settings.
- `/api/v2/policy_decisions/`: the decisions. Use `?policy=<id>` for the decisions about one policy.
- `/api/v2/policy_audit/`: the audit log.

A launch refused by policy answers `400` with the violations:

```json
{
  "detail": "This launch was refused by policy enforcement.",
  "policy_violations": ["Weekend freeze: No production changes at weekends"],
  "policy_errors": [],
  "policy_decision": 42
}
```
