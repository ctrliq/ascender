---
title: Job Slicing
description: Split a job template run into multiple slice jobs that each act on a portion of the inventory and run in parallel across a cluster.
weight: 61
---

A sliced job refers to the concept of a distributed job. Distributed jobs are used for running a job across a very large number of hosts, allowing you to run multiple ansible-playbooks, each on a subset of an inventory, that can be scheduled in parallel across a cluster.

By default, Ansible runs jobs from a single control instance. For jobs that do not require cross-host orchestration, job slicing takes advantage of Ascender's ability to distribute work to multiple nodes in a cluster. Job slicing works by adding a Job Template field `job_slice_count`, which specifies the number of jobs into which to slice the Ansible run. When this number is greater than 1, Ascender will generate a workflow from a job template instead of a job. The inventory will be distributed evenly amongst the slice jobs. The workflow job is then started, and proceeds as though it were a normal workflow. When launching a job, the API will return either a job resource (if `job_slice_count = 1`) or a workflow job resource. The corresponding User Interface will redirect to the appropriate screen to display the status of the run.

## Job slice considerations

Consider the following when setting up job slices:

- A sliced job creates a workflow job, and then that creates jobs.
- A job slice consists of a job template, an inventory, and a slice count.
- When executed, a sliced job splits each inventory into a number of "slice size" chunks. It then queues jobs of ansible-playbook runs on each chunk of the appropriate inventory. The inventory fed into ansible-playbook is a pared-down version of the original inventory that only contains the hosts in that particular slice. The completed sliced job that displays on the Jobs list are labeled accordingly, with the number of sliced jobs that have run:

  ![Sliced job shown in the Jobs list view with its number of slices](/assets/images/sliced-job-shown-jobs-list-view.webp)

- These sliced jobs follow normal scheduling behavior (number of forks, queuing due to capacity, assignation to instance groups based on inventory mapping).

<Hint type="note">

Job slicing is intended to scale job executions horizontally. Enabling job slicing on a job template divides an inventory to be acted upon in the number of slices configured at launch time and then starts a job for each slice.

It is expected that the number of slices will be equal to or less than the number of controller nodes. Setting an extremely high number of job slices (e.g., thousands), while allowed, can cause performance degradation as the job scheduler is not designed to schedule simultaneously thousands of workflow nodes, which are what the sliced jobs become.

</Hint>

- Sliced job templates with prompts and/or extra variables behave the same as standard job templates, applying all variables and limits to the entire set of slice jobs in the resulting workflow job. A limit is applied before the inventory is divided: the hosts the limit targets are shared among the slices, and the number of slices is capped at the number of those hosts. A limit that targets a single host runs one job. A limit that uses a subscript (`webservers[0:2]`) or a limit file (`@hosts.txt`) is evaluated only when the playbook runs. So is a limit whose hosts depend on whether Ansible renames group names with characters such as `-` or `.` (the `force_valid_group_names` setting), and any limit on an inventory with one of these unusual names: a host named after a group (`all` or one of the inventory's groups), a host name with `*`, `?` or `[` or starting with `~`, `&` or `!`, a group named `localhost`, `127.0.0.1` or `::1`, more than one host with one of those names, or a group named `ungrouped` inside another group. Such a job is divided across the whole inventory, and a slice with no host the limit targets fails (see [Known Issues](/release-notes/known-issues)).
- A job slice job status of a distributed job is calculated in the same manner as workflow jobs; failure if there are any unhandled failures in its sub-jobs.

<Hint type="warning">

Any job that intends to orchestrate across hosts (rather than just applying changes to individual hosts) should not be configured as a slice job. Any job that does, may fail, and Ascender will not attempt to discover or account for playbooks that fail when run as slice jobs.

</Hint>

## Job slice execution behavior

When jobs are sliced, they can run on any node and some may not run at the same time (insufficient capacity in the system, for example). When slice jobs are running, job details display the workflow and job slice(s) currently running, as well as a link to view their details individually.

![Sliced job shown in the Jobs output view](/assets/images/sliced-job-shown-jobs-output-view.webp)

By default, job templates are not normally configured to execute simultaneously (`allow_simultaneous` must be checked in the API or **Concurrent Jobs** in the UI). Slicing overrides this behavior and implies `allow_simultaneous` even if that setting is unchecked. See [Job Templates](../job-templates) for information on how to specify this, as well as the number of job slices on your job template configuration.

The [Job Templates](../job-templates) section provides additional detail on performing the following operations in the User Interface:

- Launch workflow jobs with a job template that has a slice number greater than one
- Cancel the whole workflow or individual jobs after launching a slice job template
- Relaunch the whole workflow or individual jobs after slice jobs finish running
- View the details about the workflow and slice jobs after a launching a job template
- Search slice jobs specifically after you create them (see subsequent section, [Search job slices](#search-job-slices))

## Search job slices

To make it easier to find slice jobs, use the Search functionality to apply a search filter to:

- job lists to show only slice jobs
- job lists to show only parent workflow jobs of job slices
- job templates lists to only show job templates that produce slice jobs

To show only slice jobs in job lists, as with most cases, you can filter either on the type (jobs here) or `unified_jobs`:

```text
/api/v2/jobs/?job_slice_count__gt=1
```

To show only parent workflow jobs of job slices:

```text
/api/v2/workflow_jobs/?job_template__isnull=false
```

To show only job templates that produce slice jobs:

```text
/api/v2/job_templates/?job_slice_count__gt=1
```
