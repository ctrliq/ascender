# Python
import bisect
from collections import OrderedDict
import contextlib
import errno
import functools
import hashlib
import fcntl
import json
import logging
import os
from pathlib import Path
import shutil
import re
import shlex
import stat
import tarfile
import yaml
import tempfile
import traceback
import time
import datetime
import urllib.parse as urlparse

# Django
from ascender.settings.typed import settings

logger = logging.getLogger('ascender.main.tasks.jobs')


# Runner
import ansible_runner

# GitPython
import git
from gitdb.exc import BadName as BadGitName

# Ascender
from ascender.main.dispatch.publish import task
from ascender.main.dispatch import get_task_queuename
from ascender.main.constants import (
    PRIVILEGE_ESCALATION_METHODS,
    STANDARD_INVENTORY_UPDATE_ENV,
    JOB_FOLDER_PREFIX,
    MAX_ISOLATED_PATH_COLON_DELIMITER,
    CONTAINER_VOLUMES_MOUNT_TYPES,
    ACTIVE_STATES,
    HOST_FACTS_FIELDS,
)
from ascender.main.models import (
    Instance,
    Inventory,
    InventorySource,
    Job,
    AdHocCommand,
    Project,
    ProjectUpdate,
    InventoryUpdate,
    SystemJob,
    JobEvent,
    ProjectUpdateEvent,
    InventoryUpdateEvent,
    AdHocCommandEvent,
    SystemJobEvent,
    build_safe_env,
)
from ascender.main.tasks.callback import (
    RunnerCallback,
    RunnerCallbackForAdHocCommand,
    RunnerCallbackForInventoryUpdate,
    RunnerCallbackForProjectUpdate,
    RunnerCallbackForSystemJob,
    persisted_event_counters,
)
from ascender.main.tasks.signals import with_signal_handling, signal_callback
from ascender.main.tasks.receptor import AWXReceptorJob
from ascender.main.tasks.facts import start_fact_cache, finish_fact_cache
from ascender.main.exceptions import AwxTaskError, PostRunError, ReceptorNodeNotFound
from ascender.main.utils.ansible import read_ansible_config
from ascender.main.utils.execution_environments import CONTAINER_ROOT, to_container_path
from ascender.main.utils.safe_yaml import safe_dump, sanitize_jinja
from ascender.main.utils.common import (
    update_scm_url,
    extract_ansible_vars,
    get_ascender_version,
    create_partition,
    ScheduleWorkflowManager,
    ScheduleTaskManager,
)
from ascender.main.utils.handlers import SpecialInventoryHandler
from ascender.main.tasks.system import update_smart_memberships_for_inventory, update_inventory_computed_fields
from django.db.models import F
from django.utils.dateparse import parse_datetime
from django.utils.timezone import now
from ascender.main.utils.update_model import update_model, NotOwner
from ascender.main.models.monitor import JobMonitorLease
from ascender.main.tasks.monitor import LeaseKeeper, discard_abandoned_events, job_can_detach, plan_resume, requeue_job, REQUEUE, RESUME, FAIL, WAIT
from ascender.main.utils import workload_identity
from rest_framework.exceptions import PermissionDenied
from django.utils.translation import gettext_lazy as _

logger = logging.getLogger('ascender.main.tasks.jobs')


def with_path_cleanup(f):
    @functools.wraps(f)
    def _wrapped(self, *args, **kwargs):
        try:
            return f(self, *args, **kwargs)
        finally:
            for p in self.cleanup_paths:
                try:
                    if os.path.isdir(p):
                        shutil.rmtree(p, ignore_errors=True)
                    elif os.path.exists(p):
                        os.remove(p)
                except OSError:
                    logger.exception("Failed to remove tmp file: {}".format(p))
            self.cleanup_paths = []

    return _wrapped


REQUIREMENTS_SUBFOLDERS = ('requirements_collections', 'requirements_roles')
REQUIREMENTS_HASH_RE = re.compile(r'[0-9a-f]{64}')
# Project update launch types that install requirements afresh instead of reusing a requirements cache
REQUIREMENTS_CACHE_REFRESH_LAUNCH_TYPES = ('manual', 'scheduled', 'relaunch')


def _fingerprint(value):
    return hashlib.sha256(json.dumps(value, sort_keys=True, default=str).encode('utf-8')).hexdigest()


def _link_or_copy(src, dst):
    try:
        os.link(src, dst)
    except OSError:
        shutil.copy2(src, dst)


class BaseTask(object):
    model = None
    event_model = None
    abstract = True
    callback_class = RunnerCallback

    def __init__(self):
        self.cleanup_paths = []
        self.update_attempts = int(getattr(settings, 'DISPATCHER_DB_DOWNTOWN_TOLLERANCE', settings.DISPATCHER_DB_DOWNTIME_TOLERANCE) / 5)
        self.runner_callback = self.callback_class(model=self.model)
        self.lock_fd = None
        # The task id this task owns the job under: what it was dispatched as, or what the
        # monitor sweep claimed it under. The job's final status is written only by its owner.
        self.owner_task_id = None
        self.lost_ownership = False
        # Reading a job's output after the task that launched it is gone, see resume()
        self.resuming = False
        # The receptor work unit this task submitted, once it has
        self.unit_id = None

    def update_model(self, pk, _attempt=0, **updates):
        return update_model(self.model, pk, _attempt=0, _max_attempts=self.update_attempts, **updates)

    def write_private_data_file(self, private_data_dir, file_name, data, sub_dir=None, file_permissions=0o600):
        base_path = private_data_dir
        if sub_dir:
            base_path = os.path.join(private_data_dir, sub_dir)
            os.makedirs(base_path, mode=0o700, exist_ok=True)

        # If we got a file name create it, otherwise we want a temp file
        if file_name:
            file_path = os.path.join(base_path, file_name)
        else:
            handle, file_path = tempfile.mkstemp(dir=base_path)
            os.close(handle)

        file = Path(file_path)
        file.touch(mode=file_permissions, exist_ok=True)
        with open(file_path, 'w') as f:
            f.write(data)
        return file_path

    def get_path_to(self, *args):
        """
        Return absolute path relative to this file.
        """
        return os.path.abspath(os.path.join(os.path.dirname(__file__), *args))

    def build_execution_environment_params(self, instance, private_data_dir):
        """
        Return params structure to be executed by the container runtime
        """
        if settings.IS_K8S and instance.instance_group.is_container_group:
            return {}

        image = instance.execution_environment.image
        params = {
            "container_image": image,
            "process_isolation": True,
            "process_isolation_executable": "podman",  # need to provide, runner enforces default via argparse
            "container_options": ['--user=root'],
        }

        if settings.DEFAULT_CONTAINER_RUN_OPTIONS:
            params['container_options'].extend(settings.DEFAULT_CONTAINER_RUN_OPTIONS)

        if instance.execution_environment.credential:
            cred = instance.execution_environment.credential
            if all([cred.has_input(field_name) for field_name in ('host', 'username', 'password')]):
                host = cred.get_input('host')
                username = cred.get_input('username')
                password = cred.get_input('password')
                verify_ssl = cred.get_input('verify_ssl')
                params['container_auth_data'] = {'host': host, 'username': username, 'password': password, 'verify_ssl': verify_ssl}
            else:
                raise RuntimeError('Please recheck that your host, username, and password fields are all filled.')

        pull = instance.execution_environment.pull
        if pull:
            params['container_options'].append(f'--pull={pull}')

        if settings.ASCENDER_ISOLATION_SHOW_PATHS:
            params['container_volume_mounts'] = []
            for this_path in settings.ASCENDER_ISOLATION_SHOW_PATHS:
                # Verify if a mount path and SELinux context has been passed
                # Using z allows the dir to be mounted by multiple containers
                # Uppercase Z restricts access (in weird ways) to 1 container at a time
                if this_path.count(':') == MAX_ISOLATED_PATH_COLON_DELIMITER:
                    src, dest, mount_option = this_path.split(':')

                    # mount_option validation via performed via API, but since this can be overriden via settings.py
                    if mount_option not in CONTAINER_VOLUMES_MOUNT_TYPES:
                        mount_option = 'z'
                        logger.warning(f'The path {this_path} has volume mount type {mount_option} which is not supported. Using "z" instead.')

                    params['container_volume_mounts'].append(f'{src}:{dest}:{mount_option}')
                elif this_path.count(':') == MAX_ISOLATED_PATH_COLON_DELIMITER - 1:
                    src, dest = this_path.split(':')
                    params['container_volume_mounts'].append(f'{src}:{dest}:z')
                else:
                    params['container_volume_mounts'].append(f'{this_path}:{this_path}:z')
        return params

    def build_private_data(self, instance, private_data_dir):
        """
        Return SSH private key data (only if stored in DB as ssh_key_data).
        Return structure is a dict of the form:
        """

    def build_private_data_dir(self, instance):
        """
        Create a temporary directory for job-related files.
        """
        path = tempfile.mkdtemp(prefix=JOB_FOLDER_PREFIX % instance.pk, dir=settings.ASCENDER_ISOLATION_BASE_PATH)
        os.chmod(path, stat.S_IRUSR | stat.S_IWUSR | stat.S_IXUSR)
        if settings.ASCENDER_CLEANUP_PATHS:
            self.cleanup_paths.append(path)
        # We will write files in these folders later
        for subfolder in ('inventory', 'env'):
            runner_subfolder = os.path.join(path, subfolder)
            if not os.path.exists(runner_subfolder):
                os.mkdir(runner_subfolder, 0o700)
        return path

    def build_project_dir(self, instance, private_data_dir):
        """
        Create the ansible-runner project subdirectory. In many cases this is the source checkout.
        In cases that do not even need the source checkout, we create an empty dir to be the workdir.
        """
        project_dir = os.path.join(private_data_dir, 'project')
        if not os.path.exists(project_dir):
            os.mkdir(project_dir, 0o700)

    def build_private_data_files(self, instance, private_data_dir):
        """
        Creates temporary files containing the private data.
        Returns a dictionary i.e.,

        {
            'credentials': {
                <ascender.main.models.Credential>: '/path/to/decrypted/data',
                <ascender.main.models.Credential>: '/path/to/decrypted/data',
                ...
            },
            'certificates': {
                <ascender.main.models.Credential>: /path/to/signed/ssh/certificate,
                <ascender.main.models.Credential>: /path/to/signed/ssh/certificate,
                ...
            }
        }
        """
        private_data = self.build_private_data(instance, private_data_dir)
        private_data_files = {'credentials': {}}
        ssh_key_data = None
        if private_data is not None:
            for credential, data in private_data.get('credentials', {}).items():
                # OpenSSH formatted keys must have a trailing newline to be
                # accepted by ssh-add.
                if 'OPENSSH PRIVATE KEY' in data and not data.endswith('\n'):
                    data += '\n'
                # For credentials used with ssh-add, write to a named pipe which
                # will be read then closed, instead of leaving the SSH key on disk.
                if credential and credential.credential_type.namespace in ('ssh', 'scm'):
                    ssh_key_data = data
                # Ansible network modules do not yet support ssh-agent.
                # Instead, ssh private key file is explicitly passed via an
                # env variable.
                else:
                    private_data_files['credentials'][credential] = self.write_private_data_file(private_data_dir, None, data, sub_dir='env')
            for credential, data in private_data.get('certificates', {}).items():
                self.write_private_data_file(private_data_dir, 'ssh_key_data-cert.pub', data, sub_dir=os.path.join('artifacts', str(self.instance.id)))
        return private_data_files, ssh_key_data

    def build_passwords(self, instance, runtime_passwords):
        """
        Build a dictionary of passwords for responding to prompts.
        """
        return {
            'yes': 'yes',
            'no': 'no',
            '': '',
        }

    def build_extra_vars_file(self, instance, private_data_dir):
        """
        Build ansible yaml file filled with extra vars to be passed via -e@file.yml
        """

    def _write_extra_vars_file(self, private_data_dir, vars, safe_dict={}):
        if settings.ALLOW_JINJA_IN_EXTRA_VARS == 'always':
            content = yaml.safe_dump(vars)
        else:
            content = safe_dump(vars, safe_dict)
        return self.write_private_data_file(private_data_dir, 'extravars', content, sub_dir='env')

    def build_env(self, instance, private_data_dir, private_data_files=None):
        """
        Build environment dictionary for ansible-playbook.
        """
        env = {}
        # Add ANSIBLE_* settings to the subprocess environment.
        for attr in dir(settings):
            if attr == attr.upper() and attr.startswith('ANSIBLE_') and not attr.startswith('ANSIBLE_BASE_'):
                env[attr] = str(getattr(settings, attr))
        # Also set environment variables configured in ASCENDER_TASK_ENV setting.
        for key, value in settings.ASCENDER_TASK_ENV.items():
            env[key] = str(value)

        env['AWX_PRIVATE_DATA_DIR'] = private_data_dir

        if self.instance.execution_environment is None:
            raise RuntimeError(f'The {self.model.__name__} could not run because there is no Execution Environment.')

        return env

    def write_inventory_file(self, inventory, private_data_dir, file_name, script_params):
        script_data = inventory.get_script_data(**script_params)
        for hostname, hv in script_data.get('_meta', {}).get('hostvars', {}).items():
            # maintain a list of host_name --> host_id
            # so we can associate emitted events to Host objects
            self.runner_callback.host_map[hostname] = hv.get('remote_tower_id', '')
        file_content = '#! /usr/bin/env python3\n# -*- coding: utf-8 -*-\nprint(%r)\n' % json.dumps(script_data)
        return self.write_private_data_file(private_data_dir, file_name, file_content, sub_dir='inventory', file_permissions=0o700)

    def build_inventory(self, instance, private_data_dir):
        # The same arguments a resumed read uses to rebuild the host map, see RunnerCallback.populate_host_map_from_inventory
        script_params = self.runner_callback.inventory_script_params(instance)
        return self.write_inventory_file(instance.inventory, private_data_dir, 'hosts', script_params)

    def build_args(self, instance, private_data_dir, passwords):
        raise NotImplementedError

    def write_args_file(self, private_data_dir, args):
        return self.write_private_data_file(private_data_dir, 'cmdline', ansible_runner.utils.args2cmdline(*args), sub_dir='env')

    def build_credentials_list(self, instance):
        return []

    def get_instance_timeout(self, instance):
        global_timeout_setting_name = instance._global_timeout_setting()
        if global_timeout_setting_name:
            global_timeout = getattr(settings, global_timeout_setting_name, 0)
            local_timeout = getattr(instance, 'timeout', 0)
            job_timeout = global_timeout if local_timeout == 0 else local_timeout
            job_timeout = 0 if local_timeout < 0 else job_timeout
        else:
            job_timeout = 0
        return job_timeout

    def get_password_prompts(self, passwords={}):
        """
        Return a dictionary where keys are strings or regular expressions for
        prompts, and values are password lookup keys (keys that are returned
        from build_passwords).
        """
        return OrderedDict()

    def create_expect_passwords_data_struct(self, password_prompts, passwords):
        expect_passwords = {}
        for k, v in password_prompts.items():
            expect_passwords[k] = passwords.get(v, '') or ''
        return expect_passwords

    def release_lock(self, project):
        if self.lock_fd is None:
            # Lock was never acquired, or acquire_lock cleaned up after a cancel
            return
        try:
            fcntl.lockf(self.lock_fd, fcntl.LOCK_UN)
        except IOError as e:
            logger.error("I/O error({0}) while trying to release lock file [{1}]: {2}".format(e.errno, project.get_lock_file(), e.strerror))
            os.close(self.lock_fd)
            # closing the fd released any lock; clear it so a later release_lock
            # (e.g. from a finally clause) doesn't act on a stale descriptor
            self.lock_fd = None
            raise

        os.close(self.lock_fd)
        self.lock_fd = None

    def acquire_lock(self, project, unified_job_id=None, exclusive=True):
        """Acquire a file lock on the project's local source tree.

        Uses LOCK_EX (exclusive) when the tree will be modified, or LOCK_SH (shared)
        when only reading (e.g. copying). Polls until the lock is granted, checking
        for cancellation on each iteration.

        Returns True when the lock was acquired, or False if the job was canceled
        or signaled while waiting.
        """
        os.makedirs(settings.PROJECTS_ROOT, exist_ok=True)

        lock_path = project.get_lock_file()
        if lock_path is None:
            # If from migration or someone blanked local_path for any other reason, recoverable by save
            project.save()
            lock_path = project.get_lock_file()
            if lock_path is None:
                raise RuntimeError('Invalid lock file path')

        try:
            self.lock_fd = os.open(lock_path, os.O_RDWR | os.O_CREAT)
        except OSError as e:
            logger.error("I/O error({0}) while trying to open lock file [{1}]: {2}".format(e.errno, lock_path, e.strerror))
            raise

        lock_type = fcntl.LOCK_EX if exclusive else fcntl.LOCK_SH
        emitted_lockfile_log = False
        start_time = time.time()
        while True:
            try:
                fcntl.lockf(self.lock_fd, lock_type | fcntl.LOCK_NB)
                break
            except IOError as e:
                if e.errno not in (errno.EAGAIN, errno.EACCES):
                    os.close(self.lock_fd)
                    # closing the fd released any lock; clear it so a later release_lock
                    # (e.g. from a finally clause) doesn't act on a stale descriptor
                    self.lock_fd = None
                    logger.error("I/O error({0}) while trying to acquire lock on file [{1}]: {2}".format(e.errno, lock_path, e.strerror))
                    raise
                else:
                    if not emitted_lockfile_log:
                        logger.info(f"exception acquiring lock {lock_path}: {e}")
                        emitted_lockfile_log = True
                    time.sleep(1.0)
            self.instance.refresh_from_db(fields=['cancel_flag'])
            if self.instance.cancel_flag or signal_callback():
                logger.debug(f"Unified job {self.instance.id} was canceled while waiting for project file lock")
                os.close(self.lock_fd)
                self.lock_fd = None
                return False
        waiting_time = time.time() - start_time

        if waiting_time > 1.0:
            logger.info(f'Job {unified_job_id} waited {waiting_time} to acquire lock for local source tree for path {lock_path}.')
        return True

    def pre_run_hook(self, instance, private_data_dir):
        """
        Hook for any steps to run before the job/task starts
        """
        instance.log_lifecycle("pre_run")

        # Before task is started, ensure that job_event partitions exist
        create_partition(instance.event_class._meta.db_table, start=instance.created)

    def post_run_hook(self, instance, status):
        """
        Hook for any steps to run before job/task is marked as complete.
        """
        instance.log_lifecycle("post_run")

    def artifacts_private_data_dir(self, instance):
        """
        The private data dir that holds this run's artifacts, for the post-run hooks. A launch
        records it in the job's stored environment. A resumed read has its own, and may have no
        stored environment to record it in: a launch that never got to store one, and a log
        whose start was rotated away before it was read again, leave none.
        """
        return self.runner_callback.private_data_dir_override or (instance.job_env or {}).get('AWX_PRIVATE_DATA_DIR')

    def final_run_hook(self, instance, status, private_data_dir):
        """
        Hook for any steps to run after job/task is marked as complete.
        """
        instance.log_lifecycle("finalize_run")
        # A job a resume finished without reading its output has no private data dir, and no artifacts
        artifact_dir = os.path.join(private_data_dir, 'artifacts', str(self.instance.id)) if private_data_dir else None
        collections_info = os.path.join(artifact_dir, 'collections.json') if artifact_dir else None
        ansible_version_file = os.path.join(artifact_dir, 'ansible_version.txt') if artifact_dir else None

        if collections_info and os.path.exists(collections_info):
            with open(collections_info) as ee_json_info:
                ee_collections_info = json.loads(ee_json_info.read())
                instance.installed_collections = ee_collections_info
                instance.save(update_fields=['installed_collections'])
        if ansible_version_file and os.path.exists(ansible_version_file):
            with open(ansible_version_file) as ee_ansible_info:
                ansible_version_info = ee_ansible_info.readline()
                instance.ansible_version = ansible_version_info
                instance.save(update_fields=['ansible_version'])

        # Run task manager appropriately for speculative dependencies
        if instance.unifiedjob_blocked_jobs.exists():
            ScheduleTaskManager().schedule()
        if instance.spawned_by_workflow:
            ScheduleWorkflowManager().schedule()

    def should_use_fact_cache(self):
        return False

    @with_path_cleanup
    @with_signal_handling
    def run(self, pk, **kwargs):
        """
        Run the job/task and capture its output.
        """
        self.instance = self.model.objects.get(pk=pk)
        if self.instance.status != 'canceled' and self.instance.cancel_flag:
            self.instance = self.update_model(self.instance.pk, start_args='', status='canceled')
        if self.instance.status not in ACTIVE_STATES:
            # Prevent starting the job if it has been reaped or handled by another process.
            raise RuntimeError(f'Not starting {self.instance.status} task pk={pk} because {self.instance.status} is not a valid active state')

        if self.instance.execution_environment_id is None:
            from ascender.main.signals import disable_activity_stream

            with disable_activity_stream():
                self.instance = self.update_model(self.instance.pk, execution_environment=self.instance.resolve_execution_environment())

        # self.instance because of the update_model pattern and when it's used in callback handlers
        self.instance = self.update_model(pk, status='running', start_args='')  # blank field to remove encrypted passwords
        self.instance.websocket_emit_status("running")
        self.owner_task_id = self.instance.celery_task_id or None
        status, rc = 'error', None
        self.runner_callback.event_ct = 0

        '''
        Needs to be an object property because status_handler uses it in a callback context
        '''

        self.safe_cred_env = {}
        private_data_dir = None
        # Any credential resolved while the job is prepared can be handed a
        # workload identity token for it. Entered inside the try, so that a
        # failure there is reported like any other; closed in the finally
        workload_identity_scope = contextlib.ExitStack()

        try:
            workload_identity_scope.enter_context(workload_identity.workload_identity_for(self.instance, self.get_instance_timeout(self.instance) or None))
            self.instance.send_notification_templates("running")
            private_data_dir = self.build_private_data_dir(self.instance)
            self.pre_run_hook(self.instance, private_data_dir)
            self.build_project_dir(self.instance, private_data_dir)
            self.instance.log_lifecycle("preparing_playbook")
            if self.instance.cancel_flag or signal_callback():
                self.instance = self.update_model(self.instance.pk, status='canceled')

            if self.instance.status != 'running':
                # Stop the task chain and prevent starting the job if it has
                # already been canceled.
                self.instance = self.update_model(pk)
                status = self.instance.status
                raise RuntimeError('not starting %s task' % self.instance.status)

            if not os.path.exists(settings.ASCENDER_ISOLATION_BASE_PATH):
                raise RuntimeError('ASCENDER_ISOLATION_BASE_PATH=%s does not exist' % settings.ASCENDER_ISOLATION_BASE_PATH)

            # May have to serialize the value
            private_data_files, ssh_key_data = self.build_private_data_files(self.instance, private_data_dir)
            passwords = self.build_passwords(self.instance, kwargs)
            self.build_extra_vars_file(self.instance, private_data_dir)
            args = self.build_args(self.instance, private_data_dir, passwords)
            env = self.build_env(self.instance, private_data_dir, private_data_files=private_data_files)
            self.runner_callback.safe_env = build_safe_env(env)

            self.runner_callback.instance = self.instance

            # store a reference to the parent workflow job (if any) so we can include
            # it in event data JSON
            if self.instance.spawned_by_workflow:
                self.runner_callback.parent_workflow_job_id = self.instance.get_workflow_job().id

            self.runner_callback.job_created = str(self.instance.created)

            credentials = self.build_credentials_list(self.instance)

            for credential in credentials:
                if credential:
                    credential.credential_type.inject_credential(credential, env, self.safe_cred_env, args, private_data_dir)

            self.runner_callback.safe_env.update(self.safe_cred_env)

            self.write_args_file(private_data_dir, args)

            password_prompts = self.get_password_prompts(passwords)
            expect_passwords = self.create_expect_passwords_data_struct(password_prompts, passwords)

            params = {
                'ident': self.instance.id,
                'private_data_dir': private_data_dir,
                'playbook': self.build_playbook_path_relative_to_cwd(self.instance, private_data_dir),
                'inventory': self.build_inventory(self.instance, private_data_dir),
                'passwords': expect_passwords,
                'suppress_env_files': getattr(settings, 'ASCENDER_RUNNER_OMIT_ENV_FILES', True),
                'envvars': env,
            }

            if ssh_key_data is not None:
                params['ssh_key'] = ssh_key_data

            if isinstance(self.instance, AdHocCommand):
                params['module'] = self.build_module_name(self.instance)
                params['module_args'] = self.build_module_args(self.instance)

            # TODO: refactor into a better BasTask method
            if self.should_use_fact_cache():
                # Enable Ansible fact cache.
                params['fact_cache_type'] = 'jsonfile'
            else:
                # Disable Ansible fact cache.
                params['fact_cache_type'] = ''

            if self.instance.is_container_group_task or settings.IS_K8S:
                params['envvars'].pop('HOME', None)

            '''
            Delete parameters if the values are None or empty array
            '''
            for v in ['passwords', 'playbook', 'inventory']:
                if not params[v]:
                    del params[v]

            runner_settings = {
                'job_timeout': self.get_instance_timeout(self.instance),
                'suppress_ansible_output': True,
                'suppress_output_file': getattr(settings, 'ASCENDER_RUNNER_SUPPRESS_OUTPUT_FILE', True),
            }

            idle_timeout = getattr(settings, 'DEFAULT_JOB_IDLE_TIMEOUT', 0)
            if idle_timeout > 0:
                runner_settings['idle_timeout'] = idle_timeout

            # Write out our own settings file
            self.write_private_data_file(private_data_dir, 'settings', json.dumps(runner_settings), sub_dir='env')

            self.instance.log_lifecycle("running_playbook")
            if isinstance(self.instance, SystemJob):
                res = ansible_runner.interface.run(
                    project_dir=settings.BASE_DIR,
                    event_handler=self.runner_callback.event_handler,
                    finished_callback=self.runner_callback.finished_callback,
                    status_handler=self.runner_callback.status_handler,
                    cancel_callback=signal_callback,
                    **params,
                )
            else:
                if self.instance.get_event_queryset().exists():
                    # Only a re-queued job has events before it runs: ones its abandoned attempt
                    # dispatched before it was given up, saved since. They would take the counters
                    # this attempt produces (see discard_abandoned_events).
                    logger.warning(f'{self.instance.log_format}: deleting {discard_abandoned_events(self.instance)} event(s) left by an earlier attempt')
                receptor_job = AWXReceptorJob(self, params)
                res = receptor_job.run()
                self.unit_id = receptor_job.unit_id

                if receptor_job.detached or receptor_job.lease_lost or receptor_job.requeued:
                    self._end_without_finalizing(receptor_job)
                    return

                if not res:
                    return

            status = res.status
            rc = res.rc

            if status in ('timeout', 'error'):
                self.runner_callback.delay_update(skip_if_already_set=True, job_explanation=f"Job terminated due to {status}")
                if status == 'timeout':
                    status = 'failed'
            elif status == 'canceled':
                self.instance = self.update_model(pk)
                cancel_flag_value = getattr(self.instance, 'cancel_flag', False)
                if (cancel_flag_value is False) and signal_callback():
                    self.runner_callback.delay_update(skip_if_already_set=True, job_explanation="Task was canceled due to receiving a shutdown signal.")
                    status = 'failed'
                elif cancel_flag_value is False:
                    self.runner_callback.delay_update(skip_if_already_set=True, job_explanation="The running ansible process received a shutdown signal.")
                    status = 'failed'
        except ReceptorNodeNotFound as exc:
            self.runner_callback.delay_update(job_explanation=str(exc))
        except workload_identity.WorkloadIdentityError as exc:
            self.runner_callback.delay_update(job_explanation=f'Could not issue a workload identity token for this job: {exc}')
        except Exception:
            # this could catch programming or file system errors
            self.runner_callback.delay_update(result_traceback=traceback.format_exc())
            logger.exception('%s Exception occurred while running task', self.instance.log_format)
        finally:
            workload_identity_scope.close()
            logger.debug('%s finished running, producing %s events.', self.instance.log_format, self.runner_callback.event_ct)

        self.finish_run(pk, status, rc, private_data_dir)

    def _owns_job(self, pk):
        if not self.owner_task_id:
            return True
        return self.model.objects.filter(pk=pk, celery_task_id=self.owner_task_id).exists()

    def _end_without_finalizing(self, receptor_job):
        """
        The run ends without its post-run hook and final status: the job was left running for the
        next monitor to read, taken over by another task, or stopped to be run again.
        """
        # The post-run hook is what releases a project update's lock on its project. The dispatcher
        # worker lives on after this task, and so would the lock, holding up every later update of
        # the project on this node. The work is stopped by now if it ever will be: a re-queued job's
        # by the shutdown, a project update's that lost its lease by AWXReceptorJob, and a project
        # update is never left running for the next monitor.
        self._release_project_lock()
        if receptor_job.requeued:
            # The shutdown signal cancelled the work (see AWXReceptorJob._handle_signal); start over from scheduling.
            if job_can_detach(self.instance):
                reason = 'its controller stopped before the execution environment received its payload'
            else:
                reason = 'its controller stopped, and a project update is run again rather than left running without the lock on its project'
            requeue_job(self.instance, reason, self.owner_task_id)
            return
        # The job is still running where it was sent; the next monitor reads it.
        self._leave_to_resume(receptor_job)

    def _release_project_lock(self):
        """Let go of the project lock taken in a pre-run hook, for a run that ends without the post-run hook."""
        if self.lock_fd is None:
            return
        try:
            self.release_lock(self.instance.project)
        except Exception:
            logger.exception(f'{self.instance.log_format}: could not release the lock on its project')

    def _leave_to_resume(self, receptor_job):
        """The stream ended without a result and the job is still running; say why, and let it be resumed."""
        job = self.instance
        if receptor_job.work_type == 'local' and job_can_detach(job):
            # The work goes on without this task inside this very directory: the execution
            # environment of local work has it bind-mounted. Leave it to the periodic cleanup, which
            # only removes the folders of jobs that are no longer running. Remote work took a copy
            # with its payload, and the work of a project update, which only gets here by losing its
            # lease, was stopped as it lost it (see AWXReceptorJob._await_processor). For those the
            # directory, credentials and all, goes now as it would have at the end of the job; on
            # Kubernetes there is no periodic cleanup to remove it later.
            self.cleanup_paths = []
        if receptor_job.lease_lost:
            logger.warning(f'{job.log_format}: its monitoring was taken over by another task; this task stands down without finalizing or releasing anything')
            return
        job.log_lifecycle('monitor_detached')
        JobMonitorLease.objects.release(job, self.owner_task_id)
        logger.warning(f'{job.log_format}: detached from work unit {receptor_job.unit_id} {receptor_job.detach_reason}; the next job monitor sweep resumes it')

    def _resumed_finished_at(self):
        """
        When a resumed job really ended. The launch stamps `finished` as it commits, within
        a second of the playbook ending; a resumed job may have been done for as long as it
        took to notice that nobody was reading it. The wrapup event carries the execution
        node's clock for that moment. Clamped between `started` and now, so clock skew can
        never produce a negative elapsed time.
        """
        ended = self.runner_callback.wrapup_event_created
        if ended is None:
            return None
        if not isinstance(ended, datetime.datetime):
            try:
                ended = parse_datetime(str(ended))
            except (TypeError, ValueError):
                return None
        if ended is None:
            return None
        if ended.tzinfo is None:
            ended = ended.replace(tzinfo=datetime.timezone.utc)
        right_now = now()
        started = self.instance.started or ended
        return min(max(ended, started), right_now)

    def finish_run(self, pk, status, rc, private_data_dir, post_run_hook=True):
        """
        Everything that happens once a job's output has been read: the post-run hook, the
        final status, notifications, the final-run hook. Shared by run() and resume().

        The final write is fenced by the task id this task owns the job under. If reading the
        job's output was taken over by another task meanwhile, the result is that task's to
        write, and this one stands down without touching the job.

        Without ``post_run_hook`` the job is finished without its output having been read here,
        by a resume that fails or cancels it: the hook has nothing to process, and a project
        update's would clear the project's stage directory without holding the project's lock.
        """
        if not self._owns_job(pk):
            self.lost_ownership = True
            logger.warning(f'{self.instance.log_format}: another task took over its monitoring; this task stands down without finalizing')
            self._release_project_lock()
            return

        try:
            if post_run_hook:
                self.post_run_hook(self.instance, status)
        except PostRunError as exc:
            if status == 'successful':
                status = exc.status
                self.runner_callback.delay_update(job_explanation=exc.args[0])
                if exc.tb:
                    self.runner_callback.delay_update(result_traceback=exc.tb)
        except Exception:
            logger.exception('{} Post run hook errored.'.format(self.instance.log_format))

        self.instance = self.update_model(pk)
        if self.instance is None:
            logger.error(f'Unified job pk={pk} appears to have been deleted while running')
            return
        update_fields = self.runner_callback.get_delayed_update_fields()
        if self.resuming:
            finished = self._resumed_finished_at()
            if finished is not None:
                update_fields['finished'] = finished
        try:
            self.instance = self.update_model(pk, status=status, select_for_update=True, owner_task_id=self.owner_task_id, **update_fields)
        except NotOwner as exc:
            self.lost_ownership = True
            logger.warning(f'{self.instance.log_format} is owned by task {exc.current_task_id} now; this task does not write status {status}')
            return
        if self.instance is None:
            return
        if self.instance.work_unit_id or self.resuming:
            # Only a job that was handed to receptor holds a lease, and it is normally gone by now
            # (see AWXReceptorJob.run); this catches one left by a failure on the way here.
            JobMonitorLease.objects.finish(self.instance)

        # Field host_status_counts is used as a metric to check if event processing is finished
        # we send notifications if it is, if not, callback receiver will send them
        if (self.instance.host_status_counts is not None) or (not self.runner_callback.wrapup_event_dispatched):
            self.instance.send_notification_templates('succeeded' if status == 'successful' else 'failed')

        try:
            self.final_run_hook(self.instance, status, private_data_dir)
        except Exception:
            logger.exception('{} Final run hook errored.'.format(self.instance.log_format))

        self.instance.websocket_emit_status(status)
        if status != 'successful':
            if status == 'canceled':
                raise AwxTaskError.TaskCancel(self.instance, rc)
            else:
                raise AwxTaskError.TaskError(self.instance, rc)

    def _resumed_status(self, pk, res, stream):
        """
        The job's final (status, rc) from what a resumed read produced, with the pod or unit as
        the fallback. None when the stream ended without a result while the work is still
        running: the job is not done, and its output is read again later.
        """
        status, rc = res.status, res.rc
        if status == 'canceled':
            self.instance = self.update_model(pk)
            if getattr(self.instance, 'cancel_flag', False) is False:
                self.runner_callback.delay_update(skip_if_already_set=True, job_explanation="The running ansible process received a shutdown signal.")
                status = 'failed'
            return status, rc
        if status == 'error' and 'result_traceback' not in self.runner_callback.extra_update_fields:
            # No runner status line was read: the stream broke off, the start of a pod log was
            # rotated away, or a work unit failed before producing output. Only the pod or the
            # unit can say how the job ended, and only once it has.
            if stream.is_live():
                return None
            stream_status, stream_rc = stream.final_status()
            # The streamer's complaint about the stream ending is kept only if the job did not succeed
            explanation = self.runner_callback.extra_update_fields.pop('job_explanation', '')
            if stream_status != 'successful' and explanation:
                self.runner_callback.delay_update(job_explanation=explanation)
            self.runner_callback.delay_update(
                job_explanation=f'The final status was taken from the job\'s {stream.kind}, which reported it as {stream_status}.'
            )
            return stream_status, stream_rc
        if status in ('timeout', 'error'):
            self.runner_callback.delay_update(skip_if_already_set=True, job_explanation=f"Job terminated due to {status}")
            if status == 'timeout':
                status = 'failed'
        return status, rc

    def _note_missing_events(self, stream):
        """
        Say so on the job when the resumed read could not get all of its events: some were neither
        saved before nor in the output that was left to read. The usual cause is a pod log that
        the kubelet rotated before they were read, since the log API serves only the current file.
        """
        callback = self.runner_callback
        # The saved events count too: a gap between them is a loss even when what was left of the
        # output held no event past them.
        highest = max(callback.highest_counter, callback.persisted_ranges[-1][1] if callback.persisted_ranges else 0)
        missing = highest - callback.event_ct
        if missing <= 0:
            return
        # The saved events were counted when the read began. A receiver still working through what
        # the previous reader dispatched may have saved more since, so count again before saying so.
        ranges, saved = persisted_event_counters(self.instance)
        firsts = [first for first, last in ranges]

        def is_saved(counter):
            at = bisect.bisect_right(firsts, counter) - 1
            return at >= 0 and counter <= ranges[at][1]

        held = saved + sum(1 for counter in set(callback.dispatched_counters) if not is_saved(counter))
        highest = max(highest, ranges[-1][1] if ranges else 0)
        missing = highest - held
        if missing <= 0:
            return
        why = ''
        if stream.kind == 'pod':
            why = ' They were in a part of the pod log that the kubelet had rotated away (see containerLogMaxSize) before it could be read.'
        logger.warning(f'{self.instance.log_format}: {missing} of its {highest} events could not be read on resuming')
        callback.delay_update(job_explanation=f'{missing} of the job\'s {highest} events were lost while its output was not being read.{why}')

    def _cancel_flag_set(self, pk):
        return bool(self.model.objects.filter(pk=pk).values_list('cancel_flag', flat=True).first())

    def _try_again_later(self, pk, count=True):
        """Put the job off for JOB_MONITOR_RETRY_SECONDS, unless another task has taken it meanwhile."""
        JobMonitorLease.objects.defer(self.instance, settings.JOB_MONITOR_RETRY_SECONDS, self.owner_task_id, count=count)

    def _cancel_unmonitored(self, pk, plan):
        """
        Finish, as canceled, a job that was cancelled while nobody was reading it: the cancel
        reached a resume that then had to wait, or arrived while this one was planning.

        The work is stopped where the plan found it. When it found nothing it can reach, the pod
        and work unit reapers stop what is left once the job is final.
        """
        job = self.instance
        if plan.stream is not None:
            try:
                plan.stream.cancel()
                plan.stream.release()
            except Exception:
                logger.exception(f'{job.log_format}: could not stop its {plan.stream.kind} after it was cancelled')
        elif plan.cleanup is not None:
            plan.cleanup()
        job.log_lifecycle('monitor_resume_canceled')
        self._finish_unread(pk, 'canceled')

    def _finish_unread(self, pk, status):
        """
        Finish a job whose output this task never read, failed or cancelled by a resume. There is
        nothing to process, so it takes no private data dir and no post-run hook: nothing that can
        fail again the way getting ready to read may have, so a job out of deferrals always ends.
        """
        self.runner_callback.configure_for_resume(self.instance, '', reading=False)
        self.finish_run(pk, status, None, '', post_run_hook=False)

    @with_path_cleanup
    @with_signal_handling
    def resume(self, pk, task_id):
        """
        Pick up reading a running job's output after the task that launched it is gone.

        Everything the launch did before handing the job to receptor stays done: the playbook
        is running, or has run, wherever it was sent. This reads the rest of its output from
        where it survived (see ascender.main.tasks.monitor.plan_resume), skips the events that
        are already saved, and finishes the job the way the launch would have. Called by the
        resume_job task, under the task id the monitor sweep claimed the job with.

        What cannot be decided now is decided again by a later sweep: the lease is put off by
        JOB_MONITOR_RETRY_SECONDS when the output is not reachable yet, when reading it fails,
        and when the stream ends while the work is still running.
        """
        self.instance = self.model.objects.get(pk=pk)
        job = self.instance
        self.owner_task_id = task_id
        self.resuming = True
        if job.status != 'running' or job.celery_task_id != task_id:
            logger.info(f'{job.log_format}: not resuming, it is {job.status} and owned by task {job.celery_task_id}')
            return
        lease = JobMonitorLease.objects.filter(unified_job_id=pk).first()
        if lease is None:
            logger.info(f'{job.log_format}: no monitor lease left to resume')
            return

        # Planning, and getting ready to read, can take a while; the lease is renewed meanwhile, and
        # nothing is done about the plan by a task that lost the job before it was ready.
        try:
            with LeaseKeeper(job, task_id) as keeper:
                plan = plan_resume(job, lease)
                canceled = bool(job.cancel_flag or self._cancel_flag_set(pk))
                if plan.action == RESUME and not canceled:
                    private_data_dir = self.build_private_data_dir(job)
                    self.runner_callback.configure_for_resume(job, private_data_dir)
        except Exception:
            # Counted like any other wait, so that a failure that persists (a container group whose
            # credential is broken, a full disk) ends with the job failed once its deferrals run out,
            # by a plan that needs none of this, rather than with the job claimed again forever.
            logger.exception(f'{job.log_format}: getting ready to resume it failed; the next job monitor sweep tries again')
            self._try_again_later(pk)
            return
        if keeper.lost:
            self.lost_ownership = True
            logger.warning(f'{job.log_format}: another task took over its monitoring while this one got ready to resume it; this task stands down')
            return
        logger.info(f'{job.log_format}: resume plan is to {plan.action} because {plan.reason}')
        if canceled:
            self._cancel_unmonitored(pk, plan)
            return
        if plan.action == WAIT:
            self._try_again_later(pk, count=plan.counts)
            return
        if plan.action in (REQUEUE, FAIL) and plan.cleanup is not None and not plan.cleanup():
            # Whatever is still running could not be stopped: a second copy must not start, and a
            # job must not be reported failed while its work goes on.
            self._try_again_later(pk)
            return
        if plan.action == REQUEUE:
            requeue_job(job, plan.reason, task_id)
            return

        if plan.action == FAIL:
            job.log_lifecycle('monitor_resume_failed')
            self.runner_callback.delay_update(job_explanation=f'The job failed because {plan.reason}.')
            self._finish_unread(pk, 'failed')
            return

        self.runner_callback.delay_update(job_explanation=f'Output monitoring was resumed on {settings.CLUSTER_HOST_ID} after the node reading it stopped.')
        JobMonitorLease.objects.record(job, resumed=F('resumed') + 1)
        job.log_lifecycle('monitor_resumed')
        plan.stream.follow = plan.follow
        receptor_job = AWXReceptorJob(self, {'private_data_dir': private_data_dir, 'ident': job.id}, resuming=True)
        try:
            res = receptor_job.process_stream(plan.stream, owner_task_id=task_id)
            if receptor_job.detached:
                job.log_lifecycle('monitor_detached')
                JobMonitorLease.objects.release(job, task_id)
                logger.warning(f'{job.log_format}: detached again on shutdown; the next job monitor sweep resumes it')
                return
            if receptor_job.lease_lost:
                return
            outcome = self._resumed_status(pk, res, plan.stream)
        except Exception:
            logger.exception(f'{job.log_format}: reading its output failed; the next job monitor sweep tries again')
            self._try_again_later(pk)
            return
        finally:
            try:
                plan.stream.close()
            except Exception:
                pass
            logger.debug('%s finished resuming, producing %s events.', job.log_format, self.runner_callback.event_ct)

        if outcome is None:
            logger.warning(
                f'{job.log_format}: its output stream ended while its {plan.stream.kind} is still running; the next job monitor sweep reads it again'
            )
            self._try_again_later(pk)
            return
        status, rc = outcome
        # The output has been read. As at the end of a launch (see AWXReceptorJob.run), the lease
        # and the work go before the post-run hooks, which can take longer than a lease lasts;
        # the lease is retired first, which fails if another task claimed the job meanwhile.
        if not JobMonitorLease.objects.retire(job, task_id):
            self.lost_ownership = True
            logger.warning(f'{job.log_format}: another task took over its monitoring; this task stands down without finalizing')
            return
        try:
            self._note_missing_events(plan.stream)
        except Exception:
            # Only a diagnostic: the lease is gone, and nothing may keep the job from being finished now
            logger.exception(f'{job.log_format}: could not tell whether any of its events were lost')
        if receptor_job.eof_held:
            self.runner_callback.finished_callback(None)
        try:
            plan.stream.release()
        except Exception:
            logger.exception(f'{job.log_format}: could not release its {plan.stream.kind} after resuming it')
        self.finish_run(pk, status, rc, private_data_dir)


class SourceControlMixin(BaseTask):
    """Utility methods for tasks that run use content from source control"""

    def get_dependency_project_update(self, project):
        """Return the successful update of project that this inventory update depended on, if any."""
        if not isinstance(self.instance, InventoryUpdate):
            return None
        return (
            ProjectUpdate.objects.filter(
                pk__in=self.instance.dependent_jobs.values_list('pk', flat=True),
                project=project,
                status='successful',
            )
            .order_by('-finished')
            .first()
        )

    def get_sync_needs(self, project, scm_branch=None):
        project_path = project.get_project_path(check_if_exists=False)
        job_revision = project.scm_revision
        sync_needs = []
        source_update_tag = 'update_{}'.format(project.scm_type)
        branch_override = bool(scm_branch and scm_branch != project.scm_branch)
        # An inventory update that depended on its source project's update reuses that sync the
        # way a job does. Without one, nothing else refreshed the tree, so it still syncs.
        if isinstance(self.instance, InventoryUpdate) and self.get_dependency_project_update(project) is None:
            sync_needs.append(source_update_tag)
        elif not project.scm_type:
            pass  # manual projects are not synced, user has responsibility for that
        elif not os.path.exists(project_path):
            logger.debug(f'Performing fresh clone of {project.id} for unified job {self.instance.id} on this instance.')
            sync_needs.append(source_update_tag)
        elif project.scm_type == 'git' and project.scm_revision and (not branch_override):
            try:
                git_repo = git.Repo(project_path)

                if job_revision == git_repo.head.commit.hexsha:
                    logger.debug(f'Skipping project sync for {self.instance.id} because commit is locally available')
                else:
                    sync_needs.append(source_update_tag)
            except (ValueError, BadGitName, git.exc.InvalidGitRepositoryError):
                logger.debug(f'Needed commit for {self.instance.id} not in local source tree, will sync with remote')
                sync_needs.append(source_update_tag)
        else:
            logger.debug(f'Project not available locally, {self.instance.id} will sync with remote')
            sync_needs.append(source_update_tag)

        has_cache = RunProjectUpdate.project_cache_is_complete(project)
        # Galaxy requirements are not supported for manual projects
        # If a source update is scheduled, always include roles/collections because
        # the new revision may have different requirements.
        if project.scm_type and ((not has_cache) or branch_override or source_update_tag in sync_needs):
            sync_needs.extend(['install_roles', 'install_collections'])

        return sync_needs

    def spawn_project_sync(self, project, sync_needs, scm_branch=None):
        pu_ig = self.instance.instance_group
        pu_en = Instance.objects.my_hostname()

        sync_metafields = dict(
            launch_type="sync",
            job_type='run',
            job_tags=','.join(sync_needs),
            status='running',
            instance_group=pu_ig,
            execution_node=pu_en,
            controller_node=pu_en,
            celery_task_id=self.instance.celery_task_id,
        )
        if scm_branch and scm_branch != project.scm_branch:
            sync_metafields['scm_branch'] = scm_branch
            sync_metafields['scm_clean'] = True  # to accomidate force pushes
        if 'update_' not in sync_metafields['job_tags']:
            sync_metafields['scm_revision'] = project.scm_revision
        local_project_sync = project.create_project_update(_eager_fields=sync_metafields)
        local_project_sync.log_lifecycle("controller_node_chosen")
        local_project_sync.log_lifecycle("execution_node_chosen")
        return local_project_sync

    def sync_and_copy_without_lock(self, project, private_data_dir, scm_branch=None):
        sync_needs = self.get_sync_needs(project, scm_branch=scm_branch)

        if sync_needs:
            local_project_sync = self.spawn_project_sync(project, sync_needs, scm_branch=scm_branch)
            # save the associated job before calling run() so that a
            # cancel() call on the job can cancel the project update
            if isinstance(self.instance, Job):
                self.instance = self.update_model(self.instance.pk, project_update=local_project_sync)
            else:
                self.instance = self.update_model(self.instance.pk, source_project_update=local_project_sync)

            try:
                # the job private_data_dir is passed so sync can download roles and collections there
                sync_task = RunProjectUpdate(job_private_data_dir=private_data_dir)
                sync_task.run(local_project_sync.id)
                local_project_sync.refresh_from_db()
                if local_project_sync.status != 'successful':
                    # run() raises when the sync fails, but returns without finishing it when another task
                    # took over its monitoring (see BaseTask._end_without_finalizing), which stops the sync
                    # and fails it. The job must not go on with a half-updated project.
                    raise RuntimeError(f'{local_project_sync.log_format} did not finish')
                self.instance = self.update_model(self.instance.pk, scm_revision=local_project_sync.scm_revision)
            except Exception:
                local_project_sync.refresh_from_db()
                if local_project_sync.status != 'canceled':
                    self.instance = self.update_model(
                        self.instance.pk,
                        status='failed',
                        job_explanation=(
                            'Previous Task Failed: {"job_type": "project_update", '
                            f'"job_name": "{local_project_sync.name}", "job_id": "{local_project_sync.id}"}}'
                        ),
                    )
                    raise
                self.instance.refresh_from_db()
                if self.instance.cancel_flag:
                    return
        else:
            # Case where a local sync is not needed, meaning that local tree is
            # up-to-date with project, job is running project current version
            update_fields = {'scm_revision': project.scm_revision}
            dependency_update = self.get_dependency_project_update(project)
            if dependency_update is not None:
                # Link the reused sync: the UI and the collections path in build_env read this field.
                update_fields['source_project_update'] = dependency_update
            self.instance = self.update_model(self.instance.pk, **update_fields)
            # Project update does not copy the folder, so copy here
            RunProjectUpdate.make_local_copy(project, private_data_dir)

    def sync_and_copy(self, project, private_data_dir, scm_branch=None):
        """Copy project content to private_data_dir, syncing from SCM only if needed.

        Acquires a shared lock first so concurrent copy-only jobs (e.g. slice jobs or
        federated inventory jobs) can run in parallel. Upgrades to an exclusive lock
        only when the project tree needs to be modified (fresh clone, revision mismatch,
        or missing cache). DB state is refreshed after each lock acquisition to account
        for concurrent updates.
        """
        # Always start with a shared lock so concurrent copy-only jobs don't serialize.
        # LOCK_SH waits for any in-flight LOCK_EX to drain, making the tree stable.
        # Refresh DB state after acquiring so get_sync_needs sees the current revision,
        # then upgrade to LOCK_EX only if a sync is actually required.
        lock_acquired = self.acquire_lock(project, self.instance.id, exclusive=False)
        if not lock_acquired:
            self.instance.refresh_from_db()
            if self.instance.cancel_flag:
                return
            raise RuntimeError(f'Could not acquire lock for project {project.id}, job was interrupted')
        is_commit = False
        try:
            original_branch = None
            if project.pk:
                project.refresh_from_db()
            sync_needs = self.get_sync_needs(project, scm_branch=scm_branch)
            if sync_needs:
                # Tree needs modification — upgrade to exclusive.
                # POSIX advisory locks cannot be upgraded atomically: LOCK_SH must be
                # released before LOCK_EX can be granted, leaving a window where another
                # process may sync the project. Refresh after re-acquiring so
                # sync_and_copy_without_lock operates on current DB state.
                self.release_lock(project)
                lock_acquired = self.acquire_lock(project, self.instance.id, exclusive=True)
                if not lock_acquired:
                    self.instance.refresh_from_db()
                    if self.instance.cancel_flag:
                        return
                    raise RuntimeError(f'Could not acquire lock for project {project.id}, job was interrupted')
                if project.pk:
                    project.refresh_from_db()
                if not self.get_sync_needs(project, scm_branch=scm_branch):
                    # Another process synced the project while we waited for LOCK_EX,
                    # so only the copy remains. Downgrade back to shared in place —
                    # converting an fcntl lock EX->SH on the same fd is atomic and
                    # cannot block — so concurrent copy-only jobs are not re-serialized
                    # behind this one's copy.
                    logger.debug(f'Project synced by another process while {self.instance.id} waited, downgrading to shared lock')
                    fcntl.lockf(self.lock_fd, fcntl.LOCK_SH)

            failed_reason = project.get_reason_if_failed()
            if failed_reason:
                self.update_model(self.instance.pk, status='failed', job_explanation=failed_reason)
                raise RuntimeError(failed_reason)
            project_path = project.get_project_path(check_if_exists=False)
            if project.scm_type == 'git' and (scm_branch and scm_branch != project.scm_branch):
                if os.path.exists(project_path):
                    git_repo = git.Repo(project_path)
                    if git_repo.head.is_detached:
                        is_commit = True
                        original_branch = git_repo.head.commit
                    else:
                        original_branch = git_repo.active_branch

            return self.sync_and_copy_without_lock(project, private_data_dir, scm_branch=scm_branch)
        finally:
            # We have made the copy so we can set the tree back to its normal state
            if original_branch:
                # for git project syncs, non-default branches can be problems
                # restore to branch the repo was on before this run
                try:
                    if is_commit:
                        git_repo.head.set_commit(original_branch)
                        git_repo.head.reset(index=True, working_tree=True)
                    else:
                        original_branch.checkout()
                except Exception:
                    # this could have failed due to dirty tree, but difficult to predict all cases
                    logger.exception(f'Failed to restore project repo to prior state after {self.instance.id}')

            self.release_lock(project)


@task(queue=get_task_queuename)
class RunJob(SourceControlMixin, BaseTask):
    """
    Run a job using ansible-playbook.
    """

    model = Job
    event_model = JobEvent

    def build_private_data(self, job, private_data_dir):
        """
        Returns a dict of the form
        {
            'credentials': {
                <ascender.main.models.Credential>: <credential_decrypted_ssh_key_data>,
                <ascender.main.models.Credential>: <credential_decrypted_ssh_key_data>,
                ...
            },
            'certificates': {
                <ascender.main.models.Credential>: <signed SSH certificate data>,
                <ascender.main.models.Credential>: <signed SSH certificate data>,
                ...
            }
        }
        """
        private_data = {'credentials': {}}
        for credential in job.credentials.prefetch_related('input_sources__source_credential').all():
            # If we were sent SSH credentials, decrypt them and send them
            # back (they will be written to a temporary file).
            if credential.has_input('ssh_key_data'):
                private_data['credentials'][credential] = credential.get_input('ssh_key_data', default='')
            if credential.has_input('ssh_public_key_data'):
                private_data.setdefault('certificates', {})[credential] = credential.get_input('ssh_public_key_data', default='')

        return private_data

    def build_passwords(self, job, runtime_passwords):
        """
        Build a dictionary of passwords for SSH private key, SSH user, sudo/su
        and ansible-vault.
        """
        passwords = super(RunJob, self).build_passwords(job, runtime_passwords)
        cred = job.machine_credential
        if cred:
            for field in ('ssh_key_unlock', 'ssh_password', 'become_password', 'vault_password'):
                value = runtime_passwords.get(field, cred.get_input('password' if field == 'ssh_password' else field, default=''))
                if value not in ('', 'ASK'):
                    passwords[field] = value

        for cred in job.vault_credentials:
            field = 'vault_password'
            vault_id = cred.get_input('vault_id', default=None)
            if vault_id:
                field = 'vault_password.{}'.format(vault_id)
                if field in passwords:
                    raise RuntimeError('multiple vault credentials were specified with --vault-id {}@prompt'.format(vault_id))
            value = runtime_passwords.get(field, cred.get_input('vault_password', default=''))
            if value not in ('', 'ASK'):
                passwords[field] = value

        '''
        Only 1 value can be provided for a unique prompt string. Prefer ssh
        key unlock over network key unlock.
        '''
        if 'ssh_key_unlock' not in passwords:
            for cred in job.network_credentials:
                if cred.inputs.get('ssh_key_unlock'):
                    passwords['ssh_key_unlock'] = runtime_passwords.get('ssh_key_unlock', cred.get_input('ssh_key_unlock', default=''))
                    break

        return passwords

    def build_env(self, job, private_data_dir, private_data_files=None):
        """
        Build environment dictionary for ansible-playbook.
        """
        env = super(RunJob, self).build_env(job, private_data_dir, private_data_files=private_data_files)
        if private_data_files is None:
            private_data_files = {}
        # Set environment variables needed for inventory and job event
        # callbacks to work.
        env['JOB_ID'] = str(job.pk)
        env['INVENTORY_ID'] = str(job.inventory.pk)
        if job.project:
            env['PROJECT_REVISION'] = job.project.scm_revision
        env['ANSIBLE_RETRY_FILES_ENABLED'] = "False"
        env['MAX_EVENT_RES'] = str(settings.MAX_EVENT_RES_DATA)
        if hasattr(settings, 'ASCENDER_ANSIBLE_CALLBACK_PLUGINS') and settings.ASCENDER_ANSIBLE_CALLBACK_PLUGINS:
            env['ANSIBLE_CALLBACK_PLUGINS'] = ':'.join(settings.ASCENDER_ANSIBLE_CALLBACK_PLUGINS)
        env['AWX_HOST'] = settings.ASCENDER_URL_BASE

        # Create a directory for ControlPath sockets that is unique to each job
        cp_dir = os.path.join(private_data_dir, 'cp')
        if not os.path.exists(cp_dir):
            os.mkdir(cp_dir, 0o700)
        # FIXME: more elegant way to manage this path in container
        env['ANSIBLE_SSH_CONTROL_PATH_DIR'] = '/runner/cp'

        # Set environment variables for cloud credentials.
        cred_files = private_data_files.get('credentials', {})
        for cloud_cred in job.cloud_credentials:
            if cloud_cred and cloud_cred.credential_type.namespace == 'openstack' and cred_files.get(cloud_cred, ''):
                env['OS_CLIENT_CONFIG_FILE'] = to_container_path(cred_files.get(cloud_cred, ''), private_data_dir)

        for network_cred in job.network_credentials:
            env['ANSIBLE_NET_USERNAME'] = network_cred.get_input('username', default='')
            env['ANSIBLE_NET_PASSWORD'] = network_cred.get_input('password', default='')

            ssh_keyfile = cred_files.get(network_cred, '')
            if ssh_keyfile:
                env['ANSIBLE_NET_SSH_KEYFILE'] = ssh_keyfile

            authorize = network_cred.get_input('authorize', default=False)
            env['ANSIBLE_NET_AUTHORIZE'] = str(int(authorize))
            if authorize:
                env['ANSIBLE_NET_AUTH_PASS'] = network_cred.get_input('authorize_password', default='')

        # ANSIBLE_COLLECTIONS_PATHS is Deprecated in Ansible 2.10 and replaced with ANSIBLE_COLLECTIONS_PATH
        # Ansible 2.16 has started showing Deprecation warnings for it.  Disabled by default unless someone
        # explicitly enables it to run an old version of Ansible with collections.
        path_vars = [
            ('ANSIBLE_ROLES_PATH', 'roles_path', 'requirements_roles', '~/.ansible/roles:/usr/share/ansible/roles:/etc/ansible/roles'),
            ('ANSIBLE_COLLECTIONS_PATH', 'collections_path', 'requirements_collections', '~/.ansible/collections:/usr/share/ansible/collections'),
        ]
        if getattr(settings, 'ENABLE_ANSIBLE_29', False):
            path_vars.append(
                ('ANSIBLE_COLLECTIONS_PATHS', 'collections_paths', 'requirements_collections', '~/.ansible/collections:/usr/share/ansible/collections')
            )

        config_values = read_ansible_config(os.path.join(private_data_dir, 'project'), list(map(lambda x: x[1], path_vars)))

        for env_key, config_setting, folder, default in path_vars:
            paths = default.split(':')
            if env_key in env:
                for path in env[env_key].split(':'):
                    if path not in paths:
                        paths = [env[env_key]] + paths
            elif config_setting in config_values:
                for path in config_values[config_setting].split(':'):
                    if path not in paths:
                        paths = [config_values[config_setting]] + paths
            paths = [os.path.join(CONTAINER_ROOT, folder)] + paths
            env[env_key] = os.pathsep.join(paths)

        return env

    def build_args(self, job, private_data_dir, passwords):
        """
        Build command line argument list for running ansible-playbook,
        optionally using ssh-agent for public/private key authentication.
        """
        creds = job.machine_credential

        ssh_username, become_username, become_method = '', '', ''
        if creds:
            ssh_username = creds.get_input('username', default='')
            become_method = creds.get_input('become_method', default='')
            become_username = creds.get_input('become_username', default='')
        else:
            become_method = None
            become_username = ""
        # Always specify the normal SSH user as root by default.  Since this
        # task is normally running in the background under a service account,
        # it doesn't make sense to rely on ansible-playbook's default of using
        # the current user.
        ssh_username = ssh_username or 'root'
        args = []
        if job.job_type == 'check':
            args.append('--check')
        args.extend(['-u', sanitize_jinja(ssh_username)])
        if 'ssh_password' in passwords:
            args.append('--ask-pass')
        if job.become_enabled:
            args.append('--become')
        if job.diff_mode:
            args.append('--diff')
        if become_method:
            args.extend(['--become-method', sanitize_jinja(become_method)])
        if become_username:
            args.extend(['--become-user', sanitize_jinja(become_username)])
        if 'become_password' in passwords:
            args.append('--ask-become-pass')

        # Support prompting for multiple vault passwords
        for k, v in passwords.items():
            if k.startswith('vault_password'):
                if k == 'vault_password':
                    args.append('--ask-vault-pass')
                else:
                    # split only on the first dot in case the vault ID itself contains a dot
                    vault_id = k.split('.', 1)[1]
                    args.append('--vault-id')
                    args.append('{}@prompt'.format(vault_id))

        if job.forks:
            if settings.MAX_FORKS > 0 and job.forks > settings.MAX_FORKS:
                logger.warning(f'Maximum number of forks ({settings.MAX_FORKS}) exceeded.')
                args.append('--forks=%d' % settings.MAX_FORKS)
            else:
                args.append('--forks=%d' % job.forks)
        if job.force_handlers:
            args.append('--force-handlers')
        if job.limit:
            args.extend(['-l', job.limit])
        if job.verbosity:
            args.append('-%s' % ('v' * min(5, job.verbosity)))
        if job.job_tags:
            args.extend(['-t', job.job_tags])
        if job.skip_tags:
            args.append('--skip-tags=%s' % job.skip_tags)
        if job.start_at_task:
            args.append('--start-at-task=%s' % job.start_at_task)

        return args

    def should_use_fact_cache(self):
        return self.instance.use_fact_cache

    def build_playbook_path_relative_to_cwd(self, job, private_data_dir):
        return job.playbook

    def build_extra_vars_file(self, job, private_data_dir):
        extra_vars = dict()
        # load in JT extra vars
        if job.extra_vars_dict:
            extra_vars.update(json.loads(job.decrypted_extra_vars()))
        # load in meta vars, overriding any variable set in JT extra vars
        extra_vars.update(job.awx_meta_vars())

        # By default, all extra vars disallow Jinja2 template usage for
        # security reasons; top level key-values defined in JT.extra_vars, however,
        # are allowed as "safe" (because they can only be set by users with
        # higher levels of privilege - those that have the ability create and
        # edit Job Templates)
        safe_dict = {}
        if job.job_template and settings.ALLOW_JINJA_IN_EXTRA_VARS == 'template':
            safe_dict = job.job_template.extra_vars_dict

        return self._write_extra_vars_file(private_data_dir, extra_vars, safe_dict)

    def build_credentials_list(self, job):
        return job.credentials.prefetch_related('input_sources__source_credential').all()

    def get_password_prompts(self, passwords={}):
        d = super(RunJob, self).get_password_prompts(passwords)
        d[r'Enter passphrase for .*:\s*?$'] = 'ssh_key_unlock'
        d[r'Bad passphrase, try again for .*:\s*?$'] = ''
        for method in PRIVILEGE_ESCALATION_METHODS:
            d[r'%s password.*:\s*?$' % (method[0])] = 'become_password'
            d[r'%s password.*:\s*?$' % (method[0].upper())] = 'become_password'
        d[r'BECOME password.*:\s*?$'] = 'become_password'
        d[r'SSH password:\s*?$'] = 'ssh_password'
        d[r'Password:\s*?$'] = 'ssh_password'
        d[r'Vault password:\s*?$'] = 'vault_password'
        for k, v in passwords.items():
            if k.startswith('vault_password.'):
                # split only on the first dot in case the vault ID itself contains a dot
                vault_id = k.split('.', 1)[1]
                d[r'Vault password \({}\):\s*?$'.format(vault_id)] = k
        return d

    def pre_run_hook(self, job, private_data_dir):
        super(RunJob, self).pre_run_hook(job, private_data_dir)
        if job.inventory is None:
            error = _('Job could not start because it does not have a valid inventory.')
            self.update_model(job.pk, status='failed', job_explanation=error)
            raise RuntimeError(error)
        elif job.project is None:
            error = _('Job could not start because it does not have a valid project.')
            self.update_model(job.pk, status='failed', job_explanation=error)
            raise RuntimeError(error)
        elif job.execution_environment is None:
            error = _('Job could not start because no Execution Environment could be found.')
            self.update_model(job.pk, status='error', job_explanation=error)
            raise RuntimeError(error)

        if job.inventory.kind == 'smart':
            # cache smart inventory memberships so that the host_filter query is not
            # ran inside of the event saving code
            update_smart_memberships_for_inventory(job.inventory)

        # Fetch "cached" fact data from prior runs and put on the disk
        # where ansible expects to find it
        if self.should_use_fact_cache():
            job.log_lifecycle("start_job_fact_cache")
            self.hosts_with_facts_cached = start_fact_cache(
                job.get_hosts_for_fact_cache(), artifacts_dir=os.path.join(private_data_dir, 'artifacts', str(job.id)), inventory_id=job.inventory_id
            )

    def build_project_dir(self, job, private_data_dir):
        self.sync_and_copy(job.project, private_data_dir, scm_branch=job.scm_branch)

    def post_run_hook(self, job, status):
        super(RunJob, self).post_run_hook(job, status)
        job.refresh_from_db(fields=['job_env'])
        private_data_dir = self.artifacts_private_data_dir(job)
        if not private_data_dir:
            # If there's no private data dir, that means we didn't get into the
            # actual `run()` call; this _usually_ means something failed in
            # the pre_run_hook method
            return
        if self.should_use_fact_cache() and self.runner_callback.artifacts_processed:
            job.log_lifecycle("finish_job_fact_cache")
            if job.inventory.kind == 'constructed':
                hosts_qs = job.get_source_hosts_for_constructed_inventory()
            else:
                hosts_qs = job.inventory.hosts
            finish_fact_cache(
                hosts_qs,
                artifacts_dir=os.path.join(private_data_dir, 'artifacts', str(job.id)),
                job_id=job.id,
                inventory_id=job.inventory_id,
                job_created=job.created,
            )

    def final_run_hook(self, job, status, private_data_dir):
        super(RunJob, self).final_run_hook(job, status, private_data_dir)
        try:
            inventory = job.inventory
        except Inventory.DoesNotExist:
            pass
        else:
            if inventory is not None:
                update_inventory_computed_fields.delay(inventory.id)


@task(queue=get_task_queuename)
class RunProjectUpdate(BaseTask):
    model = ProjectUpdate
    event_model = ProjectUpdateEvent
    callback_class = RunnerCallbackForProjectUpdate

    def __init__(self, *args, job_private_data_dir=None, **kwargs):
        super(RunProjectUpdate, self).__init__(*args, **kwargs)
        self.job_private_data_dir = job_private_data_dir
        # set while the extra vars are built, then recorded with the revision cache
        self.requirements_generation = None

    def build_private_data(self, project_update, private_data_dir):
        """
        Return SSH private key data needed for this project update.

        Returns a dict of the form
        {
            'credentials': {
                <ascender.main.models.Credential>: <credential_decrypted_ssh_key_data>,
                <ascender.main.models.Credential>: <credential_decrypted_ssh_key_data>,
                <ascender.main.models.Credential>: <credential_decrypted_ssh_key_data>
            }
        }
        """
        private_data = {'credentials': {}}
        if project_update.credential:
            credential = project_update.credential
            if credential.has_input('ssh_key_data'):
                private_data['credentials'][credential] = credential.get_input('ssh_key_data', default='')
        return private_data

    def build_passwords(self, project_update, runtime_passwords):
        """
        Build a dictionary of passwords for SSH private key unlock and SCM
        username/password.
        """
        passwords = super(RunProjectUpdate, self).build_passwords(project_update, runtime_passwords)
        if project_update.credential:
            passwords['scm_key_unlock'] = project_update.credential.get_input('ssh_key_unlock', default='')
            passwords['scm_username'] = project_update.credential.get_input('username', default='')
            passwords['scm_password'] = project_update.credential.get_input('password', default='')
        return passwords

    def build_env(self, project_update, private_data_dir, private_data_files=None):
        """
        Build environment dictionary for ansible-playbook.
        """
        env = super(RunProjectUpdate, self).build_env(project_update, private_data_dir, private_data_files=private_data_files)
        env['ANSIBLE_RETRY_FILES_ENABLED'] = str(False)
        env['ANSIBLE_ASK_PASS'] = str(False)
        env['ANSIBLE_BECOME_ASK_PASS'] = str(False)
        env['DISPLAY'] = ''  # Prevent stupid password popup when running tests.
        # give ansible a hint about the intended tmpdir to work around issues
        # like https://github.com/ansible/ansible/issues/30064
        env['TMP'] = settings.ASCENDER_ISOLATION_BASE_PATH
        env['PROJECT_UPDATE_ID'] = str(project_update.pk)
        if settings.GALAXY_IGNORE_CERTS:
            env['ANSIBLE_GALAXY_IGNORE'] = str(True)

        # build out env vars for Galaxy credentials (in order)
        galaxy_server_list = []
        if project_update.project.organization:
            for i, cred in enumerate(project_update.project.organization.galaxy_credentials.all()):
                env[f'ANSIBLE_GALAXY_SERVER_SERVER{i}_URL'] = cred.get_input('url')
                auth_url = cred.get_input('auth_url', default=None)
                token = cred.get_input('token', default=None)
                if token:
                    env[f'ANSIBLE_GALAXY_SERVER_SERVER{i}_TOKEN'] = token
                if auth_url:
                    env[f'ANSIBLE_GALAXY_SERVER_SERVER{i}_AUTH_URL'] = auth_url
                galaxy_server_list.append(f'server{i}')

        if galaxy_server_list:
            env['ANSIBLE_GALAXY_SERVER_LIST'] = ','.join(galaxy_server_list)

        self._add_git_credential_env(project_update, env)

        return env

    @staticmethod
    def _add_git_credential_env(project_update, env):
        """
        Let git authenticate to the project's own server with the project's credential, for
        the roles and collections ansible-galaxy clones from there.

        ansible-core 2.19 and later run tasks without a controlling terminal, so git cannot
        ask for a username and password and get_password_prompts never sees the question.
        The credential is only offered to the scheme, host and port of the project URL.
        """
        if not project_update.credential:
            return
        url_parts = urlparse.urlsplit(project_update.scm_url)
        if url_parts.scheme not in ('http', 'https') or not url_parts.hostname:
            return
        # Prefer the username/password in the URL, as _build_scm_url_extra_vars does.
        username = urlparse.unquote(url_parts.username or '') or project_update.credential.get_input('username', default='')
        password = urlparse.unquote(url_parts.password or '') or project_update.credential.get_input('password', default='')
        if not username:
            return

        origin = f"{url_parts.scheme}://{url_parts.netloc.rpartition('@')[2]}"
        # Helpers configured by the user are asked first, and may hold another credential for this server. So the
        # username is only given in this helper's answer: as credential.<url>.username it would limit their lookup.
        # A username in the requirement's URL is kept, as it was with the prompts, and so is a password from an
        # earlier helper that gave no username.
        helper = (
            '!f() { [ "$1" = get ] || return 0; '
            f'user={shlex.quote(username)}; pass=1; '
            'while read -r line; do case "$line" in username=?*) user= ;; password=?*) pass= ;; esac; done; '
            '[ -z "$user" ] || printf "username=%s\\n" "$user"; '
            '[ -z "$pass" ] || printf "password=%s\\n" "$ASCENDER_SCM_PASSWORD"; }; f'
        )
        env['ASCENDER_SCM_PASSWORD'] = password
        # ASCENDER_TASK_ENV may already hold git configuration, so add to it
        count = str(env.get('GIT_CONFIG_COUNT', ''))
        index = int(count) if count.isdecimal() else 0
        env[f'GIT_CONFIG_KEY_{index}'] = f'credential.{origin}.helper'
        env[f'GIT_CONFIG_VALUE_{index}'] = helper
        env['GIT_CONFIG_COUNT'] = str(index + 1)

    def _build_scm_url_extra_vars(self, project_update):
        """
        Helper method to build SCM url and extra vars with parameters needed
        for authentication.
        """
        extra_vars = {}
        if project_update.credential:
            scm_username = project_update.credential.get_input('username', default='')
            scm_password = project_update.credential.get_input('password', default='')
        else:
            scm_username = ''
            scm_password = ''
        scm_type = project_update.scm_type
        scm_url = update_scm_url(scm_type, project_update.scm_url, check_special_cases=False)
        scm_url_parts = urlparse.urlsplit(scm_url)
        # Prefer the username/password in the URL, if provided.
        scm_username = scm_url_parts.username or scm_username
        scm_password = scm_url_parts.password or scm_password
        if scm_username:
            if scm_type == 'svn':
                extra_vars['scm_username'] = scm_username
                extra_vars['scm_password'] = scm_password
                scm_password = False
                if scm_url_parts.scheme != 'svn+ssh':
                    scm_username = False
            elif scm_url_parts.scheme.endswith('ssh'):
                scm_password = False
            elif scm_type == 'archive':
                extra_vars['scm_username'] = scm_username
                extra_vars['scm_password'] = scm_password
            scm_url = update_scm_url(scm_type, scm_url, scm_username, scm_password, scp_format=True)
        else:
            scm_url = update_scm_url(scm_type, scm_url, scp_format=True)

        # Pass the extra accept_hostkey parameter to the git module.
        if scm_type == 'git' and scm_url_parts.scheme.endswith('ssh'):
            extra_vars['scm_accept_hostkey'] = 'true'

        return scm_url, extra_vars

    def build_inventory(self, instance, private_data_dir):
        return 'localhost,'

    def build_args(self, project_update, private_data_dir, passwords):
        """
        Build command line argument list for running ansible-playbook,
        optionally using ssh-agent for public/private key authentication.
        """
        args = []
        if getattr(settings, 'PROJECT_UPDATE_VVV', False):
            args.append('-vvv')
        if project_update.job_tags:
            args.extend(['-t', project_update.job_tags])
        return args

    def build_extra_vars_file(self, project_update, private_data_dir):
        extra_vars = {}
        scm_url, extra_vars_new = self._build_scm_url_extra_vars(project_update)
        extra_vars.update(extra_vars_new)

        scm_branch = project_update.scm_branch
        if project_update.job_type == 'run' and (not project_update.branch_override):
            if project_update.project.scm_revision:
                scm_branch = project_update.project.scm_revision
            elif not scm_branch:
                raise RuntimeError('Could not determine a revision to run from project.')
        elif not scm_branch:
            scm_branch = 'HEAD'

        galaxy_creds_are_defined = project_update.project.organization and project_update.project.organization.galaxy_credentials.exists()
        galaxy_creds = []
        if galaxy_creds_are_defined:
            # the same inputs build_env hands to ansible-galaxy, in server order
            galaxy_creds = [
                {field: cred.get_input(field, default=None) for field in ('url', 'auth_url', 'token')}
                for cred in project_update.project.organization.galaxy_credentials.all()
            ]
        self.requirements_generation = self.current_requirements_generation(project_update.project, project_update)
        if not galaxy_creds_are_defined and (settings.ASCENDER_ROLES_ENABLED or settings.ASCENDER_COLLECTIONS_ENABLED):
            logger.warning(f'Galaxy role/collection syncing is enabled, but no credentials are configured for {project_update.project.organization}.')

        extra_vars.update(
            {
                'projects_root': settings.PROJECTS_ROOT.rstrip('/'),
                'local_path': os.path.basename(project_update.project.local_path),
                'project_path': project_update.get_project_path(check_if_exists=False),  # deprecated
                'awx_version': get_ascender_version(),
                'scm_url': scm_url,
                'scm_branch': scm_branch,
                'scm_clean': project_update.scm_clean,
                'scm_track_submodules': project_update.scm_track_submodules,
                'roles_enabled': galaxy_creds_are_defined and settings.ASCENDER_ROLES_ENABLED,
                'collections_enabled': galaxy_creds_are_defined and settings.ASCENDER_COLLECTIONS_ENABLED,
                'collections_from_ee': settings.ASCENDER_COLLECTIONS_FROM_EE,
                'galaxy_task_env': settings.GALAXY_TASK_ENV,
                'requirements_cache_enabled': project_update.project.reuse_requirements,
                # an update someone asked for installs afresh, picking up new releases of unpinned requirements
                'requirements_cache_refresh': project_update.launch_type in REQUIREMENTS_CACHE_REFRESH_LAUNCH_TYPES,
                # reused requirements are only valid for the Galaxy servers, credentials and environment they were
                # installed with, and only until the next refresh on any node
                'requirements_cache_salt': {
                    'galaxy_servers': [cred.get('url') for cred in galaxy_creds],
                    # fingerprints only: these hold tokens, and module arguments are recorded in job events
                    'galaxy_auth': _fingerprint(galaxy_creds),
                    'galaxy_task_env': _fingerprint(settings.GALAXY_TASK_ENV),
                    # content downloaded without certificate verification is not reused once it is required
                    'galaxy_ignore_certs': bool(settings.GALAXY_IGNORE_CERTS),
                    # build_env hands these to every task, ansible-galaxy included
                    'task_env': _fingerprint(
                        {
                            'ASCENDER_TASK_ENV': settings.ASCENDER_TASK_ENV,
                            'settings': {attr: getattr(settings, attr) for attr in dir(settings) if attr.startswith('ANSIBLE_GALAXY_')},
                        }
                    ),
                    'refresh_generation': self.requirements_generation,
                },
            }
        )
        # apply custom refspec from user for PR refs and the like
        if project_update.scm_refspec:
            extra_vars['scm_refspec'] = project_update.scm_refspec
        elif project_update.project.allow_override:
            # If branch is override-able, do extra fetch for all branches
            extra_vars['scm_refspec'] = '+refs/heads/*:refs/remotes/origin/*'

        if project_update.scm_type == 'archive':
            # for raw archive, prevent error moving files between volumes
            extra_vars['ansible_remote_tmp'] = os.path.join(project_update.get_project_path(check_if_exists=False), '.ansible_awx', 'tmp')

        if project_update.project.signature_validation_credential is not None:
            pubkey = project_update.project.signature_validation_credential.get_input('gpg_public_key')
            extra_vars['gpg_pubkey'] = pubkey

        self._write_extra_vars_file(private_data_dir, extra_vars)

    def build_playbook_path_relative_to_cwd(self, project_update, private_data_dir):
        return os.path.join('project_update.yml')

    def get_password_prompts(self, passwords={}):
        d = super(RunProjectUpdate, self).get_password_prompts(passwords)
        d[r'Username for.*:\s*?$'] = 'scm_username'
        d[r'Password for.*:\s*?$'] = 'scm_password'
        d[r'Password:\s*?$'] = 'scm_password'
        d[r'\S+?@\S+?\'s\s+?password:\s*?$'] = 'scm_password'
        d[r'Enter passphrase for .*:\s*?$'] = 'scm_key_unlock'
        d[r'Bad passphrase, try again for .*:\s*?$'] = ''
        # FIXME: Configure whether we should auto accept host keys?
        d[r'^Are you sure you want to continue connecting \(yes/no\)\?\s*?$'] = 'yes'
        return d

    def pre_run_hook(self, instance, private_data_dir):
        super(RunProjectUpdate, self).pre_run_hook(instance, private_data_dir)
        # re-create root project folder if a natural disaster has destroyed it
        project_path = instance.project.get_project_path(check_if_exists=False)

        if instance.launch_type != 'sync':
            lock_acquired = self.acquire_lock(instance.project, instance.id)
            if not lock_acquired:
                raise RuntimeError(f'Could not acquire lock for project {instance.project.id}, job was interrupted')

        if not os.path.exists(project_path):
            os.makedirs(project_path)  # used as container mount

        stage_path = os.path.join(instance.get_cache_path(), 'stage')
        if os.path.exists(stage_path):
            logger.warning('{0} unexpectedly existed before update'.format(stage_path))
            shutil.rmtree(stage_path)
        os.makedirs(stage_path)  # presence of empty cache indicates lack of roles or collections

    def build_project_dir(self, instance, private_data_dir):
        # the project update playbook is not in a git repo, but uses a vendoring directory
        # to be consistent with the ansible-runner model,
        # that is moved into the runner project folder here
        awx_playbooks = self.get_path_to('../../', 'playbooks')
        shutil.copytree(awx_playbooks, os.path.join(private_data_dir, 'project'))

    @staticmethod
    def read_requirements_hash(cache_path):
        """Return the requirements cache key recorded in a project cache directory, or None"""
        try:
            with open(os.path.join(cache_path, '.requirements_hash')) as f:
                req_hash = f.read().strip()
        except OSError:
            return None
        # the key becomes part of a path, so accept only what the playbook writes
        if REQUIREMENTS_HASH_RE.fullmatch(req_hash):
            return req_hash
        return None

    @staticmethod
    def current_requirements_generation(project, project_update=None):
        """Id of the latest successful update that refreshed the project's requirements, or 0

        Every node keys its requirements caches and revision caches by this, so a refresh on one
        node makes the others install afresh too instead of reusing what they installed before it.
        It is read from the project, which a refresh sets before releasing the project lock, so it
        never goes back when job history is deleted. The newest refresh in job history covers a
        concurrent save of the project writing back an older value.
        """
        if project_update is not None and project_update.launch_type in REQUIREMENTS_CACHE_REFRESH_LAUNCH_TYPES:
            return project_update.pk
        recorded = RunProjectUpdate.recorded_requirements_generation(project)
        latest = (
            ProjectUpdate.objects.filter(
                project=project, launch_type__in=REQUIREMENTS_CACHE_REFRESH_LAUNCH_TYPES, status='successful', job_tags__contains='install_'
            )
            .order_by('-id')
            .values_list('id', flat=True)
            .first()
            or 0
        )
        return max(recorded, latest)

    @staticmethod
    def recorded_requirements_generation(project):
        """The refresh generation stored on the project, 0 until a refresh has run since the upgrade"""
        return Project.objects.filter(pk=project.pk).values_list('requirements_generation', flat=True).first() or 0

    @staticmethod
    def read_requirements_generation(cache_path):
        """The generation a revision cache was installed under, None when it predates generations"""
        try:
            with open(os.path.join(cache_path, '.requirements_generation')) as f:
                content = f.read()
        except OSError:
            return None
        try:
            return int(content.strip())
        except ValueError:
            return 0  # unreadable, so older than any refresh

    @staticmethod
    def reqcache_path(base_path, req_hash):
        return os.path.join(base_path, f'reqcache_{req_hash}')

    @classmethod
    def project_cache_is_complete(cls, project):
        """Whether the project's cache directory exists and can provide its roles and collections

        A revision whose update reused a requirements cache holds no roles or collections of its own,
        so it is only usable while that requirements cache still exists.
        """
        base_path = project.get_cache_path()
        cache_path = os.path.join(base_path, project.cache_id)
        if not os.path.exists(cache_path):
            return False
        # installed before a refresh that ran since, possibly on another node
        generation = cls.read_requirements_generation(cache_path)
        if generation is None:
            # Written before generations existed. Usable, as on earlier releases, until the first refresh
            # after the upgrade records one on the project; job history alone does not count, since
            # nearly every project has refreshed at some point and every node would reinstall at once.
            if cls.recorded_requirements_generation(project):
                return False
        elif generation != cls.current_requirements_generation(project):
            return False
        req_hash = cls.read_requirements_hash(cache_path)
        if req_hash is None or os.path.exists(cls.reqcache_path(base_path, req_hash)):
            return True
        return any(os.path.exists(os.path.join(cache_path, subfolder)) for subfolder in REQUIREMENTS_SUBFOLDERS)

    @classmethod
    def clear_project_cache(cls, cache_dir, keep_value, max_reqcache=10):
        if not os.path.isdir(cache_dir):
            return
        # Requirements caches still referenced by a cache directory that is kept are never evicted
        protected = set()
        for kept in ('stage', keep_value):
            req_hash = cls.read_requirements_hash(os.path.join(cache_dir, kept))
            if req_hash:
                protected.add(f'reqcache_{req_hash}')

        reqcache_entries = []
        for entry in os.listdir(cache_dir):
            if entry.startswith('reqcache_'):
                reqcache_entries.append(entry)
            elif entry not in (keep_value, 'stage'):
                cls._remove_cache_entry(cache_dir, entry)

        excess = len(reqcache_entries) - max_reqcache
        if excess > 0:
            # least recently used first, a reuse touches the directory
            evictable = sorted((e for e in reqcache_entries if e not in protected), key=lambda e: os.path.getmtime(os.path.join(cache_dir, e)))
            for entry in evictable[:excess]:
                cls._remove_cache_entry(cache_dir, entry)
                logger.debug(f'Evicted requirements cache {os.path.join(cache_dir, entry)}')

    @staticmethod
    def _remove_cache_entry(cache_dir, entry):
        # invalidate, then delete, so a partial delete never looks like a usable cache
        old_path = os.path.join(cache_dir, entry)
        new_path = os.path.join(cache_dir, '.~~delete~~' + entry)
        try:
            os.rename(old_path, new_path)
            shutil.rmtree(new_path)
        except OSError:
            logger.warning(f"Could not remove cache directory {old_path}")

    @classmethod
    def sync_requirements_cache(cls, base_path, cache_path, refresh=False):
        """Publish the roles and collections of a successful update for reuse by later revisions

        Runs under the project lock after stage has been promoted to cache_path. Galaxy ran unless
        the playbook found an existing requirements cache, which is then only marked as used. A
        refresh replaces it with what Galaxy just installed. Failures are logged, never raised:
        the update itself succeeded and its own cache directory is complete.
        """
        req_hash = cls.read_requirements_hash(cache_path)
        if req_hash is None:
            return
        reqcache_path = cls.reqcache_path(base_path, req_hash)
        if os.path.exists(reqcache_path) and not refresh:
            try:
                os.utime(reqcache_path)
            except OSError:
                pass
            return

        tmp_path = None
        try:
            tmp_path = tempfile.mkdtemp(dir=base_path, prefix='.~~delete~~reqcache_tmp_')
            for subfolder in REQUIREMENTS_SUBFOLDERS:
                src = os.path.join(cache_path, subfolder)
                if not os.path.exists(src):
                    continue
                dst = os.path.join(tmp_path, subfolder)
                # Hard link rather than copy: both trees are on the same volume and neither is modified in place
                shutil.copytree(src, dst, symlinks=True, copy_function=_link_or_copy)
                # One archive per folder lets each job read a single file instead of thousands
                try:
                    with tarfile.open(dst + '.tar', 'w') as tar:
                        tar.add(dst, arcname=subfolder)
                except Exception:
                    logger.warning(f'Could not archive {subfolder} for requirements cache {reqcache_path}, jobs will copy the folder')
                    if os.path.exists(dst + '.tar'):
                        os.remove(dst + '.tar')
            if os.path.exists(reqcache_path):
                cls._remove_cache_entry(base_path, os.path.basename(reqcache_path))
            os.rename(tmp_path, reqcache_path)
            tmp_path = None
            logger.debug(f'Saved requirements cache {reqcache_path}')
        except Exception:
            logger.exception(f'Could not save requirements cache {reqcache_path}')
        finally:
            if tmp_path:
                shutil.rmtree(tmp_path, ignore_errors=True)

    @staticmethod
    def make_local_copy(project, job_private_data_dir):
        """Copy project content (roles and collections) to a job private_data_dir

        :param object project: Either a project or a project update
        :param str job_private_data_dir: The root of the target ansible-runner folder
        """
        project_path = project.get_project_path(check_if_exists=False)
        destination_folder = os.path.join(job_private_data_dir, 'project')
        shutil.copytree(project_path, destination_folder, ignore=shutil.ignore_patterns('.git'), symlinks=True)

        # copy over the roles and collection cache to job folder
        cache_path = os.path.join(project.get_cache_path(), project.cache_id)
        subfolders = []
        if settings.ASCENDER_COLLECTIONS_ENABLED:
            subfolders.append('requirements_collections')
        if settings.ASCENDER_ROLES_ENABLED:
            subfolders.append('requirements_roles')
        req_hash = RunProjectUpdate.read_requirements_hash(cache_path)
        for subfolder in subfolders:
            cache_subpath = os.path.join(cache_path, subfolder)
            dest_subpath = os.path.join(job_private_data_dir, subfolder)
            if not os.path.exists(cache_subpath) and req_hash:
                # This revision reused the requirements installed for an earlier one
                reqcache_subpath = os.path.join(RunProjectUpdate.reqcache_path(project.get_cache_path(), req_hash), subfolder)
                if os.path.exists(reqcache_subpath + '.tar'):
                    try:
                        with tarfile.open(reqcache_subpath + '.tar') as tar:
                            tar.extractall(path=job_private_data_dir, filter='data')
                        logger.debug('{0} {1} prepared {2} from requirements cache archive'.format(type(project).__name__, project.pk, dest_subpath))
                        continue
                    except Exception:
                        logger.warning(f'Could not extract {reqcache_subpath}.tar, copying the folder instead')
                        shutil.rmtree(dest_subpath, ignore_errors=True)
                cache_subpath = reqcache_subpath
            if os.path.exists(cache_subpath):
                shutil.copytree(cache_subpath, dest_subpath, symlinks=True)
                logger.debug('{0} {1} prepared {2} from cache'.format(type(project).__name__, project.pk, dest_subpath))

    def post_run_hook(self, instance, status):
        super(RunProjectUpdate, self).post_run_hook(instance, status)
        # To avoid hangs, very important to release lock even if errors happen here
        try:
            if self.runner_callback.playbook_new_revision:
                instance.scm_revision = self.runner_callback.playbook_new_revision
                instance.save(update_fields=['scm_revision'])

            # Roles and collection folders copy to durable cache
            base_path = instance.get_cache_path()
            stage_path = os.path.join(base_path, 'stage')
            if status == 'successful' and 'install_' in instance.job_tags:
                # Clear other caches before saving this one, and if branch is overridden
                # do not clear cache for main branch, but do clear it for other branches
                if instance.branch_override:
                    keep_value = instance.project.cache_id
                else:
                    # Keep the directory about to be written; the project's scm_revision (and
                    # therefore project.cache_id) is only updated further below.
                    keep_value = instance.cache_id
                # with reuse turned off, drop every requirements cache the kept revision does not rely on
                max_reqcache = 10 if instance.project.reuse_requirements else 0
                self.clear_project_cache(base_path, keep_value=keep_value, max_reqcache=max_reqcache)
                cache_path = os.path.join(base_path, instance.cache_id)
                if os.path.exists(stage_path):
                    if os.path.exists(cache_path):
                        logger.warning('Rewriting cache at {0}, performance may suffer'.format(cache_path))
                        shutil.rmtree(cache_path)
                    os.rename(stage_path, cache_path)
                    logger.debug('{0} wrote to cache at {1}'.format(instance.log_format, cache_path))
                    refresh = instance.launch_type in REQUIREMENTS_CACHE_REFRESH_LAUNCH_TYPES
                    if not refresh and instance.job_type == 'check' and os.path.exists(os.path.join(cache_path, '.requirements_mutable')):
                        # a git requirement on a branch can change while the revision other nodes cache by does not, so refresh
                        # them all; a job's own local sync ('run', not 'check') only follows, or nodes would keep invalidating each other
                        refresh = True
                        self.requirements_generation = instance.pk
                        logger.info(f'{instance.log_format} installed requirements that can change without the project, refreshing them on every node')
                    self.sync_requirements_cache(base_path, cache_path, refresh=refresh)
                    if refresh:
                        # Publish the refresh before the lock is released: the update is only saved as
                        # successful after this hook, and a job waiting on the lock must not key its
                        # requirements by the generation this refresh replaces
                        Project.objects.filter(pk=instance.project_id, requirements_generation__lt=instance.pk).update(requirements_generation=instance.pk)
                    # an older refresh finishing after a newer one writes its own generation, costing one extra reinstall
                    if self.requirements_generation is not None:
                        try:
                            with open(os.path.join(cache_path, '.requirements_generation'), 'w') as f:
                                f.write(str(self.requirements_generation))
                        except OSError:
                            logger.warning(f'Could not record the requirements generation in {cache_path}')
            elif os.path.exists(stage_path):
                shutil.rmtree(stage_path)  # cannot trust content update produced

            if self.job_private_data_dir:
                if status == 'successful':
                    # copy project folder before resetting to default branch
                    self.make_local_copy(instance, self.job_private_data_dir)
        finally:
            if instance.launch_type != 'sync' and self.lock_fd is not None:
                self.release_lock(instance.project)

        p = instance.project
        if instance.job_type == 'check' and status not in ('failed', 'canceled'):
            if self.runner_callback.playbook_new_revision:
                p.scm_revision = self.runner_callback.playbook_new_revision
            else:
                if status == 'successful':
                    logger.error("{} Could not find scm revision in check".format(instance.log_format))
            p.playbook_files = p.playbooks
            p.inventory_files = p.inventories
            p.save(update_fields=['scm_revision', 'playbook_files', 'inventory_files'])

    def build_execution_environment_params(self, instance, private_data_dir):
        if settings.IS_K8S:
            return {}

        params = super(RunProjectUpdate, self).build_execution_environment_params(instance, private_data_dir)
        project_path = instance.get_project_path(check_if_exists=False)
        cache_path = instance.get_cache_path()
        params.setdefault('container_volume_mounts', [])
        params['container_volume_mounts'].extend(
            [
                f"{project_path}:{project_path}:z",
                f"{cache_path}:{cache_path}:z",
            ]
        )
        return params


@task(queue=get_task_queuename)
class RunInventoryUpdate(SourceControlMixin, BaseTask):
    model = InventoryUpdate
    event_model = InventoryUpdateEvent
    callback_class = RunnerCallbackForInventoryUpdate

    def build_private_data(self, inventory_update, private_data_dir):
        """
        Return private data needed for inventory update.

        Returns a dict of the form
        {
            'credentials': {
                <ascender.main.models.Credential>: <credential_decrypted_ssh_key_data>,
                <ascender.main.models.Credential>: <credential_decrypted_ssh_key_data>,
                <ascender.main.models.Credential>: <credential_decrypted_ssh_key_data>
            }
        }

        If no private data is needed, return None.
        """
        if inventory_update.source in InventorySource.injectors:
            injector = InventorySource.injectors[inventory_update.source]()
            return injector.build_private_data(inventory_update, private_data_dir)

    def build_env(self, inventory_update, private_data_dir, private_data_files=None):
        """Build environment dictionary for ansible-inventory.

        Most environment variables related to credentials or configuration
        are accomplished by the inventory source injectors (in this method)
        or custom credential type injectors (in main run method).
        """
        env = super(RunInventoryUpdate, self).build_env(inventory_update, private_data_dir, private_data_files=private_data_files)

        if private_data_files is None:
            private_data_files = {}
        # Pass inventory source ID to inventory script.
        env['INVENTORY_SOURCE_ID'] = str(inventory_update.inventory_source_id)
        env['INVENTORY_UPDATE_ID'] = str(inventory_update.pk)
        env.update(STANDARD_INVENTORY_UPDATE_ENV)

        injector = None
        if inventory_update.source in InventorySource.injectors:
            injector = InventorySource.injectors[inventory_update.source]()

        if injector is not None:
            env = injector.build_env(inventory_update, env, private_data_dir, private_data_files)

        if inventory_update.source == 'scm':
            for env_k in inventory_update.source_vars_dict:
                if str(env_k) not in env and str(env_k) not in settings.INV_ENV_VARIABLE_BLOCKED:
                    env[str(env_k)] = str(inventory_update.source_vars_dict[env_k])
        elif inventory_update.source == 'file':
            raise NotImplementedError('Cannot update file sources through the task system.')

        if inventory_update.source == 'scm' and inventory_update.source_project_update:
            env_key = 'ANSIBLE_COLLECTIONS_PATH'
            config_setting = 'collections_paths'
            folder = 'requirements_collections'
            default = '~/.ansible/collections:/usr/share/ansible/collections'

            config_values = read_ansible_config(os.path.join(private_data_dir, 'project'), [config_setting])

            paths = default.split(':')
            if env_key in env:
                for path in env[env_key].split(':'):
                    if path not in paths:
                        paths = [env[env_key]] + paths
            elif config_setting in config_values:
                for path in config_values[config_setting].split(':'):
                    if path not in paths:
                        paths = [config_values[config_setting]] + paths
            paths = [os.path.join(CONTAINER_ROOT, folder)] + paths
            env[env_key] = os.pathsep.join(paths)
        if 'ANSIBLE_COLLECTIONS_PATH' in env:
            paths = env['ANSIBLE_COLLECTIONS_PATH'].split(':')
        else:
            paths = ['~/.ansible/collections', '/usr/share/ansible/collections']
        paths.append('/usr/share/automation-controller/collections')
        env['ANSIBLE_COLLECTIONS_PATH'] = os.pathsep.join(paths)
        if getattr(settings, 'ENABLE_ANSIBLE_29', False):
            env['ANSIBLE_COLLECTIONS_PATHS'] = os.pathsep.join(paths)
        return env

    def write_args_file(self, private_data_dir, args):
        return self.write_private_data_file(private_data_dir, 'args', ' '.join(args))

    def build_args(self, inventory_update, private_data_dir, passwords):
        """Build the command line argument list for running an inventory
        import.
        """
        # Get the inventory source and inventory.
        inventory_source = inventory_update.inventory_source
        inventory = inventory_source.inventory

        if inventory is None:
            raise RuntimeError('Inventory Source is not associated with an Inventory.')

        args = ['ansible-inventory', '--list', '--export']

        # special case for constructed inventories, we pass source inventories from database
        # these must come in order, and in order _before_ the constructed inventory itself
        if inventory_update.inventory.kind == 'constructed':
            inventory_update.log_lifecycle("start_job_fact_cache")
            input_inventories = list(inventory_update.inventory.input_inventories.all())
            for input_inventory in input_inventories:
                args.append('-i')
                script_params = dict(hostvars=True, ascendervars=True)
                source_inv_path = self.write_inventory_file(input_inventory, private_data_dir, f'hosts_{input_inventory.id}', script_params)
                args.append(to_container_path(source_inv_path, private_data_dir))
            # Include any facts from input inventories so they can be used in filters.
            # They share one cache directory, and host names from different inputs can
            # collide in the ansible-core 2.19+ cache format, so the names of all of them
            # are checked together while the hosts and their facts are streamed.
            host_names = set()
            for input_inventory in input_inventories:
                host_names.update(input_inventory.hosts.values_list('name', flat=True))
            start_fact_cache(
                (host for input_inventory in input_inventories for host in input_inventory.hosts.only(*HOST_FACTS_FIELDS).iterator()),
                artifacts_dir=os.path.join(private_data_dir, 'artifacts', str(inventory_update.id)),
                inventory_id=inventory_update.inventory_id,
                host_names=host_names,
            )

        # Add arguments for the source inventory file/script/thing
        rel_path = self.pseudo_build_inventory(inventory_update, private_data_dir)
        container_location = os.path.join(CONTAINER_ROOT, rel_path)
        source_location = os.path.join(private_data_dir, rel_path)

        args.append('-i')
        args.append(container_location)
        # Added this in order to allow older versions of ansible-inventory https://github.com/ansible/ansible/pull/79596
        # limit should be usable in ansible-inventory 2.15+
        if inventory_update.limit:
            args.append('--limit')
            args.append(inventory_update.limit)

        args.append('--output')
        args.append(os.path.join(CONTAINER_ROOT, 'artifacts', str(inventory_update.id), 'output.json'))

        if os.path.isdir(source_location):
            playbook_dir = container_location
        else:
            playbook_dir = os.path.dirname(container_location)
        args.extend(['--playbook-dir', playbook_dir])

        if inventory_update.verbosity:
            args.append('-' + 'v' * min(5, inventory_update.verbosity * 2 + 1))

        return args

    def should_use_fact_cache(self):
        return bool(self.instance.source == 'constructed')

    def build_inventory(self, inventory_update, private_data_dir):
        return None  # what runner expects in order to not deal with inventory

    def pseudo_build_inventory(self, inventory_update, private_data_dir):
        """Inventory imports are ran through a management command
        we pass the inventory in args to that command, so this is not considered
        to be "Ansible" inventory (by runner) even though it is
        Eventually, we would like to cut out the management command,
        and thus use this as the real inventory
        """
        src = inventory_update.source

        injector = None
        if inventory_update.source in InventorySource.injectors:
            injector = InventorySource.injectors[src]()

        if injector is not None:
            content = injector.inventory_contents(inventory_update, private_data_dir)
            # the file must bear the exact name the selected plugin's verify_file() demands
            inventory_filename = injector.get_filename(inventory_update)
            self.write_private_data_file(private_data_dir, inventory_filename, content, sub_dir='inventory', file_permissions=0o700)
            rel_path = os.path.join('inventory', inventory_filename)
        elif src == 'scm':
            rel_path = os.path.join('project', inventory_update.source_path)

        return rel_path

    def build_playbook_path_relative_to_cwd(self, inventory_update, private_data_dir):
        return None

    def build_credentials_list(self, inventory_update):
        # All credentials not used by inventory source injector
        return inventory_update.get_extra_credentials()

    def build_project_dir(self, inventory_update, private_data_dir):
        source_project = None
        if inventory_update.inventory_source:
            source_project = inventory_update.inventory_source.source_project

        if inventory_update.source == 'scm':
            if not source_project:
                raise RuntimeError('Could not find project to run SCM inventory update from.')
            self.sync_and_copy(source_project, private_data_dir, scm_branch=inventory_update.inventory_source.scm_branch)
        else:
            # If source is not SCM make an empty project directory, content is built inside inventory folder
            super(RunInventoryUpdate, self).build_project_dir(inventory_update, private_data_dir)

    def post_run_hook(self, inventory_update, status):
        super(RunInventoryUpdate, self).post_run_hook(inventory_update, status)
        if status != 'successful':
            return  # nothing to save, step out of the way to allow error reporting

        inventory_update.refresh_from_db()
        private_data_dir = self.artifacts_private_data_dir(inventory_update)
        if not private_data_dir:
            logger.warning('AWX_PRIVATE_DATA_DIR not found in job_env, skipping inventory save')
            return
        expected_output = os.path.join(private_data_dir, 'artifacts', str(inventory_update.id), 'output.json')
        with open(expected_output) as f:
            data = json.load(f)

        # build inventory save options
        options = dict(
            overwrite=inventory_update.overwrite,
            overwrite_vars=inventory_update.overwrite_vars,
        )
        src = inventory_update.source

        if inventory_update.enabled_var:
            options['enabled_var'] = inventory_update.enabled_var
            options['enabled_value'] = inventory_update.enabled_value
        else:
            if getattr(settings, '%s_ENABLED_VAR' % src.upper(), False):
                options['enabled_var'] = getattr(settings, '%s_ENABLED_VAR' % src.upper())
            if getattr(settings, '%s_ENABLED_VALUE' % src.upper(), False):
                options['enabled_value'] = getattr(settings, '%s_ENABLED_VALUE' % src.upper())

        if inventory_update.host_filter:
            options['host_filter'] = inventory_update.host_filter

        if getattr(settings, '%s_EXCLUDE_EMPTY_GROUPS' % src.upper()):
            options['exclude_empty_groups'] = True
        if getattr(settings, '%s_INSTANCE_ID_VAR' % src.upper(), False):
            options['instance_id_var'] = getattr(settings, '%s_INSTANCE_ID_VAR' % src.upper())

        # Verbosity is applied to saving process, as well as ansible-inventory CLI option
        if inventory_update.verbosity:
            options['verbosity'] = inventory_update.verbosity

        handler = SpecialInventoryHandler(
            self.runner_callback.event_handler,
            signal_callback,
            verbosity=inventory_update.verbosity,
            job_timeout=self.get_instance_timeout(self.instance),
            start_time=inventory_update.started,
            counter=self.runner_callback.event_ct,
            initial_line=self.runner_callback.end_line,
        )
        inv_logger = logging.getLogger('ascender.main.commands.inventory_import')
        formatter = inv_logger.handlers[0].formatter
        formatter.job_start = inventory_update.started
        handler.formatter = formatter
        inv_logger.handlers[0] = handler

        from ascender.main.management.commands.inventory_import import Command as InventoryImportCommand

        cmd = InventoryImportCommand()
        try:
            # save the inventory data to database.
            # canceling exceptions will be handled in the global post_run_hook
            cmd.perform_update(options, data, inventory_update)
        except PermissionDenied as exc:
            logger.exception('Permission denied saving {} content'.format(inventory_update.log_format))
            raise PostRunError(str(exc), status='error')
        except PostRunError:
            logger.exception('Error saving {} content, rolling back changes'.format(inventory_update.log_format))
            raise
        except Exception:
            logger.exception('Exception saving {} content, rolling back changes.'.format(inventory_update.log_format))
            raise PostRunError('Error occured while saving inventory data, see traceback or server logs', status='error', tb=traceback.format_exc())


@task(queue=get_task_queuename)
class RunAdHocCommand(BaseTask):
    """
    Run an ad hoc command using ansible.
    """

    model = AdHocCommand
    event_model = AdHocCommandEvent
    callback_class = RunnerCallbackForAdHocCommand

    def build_private_data(self, ad_hoc_command, private_data_dir):
        """
        Return SSH private key data needed for this ad hoc command (only if
        stored in DB as ssh_key_data).

        Returns a dict of the form
        {
            'credentials': {
                <ascender.main.models.Credential>: <credential_decrypted_ssh_key_data>,
                <ascender.main.models.Credential>: <credential_decrypted_ssh_key_data>,
                ...
            },
            'certificates': {
                <ascender.main.models.Credential>: <signed SSH certificate data>,
                <ascender.main.models.Credential>: <signed SSH certificate data>,
                ...
            }
        }
        """
        # If we were sent SSH credentials, decrypt them and send them
        # back (they will be written to a temporary file).
        creds = ad_hoc_command.credential
        private_data = {'credentials': {}}
        if creds and creds.has_input('ssh_key_data'):
            private_data['credentials'][creds] = creds.get_input('ssh_key_data', default='')
        if creds and creds.has_input('ssh_public_key_data'):
            private_data.setdefault('certificates', {})[creds] = creds.get_input('ssh_public_key_data', default='')
        return private_data

    def build_passwords(self, ad_hoc_command, runtime_passwords):
        """
        Build a dictionary of passwords for SSH private key, SSH user and
        sudo/su.
        """
        passwords = super(RunAdHocCommand, self).build_passwords(ad_hoc_command, runtime_passwords)
        cred = ad_hoc_command.credential
        if cred:
            for field in ('ssh_key_unlock', 'ssh_password', 'become_password'):
                value = runtime_passwords.get(field, cred.get_input('password' if field == 'ssh_password' else field, default=''))
                if value not in ('', 'ASK'):
                    passwords[field] = value
        return passwords

    def build_env(self, ad_hoc_command, private_data_dir, private_data_files=None):
        """
        Build environment dictionary for ansible.
        """
        env = super(RunAdHocCommand, self).build_env(ad_hoc_command, private_data_dir, private_data_files=private_data_files)
        # Set environment variables needed for inventory and ad hoc event
        # callbacks to work.
        env['AD_HOC_COMMAND_ID'] = str(ad_hoc_command.pk)
        env['INVENTORY_ID'] = str(ad_hoc_command.inventory.pk)
        env['INVENTORY_HOSTVARS'] = str(True)
        env['ANSIBLE_LOAD_CALLBACK_PLUGINS'] = '1'
        env['ANSIBLE_SFTP_BATCH_MODE'] = 'False'

        return env

    def build_args(self, ad_hoc_command, private_data_dir, passwords):
        """
        Build command line argument list for running ansible, optionally using
        ssh-agent for public/private key authentication.
        """
        creds = ad_hoc_command.credential
        ssh_username, become_username, become_method = '', '', ''
        if creds:
            ssh_username = creds.get_input('username', default='')
            become_method = creds.get_input('become_method', default='')
            become_username = creds.get_input('become_username', default='')
        else:
            become_method = None
            become_username = ""
        # Always specify the normal SSH user as root by default.  Since this
        # task is normally running in the background under a service account,
        # it doesn't make sense to rely on ansible's default of using the
        # current user.
        ssh_username = ssh_username or 'root'
        args = []
        if ad_hoc_command.job_type == 'check':
            args.append('--check')
        args.extend(['-u', sanitize_jinja(ssh_username)])
        if 'ssh_password' in passwords:
            args.append('--ask-pass')
        # We only specify sudo/su user and password if explicitly given by the
        # credential.  Credential should never specify both sudo and su.
        if ad_hoc_command.become_enabled:
            args.append('--become')
        if become_method:
            args.extend(['--become-method', sanitize_jinja(become_method)])
        if become_username:
            args.extend(['--become-user', sanitize_jinja(become_username)])
        if 'become_password' in passwords:
            args.append('--ask-become-pass')

        if ad_hoc_command.forks:  # FIXME: Max limit?
            args.append('--forks=%d' % ad_hoc_command.forks)
        if ad_hoc_command.diff_mode:
            args.append('--diff')
        if ad_hoc_command.verbosity:
            args.append('-%s' % ('v' * min(5, ad_hoc_command.verbosity)))

        if ad_hoc_command.limit:
            args.append(ad_hoc_command.limit)
        else:
            args.append('all')

        return args

    def build_extra_vars_file(self, ad_hoc_command, private_data_dir):
        extra_vars = dict()
        if ad_hoc_command.extra_vars_dict:
            redacted_extra_vars, removed_vars = extract_ansible_vars(ad_hoc_command.extra_vars_dict)
            if removed_vars:
                raise ValueError(_("{} are prohibited from use in ad hoc commands.").format(", ".join(removed_vars)))
            extra_vars.update(ad_hoc_command.extra_vars_dict)
        extra_vars.update(ad_hoc_command.awx_meta_vars())
        self._write_extra_vars_file(private_data_dir, extra_vars)

    def build_module_name(self, ad_hoc_command):
        return ad_hoc_command.module_name

    def build_module_args(self, ad_hoc_command):
        module_args = ad_hoc_command.module_args
        if settings.ALLOW_JINJA_IN_EXTRA_VARS != 'always':
            module_args = sanitize_jinja(module_args)
        return module_args

    def build_playbook_path_relative_to_cwd(self, job, private_data_dir):
        return None

    def get_password_prompts(self, passwords={}):
        d = super(RunAdHocCommand, self).get_password_prompts()
        d[r'Enter passphrase for .*:\s*?$'] = 'ssh_key_unlock'
        d[r'Bad passphrase, try again for .*:\s*?$'] = ''
        for method in PRIVILEGE_ESCALATION_METHODS:
            d[r'%s password.*:\s*?$' % (method[0])] = 'become_password'
            d[r'%s password.*:\s*?$' % (method[0].upper())] = 'become_password'
        d[r'BECOME password.*:\s*?$'] = 'become_password'
        d[r'SSH password:\s*?$'] = 'ssh_password'
        d[r'Password:\s*?$'] = 'ssh_password'
        return d


@task(queue=get_task_queuename)
class RunSystemJob(BaseTask):
    model = SystemJob
    event_model = SystemJobEvent
    callback_class = RunnerCallbackForSystemJob

    def build_execution_environment_params(self, system_job, private_data_dir):
        return {}

    def build_args(self, system_job, private_data_dir, passwords):
        args = ['awx-manage', system_job.job_type]
        try:
            # System Job extra_vars can be blank, must be JSON if not blank
            if system_job.extra_vars == '':
                json_vars = {}
            else:
                json_vars = json.loads(system_job.extra_vars)
            if system_job.job_type in ('cleanup_jobs', 'cleanup_activitystream'):
                if 'days' in json_vars:
                    args.extend(['--days', str(json_vars.get('days', 60))])
                if 'batch_size' in json_vars:
                    args.extend(['--batch-size', str(json_vars['batch_size'])])
                if 'dry_run' in json_vars and json_vars['dry_run']:
                    args.extend(['--dry-run'])
            if system_job.job_type == 'cleanup_jobs':
                args.extend(
                    ['--jobs', '--project-updates', '--inventory-updates', '--management-jobs', '--ad-hoc-commands', '--workflow-jobs', '--notifications']
                )
        except Exception:
            logger.exception("{} Failed to parse system job".format(system_job.log_format))
        return args

    def write_args_file(self, private_data_dir, args):
        return self.write_private_data_file(private_data_dir, 'args', ' '.join(args))

    def build_env(self, instance, private_data_dir, private_data_files=None):
        base_env = super(RunSystemJob, self).build_env(instance, private_data_dir, private_data_files=private_data_files)
        # TODO: this is able to run by turning off isolation
        # the goal is to run it a container instead
        env = dict(os.environ.items())
        env.update(base_env)
        return env

    def build_playbook_path_relative_to_cwd(self, job, private_data_dir):
        return None

    def build_inventory(self, instance, private_data_dir):
        return None
