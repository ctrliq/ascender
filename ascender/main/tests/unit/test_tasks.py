# -*- coding: utf-8 -*-
import json
import os
import shutil
import subprocess
import tarfile
import tempfile
from pathlib import Path

import fcntl
from unittest import mock
import pytest
import yaml
import jinja2

from django.conf import settings

from ascender.main.models import (
    AdHocCommand,
    Credential,
    CredentialType,
    ExecutionEnvironment,
    Inventory,
    InventorySource,
    InventoryUpdate,
    Job,
    JobTemplate,
    Notification,
    Organization,
    Project,
    ProjectUpdate,
    UnifiedJob,
    User,
    build_safe_env,
)
from ascender.main.models.credential import HIDDEN_PASSWORD, ManagedCredentialType

from ascender.main.tasks import jobs, system, receptor
from ascender.main.utils import encrypt_field, encrypt_value, workload_identity
from ascender.main.utils.safe_yaml import SafeLoader
from ascender.main.tests.unit.utils.test_safe_yaml import ReResolvingLoader
from ascender.main.utils.execution_environments import CONTAINER_ROOT

from ascender.main.constants import JOB_VARIABLE_PREFIXES

from receptorctl.socket_interface import ReceptorControl


def to_host_path(path, private_data_dir):
    """Given a path inside of the EE container, this gives the absolute path
    on the host machine within the private_data_dir
    """
    if not os.path.isabs(private_data_dir):
        raise RuntimeError('The private_data_dir path must be absolute')
    if CONTAINER_ROOT != path and Path(CONTAINER_ROOT) not in Path(path).resolve().parents:
        raise RuntimeError(f'Cannot convert path {path} unless it is a subdir of {CONTAINER_ROOT}')
    return path.replace(CONTAINER_ROOT, private_data_dir, 1)


class TestJobExecution(object):
    EXAMPLE_PRIVATE_KEY = '-----BEGIN PRIVATE KEY-----\nxyz==\n-----END PRIVATE KEY-----'


@pytest.fixture
def private_data_dir():
    private_data = tempfile.mkdtemp(prefix='awx_')
    for subfolder in ('inventory', 'env'):
        runner_subfolder = os.path.join(private_data, subfolder)
        if not os.path.exists(runner_subfolder):
            os.mkdir(runner_subfolder)
    yield private_data
    shutil.rmtree(private_data, True)


@pytest.fixture
def patch_Job():
    with mock.patch.object(Job, 'cloud_credentials') as mock_cred:
        mock_cred.__get__ = lambda *args, **kwargs: []
        with mock.patch.object(Job, 'network_credentials') as mock_net:
            mock_net.__get__ = lambda *args, **kwargs: []
            yield


@pytest.fixture
def mock_create_partition():
    with mock.patch('ascender.main.tasks.jobs.create_partition') as cp_mock:
        yield cp_mock


@pytest.fixture
def patch_Organization():
    _credentials = []
    credentials_mock = mock.Mock(
        **{
            'all': lambda: _credentials,
            'add': _credentials.append,
            'exists': lambda: len(_credentials) > 0,
            'spec_set': ['all', 'add', 'exists'],
        }
    )
    with mock.patch.object(Organization, 'galaxy_credentials', credentials_mock):
        yield


@pytest.fixture
def job():
    return Job(pk=1, id=1, project=Project(local_path='/projects/_23_foo'), inventory=Inventory(), job_template=JobTemplate(id=1, name='foo'))


@pytest.fixture
def adhoc_job():
    return AdHocCommand(pk=1, id=1, inventory=Inventory())


@pytest.fixture
def update_model_wrapper(job):
    def fn(pk, **kwargs):
        for k, v in kwargs.items():
            setattr(job, k, v)
        return job

    return fn


@pytest.fixture
def adhoc_update_model_wrapper(adhoc_job):
    def fn(pk, **kwargs):
        for k, v in kwargs.items():
            setattr(adhoc_job, k, v)
        return adhoc_job

    return fn


def test_send_notifications_not_list():
    with pytest.raises(TypeError):
        system.send_notifications(None)


def test_send_notifications_job_id(mocker):
    mocker.patch('ascender.main.models.UnifiedJob.objects.get')
    system.send_notifications([], job_id=1)
    assert UnifiedJob.objects.get.called
    UnifiedJob.objects.get.assert_called_with(id=1)


@mock.patch('ascender.main.models.UnifiedJob.objects.get')
@mock.patch('ascender.main.models.Notification.objects.filter')
def test_send_notifications_list(mock_notifications_filter, mock_job_get, mocker):
    mock_job = mocker.MagicMock(spec=UnifiedJob)
    mock_job_get.return_value = mock_job
    mock_notifications = [mocker.MagicMock(spec=Notification, subject="test", body={'hello': 'world'})]
    mock_notifications_filter.return_value = mock_notifications

    system.send_notifications([1, 2], job_id=1)
    assert Notification.objects.filter.call_count == 1
    assert mock_notifications[0].status == "successful"
    assert mock_notifications[0].save.called

    assert mock_job.notifications.add.called
    mock_job.notifications.add.assert_called_with(*mock_notifications)


@pytest.mark.parametrize(
    "key,value",
    [
        ('REST_API_TOKEN', 'SECRET'),
        ('SECRET_KEY', 'SECRET'),
        ('VMWARE_PASSWORD', 'SECRET'),
        ('API_SECRET', 'SECRET'),
        ('ANSIBLE_GALAXY_SERVER_PRIMARY_GALAXY_TOKEN', 'SECRET'),
    ],
)
def test_safe_env_filtering(key, value):
    assert build_safe_env({key: value})[key] == HIDDEN_PASSWORD


def test_safe_env_returns_new_copy():
    env = {'foo': 'bar'}
    assert build_safe_env(env) is not env


@pytest.mark.parametrize("source,expected", [(None, True), (False, False), (True, True)])
def test_openstack_client_config_generation(mocker, source, expected, private_data_dir, mock_me):
    update = jobs.RunInventoryUpdate()
    credential_type = CredentialType.defaults['openstack']()
    inputs = {
        'host': 'https://keystone.openstack.example.org',
        'username': 'demo',
        'password': 'secrete',
        'project': 'demo-project',
        'domain': 'my-demo-domain',
    }
    if source is not None:
        inputs['verify_ssl'] = source
    credential = Credential(pk=1, credential_type=credential_type, inputs=inputs)

    inventory_update = mocker.Mock(
        **{
            'source': 'openstack',
            'source_vars_dict': {},
            'get_cloud_credential': mocker.Mock(return_value=credential),
            'get_extra_credentials': lambda x: [],
        }
    )
    cloud_config = update.build_private_data(inventory_update, private_data_dir)
    cloud_credential = yaml.safe_load(cloud_config.get('credentials')[credential])
    assert cloud_credential['clouds'] == {
        'devstack': {
            'auth': {
                'auth_url': 'https://keystone.openstack.example.org',
                'password': 'secrete',
                'project_name': 'demo-project',
                'username': 'demo',
                'domain_name': 'my-demo-domain',
            },
            'verify': expected,
            'private': True,
        }
    }


@pytest.mark.parametrize("source,expected", [(None, True), (False, False), (True, True)])
def test_openstack_client_config_generation_with_project_domain_name(mocker, source, expected, private_data_dir, mock_me):
    update = jobs.RunInventoryUpdate()
    credential_type = CredentialType.defaults['openstack']()
    inputs = {
        'host': 'https://keystone.openstack.example.org',
        'username': 'demo',
        'password': 'secrete',
        'project': 'demo-project',
        'domain': 'my-demo-domain',
        'project_domain_name': 'project-domain',
    }
    if source is not None:
        inputs['verify_ssl'] = source
    credential = Credential(pk=1, credential_type=credential_type, inputs=inputs)

    inventory_update = mocker.Mock(
        **{
            'source': 'openstack',
            'source_vars_dict': {},
            'get_cloud_credential': mocker.Mock(return_value=credential),
            'get_extra_credentials': lambda x: [],
        }
    )
    cloud_config = update.build_private_data(inventory_update, private_data_dir)
    cloud_credential = yaml.safe_load(cloud_config.get('credentials')[credential])
    assert cloud_credential['clouds'] == {
        'devstack': {
            'auth': {
                'auth_url': 'https://keystone.openstack.example.org',
                'password': 'secrete',
                'project_name': 'demo-project',
                'username': 'demo',
                'domain_name': 'my-demo-domain',
                'project_domain_name': 'project-domain',
            },
            'verify': expected,
            'private': True,
        }
    }


@pytest.mark.parametrize("source,expected", [(None, True), (False, False), (True, True)])
def test_openstack_client_config_generation_with_region(mocker, source, expected, private_data_dir, mock_me):
    update = jobs.RunInventoryUpdate()
    credential_type = CredentialType.defaults['openstack']()
    inputs = {
        'host': 'https://keystone.openstack.example.org',
        'username': 'demo',
        'password': 'secrete',
        'project': 'demo-project',
        'domain': 'my-demo-domain',
        'project_domain_name': 'project-domain',
        'region': 'region-name',
    }
    if source is not None:
        inputs['verify_ssl'] = source
    credential = Credential(pk=1, credential_type=credential_type, inputs=inputs)

    inventory_update = mocker.Mock(
        **{
            'source': 'openstack',
            'source_vars_dict': {},
            'get_cloud_credential': mocker.Mock(return_value=credential),
            'get_extra_credentials': lambda x: [],
        }
    )
    cloud_config = update.build_private_data(inventory_update, private_data_dir)
    cloud_credential = yaml.safe_load(cloud_config.get('credentials')[credential])
    assert cloud_credential['clouds'] == {
        'devstack': {
            'auth': {
                'auth_url': 'https://keystone.openstack.example.org',
                'password': 'secrete',
                'project_name': 'demo-project',
                'username': 'demo',
                'domain_name': 'my-demo-domain',
                'project_domain_name': 'project-domain',
            },
            'verify': expected,
            'private': True,
            'region_name': 'region-name',
        }
    }


@pytest.mark.parametrize("source,expected", [(None, True), (False, False), (True, True)])
def test_openstack_client_config_generation_with_application_credential(mocker, source, expected, private_data_dir, mock_me):
    update = jobs.RunInventoryUpdate()
    credential_type = CredentialType.defaults['openstack']()
    inputs = {
        'host': 'https://keystone.openstack.example.org',
        'application_credential_id': 'app-cred-id',
        'application_credential_secret': 'app-cred-secret',
        # scoping fields must be ignored when an application credential is used
        'username': 'demo',
        'password': 'secrete',
        'project': 'demo-project',
        'domain': 'my-demo-domain',
        'project_domain_name': 'project-domain',
    }
    if source is not None:
        inputs['verify_ssl'] = source
    credential = Credential(pk=1, credential_type=credential_type, inputs=inputs)

    inventory_update = mocker.Mock(
        **{
            'source': 'openstack',
            'source_vars_dict': {},
            'get_cloud_credential': mocker.Mock(return_value=credential),
            'get_extra_credentials': lambda x: [],
        }
    )
    cloud_config = update.build_private_data(inventory_update, private_data_dir)
    cloud_credential = yaml.safe_load(cloud_config.get('credentials')[credential])
    assert cloud_credential['clouds'] == {
        'devstack': {
            'auth': {
                'auth_url': 'https://keystone.openstack.example.org',
                'application_credential_id': 'app-cred-id',
                'application_credential_secret': 'app-cred-secret',
            },
            'auth_type': 'v3applicationcredential',
            'verify': expected,
            'private': True,
        }
    }


@pytest.mark.parametrize("source,expected", [(False, False), (True, True)])
def test_openstack_client_config_generation_with_private_source_vars(mocker, source, expected, private_data_dir, mock_me):
    update = jobs.RunInventoryUpdate()
    credential_type = CredentialType.defaults['openstack']()
    inputs = {
        'host': 'https://keystone.openstack.example.org',
        'username': 'demo',
        'password': 'secrete',
        'project': 'demo-project',
        'domain': None,
        'verify_ssl': True,
    }
    credential = Credential(pk=1, credential_type=credential_type, inputs=inputs)

    inventory_update = mocker.Mock(
        **{
            'source': 'openstack',
            'source_vars_dict': {'private': source},
            'get_cloud_credential': mocker.Mock(return_value=credential),
            'get_extra_credentials': lambda x: [],
        }
    )
    cloud_config = update.build_private_data(inventory_update, private_data_dir)
    cloud_credential = yaml.load(cloud_config.get('credentials')[credential], Loader=SafeLoader)
    assert cloud_credential['clouds'] == {
        'devstack': {
            'auth': {'auth_url': 'https://keystone.openstack.example.org', 'password': 'secrete', 'project_name': 'demo-project', 'username': 'demo'},
            'verify': True,
            'private': expected,
        }
    }


def pytest_generate_tests(metafunc):
    # pytest.mark.parametrize doesn't work on unittest.TestCase methods
    # see: https://docs.pytest.org/en/latest/example/parametrize.html#parametrizing-test-methods-through-per-class-configuration
    if metafunc.cls and hasattr(metafunc.cls, 'parametrize'):
        funcarglist = metafunc.cls.parametrize.get(metafunc.function.__name__)
        if funcarglist:
            argnames = sorted(funcarglist[0])
            metafunc.parametrize(argnames, [[funcargs[name] for name in argnames] for funcargs in funcarglist])


def parse_extra_vars(args, private_data_dir):
    extra_vars = {}
    for chunk in args:
        if chunk.startswith(f'@{CONTAINER_ROOT}'):
            local_path = chunk[len('@') :].replace(CONTAINER_ROOT, private_data_dir)  # container path to host path
            with open(local_path, 'r') as f:
                extra_vars.update(yaml.load(f, Loader=SafeLoader))
    return extra_vars


class TestExtraVarSanitation(TestJobExecution):
    # By default, extra vars are marked as `!unsafe` in the generated yaml
    # _unless_ they've been specified on the JobTemplate's extra_vars (which
    # are deemed trustable, because they can only be added by users w/ enough
    # privilege to add/modify a Job Template)

    UNSAFE = "{{ lookup('pipe', 'ls -la') }}"

    def test_vars_unsafe_by_default(self, job, private_data_dir, mock_me):
        job.created_by = User(pk=123, username='angry-spud')
        job.inventory = Inventory(pk=123, name='example-inv')
        # an empty revision would be written untagged (see safe_dump), so use a real one
        job.project.scm_revision = 'abc123'

        task = jobs.RunJob()
        task.build_extra_vars_file(job, private_data_dir)

        fd = open(os.path.join(private_data_dir, 'env', 'extravars'))
        extra_vars = yaml.load(fd, Loader=SafeLoader)

        # ensure that strings are marked as unsafe
        for name in JOB_VARIABLE_PREFIXES:
            for variable_name in ['_job_template_name', '_user_name', '_job_launch_type', '_project_revision', '_inventory_name']:
                assert hasattr(extra_vars['{}{}'.format(name, variable_name)], '__UNSAFE__')

        # ensure that non-strings are marked as safe
        for name in JOB_VARIABLE_PREFIXES:
            for variable_name in ['_job_template_id', '_job_id', '_user_id', '_inventory_id']:
                assert not hasattr(extra_vars['{}{}'.format(name, variable_name)], '__UNSAFE__')

    def test_launchtime_vars_unsafe(self, job, private_data_dir, mock_me):
        job.extra_vars = json.dumps({'msg': self.UNSAFE})
        task = jobs.RunJob()

        task.build_extra_vars_file(job, private_data_dir)

        fd = open(os.path.join(private_data_dir, 'env', 'extravars'))
        extra_vars = yaml.load(fd, Loader=SafeLoader)
        assert extra_vars['msg'] == self.UNSAFE
        assert hasattr(extra_vars['msg'], '__UNSAFE__')

    def test_nested_launchtime_vars_unsafe(self, job, private_data_dir, mock_me):
        job.extra_vars = json.dumps({'msg': {'a': [self.UNSAFE]}})
        task = jobs.RunJob()

        task.build_extra_vars_file(job, private_data_dir)

        fd = open(os.path.join(private_data_dir, 'env', 'extravars'))
        extra_vars = yaml.load(fd, Loader=SafeLoader)
        assert extra_vars['msg'] == {'a': [self.UNSAFE]}
        assert hasattr(extra_vars['msg']['a'][0], '__UNSAFE__')

    def test_allowed_jt_extra_vars(self, job, private_data_dir, mock_me):
        job.job_template.extra_vars = job.extra_vars = json.dumps({'msg': self.UNSAFE})
        task = jobs.RunJob()

        task.build_extra_vars_file(job, private_data_dir)

        fd = open(os.path.join(private_data_dir, 'env', 'extravars'))
        extra_vars = yaml.load(fd, Loader=SafeLoader)
        assert extra_vars['msg'] == self.UNSAFE
        assert not hasattr(extra_vars['msg'], '__UNSAFE__')

    def test_nested_allowed_vars(self, job, private_data_dir, mock_me):
        job.extra_vars = json.dumps({'msg': {'a': {'b': [self.UNSAFE]}}})
        job.job_template.extra_vars = job.extra_vars
        task = jobs.RunJob()

        task.build_extra_vars_file(job, private_data_dir)

        fd = open(os.path.join(private_data_dir, 'env', 'extravars'))
        extra_vars = yaml.load(fd, Loader=SafeLoader)
        assert extra_vars['msg'] == {'a': {'b': [self.UNSAFE]}}
        assert not hasattr(extra_vars['msg']['a']['b'][0], '__UNSAFE__')

    def test_sensitive_values_dont_leak(self, job, private_data_dir, mock_me):
        # JT defines `msg=SENSITIVE`, the job *should not* be able to do
        # `other_var=SENSITIVE`
        job.job_template.extra_vars = json.dumps({'msg': self.UNSAFE})
        job.extra_vars = json.dumps({'msg': 'other-value', 'other_var': self.UNSAFE})
        task = jobs.RunJob()

        task.build_extra_vars_file(job, private_data_dir)

        fd = open(os.path.join(private_data_dir, 'env', 'extravars'))
        extra_vars = yaml.load(fd, Loader=SafeLoader)
        assert extra_vars['msg'] == 'other-value'
        assert hasattr(extra_vars['msg'], '__UNSAFE__')

        assert extra_vars['other_var'] == self.UNSAFE
        assert hasattr(extra_vars['other_var'], '__UNSAFE__')

    def test_overwritten_jt_extra_vars(self, job, private_data_dir, mock_me):
        job.job_template.extra_vars = json.dumps({'msg': 'SAFE'})
        job.extra_vars = json.dumps({'msg': self.UNSAFE})
        task = jobs.RunJob()

        task.build_extra_vars_file(job, private_data_dir)

        fd = open(os.path.join(private_data_dir, 'env', 'extravars'))
        extra_vars = yaml.load(fd, Loader=SafeLoader)
        assert extra_vars['msg'] == self.UNSAFE
        assert hasattr(extra_vars['msg'], '__UNSAFE__')


class TestGenericRun:
    def test_generic_failure(self, patch_Job, execution_environment, mock_me, mock_create_partition, mocker):
        job = Job(status='running', inventory=Inventory(), project=Project(local_path='/projects/_23_foo'))
        job.websocket_emit_status = mock.Mock()
        job.execution_environment = execution_environment

        task = jobs.RunJob()
        task.instance = job
        task.update_model = mock.Mock(return_value=job)
        mocker.patch.object(task.model.objects, 'get', return_value=job)
        task.build_private_data_files = mock.Mock(side_effect=OSError())

        with mock.patch('ascender.main.tasks.jobs.shutil.copytree'):
            with pytest.raises(Exception):
                task.run(1)

        update_model_call = task.update_model.call_args[1]
        assert 'OSError' in update_model_call['result_traceback']
        assert update_model_call['status'] == 'error'
        assert update_model_call['emitted_events'] == 0

    def test_workload_identity_scope(self, patch_Job, execution_environment, mock_me, mock_create_partition, mocker):
        job = Job(status='running', inventory=Inventory(), project=Project(local_path='/projects/_23_foo'), timeout=900)
        job.websocket_emit_status = mock.Mock()
        job.execution_environment = execution_environment

        task = jobs.RunJob()
        task.instance = job
        task.update_model = mock.Mock(return_value=job)
        mocker.patch.object(task.model.objects, 'get', return_value=job)
        seen = []

        def build_private_data_files(*args, **kwargs):
            # credentials are resolved from here on, inside the job's scope
            seen.append(workload_identity._current_workload.get())
            raise workload_identity.WorkloadIdentityError('Workload identity is not enabled.')

        task.build_project_dir = mock.Mock()
        task.build_private_data_files = build_private_data_files

        with mock.patch('ascender.main.tasks.jobs.shutil.copytree'):
            with pytest.raises(Exception, match='encountered an error'):
                task.run(1)

        assert seen[0].unified_job is job
        assert seen[0].ttl_seconds == 900
        assert workload_identity._current_workload.get() is None
        update_model_call = task.update_model.call_args[1]
        assert update_model_call['status'] == 'error'
        assert update_model_call['job_explanation'] == 'Could not issue a workload identity token for this job: Workload identity is not enabled.'

    def test_cancel_flag(self, job, update_model_wrapper, execution_environment, mock_me, mock_create_partition, mocker):
        job.status = 'running'
        job.cancel_flag = True
        job.websocket_emit_status = mock.Mock()
        job.send_notification_templates = mock.Mock()
        job.execution_environment = execution_environment

        task = jobs.RunJob()
        task.instance = job
        task.update_model = mock.Mock(wraps=update_model_wrapper)
        mocker.patch.object(task.model.objects, 'get', return_value=job)
        task.build_private_data_files = mock.Mock()

        with mock.patch('ascender.main.tasks.jobs.shutil.copytree'):
            with pytest.raises(Exception):
                task.run(1)

        for c in [mock.call(1, start_args='', status='canceled')]:
            assert c in task.update_model.call_args_list

    def test_event_count(self, mock_me):
        task = jobs.RunJob()
        task.runner_callback.dispatcher = mock.MagicMock()
        task.runner_callback.instance = Job()
        task.runner_callback.event_ct = 0
        event_data = {}

        [task.runner_callback.event_handler(event_data) for i in range(20)]
        assert 20 == task.runner_callback.event_ct

    def test_finished_callback_eof(self, mock_me):
        task = jobs.RunJob()
        task.runner_callback.dispatcher = mock.MagicMock()
        task.runner_callback.instance = Job(pk=1, id=1)
        task.runner_callback.event_ct = 17
        task.runner_callback.finished_callback(None)
        task.runner_callback.dispatcher.dispatch.assert_called_with({'event': 'EOF', 'final_counter': 17, 'job_id': 1, 'guid': None})

    def test_save_job_metadata(self, job, update_model_wrapper, mock_me):
        class MockMe:
            pass

        task = jobs.RunJob()
        task.runner_callback.instance = job
        task.runner_callback.safe_env = {'secret_key': 'redacted_value'}
        task.runner_callback.update_model = mock.Mock(wraps=update_model_wrapper)
        runner_config = MockMe()
        runner_config.command = {'foo': 'bar'}
        runner_config.cwd = '/foobar'
        runner_config.env = {'switch': 'blade', 'foot': 'ball', 'secret_key': 'secret_value'}
        task.runner_callback.status_handler({'status': 'starting'}, runner_config)

        task.runner_callback.update_model.assert_called_with(
            1, job_args=json.dumps({'foo': 'bar'}), job_cwd='/foobar', job_env={'switch': 'blade', 'foot': 'ball', 'secret_key': 'redacted_value'}
        )

    def test_created_by_extra_vars(self, mock_me):
        job = Job(created_by=User(pk=123, username='angry-spud'))

        task = jobs.RunJob()
        task._write_extra_vars_file = mock.Mock()
        task.build_extra_vars_file(job, None)

        call_args, _ = task._write_extra_vars_file.call_args_list[0]

        private_data_dir, extra_vars, safe_dict = call_args
        for name in JOB_VARIABLE_PREFIXES:
            assert extra_vars['{}_user_id'.format(name)] == 123
            assert extra_vars['{}_user_name'.format(name)] == "angry-spud"

    def test_survey_extra_vars(self, mock_me):
        job = Job()
        job.extra_vars = json.dumps({'super_secret': encrypt_value('CLASSIFIED', pk=None)})
        job.survey_passwords = {'super_secret': '$encrypted$'}

        task = jobs.RunJob()
        task._write_extra_vars_file = mock.Mock()
        task.build_extra_vars_file(job, None)

        call_args, _ = task._write_extra_vars_file.call_args_list[0]

        private_data_dir, extra_vars, safe_dict = call_args
        assert extra_vars['super_secret'] == "CLASSIFIED"

    def test_awx_task_env(self, patch_Job, private_data_dir, execution_environment, mock_me):
        job = Job(project=Project(), inventory=Inventory())
        job.execution_environment = execution_environment

        task = jobs.RunJob()
        task.instance = job
        task._write_extra_vars_file = mock.Mock()

        with mock.patch('ascender.main.tasks.jobs.settings.ASCENDER_TASK_ENV', {'FOO': 'BAR'}):
            env = task.build_env(job, private_data_dir)
        assert env['FOO'] == 'BAR'


@pytest.mark.django_db
class TestAdhocRun(TestJobExecution):
    def test_options_jinja_usage(self, adhoc_job, adhoc_update_model_wrapper, mock_me, mock_create_partition, mocker):
        ExecutionEnvironment.objects.create(name='Control Plane EE', managed=True)
        ExecutionEnvironment.objects.create(name='Default Job EE', managed=False)

        adhoc_job.module_args = '{{ ansible_ssh_pass }}'
        adhoc_job.websocket_emit_status = mock.Mock()
        adhoc_job.send_notification_templates = mock.Mock()

        task = jobs.RunAdHocCommand()
        task.update_model = mock.Mock(wraps=adhoc_update_model_wrapper)
        mocker.patch.object(task.model.objects, 'get', return_value=adhoc_job)
        task.build_inventory = mock.Mock()

        with pytest.raises(Exception):
            task.run(adhoc_job.pk)

        call_args, _ = task.update_model.call_args_list[0]
        update_model_call = task.update_model.call_args[1]
        assert 'Jinja variables are not allowed' in update_model_call['result_traceback']

    '''
    TODO: The jinja action is in _write_extra_vars_file. The extra vars should
    be wrapped in unsafe
    '''
    '''
    def test_extra_vars_jinja_usage(self, adhoc_job, adhoc_update_model_wrapper, mock_me):
        adhoc_job.module_args = 'ls'
        adhoc_job.extra_vars = json.dumps({
            'foo': '{{ bar }}'
        })
        #adhoc_job.websocket_emit_status = mock.Mock()

        task = jobs.RunAdHocCommand()
        #task.update_model = mock.Mock(wraps=adhoc_update_model_wrapper)
        #task.build_inventory = mock.Mock(return_value='/tmp/something.inventory')
        task._write_extra_vars_file = mock.Mock()

        task.build_extra_vars_file(adhoc_job, 'ignore')

        call_args, _ = task._write_extra_vars_file.call_args_list[0]
        private_data_dir, extra_vars = call_args
        assert extra_vars['foo'] == '{{ bar }}'
    '''

    def test_created_by_extra_vars(self, mock_me):
        adhoc_job = AdHocCommand(created_by=User(pk=123, username='angry-spud'))

        task = jobs.RunAdHocCommand()
        task._write_extra_vars_file = mock.Mock()
        task.build_extra_vars_file(adhoc_job, None)

        call_args, _ = task._write_extra_vars_file.call_args_list[0]

        private_data_dir, extra_vars = call_args
        for name in JOB_VARIABLE_PREFIXES:
            assert extra_vars['{}_user_id'.format(name)] == 123
            assert extra_vars['{}_user_name'.format(name)] == "angry-spud"


class TestJobCredentials(TestJobExecution):
    @pytest.fixture
    def job(self, execution_environment):
        job = Job(pk=1, inventory=Inventory(pk=1), project=Project(pk=1))
        job.websocket_emit_status = mock.Mock()
        job._credentials = []

        job.execution_environment = execution_environment

        def _credentials_filter(credential_type__kind=None):
            creds = job._credentials
            if credential_type__kind:
                creds = [c for c in creds if c.credential_type.kind == credential_type__kind]
            return mock.Mock(__iter__=lambda *args: iter(creds), first=lambda: creds[0] if len(creds) else None)

        credentials_mock = mock.Mock(
            **{
                'all': lambda: job._credentials,
                'add': job._credentials.append,
                'filter.side_effect': _credentials_filter,
                'prefetch_related': lambda _: credentials_mock,
                'spec_set': ['all', 'add', 'filter', 'prefetch_related'],
            }
        )

        with mock.patch.object(UnifiedJob, 'credentials', credentials_mock):
            yield job

    @pytest.fixture
    def update_model_wrapper(self, job):
        def fn(pk, **kwargs):
            for k, v in kwargs.items():
                setattr(job, k, v)
            return job

        return fn

    parametrize = {
        'test_ssh_passwords': [
            dict(field='password', password_name='ssh_password', expected_flag='--ask-pass'),
            dict(field='ssh_key_unlock', password_name='ssh_key_unlock', expected_flag=None),
            dict(field='become_password', password_name='become_password', expected_flag='--ask-become-pass'),
        ]
    }

    def test_username_jinja_usage(self, job, private_data_dir, mock_me):
        task = jobs.RunJob()
        ssh = CredentialType.defaults['ssh']()
        credential = Credential(pk=1, credential_type=ssh, inputs={'username': '{{ ansible_ssh_pass }}'})
        job.credentials.add(credential)
        with pytest.raises(ValueError) as e:
            task.build_args(job, private_data_dir, {})

        assert 'Jinja variables are not allowed' in str(e.value)

    @pytest.mark.parametrize("flag", ['become_username', 'become_method'])
    def test_become_jinja_usage(self, job, private_data_dir, flag, mock_me):
        task = jobs.RunJob()
        ssh = CredentialType.defaults['ssh']()
        credential = Credential(pk=1, credential_type=ssh, inputs={'username': 'joe', flag: '{{ ansible_ssh_pass }}'})
        job.credentials.add(credential)

        with pytest.raises(ValueError) as e:
            task.build_args(job, private_data_dir, {})

        assert 'Jinja variables are not allowed' in str(e.value)

    def test_ssh_passwords(self, job, private_data_dir, field, password_name, expected_flag, mock_me):
        task = jobs.RunJob()
        ssh = CredentialType.defaults['ssh']()
        credential = Credential(pk=1, credential_type=ssh, inputs={'username': 'bob', field: 'secret'})
        credential.inputs[field] = encrypt_field(credential, field)
        job.credentials.add(credential)

        passwords = task.build_passwords(job, {})
        password_prompts = task.get_password_prompts(passwords)
        expect_passwords = task.create_expect_passwords_data_struct(password_prompts, passwords)
        args = task.build_args(job, private_data_dir, passwords)

        assert 'secret' in expect_passwords.values()
        assert '-u bob' in ' '.join(args)
        if expected_flag:
            assert expected_flag in ' '.join(args)

    def test_net_ssh_key_unlock(self, job, mock_me):
        task = jobs.RunJob()
        net = CredentialType.defaults['net']()
        credential = Credential(pk=1, credential_type=net, inputs={'ssh_key_unlock': 'secret'})
        credential.inputs['ssh_key_unlock'] = encrypt_field(credential, 'ssh_key_unlock')
        job.credentials.add(credential)

        passwords = task.build_passwords(job, {})
        password_prompts = task.get_password_prompts(passwords)
        expect_passwords = task.create_expect_passwords_data_struct(password_prompts, passwords)

        assert 'secret' in expect_passwords.values()

    def test_net_first_ssh_key_unlock_wins(self, job, mock_me):
        task = jobs.RunJob()
        for i in range(3):
            net = CredentialType.defaults['net']()
            credential = Credential(pk=i, credential_type=net, inputs={'ssh_key_unlock': 'secret{}'.format(i)})
            credential.inputs['ssh_key_unlock'] = encrypt_field(credential, 'ssh_key_unlock')
            job.credentials.add(credential)

        passwords = task.build_passwords(job, {})
        password_prompts = task.get_password_prompts(passwords)
        expect_passwords = task.create_expect_passwords_data_struct(password_prompts, passwords)

        assert 'secret0' in expect_passwords.values()

    def test_prefer_ssh_over_net_ssh_key_unlock(self, job, mock_me):
        task = jobs.RunJob()
        net = CredentialType.defaults['net']()
        net_credential = Credential(pk=1, credential_type=net, inputs={'ssh_key_unlock': 'net_secret'})
        net_credential.inputs['ssh_key_unlock'] = encrypt_field(net_credential, 'ssh_key_unlock')

        ssh = CredentialType.defaults['ssh']()
        ssh_credential = Credential(pk=2, credential_type=ssh, inputs={'ssh_key_unlock': 'ssh_secret'})
        ssh_credential.inputs['ssh_key_unlock'] = encrypt_field(ssh_credential, 'ssh_key_unlock')

        job.credentials.add(net_credential)
        job.credentials.add(ssh_credential)

        passwords = task.build_passwords(job, {})
        password_prompts = task.get_password_prompts(passwords)
        expect_passwords = task.create_expect_passwords_data_struct(password_prompts, passwords)

        assert 'ssh_secret' in expect_passwords.values()

    def test_vault_password(self, private_data_dir, job, mock_me):
        task = jobs.RunJob()
        vault = CredentialType.defaults['vault']()
        credential = Credential(pk=1, credential_type=vault, inputs={'vault_password': 'vault-me'})
        credential.inputs['vault_password'] = encrypt_field(credential, 'vault_password')
        job.credentials.add(credential)

        passwords = task.build_passwords(job, {})
        args = task.build_args(job, private_data_dir, passwords)
        password_prompts = task.get_password_prompts(passwords)
        expect_passwords = task.create_expect_passwords_data_struct(password_prompts, passwords)

        assert expect_passwords[r'Vault password:\s*?$'] == 'vault-me'  # noqa
        assert '--ask-vault-pass' in ' '.join(args)

    def test_vault_password_ask(self, private_data_dir, job, mock_me):
        task = jobs.RunJob()
        vault = CredentialType.defaults['vault']()
        credential = Credential(pk=1, credential_type=vault, inputs={'vault_password': 'ASK'})
        credential.inputs['vault_password'] = encrypt_field(credential, 'vault_password')
        job.credentials.add(credential)

        passwords = task.build_passwords(job, {'vault_password': 'provided-at-launch'})
        args = task.build_args(job, private_data_dir, passwords)
        password_prompts = task.get_password_prompts(passwords)
        expect_passwords = task.create_expect_passwords_data_struct(password_prompts, passwords)

        assert expect_passwords[r'Vault password:\s*?$'] == 'provided-at-launch'  # noqa
        assert '--ask-vault-pass' in ' '.join(args)

    def test_multi_vault_password(self, private_data_dir, job, mock_me):
        task = jobs.RunJob()
        vault = CredentialType.defaults['vault']()
        for i, label in enumerate(['dev', 'prod', 'dotted.name']):
            credential = Credential(pk=i, credential_type=vault, inputs={'vault_password': 'pass@{}'.format(label), 'vault_id': label})
            credential.inputs['vault_password'] = encrypt_field(credential, 'vault_password')
            job.credentials.add(credential)

        passwords = task.build_passwords(job, {})
        args = task.build_args(job, private_data_dir, passwords)
        password_prompts = task.get_password_prompts(passwords)
        expect_passwords = task.create_expect_passwords_data_struct(password_prompts, passwords)

        vault_passwords = dict((k, v) for k, v in expect_passwords.items() if 'Vault' in k)
        assert vault_passwords[r'Vault password \(prod\):\s*?$'] == 'pass@prod'  # noqa
        assert vault_passwords[r'Vault password \(dev\):\s*?$'] == 'pass@dev'  # noqa
        assert vault_passwords[r'Vault password \(dotted.name\):\s*?$'] == 'pass@dotted.name'  # noqa
        assert vault_passwords[r'Vault password:\s*?$'] == ''  # noqa
        assert '--ask-vault-pass' not in ' '.join(args)
        assert '--vault-id dev@prompt' in ' '.join(args)
        assert '--vault-id prod@prompt' in ' '.join(args)
        assert '--vault-id dotted.name@prompt' in ' '.join(args)

    def test_multi_vault_id_conflict(self, job, mock_me):
        task = jobs.RunJob()
        vault = CredentialType.defaults['vault']()
        for i in range(2):
            credential = Credential(pk=i, credential_type=vault, inputs={'vault_password': 'some-pass', 'vault_id': 'conflict'})
            credential.inputs['vault_password'] = encrypt_field(credential, 'vault_password')
            job.credentials.add(credential)

        with pytest.raises(RuntimeError) as e:
            task.build_passwords(job, {})

        assert 'multiple vault credentials were specified with --vault-id' in str(e.value)

    def test_multi_vault_password_ask(self, private_data_dir, job, mock_me):
        task = jobs.RunJob()
        vault = CredentialType.defaults['vault']()
        for i, label in enumerate(['dev', 'prod']):
            credential = Credential(pk=i, credential_type=vault, inputs={'vault_password': 'ASK', 'vault_id': label})
            credential.inputs['vault_password'] = encrypt_field(credential, 'vault_password')
            job.credentials.add(credential)
        passwords = task.build_passwords(job, {'vault_password.dev': 'provided-at-launch@dev', 'vault_password.prod': 'provided-at-launch@prod'})
        args = task.build_args(job, private_data_dir, passwords)
        password_prompts = task.get_password_prompts(passwords)
        expect_passwords = task.create_expect_passwords_data_struct(password_prompts, passwords)

        vault_passwords = dict((k, v) for k, v in expect_passwords.items() if 'Vault' in k)
        assert vault_passwords[r'Vault password \(prod\):\s*?$'] == 'provided-at-launch@prod'  # noqa
        assert vault_passwords[r'Vault password \(dev\):\s*?$'] == 'provided-at-launch@dev'  # noqa
        assert vault_passwords[r'Vault password:\s*?$'] == ''  # noqa
        assert '--ask-vault-pass' not in ' '.join(args)
        assert '--vault-id dev@prompt' in ' '.join(args)
        assert '--vault-id prod@prompt' in ' '.join(args)

    @pytest.mark.parametrize("verify", (True, False))
    def test_k8s_credential(self, job, private_data_dir, verify, mock_me):
        k8s = CredentialType.defaults['kubernetes_bearer_token']()
        inputs = {
            'host': 'https://example.org/',
            'bearer_token': 'token123',
        }
        if verify:
            inputs['verify_ssl'] = True
            inputs['ssl_ca_cert'] = 'CERTDATA'
        credential = Credential(
            pk=1,
            credential_type=k8s,
            inputs=inputs,
        )
        credential.inputs['bearer_token'] = encrypt_field(credential, 'bearer_token')
        job.credentials.add(credential)

        env = {}
        safe_env = {}
        credential.credential_type.inject_credential(credential, env, safe_env, [], private_data_dir)

        assert env['K8S_AUTH_HOST'] == 'https://example.org/'
        assert env['K8S_AUTH_API_KEY'] == 'token123'

        if verify:
            assert env['K8S_AUTH_VERIFY_SSL'] == 'True'
            local_path = to_host_path(env['K8S_AUTH_SSL_CA_CERT'], private_data_dir)
            cert = open(local_path, 'r').read()
            assert cert == 'CERTDATA'
        else:
            assert env['K8S_AUTH_VERIFY_SSL'] == 'False'
            assert 'K8S_AUTH_SSL_CA_CERT' not in env

        assert safe_env['K8S_AUTH_API_KEY'] == HIDDEN_PASSWORD

    def test_aws_cloud_credential(self, job, private_data_dir, mock_me):
        aws = CredentialType.defaults['aws']()
        credential = Credential(pk=1, credential_type=aws, inputs={'username': 'bob', 'password': 'secret'})
        credential.inputs['password'] = encrypt_field(credential, 'password')
        job.credentials.add(credential)

        env = {}
        safe_env = {}
        credential.credential_type.inject_credential(credential, env, safe_env, [], private_data_dir)

        assert env['AWS_ACCESS_KEY_ID'] == 'bob'
        assert env['AWS_SECRET_ACCESS_KEY'] == 'secret'
        assert 'AWS_SECURITY_TOKEN' not in env
        assert safe_env['AWS_SECRET_ACCESS_KEY'] == HIDDEN_PASSWORD

    def test_aws_cloud_credential_with_sts_token(self, private_data_dir, job, mock_me):
        aws = CredentialType.defaults['aws']()
        credential = Credential(pk=1, credential_type=aws, inputs={'username': 'bob', 'password': 'secret', 'security_token': 'token'})
        for key in ('password', 'security_token'):
            credential.inputs[key] = encrypt_field(credential, key)
        job.credentials.add(credential)

        env = {}
        safe_env = {}
        credential.credential_type.inject_credential(credential, env, safe_env, [], private_data_dir)

        assert env['AWS_ACCESS_KEY_ID'] == 'bob'
        assert env['AWS_SECRET_ACCESS_KEY'] == 'secret'
        assert env['AWS_SECURITY_TOKEN'] == 'token'
        assert safe_env['AWS_SECRET_ACCESS_KEY'] == HIDDEN_PASSWORD

    @pytest.mark.parametrize("cred_env_var", ['GCE_CREDENTIALS_FILE_PATH', 'GOOGLE_APPLICATION_CREDENTIALS'])
    def test_gce_credentials(self, cred_env_var, private_data_dir, job, mock_me):
        gce = CredentialType.defaults['gce']()
        credential = Credential(pk=1, credential_type=gce, inputs={'username': 'bob', 'project': 'some-project', 'ssh_key_data': self.EXAMPLE_PRIVATE_KEY})
        credential.inputs['ssh_key_data'] = encrypt_field(credential, 'ssh_key_data')
        job.credentials.add(credential)

        env = {}
        safe_env = {}
        credential.credential_type.inject_credential(credential, env, safe_env, [], private_data_dir)
        runner_path = env[cred_env_var]
        local_path = to_host_path(runner_path, private_data_dir)
        json_data = json.load(open(local_path, 'rb'))
        assert json_data['type'] == 'service_account'
        assert json_data['private_key'] == self.EXAMPLE_PRIVATE_KEY
        assert json_data['client_email'] == 'bob'
        assert json_data['project_id'] == 'some-project'

    def test_azure_rm_with_tenant(self, private_data_dir, job, mock_me):
        azure = CredentialType.defaults['azure_rm']()
        credential = Credential(
            pk=1, credential_type=azure, inputs={'client': 'some-client', 'secret': 'some-secret', 'tenant': 'some-tenant', 'subscription': 'some-subscription'}
        )
        credential.inputs['secret'] = encrypt_field(credential, 'secret')
        job.credentials.add(credential)

        env = {}
        safe_env = {}
        credential.credential_type.inject_credential(credential, env, safe_env, [], private_data_dir)

        assert env['AZURE_CLIENT_ID'] == 'some-client'
        assert env['AZURE_SECRET'] == 'some-secret'
        assert env['AZURE_TENANT'] == 'some-tenant'
        assert env['AZURE_SUBSCRIPTION_ID'] == 'some-subscription'
        assert safe_env['AZURE_SECRET'] == HIDDEN_PASSWORD

    def test_azure_rm_with_password(self, private_data_dir, job, mock_me):
        azure = CredentialType.defaults['azure_rm']()
        credential = Credential(
            pk=1, credential_type=azure, inputs={'subscription': 'some-subscription', 'username': 'bob', 'password': 'secret', 'cloud_environment': 'foobar'}
        )
        credential.inputs['password'] = encrypt_field(credential, 'password')
        job.credentials.add(credential)

        env = {}
        safe_env = {}
        credential.credential_type.inject_credential(credential, env, safe_env, [], private_data_dir)

        assert env['AZURE_SUBSCRIPTION_ID'] == 'some-subscription'
        assert env['AZURE_AD_USER'] == 'bob'
        assert env['AZURE_PASSWORD'] == 'secret'
        assert env['AZURE_CLOUD_ENVIRONMENT'] == 'foobar'
        assert safe_env['AZURE_PASSWORD'] == HIDDEN_PASSWORD

    def test_vmware_credentials(self, private_data_dir, job, mock_me):
        vmware = CredentialType.defaults['vmware']()
        credential = Credential(pk=1, credential_type=vmware, inputs={'username': 'bob', 'password': 'secret', 'host': 'https://example.org'})
        credential.inputs['password'] = encrypt_field(credential, 'password')
        job.credentials.add(credential)

        env = {}
        safe_env = {}
        credential.credential_type.inject_credential(credential, env, safe_env, [], private_data_dir)

        assert env['VMWARE_USER'] == 'bob'
        assert env['VMWARE_PASSWORD'] == 'secret'
        assert env['VMWARE_HOST'] == 'https://example.org'
        assert safe_env['VMWARE_PASSWORD'] == HIDDEN_PASSWORD

    def test_openstack_credentials(self, private_data_dir, job, mock_me):
        task = jobs.RunJob()
        task.instance = job
        openstack = CredentialType.defaults['openstack']()
        credential = Credential(
            pk=1, credential_type=openstack, inputs={'username': 'bob', 'password': 'secret', 'project': 'tenant-name', 'host': 'https://keystone.example.org'}
        )
        credential.inputs['password'] = encrypt_field(credential, 'password')
        job.credentials.add(credential)

        private_data_files, ssh_key_data = task.build_private_data_files(job, private_data_dir)
        env = task.build_env(job, private_data_dir, private_data_files=private_data_files)
        credential.credential_type.inject_credential(credential, env, {}, [], private_data_dir)

        config_loc = to_host_path(env['OS_CLIENT_CONFIG_FILE'], private_data_dir)
        shade_config = open(config_loc, 'r').read()
        assert shade_config == '\n'.join(
            [
                'clouds:',
                '  devstack:',
                '    auth:',
                '      auth_url: https://keystone.example.org',
                '      password: secret',
                '      project_name: tenant-name',
                '      username: bob',
                '    verify: true',
                '',
            ]
        )

    @pytest.mark.parametrize(
        'authorize, expected_authorize',
        [
            [True, '1'],
            [False, '0'],
            [None, '0'],
        ],
    )
    def test_net_credentials(self, authorize, expected_authorize, job, private_data_dir, mock_me):
        task = jobs.RunJob()
        task.instance = job
        net = CredentialType.defaults['net']()
        inputs = {'username': 'bob', 'password': 'secret', 'ssh_key_data': self.EXAMPLE_PRIVATE_KEY, 'authorize_password': 'authorizeme'}
        if authorize is not None:
            inputs['authorize'] = authorize
        credential = Credential(pk=1, credential_type=net, inputs=inputs)
        for field in ('password', 'ssh_key_data', 'authorize_password'):
            credential.inputs[field] = encrypt_field(credential, field)
        job.credentials.add(credential)

        private_data_files, ssh_key_data = task.build_private_data_files(job, private_data_dir)
        env = task.build_env(job, private_data_dir, private_data_files=private_data_files)
        safe_env = build_safe_env(env)
        credential.credential_type.inject_credential(credential, env, safe_env, [], private_data_dir)

        assert env['ANSIBLE_NET_USERNAME'] == 'bob'
        assert env['ANSIBLE_NET_PASSWORD'] == 'secret'
        assert env['ANSIBLE_NET_AUTHORIZE'] == expected_authorize
        if authorize:
            assert env['ANSIBLE_NET_AUTH_PASS'] == 'authorizeme'
        assert open(env['ANSIBLE_NET_SSH_KEYFILE'], 'r').read() == self.EXAMPLE_PRIVATE_KEY
        assert safe_env['ANSIBLE_NET_PASSWORD'] == HIDDEN_PASSWORD

    def test_terraform_cloud_credentials(self, job, private_data_dir, mock_me):
        terraform = CredentialType.defaults['terraform']()
        hcl_config = '''
        backend "s3" {
            bucket = "s3_sample_bucket"
            key    = "/tf_state/"
            region = "us-east-1"
        }
        '''
        credential = Credential(pk=1, credential_type=terraform, inputs={'configuration': hcl_config})
        credential.inputs['configuration'] = encrypt_field(credential, 'configuration')
        job.credentials.add(credential)

        env = {}
        safe_env = {}
        credential.credential_type.inject_credential(credential, env, safe_env, [], private_data_dir)

        local_path = to_host_path(env['TF_BACKEND_CONFIG_FILE'], private_data_dir)
        config = open(local_path, 'r').read()
        assert config == hcl_config

    def test_custom_environment_injectors_with_jinja_syntax_error(self, private_data_dir, mock_me):
        some_cloud = CredentialType(
            kind='cloud',
            name='SomeCloud',
            managed=False,
            inputs={'fields': [{'id': 'api_token', 'label': 'API Token', 'type': 'string'}]},
            injectors={'env': {'MY_CLOUD_API_TOKEN': '{{api_token.foo()}}'}},
        )
        credential = Credential(pk=1, credential_type=some_cloud, inputs={'api_token': 'ABC123'})

        with pytest.raises(jinja2.exceptions.UndefinedError):
            credential.credential_type.inject_credential(credential, {}, {}, [], private_data_dir)

    def test_custom_environment_injectors(self, private_data_dir, mock_me):
        some_cloud = CredentialType(
            kind='cloud',
            name='SomeCloud',
            managed=False,
            inputs={'fields': [{'id': 'api_token', 'label': 'API Token', 'type': 'string'}]},
            injectors={'env': {'MY_CLOUD_API_TOKEN': '{{api_token}}'}},
        )
        credential = Credential(pk=1, credential_type=some_cloud, inputs={'api_token': 'ABC123'})

        env = {}
        credential.credential_type.inject_credential(credential, env, {}, [], private_data_dir)

        assert env['MY_CLOUD_API_TOKEN'] == 'ABC123'

    def test_custom_environment_injectors_with_boolean_env_var(self, private_data_dir, mock_me):
        some_cloud = CredentialType(
            kind='cloud',
            name='SomeCloud',
            managed=False,
            inputs={'fields': [{'id': 'turbo_button', 'label': 'Turbo Button', 'type': 'boolean'}]},
            injectors={'env': {'TURBO_BUTTON': '{{turbo_button}}'}},
        )
        credential = Credential(pk=1, credential_type=some_cloud, inputs={'turbo_button': True})

        env = {}
        credential.credential_type.inject_credential(credential, env, {}, [], private_data_dir)

        assert env['TURBO_BUTTON'] == str(True)

    def test_custom_environment_injectors_with_reserved_env_var(self, private_data_dir, job, mock_me):
        task = jobs.RunJob()
        task.instance = job
        some_cloud = CredentialType(
            kind='cloud',
            name='SomeCloud',
            managed=False,
            inputs={'fields': [{'id': 'api_token', 'label': 'API Token', 'type': 'string'}]},
            injectors={'env': {'JOB_ID': 'reserved'}},
        )
        credential = Credential(pk=1, credential_type=some_cloud, inputs={'api_token': 'ABC123'})
        job.credentials.add(credential)

        env = task.build_env(job, private_data_dir)

        assert env['JOB_ID'] == str(job.pk)

    def test_custom_environment_injectors_with_secret_field(self, private_data_dir, mock_me):
        some_cloud = CredentialType(
            kind='cloud',
            name='SomeCloud',
            managed=False,
            inputs={'fields': [{'id': 'password', 'label': 'Password', 'type': 'string', 'secret': True}]},
            injectors={'env': {'MY_CLOUD_PRIVATE_VAR': '{{password}}'}},
        )
        credential = Credential(pk=1, credential_type=some_cloud, inputs={'password': 'SUPER-SECRET-123'})
        credential.inputs['password'] = encrypt_field(credential, 'password')

        env = {}
        safe_env = {}
        credential.credential_type.inject_credential(credential, env, safe_env, [], private_data_dir)

        assert env['MY_CLOUD_PRIVATE_VAR'] == 'SUPER-SECRET-123'
        assert 'SUPER-SECRET-123' not in safe_env.values()
        assert safe_env['MY_CLOUD_PRIVATE_VAR'] == HIDDEN_PASSWORD

    def test_custom_environment_injectors_with_extra_vars(self, private_data_dir, job, mock_me):
        task = jobs.RunJob()
        some_cloud = CredentialType(
            kind='cloud',
            name='SomeCloud',
            managed=False,
            inputs={'fields': [{'id': 'api_token', 'label': 'API Token', 'type': 'string'}]},
            injectors={'extra_vars': {'api_token': '{{api_token}}'}},
        )
        credential = Credential(pk=1, credential_type=some_cloud, inputs={'api_token': 'ABC123'})
        job.credentials.add(credential)

        args = task.build_args(job, private_data_dir, {})
        credential.credential_type.inject_credential(credential, {}, {}, args, private_data_dir)
        extra_vars = parse_extra_vars(args, private_data_dir)

        assert extra_vars["api_token"] == "ABC123"
        assert hasattr(extra_vars["api_token"], '__UNSAFE__')

    @pytest.mark.parametrize('token', ['0123', '12:34', 'true', '1.5', '2026-13-45', '='])
    def test_custom_environment_injectors_with_type_like_extra_vars(self, private_data_dir, job, mock_me, token):
        # ansible-core 2.19+ re-resolves !unsafe scalars, so a secret like '0123' used to reach the playbook as 83
        task = jobs.RunJob()
        some_cloud = CredentialType(
            kind='cloud',
            name='SomeCloud',
            managed=False,
            inputs={'fields': [{'id': 'api_token', 'label': 'API Token', 'type': 'string'}]},
            injectors={'extra_vars': {'api_token': '{{api_token}}'}},
        )
        credential = Credential(pk=1, credential_type=some_cloud, inputs={'api_token': token})
        job.credentials.add(credential)

        args = task.build_args(job, private_data_dir, {})
        credential.credential_type.inject_credential(credential, {}, {}, args, private_data_dir)
        for chunk in args:
            if chunk.startswith(f'@{CONTAINER_ROOT}'):
                with open(chunk[len('@') :].replace(CONTAINER_ROOT, private_data_dir)) as f:
                    assert yaml.load(f, Loader=ReResolvingLoader) == {'api_token': token}

    def test_custom_environment_injectors_with_boolean_extra_vars(self, job, private_data_dir, mock_me):
        task = jobs.RunJob()
        some_cloud = CredentialType(
            kind='cloud',
            name='SomeCloud',
            managed=False,
            inputs={'fields': [{'id': 'turbo_button', 'label': 'Turbo Button', 'type': 'boolean'}]},
            injectors={'extra_vars': {'turbo_button': '{{turbo_button}}'}},
        )
        credential = Credential(pk=1, credential_type=some_cloud, inputs={'turbo_button': True})
        job.credentials.add(credential)

        args = task.build_args(job, private_data_dir, {})
        credential.credential_type.inject_credential(credential, {}, {}, args, private_data_dir)
        extra_vars = parse_extra_vars(args, private_data_dir)

        assert extra_vars["turbo_button"] == "True"

    def test_custom_environment_injectors_with_nested_extra_vars(self, private_data_dir, job, mock_me):
        task = jobs.RunJob()
        some_cloud = CredentialType(
            kind='cloud',
            name='SomeCloud',
            managed=False,
            inputs={'fields': [{'id': 'host', 'label': 'Host', 'type': 'string'}]},
            injectors={'extra_vars': {'auth': {'host': '{{host}}'}}},
        )
        credential = Credential(pk=1, credential_type=some_cloud, inputs={'host': 'example.com'})
        job.credentials.add(credential)

        args = task.build_args(job, private_data_dir, {})
        credential.credential_type.inject_credential(credential, {}, {}, args, private_data_dir)
        extra_vars = parse_extra_vars(args, private_data_dir)

        assert extra_vars["auth"]["host"] == "example.com"

    def test_custom_environment_injectors_with_templated_extra_vars_key(self, private_data_dir, job, mock_me):
        task = jobs.RunJob()
        some_cloud = CredentialType(
            kind='cloud',
            name='SomeCloud',
            managed=False,
            inputs={'fields': [{'id': 'environment', 'label': 'Environment', 'type': 'string'}, {'id': 'host', 'label': 'Host', 'type': 'string'}]},
            injectors={'extra_vars': {'{{environment}}_auth': {'host': '{{host}}'}}},
        )
        credential = Credential(pk=1, credential_type=some_cloud, inputs={'environment': 'test', 'host': 'example.com'})
        job.credentials.add(credential)

        args = task.build_args(job, private_data_dir, {})
        credential.credential_type.inject_credential(credential, {}, {}, args, private_data_dir)
        extra_vars = parse_extra_vars(args, private_data_dir)

        assert extra_vars["test_auth"]["host"] == "example.com"

    def test_custom_environment_injectors_with_complicated_boolean_template(self, job, private_data_dir, mock_me):
        task = jobs.RunJob()
        some_cloud = CredentialType(
            kind='cloud',
            name='SomeCloud',
            managed=False,
            inputs={'fields': [{'id': 'turbo_button', 'label': 'Turbo Button', 'type': 'boolean'}]},
            injectors={'extra_vars': {'turbo_button': '{% if turbo_button %}FAST!{% else %}SLOW!{% endif %}'}},
        )
        credential = Credential(pk=1, credential_type=some_cloud, inputs={'turbo_button': True})
        job.credentials.add(credential)

        args = task.build_args(job, private_data_dir, {})
        credential.credential_type.inject_credential(credential, {}, {}, args, private_data_dir)
        extra_vars = parse_extra_vars(args, private_data_dir)

        assert extra_vars["turbo_button"] == "FAST!"

    def test_custom_environment_injectors_with_secret_extra_vars(self, job, private_data_dir, mock_me):
        """
        extra_vars that contain secret field values should be censored in the DB
        """
        task = jobs.RunJob()
        some_cloud = CredentialType(
            kind='cloud',
            name='SomeCloud',
            managed=False,
            inputs={'fields': [{'id': 'password', 'label': 'Password', 'type': 'string', 'secret': True}]},
            injectors={'extra_vars': {'password': '{{password}}'}},
        )
        credential = Credential(pk=1, credential_type=some_cloud, inputs={'password': 'SUPER-SECRET-123'})
        credential.inputs['password'] = encrypt_field(credential, 'password')
        job.credentials.add(credential)

        args = task.build_args(job, private_data_dir, {})
        credential.credential_type.inject_credential(credential, {}, {}, args, private_data_dir)

        extra_vars = parse_extra_vars(args, private_data_dir)
        assert extra_vars["password"] == "SUPER-SECRET-123"

    def test_custom_environment_injectors_with_file(self, private_data_dir, mock_me):
        some_cloud = CredentialType(
            kind='cloud',
            name='SomeCloud',
            managed=False,
            inputs={'fields': [{'id': 'api_token', 'label': 'API Token', 'type': 'string'}]},
            injectors={'file': {'template': '[mycloud]\n{{api_token}}'}, 'env': {'MY_CLOUD_INI_FILE': '{{tower.filename}}'}},
        )
        credential = Credential(pk=1, credential_type=some_cloud, inputs={'api_token': 'ABC123'})

        env = {}
        credential.credential_type.inject_credential(credential, env, {}, [], private_data_dir)

        path = to_host_path(env['MY_CLOUD_INI_FILE'], private_data_dir)
        assert open(path, 'r').read() == '[mycloud]\nABC123'

    @pytest.mark.parametrize('namespace', ['ascender', 'tower'])
    def test_custom_environment_injectors_with_file_under_either_namespace(self, namespace, private_data_dir, mock_me):
        """The filename resolves under the Ascender name and the one it replaced.

        A custom credential type is the administrator's own template, stored in
        the database, so the ones written before the rename say tower.filename
        and cannot be rewritten from here. Both names are bound to one object,
        and this is what says so.
        """
        some_cloud = CredentialType(
            kind='cloud',
            name='SomeCloud',
            managed=False,
            inputs={'fields': [{'id': 'api_token', 'label': 'API Token', 'type': 'string'}]},
            injectors={'file': {'template': '[mycloud]\n{{api_token}}'}, 'env': {'MY_CLOUD_INI_FILE': '{{%s.filename}}' % namespace}},
        )
        credential = Credential(pk=1, credential_type=some_cloud, inputs={'api_token': 'ABC123'})

        env = {}
        credential.credential_type.inject_credential(credential, env, {}, [], private_data_dir)

        path = to_host_path(env['MY_CLOUD_INI_FILE'], private_data_dir)
        assert open(path, 'r').read() == '[mycloud]\nABC123'

    def test_custom_environment_injectors_with_unicode_content(self, private_data_dir, mock_me):
        value = 'Iñtërnâtiônàlizætiøn'
        some_cloud = CredentialType(
            kind='cloud',
            name='SomeCloud',
            managed=False,
            inputs={'fields': []},
            injectors={'file': {'template': value}, 'env': {'MY_CLOUD_INI_FILE': '{{tower.filename}}'}},
        )
        credential = Credential(
            pk=1,
            credential_type=some_cloud,
        )

        env = {}
        credential.credential_type.inject_credential(credential, env, {}, [], private_data_dir)

        path = to_host_path(env['MY_CLOUD_INI_FILE'], private_data_dir)
        assert open(path, 'r').read() == value

    def test_custom_environment_injectors_with_files(self, private_data_dir, mock_me):
        some_cloud = CredentialType(
            kind='cloud',
            name='SomeCloud',
            managed=False,
            inputs={'fields': [{'id': 'cert', 'label': 'Certificate', 'type': 'string'}, {'id': 'key', 'label': 'Key', 'type': 'string'}]},
            injectors={
                'file': {'template.cert': '[mycert]\n{{cert}}', 'template.key': '[mykey]\n{{key}}'},
                'env': {'MY_CERT_INI_FILE': '{{tower.filename.cert}}', 'MY_KEY_INI_FILE': '{{tower.filename.key}}'},
            },
        )
        credential = Credential(pk=1, credential_type=some_cloud, inputs={'cert': 'CERT123', 'key': 'KEY123'})

        env = {}
        credential.credential_type.inject_credential(credential, env, {}, [], private_data_dir)

        cert_path = to_host_path(env['MY_CERT_INI_FILE'], private_data_dir)
        key_path = to_host_path(env['MY_KEY_INI_FILE'], private_data_dir)
        assert open(cert_path, 'r').read() == '[mycert]\nCERT123'
        assert open(key_path, 'r').read() == '[mykey]\nKEY123'

    def test_multi_cloud(self, private_data_dir, mock_me):
        gce = CredentialType.defaults['gce']()
        gce_credential = Credential(pk=1, credential_type=gce, inputs={'username': 'bob', 'project': 'some-project', 'ssh_key_data': self.EXAMPLE_PRIVATE_KEY})
        gce_credential.inputs['ssh_key_data'] = encrypt_field(gce_credential, 'ssh_key_data')

        azure_rm = CredentialType.defaults['azure_rm']()
        azure_rm_credential = Credential(pk=2, credential_type=azure_rm, inputs={'subscription': 'some-subscription', 'username': 'bob', 'password': 'secret'})
        azure_rm_credential.inputs['secret'] = ''
        azure_rm_credential.inputs['secret'] = encrypt_field(azure_rm_credential, 'secret')

        env = {}
        safe_env = {}
        for credential in [gce_credential, azure_rm_credential]:
            credential.credential_type.inject_credential(credential, env, safe_env, [], private_data_dir)

        assert env['AZURE_SUBSCRIPTION_ID'] == 'some-subscription'
        assert env['AZURE_AD_USER'] == 'bob'
        assert env['AZURE_PASSWORD'] == 'secret'

        # Because this is testing a mix of multiple cloud creds, we are not going to test the GOOGLE_APPLICATION_CREDENTIALS here
        path = to_host_path(env['GCE_CREDENTIALS_FILE_PATH'], private_data_dir)
        json_data = json.load(open(path, 'rb'))
        assert json_data['type'] == 'service_account'
        assert json_data['private_key'] == self.EXAMPLE_PRIVATE_KEY
        assert json_data['client_email'] == 'bob'
        assert json_data['project_id'] == 'some-project'

        assert safe_env['AZURE_PASSWORD'] == HIDDEN_PASSWORD

    def test_awx_task_env(self, settings, private_data_dir, job, mock_me):
        settings.ASCENDER_TASK_ENV = {'FOO': 'BAR'}
        task = jobs.RunJob()
        task.instance = job
        env = task.build_env(job, private_data_dir)

        assert env['FOO'] == 'BAR'


@pytest.mark.usefixtures("patch_Organization")
class TestProjectUpdateGalaxyCredentials(TestJobExecution):
    @pytest.fixture
    def project_update(self, execution_environment):
        org = Organization(pk=1)
        proj = Project(pk=1, organization=org)
        project_update = ProjectUpdate(pk=1, project=proj, scm_type='git')
        project_update.websocket_emit_status = mock.Mock()
        project_update.execution_environment = execution_environment
        return project_update

    parametrize = {
        'test_galaxy_credentials_ignore_certs': [
            dict(ignore=True),
            dict(ignore=False),
        ],
    }

    def test_galaxy_credentials_ignore_certs(self, private_data_dir, project_update, ignore, mock_me):
        settings.GALAXY_IGNORE_CERTS = ignore
        task = jobs.RunProjectUpdate()
        task.instance = project_update
        env = task.build_env(project_update, private_data_dir)
        if ignore:
            assert env['ANSIBLE_GALAXY_IGNORE'] == 'True'
        else:
            assert 'ANSIBLE_GALAXY_IGNORE' not in env

    def test_galaxy_credentials_empty(self, private_data_dir, project_update, mock_me):
        class RunProjectUpdate(jobs.RunProjectUpdate):
            __vars__ = {}

            def _write_extra_vars_file(self, private_data_dir, extra_vars, *kw):
                self.__vars__ = extra_vars

        task = RunProjectUpdate()
        task.instance = project_update
        env = task.build_env(project_update, private_data_dir)

        task.build_extra_vars_file(project_update, private_data_dir)

        assert task.__vars__['roles_enabled'] is False
        assert task.__vars__['collections_enabled'] is False
        assert task.__vars__['requirements_cache_salt']['galaxy_servers'] == []
        for k in env:
            assert not k.startswith('ANSIBLE_GALAXY_SERVER')

    def test_single_public_galaxy(self, private_data_dir, project_update, mock_me):
        class RunProjectUpdate(jobs.RunProjectUpdate):
            __vars__ = {}

            def _write_extra_vars_file(self, private_data_dir, extra_vars, *kw):
                self.__vars__ = extra_vars

        credential_type = CredentialType.defaults['galaxy_api_token']()
        public_galaxy = Credential(
            pk=1,
            credential_type=credential_type,
            inputs={
                'url': 'https://galaxy.ansible.com/',
            },
        )
        project_update.project.organization.galaxy_credentials.add(public_galaxy)
        task = RunProjectUpdate()
        task.instance = project_update
        env = task.build_env(project_update, private_data_dir)

        task.build_extra_vars_file(project_update, private_data_dir)

        assert task.__vars__['roles_enabled'] is True
        assert task.__vars__['collections_enabled'] is True
        assert task.__vars__['requirements_cache_enabled'] is True
        project_update.project.reuse_requirements = False
        task.build_extra_vars_file(project_update, private_data_dir)
        assert task.__vars__['requirements_cache_enabled'] is False
        assert task.__vars__['requirements_cache_salt']['galaxy_servers'] == ['https://galaxy.ansible.com/']

        assert task.__vars__['collections_from_ee'] is False
        with mock.patch.object(settings, 'ASCENDER_COLLECTIONS_FROM_EE', True):
            task.build_extra_vars_file(project_update, private_data_dir)
        assert task.__vars__['collections_from_ee'] is True

        # GALAXY_TASK_ENV reaches the install commands, so it is part of the key, as a fingerprint only
        fingerprint = task.__vars__['requirements_cache_salt']['galaxy_task_env']
        task_env = {'ANSIBLE_GALAXY_SERVER_SERVER0_URL': 'https://hub.example.com/', 'ANSIBLE_GALAXY_SERVER_SERVER0_TOKEN': 'sekrit'}
        with mock.patch.object(settings, 'GALAXY_TASK_ENV', task_env):
            task.build_extra_vars_file(project_update, private_data_dir)
        assert task.__vars__['requirements_cache_salt']['galaxy_task_env'] != fingerprint
        assert 'sekrit' not in json.dumps(task.__vars__['requirements_cache_salt'])

        # build_env turns this into ANSIBLE_GALAXY_IGNORE, so turning verification back on must not reuse
        for ignore in (True, False):
            with mock.patch.object(settings, 'GALAXY_IGNORE_CERTS', ignore):
                task.build_extra_vars_file(project_update, private_data_dir)
            assert task.__vars__['requirements_cache_salt']['galaxy_ignore_certs'] is ignore

        # ASCENDER_TASK_ENV reaches ansible-galaxy through build_env, e.g. a token for a URL-only credential
        task_env_fingerprint = task.__vars__['requirements_cache_salt']['task_env']
        with mock.patch.object(settings, 'ASCENDER_TASK_ENV', {'ANSIBLE_GALAXY_SERVER_SERVER0_TOKEN': 'sekrit'}):
            task.build_extra_vars_file(project_update, private_data_dir)
        assert task.__vars__['requirements_cache_salt']['task_env'] != task_env_fingerprint
        assert 'sekrit' not in json.dumps(task.__vars__['requirements_cache_salt'])

        # a refresh keys its own install, so every node installs afresh after it
        assert task.__vars__['requirements_cache_salt']['refresh_generation'] == project_update.pk
        assert sorted([(k, v) for k, v in env.items() if k.startswith('ANSIBLE_GALAXY')]) == [
            ('ANSIBLE_GALAXY_SERVER_LIST', 'server0'),
            ('ANSIBLE_GALAXY_SERVER_SERVER0_URL', 'https://galaxy.ansible.com/'),
        ]

    def test_multiple_galaxy_endpoints(self, private_data_dir, project_update, mock_me):
        credential_type = CredentialType.defaults['galaxy_api_token']()
        public_galaxy = Credential(
            pk=1,
            credential_type=credential_type,
            inputs={
                'url': 'https://galaxy.ansible.com/',
            },
        )
        rh = Credential(
            pk=2,
            credential_type=credential_type,
            inputs={
                'url': 'https://cloud.redhat.com/api/automation-hub/',
                'auth_url': 'https://sso.redhat.com/example/openid-connect/token/',
                'token': 'secret123',
            },
        )
        project_update.project.organization.galaxy_credentials.add(public_galaxy)
        project_update.project.organization.galaxy_credentials.add(rh)
        task = jobs.RunProjectUpdate()
        task.instance = project_update
        env = task.build_env(project_update, private_data_dir)
        assert sorted([(k, v) for k, v in env.items() if k.startswith('ANSIBLE_GALAXY')]) == [
            ('ANSIBLE_GALAXY_SERVER_LIST', 'server0,server1'),
            ('ANSIBLE_GALAXY_SERVER_SERVER0_URL', 'https://galaxy.ansible.com/'),
            ('ANSIBLE_GALAXY_SERVER_SERVER1_AUTH_URL', 'https://sso.redhat.com/example/openid-connect/token/'),  # noqa
            ('ANSIBLE_GALAXY_SERVER_SERVER1_TOKEN', 'secret123'),
            ('ANSIBLE_GALAXY_SERVER_SERVER1_URL', 'https://cloud.redhat.com/api/automation-hub/'),
        ]

    def test_galaxy_credential_auth_is_part_of_requirements_key(self, private_data_dir, project_update, mock_me):
        class RunProjectUpdate(jobs.RunProjectUpdate):
            __vars__ = {}

            def _write_extra_vars_file(self, private_data_dir, extra_vars, *kw):
                self.__vars__ = extra_vars

        credential_type = CredentialType.defaults['galaxy_api_token']()
        hub = Credential(pk=2, credential_type=credential_type, inputs={'url': 'https://hub.example.com/', 'token': 'secret123'})
        project_update.project.organization.galaxy_credentials.add(hub)
        task = RunProjectUpdate()
        task.instance = project_update

        task.build_extra_vars_file(project_update, private_data_dir)
        before = task.__vars__['requirements_cache_salt']['galaxy_auth']
        hub.inputs['token'] = 'other-account'
        task.build_extra_vars_file(project_update, private_data_dir)

        # a new token at the same URL can see different content, so it must not reuse the old install
        assert task.__vars__['requirements_cache_salt']['galaxy_auth'] != before
        assert task.__vars__['requirements_cache_salt']['galaxy_servers'] == ['https://hub.example.com/']
        assert 'other-account' not in json.dumps(task.__vars__['requirements_cache_salt'])


@pytest.mark.usefixtures("patch_Organization")
class TestProjectUpdateCredentials(TestJobExecution):
    @pytest.fixture
    def project_update(self):
        project_update = ProjectUpdate(
            pk=1,
            project=Project(pk=1, organization=Organization(pk=1)),
        )
        project_update.websocket_emit_status = mock.Mock()
        return project_update

    parametrize = {
        'test_username_and_password_auth': [
            dict(scm_type='git'),
            dict(scm_type='svn'),
            dict(scm_type='archive'),
        ],
        'test_ssh_key_auth': [
            dict(scm_type='git'),
            dict(scm_type='svn'),
            dict(scm_type='archive'),
        ],
        'test_awx_task_env': [
            dict(scm_type='git'),
            dict(scm_type='svn'),
            dict(scm_type='archive'),
        ],
    }

    def test_username_and_password_auth(self, project_update, scm_type, mock_me):
        task = jobs.RunProjectUpdate()
        ssh = CredentialType.defaults['ssh']()
        project_update.scm_type = scm_type
        project_update.credential = Credential(pk=1, credential_type=ssh, inputs={'username': 'bob', 'password': 'secret'})
        project_update.credential.inputs['password'] = encrypt_field(project_update.credential, 'password')

        passwords = task.build_passwords(project_update, {})
        password_prompts = task.get_password_prompts(passwords)
        expect_passwords = task.create_expect_passwords_data_struct(password_prompts, passwords)

        assert 'bob' in expect_passwords.values()
        assert 'secret' in expect_passwords.values()

    def test_ssh_key_auth(self, project_update, scm_type, mock_me):
        task = jobs.RunProjectUpdate()
        ssh = CredentialType.defaults['ssh']()
        project_update.scm_type = scm_type
        project_update.credential = Credential(pk=1, credential_type=ssh, inputs={'username': 'bob', 'ssh_key_data': self.EXAMPLE_PRIVATE_KEY})
        project_update.credential.inputs['ssh_key_data'] = encrypt_field(project_update.credential, 'ssh_key_data')

        passwords = task.build_passwords(project_update, {})
        password_prompts = task.get_password_prompts(passwords)
        expect_passwords = task.create_expect_passwords_data_struct(password_prompts, passwords)
        assert 'bob' in expect_passwords.values()

    def test_awx_task_env(self, project_update, settings, private_data_dir, scm_type, execution_environment, mock_me):
        project_update.execution_environment = execution_environment
        settings.ASCENDER_TASK_ENV = {'FOO': 'BAR'}
        task = jobs.RunProjectUpdate()
        task.instance = project_update
        project_update.scm_type = scm_type

        env = task.build_env(project_update, private_data_dir)

        assert env['FOO'] == 'BAR'

    @staticmethod
    def git_config(env):
        return {env[f'GIT_CONFIG_KEY_{i}']: env[f'GIT_CONFIG_VALUE_{i}'] for i in range(int(env.get('GIT_CONFIG_COUNT', 0)))}

    def build_git_env(self, project_update, execution_environment, private_data_dir, scm_url, **inputs):
        project_update.execution_environment = execution_environment
        project_update.scm_type = 'git'
        project_update.scm_url = scm_url
        if inputs:
            project_update.credential = Credential(pk=1, credential_type=CredentialType.defaults['scm'](), inputs=inputs)
            for field in ('password', 'ssh_key_data'):
                if field in inputs:
                    project_update.credential.inputs[field] = encrypt_field(project_update.credential, field)
        task = jobs.RunProjectUpdate()
        task.instance = project_update
        return task.build_env(project_update, private_data_dir)

    @pytest.mark.parametrize(
        'scm_url, origin, username, password',
        [
            ('https://git.example.com/org/repo.git', 'https://git.example.com', 'bob', 'secret'),
            ('http://git.example.com:8080/org/repo.git', 'http://git.example.com:8080', 'bob', 'secret'),
            ('https://[fd00::11]:8443/repo.git', 'https://[fd00::11]:8443', 'bob', 'secret'),
            ('https://al%40ice:p%40ss@git.example.com/repo.git', 'https://git.example.com', 'al@ice', 'p@ss'),
        ],
    )
    def test_git_credential_for_requirements(self, project_update, execution_environment, private_data_dir, mock_me, scm_url, origin, username, password):
        env = self.build_git_env(project_update, execution_environment, private_data_dir, scm_url, username='bob', password='secret')

        config = self.git_config(env)
        assert set(config) == {f'credential.{origin}.helper'}
        assert username in config[f'credential.{origin}.helper']
        assert env['ASCENDER_SCM_PASSWORD'] == password
        assert password not in config[f'credential.{origin}.helper']

        # some services take a token as the username, so neither may be shown on the job
        safe_env = jobs.build_safe_env(env)
        assert safe_env['ASCENDER_SCM_PASSWORD'] == HIDDEN_PASSWORD
        assert not [value for value in safe_env.values() if username in str(value)]

    @pytest.mark.parametrize(
        'scm_url, inputs',
        [
            ('https://git.example.com/repo.git', {}),
            ('https://git.example.com/repo.git', {'password': 'secret'}),
            ('git@git.example.com:org/repo.git', {'username': 'bob', 'password': 'secret'}),
            ('ssh://git@git.example.com/repo.git', {'username': 'bob', 'password': 'secret'}),
        ],
    )
    def test_no_git_credential_for_requirements(self, project_update, execution_environment, private_data_dir, mock_me, scm_url, inputs):
        env = self.build_git_env(project_update, execution_environment, private_data_dir, scm_url, **inputs)

        assert not [key for key in env if key.startswith('GIT_CONFIG')]
        assert 'ASCENDER_SCM_PASSWORD' not in env

    def test_git_credential_keeps_configured_git_config(self, project_update, execution_environment, private_data_dir, settings, mock_me):
        settings.ASCENDER_TASK_ENV = {'GIT_CONFIG_COUNT': 1, 'GIT_CONFIG_KEY_0': 'http.sslVerify', 'GIT_CONFIG_VALUE_0': 'false'}
        env = self.build_git_env(project_update, execution_environment, private_data_dir, 'https://git.example.com/r.git', username='bob', password='secret')

        config = self.git_config(env)
        assert len(config) == 2
        assert config['http.sslVerify'] == 'false'

    def test_git_accepts_the_credential_helper(self, project_update, execution_environment, private_data_dir, mock_me):
        password = 'p@s\'"$HOME %s\\n`x` w'
        env = self.build_git_env(project_update, execution_environment, private_data_dir, 'https://git.example.com/r.git', username='bob', password=password)

        def fill(url):
            git_env = {'PATH': os.environ['PATH'], 'HOME': private_data_dir, 'GIT_CONFIG_NOSYSTEM': '1', 'GIT_TERMINAL_PROMPT': '0'}
            git_env.update({k: v for k, v in env.items() if k.startswith('GIT_CONFIG_') or k == 'ASCENDER_SCM_PASSWORD'})
            return subprocess.run(['git', 'credential', 'fill'], input=f'url={url}\n\n', env=git_env, capture_output=True, text=True)

        lines = fill('https://git.example.com/other/role.git').stdout.splitlines()
        assert 'username=bob' in lines
        assert f'password={password}' in lines
        assert 'username=deploy' in fill('https://deploy@git.example.com/other/role.git').stdout.splitlines()
        for other in (
            'https://git.example.org/r.git',
            'http://git.example.com/r.git',
            'https://git.example.com:8443/r.git',
            'https://git.example.com.evil.test/r.git',
        ):
            result = fill(other)
            assert result.returncode != 0
            assert 'password=' not in result.stdout

    @pytest.mark.parametrize(
        'helper, username',
        [
            ('store --file={store}', 'deploy'),
            # gives no username, so the project's is used with it
            ('!f() {{ echo password=token; }}; f', 'bob'),
        ],
    )
    def test_git_credential_helper_of_the_user_comes_first(self, project_update, execution_environment, private_data_dir, settings, mock_me, helper, username):
        store = os.path.join(private_data_dir, 'store')
        with open(store, 'w') as f:
            f.write('https://deploy:token@git.example.com\n')
        settings.ASCENDER_TASK_ENV = {'GIT_CONFIG_COUNT': 1, 'GIT_CONFIG_KEY_0': 'credential.helper', 'GIT_CONFIG_VALUE_0': helper.format(store=store)}
        env = self.build_git_env(project_update, execution_environment, private_data_dir, 'https://git.example.com/r.git', username='bob', password='secret')

        git_env = {'PATH': os.environ['PATH'], 'HOME': private_data_dir, 'GIT_CONFIG_NOSYSTEM': '1', 'GIT_TERMINAL_PROMPT': '0'}
        git_env.update({k: v for k, v in env.items() if k.startswith('GIT_CONFIG_') or k == 'ASCENDER_SCM_PASSWORD'})
        result = subprocess.run(
            ['git', 'credential', 'fill'], input='url=https://git.example.com/role.git\n\n', env=git_env, capture_output=True, text=True, check=True
        )
        assert f'username={username}' in result.stdout.splitlines()
        assert 'password=token' in result.stdout.splitlines()


class TestInventoryUpdateCredentials(TestJobExecution):
    @pytest.fixture
    def inventory_update(self, execution_environment):
        return InventoryUpdate(pk=1, execution_environment=execution_environment, inventory_source=InventorySource(pk=1, inventory=Inventory(pk=1)))

    def test_source_without_credential(self, mocker, inventory_update, private_data_dir, mock_me):
        task = jobs.RunInventoryUpdate()
        task.instance = inventory_update
        inventory_update.source = 'ec2'
        inventory_update.get_cloud_credential = mocker.Mock(return_value=None)
        inventory_update.get_extra_credentials = mocker.Mock(return_value=[])

        private_data_files, ssh_key_data = task.build_private_data_files(inventory_update, private_data_dir)
        env = task.build_env(inventory_update, private_data_dir, private_data_files)

        assert 'AWS_ACCESS_KEY_ID' not in env
        assert 'AWS_SECRET_ACCESS_KEY' not in env

    def test_ec2_source(self, private_data_dir, inventory_update, mocker, mock_me):
        task = jobs.RunInventoryUpdate()
        task.instance = inventory_update
        aws = CredentialType.defaults['aws']()
        inventory_update.source = 'ec2'

        def get_cred():
            cred = Credential(pk=1, credential_type=aws, inputs={'username': 'bob', 'password': 'secret'})
            cred.inputs['password'] = encrypt_field(cred, 'password')
            return cred

        inventory_update.get_cloud_credential = get_cred
        inventory_update.get_extra_credentials = mocker.Mock(return_value=[])

        private_data_files, ssh_key_data = task.build_private_data_files(inventory_update, private_data_dir)
        env = task.build_env(inventory_update, private_data_dir, private_data_files)

        safe_env = build_safe_env(env)

        assert env['AWS_ACCESS_KEY_ID'] == 'bob'
        assert env['AWS_SECRET_ACCESS_KEY'] == 'secret'

        assert safe_env['AWS_SECRET_ACCESS_KEY'] == HIDDEN_PASSWORD

    def test_vmware_source(self, inventory_update, private_data_dir, mocker, mock_me):
        task = jobs.RunInventoryUpdate()
        task.instance = inventory_update
        vmware = CredentialType.defaults['vmware']()
        inventory_update.source = 'vmware'

        def get_cred():
            cred = Credential(pk=1, credential_type=vmware, inputs={'username': 'bob', 'password': 'secret', 'host': 'https://example.org'})
            cred.inputs['password'] = encrypt_field(cred, 'password')
            return cred

        inventory_update.get_cloud_credential = get_cred
        inventory_update.get_extra_credentials = mocker.Mock(return_value=[])

        private_data_files, ssh_key_data = task.build_private_data_files(inventory_update, private_data_dir)
        env = task.build_env(inventory_update, private_data_dir, private_data_files)

        safe_env = {}
        credentials = task.build_credentials_list(inventory_update)
        for credential in credentials:
            if credential:
                credential.credential_type.inject_credential(credential, env, safe_env, [], private_data_dir)

        (env["VMWARE_USER"] == "bob",)
        (env["VMWARE_PASSWORD"] == "secret",)
        (env["VMWARE_HOST"] == "https://example.org",)
        (env["VMWARE_VALIDATE_CERTS"] == "False",)

    def test_azure_rm_source_with_tenant(self, private_data_dir, inventory_update, mocker, mock_me):
        task = jobs.RunInventoryUpdate()
        task.instance = inventory_update
        azure_rm = CredentialType.defaults['azure_rm']()
        inventory_update.source = 'azure_rm'

        def get_cred():
            cred = Credential(
                pk=1,
                credential_type=azure_rm,
                inputs={
                    'client': 'some-client',
                    'secret': 'some-secret',
                    'tenant': 'some-tenant',
                    'subscription': 'some-subscription',
                    'cloud_environment': 'foobar',
                },
            )
            return cred

        inventory_update.get_cloud_credential = get_cred
        inventory_update.get_extra_credentials = mocker.Mock(return_value=[])

        private_data_files, ssh_key_data = task.build_private_data_files(inventory_update, private_data_dir)
        env = task.build_env(inventory_update, private_data_dir, private_data_files)

        safe_env = build_safe_env(env)

        assert env['AZURE_CLIENT_ID'] == 'some-client'
        assert env['AZURE_SECRET'] == 'some-secret'
        assert env['AZURE_TENANT'] == 'some-tenant'
        assert env['AZURE_SUBSCRIPTION_ID'] == 'some-subscription'
        assert env['AZURE_CLOUD_ENVIRONMENT'] == 'foobar'

        assert safe_env['AZURE_SECRET'] == HIDDEN_PASSWORD

    def test_azure_rm_source_with_password(self, private_data_dir, inventory_update, mocker, mock_me):
        task = jobs.RunInventoryUpdate()
        task.instance = inventory_update
        azure_rm = CredentialType.defaults['azure_rm']()
        inventory_update.source = 'azure_rm'

        def get_cred():
            cred = Credential(
                pk=1,
                credential_type=azure_rm,
                inputs={'subscription': 'some-subscription', 'username': 'bob', 'password': 'secret', 'cloud_environment': 'foobar'},
            )
            return cred

        inventory_update.get_cloud_credential = get_cred
        inventory_update.get_extra_credentials = mocker.Mock(return_value=[])

        private_data_files, ssh_key_data = task.build_private_data_files(inventory_update, private_data_dir)
        env = task.build_env(inventory_update, private_data_dir, private_data_files)

        safe_env = build_safe_env(env)

        assert env['AZURE_SUBSCRIPTION_ID'] == 'some-subscription'
        assert env['AZURE_AD_USER'] == 'bob'
        assert env['AZURE_PASSWORD'] == 'secret'
        assert env['AZURE_CLOUD_ENVIRONMENT'] == 'foobar'

        assert safe_env['AZURE_PASSWORD'] == HIDDEN_PASSWORD

    @pytest.mark.parametrize("cred_env_var", ['GCE_CREDENTIALS_FILE_PATH', 'GOOGLE_APPLICATION_CREDENTIALS'])
    def test_gce_source(self, cred_env_var, inventory_update, private_data_dir, mocker, mock_me):
        task = jobs.RunInventoryUpdate()
        task.instance = inventory_update
        gce = CredentialType.defaults['gce']()
        inventory_update.source = 'gce'

        def get_cred():
            cred = Credential(pk=1, credential_type=gce, inputs={'username': 'bob', 'project': 'some-project', 'ssh_key_data': self.EXAMPLE_PRIVATE_KEY})
            cred.inputs['ssh_key_data'] = encrypt_field(cred, 'ssh_key_data')
            return cred

        inventory_update.get_cloud_credential = get_cred
        inventory_update.get_extra_credentials = mocker.Mock(return_value=[])

        def run(expected_gce_zone):
            private_data_files, ssh_key_data = task.build_private_data_files(inventory_update, private_data_dir)
            env = task.build_env(inventory_update, private_data_dir, private_data_files)
            safe_env = {}
            credentials = task.build_credentials_list(inventory_update)
            for credential in credentials:
                if credential:
                    credential.credential_type.inject_credential(credential, env, safe_env, [], private_data_dir)

            assert env['GCE_ZONE'] == expected_gce_zone
            json_data = json.load(open(env[cred_env_var], 'rb'))
            assert json_data['type'] == 'service_account'
            assert json_data['private_key'] == self.EXAMPLE_PRIVATE_KEY
            assert json_data['client_email'] == 'bob'
            assert json_data['project_id'] == 'some-project'

    def test_openstack_source(self, inventory_update, private_data_dir, mocker, mock_me):
        task = jobs.RunInventoryUpdate()
        task.instance = inventory_update
        openstack = CredentialType.defaults['openstack']()
        inventory_update.source = 'openstack'

        def get_cred():
            cred = Credential(
                pk=1,
                credential_type=openstack,
                inputs={'username': 'bob', 'password': 'secret', 'project': 'tenant-name', 'host': 'https://keystone.example.org'},
            )
            cred.inputs['ssh_key_data'] = ''
            cred.inputs['ssh_key_data'] = encrypt_field(cred, 'ssh_key_data')
            return cred

        inventory_update.get_cloud_credential = get_cred
        inventory_update.get_extra_credentials = mocker.Mock(return_value=[])

        private_data_files, ssh_key_data = task.build_private_data_files(inventory_update, private_data_dir)
        env = task.build_env(inventory_update, private_data_dir, private_data_files)

        path = to_host_path(env['OS_CLIENT_CONFIG_FILE'], private_data_dir)
        shade_config = open(path, 'r').read()
        assert (
            '\n'.join(
                [
                    'clouds:',
                    '  devstack:',
                    '    auth:',
                    '      auth_url: https://keystone.example.org',
                    '      password: secret',
                    '      project_name: tenant-name',
                    '      username: bob',
                    '',
                ]
            )
            in shade_config
        )

    def test_satellite6_source(self, inventory_update, private_data_dir, mocker, mock_me):
        task = jobs.RunInventoryUpdate()
        task.instance = inventory_update
        satellite6 = CredentialType.defaults['satellite6']()
        inventory_update.source = 'satellite6'

        def get_cred():
            cred = Credential(pk=1, credential_type=satellite6, inputs={'username': 'bob', 'password': 'secret', 'host': 'https://example.org'})
            cred.inputs['password'] = encrypt_field(cred, 'password')
            return cred

        inventory_update.get_cloud_credential = get_cred
        inventory_update.get_extra_credentials = mocker.Mock(return_value=[])

        private_data_files, ssh_key_data = task.build_private_data_files(inventory_update, private_data_dir)
        env = task.build_env(inventory_update, private_data_dir, private_data_files)
        safe_env = build_safe_env(env)

        assert env["FOREMAN_SERVER"] == "https://example.org"
        assert env["FOREMAN_USER"] == "bob"
        assert env["FOREMAN_PASSWORD"] == "secret"
        assert safe_env["FOREMAN_PASSWORD"] == HIDDEN_PASSWORD

    @pytest.mark.parametrize('verify', [True, False])
    def test_tower_source(self, verify, inventory_update, private_data_dir, mocker, mock_me):
        task = jobs.RunInventoryUpdate()
        task.instance = inventory_update
        tower = CredentialType.defaults['ascender']()
        inventory_update.source = 'ascender'
        inputs = {'host': 'https://tower.example.org', 'username': 'bob', 'password': 'secret', 'verify_ssl': verify}

        def get_cred():
            cred = Credential(pk=1, credential_type=tower, inputs=inputs)
            cred.inputs['password'] = encrypt_field(cred, 'password')
            return cred

        inventory_update.get_cloud_credential = get_cred
        inventory_update.get_extra_credentials = mocker.Mock(return_value=[])

        env = task.build_env(inventory_update, private_data_dir)

        safe_env = build_safe_env(env)

        assert env['CONTROLLER_HOST'] == 'https://tower.example.org'
        assert env['CONTROLLER_USERNAME'] == 'bob'
        assert env['CONTROLLER_PASSWORD'] == 'secret'
        if verify:
            assert env['CONTROLLER_VERIFY_SSL'] == 'True'
        else:
            assert env['CONTROLLER_VERIFY_SSL'] == 'False'
        assert safe_env['CONTROLLER_PASSWORD'] == HIDDEN_PASSWORD

    def test_tower_source_ssl_verify_empty(self, inventory_update, private_data_dir, mocker, mock_me):
        task = jobs.RunInventoryUpdate()
        task.instance = inventory_update
        tower = CredentialType.defaults['ascender']()
        inventory_update.source = 'ascender'
        inputs = {
            'host': 'https://tower.example.org',
            'username': 'bob',
            'password': 'secret',
        }

        def get_cred():
            cred = Credential(pk=1, credential_type=tower, inputs=inputs)
            cred.inputs['password'] = encrypt_field(cred, 'password')
            return cred

        inventory_update.get_cloud_credential = get_cred
        inventory_update.get_extra_credentials = mocker.Mock(return_value=[])

        env = task.build_env(inventory_update, private_data_dir)
        safe_env = {}
        credentials = task.build_credentials_list(inventory_update)
        for credential in credentials:
            if credential:
                credential.credential_type.inject_credential(credential, env, safe_env, [], private_data_dir)

        assert env['TOWER_VERIFY_SSL'] == 'False'

    def test_awx_task_env(self, inventory_update, private_data_dir, settings, mocker, mock_me):
        task = jobs.RunInventoryUpdate()
        task.instance = inventory_update
        gce = CredentialType.defaults['gce']()
        inventory_update.source = 'gce'

        def get_cred():
            cred = Credential(
                pk=1,
                credential_type=gce,
                inputs={
                    'username': 'bob',
                    'project': 'some-project',
                },
            )
            return cred

        inventory_update.get_cloud_credential = get_cred
        inventory_update.get_extra_credentials = mocker.Mock(return_value=[])
        settings.ASCENDER_TASK_ENV = {'FOO': 'BAR'}

        private_data_files, ssh_key_data = task.build_private_data_files(inventory_update, private_data_dir)
        env = task.build_env(inventory_update, private_data_dir, private_data_files)

        assert env['FOO'] == 'BAR'


def test_os_open_oserror():
    with pytest.raises(OSError):
        os.open('this_file_does_not_exist', os.O_RDONLY)


def test_fcntl_ioerror():
    with pytest.raises(OSError):
        fcntl.lockf(99999, fcntl.LOCK_EX)


@mock.patch('os.open')
@mock.patch('ascender.main.tasks.jobs.logger')
def test_acquire_lock_open_fail_logged(logger, os_open, mock_me):
    err = OSError()
    err.errno = 3
    err.strerror = 'dummy message'

    instance = mock.Mock()
    instance.get_lock_file.return_value = 'this_file_does_not_exist'

    os_open.side_effect = err

    ProjectUpdate = jobs.RunProjectUpdate()

    with pytest.raises(OSError):
        ProjectUpdate.acquire_lock(instance)
    logger.error.assert_called_with("I/O error({0}) while trying to open lock file [{1}]: {2}".format(3, 'this_file_does_not_exist', 'dummy message'))


@mock.patch('os.open')
@mock.patch('os.close')
@mock.patch('ascender.main.tasks.jobs.logger')
@mock.patch('fcntl.lockf')
def test_acquire_lock_acquisition_fail_logged(fcntl_lockf, logger, os_close, os_open, mock_me):
    err = IOError()
    err.errno = 3
    err.strerror = 'dummy message'

    instance = mock.Mock()
    instance.get_lock_file.return_value = 'this_file_does_not_exist'
    instance.cancel_flag = False

    os_open.return_value = 3

    fcntl_lockf.side_effect = err

    ProjectUpdate = jobs.RunProjectUpdate()
    with pytest.raises(IOError):
        ProjectUpdate.acquire_lock(instance)
    os_close.assert_called_with(3)
    logger.error.assert_called_with("I/O error({0}) while trying to acquire lock on file [{1}]: {2}".format(3, 'this_file_does_not_exist', 'dummy message'))


@mock.patch('os.open')
@mock.patch('os.close')
@mock.patch('fcntl.lockf')
def test_acquire_lock_returns_false_on_cancel(fcntl_lockf, os_close, os_open, mock_me):
    """acquire_lock returns False and cleans up fd when cancel_flag is set while waiting."""
    import errno

    err = IOError()
    err.errno = errno.EAGAIN
    err.strerror = 'Resource temporarily unavailable'

    os_open.return_value = 3
    fcntl_lockf.side_effect = err

    task = jobs.RunProjectUpdate()
    instance = mock.Mock()
    instance.get_lock_file.return_value = '/tmp/test.lock'
    instance.cancel_flag = True
    instance.id = 42
    task.instance = instance

    result = task.acquire_lock(instance)
    assert result is False
    assert task.lock_fd is None
    os_close.assert_called_with(3)


@mock.patch('os.open')
@mock.patch('os.close')
@mock.patch('fcntl.lockf')
@mock.patch('ascender.main.tasks.jobs.signal_callback', return_value=True)
def test_acquire_lock_returns_false_on_signal(signal_cb, fcntl_lockf, os_close, os_open, mock_me):
    """acquire_lock returns False and cleans up fd when signal_callback returns True."""
    import errno

    err = IOError()
    err.errno = errno.EAGAIN
    err.strerror = 'Resource temporarily unavailable'

    os_open.return_value = 5
    fcntl_lockf.side_effect = err

    task = jobs.RunProjectUpdate()
    instance = mock.Mock()
    instance.get_lock_file.return_value = '/tmp/test.lock'
    instance.cancel_flag = False
    instance.id = 99
    task.instance = instance

    result = task.acquire_lock(instance)
    assert result is False
    assert task.lock_fd is None
    os_close.assert_called_with(5)


@mock.patch('os.open')
@mock.patch('os.close')
@mock.patch('fcntl.lockf')
def test_acquire_lock_returns_true_on_success(fcntl_lockf, os_close, os_open, mock_me):
    """acquire_lock returns True when lock is acquired successfully."""
    os_open.return_value = 7
    # lockf succeeds (no exception)
    fcntl_lockf.return_value = None

    task = jobs.RunProjectUpdate()
    instance = mock.Mock()
    instance.get_lock_file.return_value = '/tmp/test.lock'
    task.instance = instance

    result = task.acquire_lock(instance)
    assert result is True
    assert task.lock_fd == 7


def test_sync_and_copy_returns_on_cancel(mock_me):
    """sync_and_copy returns gracefully when acquire_lock fails due to cancel."""
    task = jobs.RunJob()
    task.instance = mock.Mock()
    task.instance.id = 1
    task.instance.cancel_flag = True

    project = mock.Mock()
    project.id = 10

    with mock.patch.object(task, 'acquire_lock', return_value=False):
        # Should return without raising
        result = task.sync_and_copy(project, '/tmp/pdd')
        assert result is None


def test_sync_and_copy_raises_on_signal_interrupt(mock_me):
    """sync_and_copy raises RuntimeError when acquire_lock fails due to signal (not cancel)."""
    task = jobs.RunJob()
    task.instance = mock.Mock()
    task.instance.id = 1
    task.instance.cancel_flag = False

    project = mock.Mock()
    project.id = 10

    with mock.patch.object(task, 'acquire_lock', return_value=False):
        with pytest.raises(RuntimeError, match='Could not acquire lock for project 10'):
            task.sync_and_copy(project, '/tmp/pdd')


@pytest.mark.parametrize(
    'kwargs,expected_flag',
    [
        ({}, fcntl.LOCK_EX | fcntl.LOCK_NB),  # default is exclusive
        ({'exclusive': False}, fcntl.LOCK_SH | fcntl.LOCK_NB),
    ],
)
@mock.patch('os.open')
@mock.patch('fcntl.lockf')
def test_acquire_lock_flag(fcntl_lockf, os_open, mock_me, kwargs, expected_flag):
    """acquire_lock passes the correct fcntl flag based on the exclusive parameter."""
    instance = mock.Mock()
    instance.get_lock_file.return_value = '/fake/path.lock'
    os_open.return_value = 3

    task = jobs.RunProjectUpdate()
    task.acquire_lock(instance, **kwargs)

    assert fcntl_lockf.call_args[0][1] == expected_flag


# Each entry: (sync_needs, has_pk, expected exclusive= sequence, expected refresh_from_db count)
# - copy-only path: refresh once under LOCK_SH
# - upgrade path: refresh under LOCK_SH and again under LOCK_EX (POSIX locks cannot
#   be upgraded atomically, so state may change in the gap between releasing SH and
#   acquiring EX)
# - pk=None cases: refresh_from_db is skipped (unsaved model instances used in some tests)
@pytest.mark.parametrize(
    'sync_needs,has_pk,expected_exclusive_seq,expected_refresh_count',
    [
        ([], True, [False], 1),  # copy-only: shared lock, refresh once
        (['update_git'], True, [False, True], 2),  # upgrade path: refresh under SH and EX
        ([], False, [False], 0),  # copy-only, no pk: refresh skipped
        (['update_git'], False, [False, True], 0),  # upgrade path, no pk: refresh skipped
    ],
)
@mock.patch('ascender.main.tasks.jobs.BaseTask.release_lock')
@mock.patch('ascender.main.tasks.jobs.BaseTask.acquire_lock', return_value=True)
@mock.patch('ascender.main.tasks.jobs.SourceControlMixin.sync_and_copy_without_lock')
@mock.patch('ascender.main.tasks.jobs.SourceControlMixin.get_sync_needs')
def test_sync_and_copy_lock_behavior(
    get_sync_needs, sync_without_lock, acquire_lock, release_lock, mock_me, sync_needs, has_pk, expected_exclusive_seq, expected_refresh_count
):
    """sync_and_copy acquires LOCK_SH first, upgrading to LOCK_EX only when a sync is needed.
    project.refresh_from_db() is called after each lock acquisition to ensure current DB state,
    but only when the project has a pk (i.e. is persisted to the database)."""
    get_sync_needs.return_value = sync_needs

    project = mock.Mock()
    project.pk = 1 if has_pk else None
    project.get_reason_if_failed.return_value = None
    project.scm_type = 'git'
    project.scm_branch = 'main'

    task = jobs.RunJob()
    task.instance = mock.Mock()
    task.instance.id = 1
    task.update_model = mock.Mock(return_value=task.instance)

    task.sync_and_copy(project, '/fake/private_data_dir')

    assert acquire_lock.call_count == len(expected_exclusive_seq)
    for i, exclusive in enumerate(expected_exclusive_seq):
        assert acquire_lock.call_args_list[i] == mock.call(project, task.instance.id, exclusive=exclusive)
    assert release_lock.call_count == len(expected_exclusive_seq)
    assert project.refresh_from_db.call_count == expected_refresh_count


@mock.patch('ascender.main.tasks.jobs.BaseTask.release_lock')
@mock.patch('ascender.main.tasks.jobs.BaseTask.acquire_lock')
@mock.patch('ascender.main.tasks.jobs.SourceControlMixin.sync_and_copy_without_lock')
@mock.patch('ascender.main.tasks.jobs.SourceControlMixin.get_sync_needs')
def test_sync_and_copy_get_sync_needs_called_under_shared_lock(get_sync_needs, sync_without_lock, acquire_lock, release_lock, mock_me):
    """get_sync_needs is called after acquiring LOCK_SH, not before any lock."""
    call_order = []
    acquire_lock.side_effect = lambda *a, **kw: call_order.append('acquire') or True
    get_sync_needs.side_effect = lambda *a, **kw: call_order.append('get_sync_needs') or []

    project = mock.Mock()
    project.get_reason_if_failed.return_value = None
    project.scm_type = 'git'
    project.scm_branch = 'main'

    task = jobs.RunJob()
    task.instance = mock.Mock()
    task.instance.id = 1
    task.update_model = mock.Mock(return_value=task.instance)

    task.sync_and_copy(project, '/fake/private_data_dir')

    assert call_order[0] == 'acquire', 'lock must be acquired before get_sync_needs is called'
    assert call_order[1] == 'get_sync_needs'


@mock.patch('ascender.main.tasks.jobs.BaseTask.release_lock')
@mock.patch('ascender.main.tasks.jobs.SourceControlMixin.sync_and_copy_without_lock')
@mock.patch('ascender.main.tasks.jobs.SourceControlMixin.get_sync_needs', return_value=['update_git'])
def test_sync_and_copy_canceled_during_lock_upgrade(get_sync_needs, sync_without_lock, release_lock, mock_me):
    """If the job is canceled while waiting to upgrade from LOCK_SH to LOCK_EX,
    sync_and_copy returns gracefully without running the sync."""
    task = jobs.RunJob()
    task.instance = mock.Mock()
    task.instance.id = 1
    task.instance.cancel_flag = True
    task.update_model = mock.Mock(return_value=task.instance)

    project = mock.Mock()
    project.pk = 1
    project.id = 10

    # Shared acquire succeeds; exclusive re-acquire fails due to cancel
    with mock.patch('ascender.main.tasks.jobs.BaseTask.acquire_lock', side_effect=[True, False]):
        result = task.sync_and_copy(project, '/fake/private_data_dir')

    assert result is None
    sync_without_lock.assert_not_called()


def _make_sync_and_copy_task(lock_fd=7):
    """RunJob wired up for sync_and_copy tests, with acquire_lock faked to set lock_fd."""
    task = jobs.RunJob()
    task.instance = mock.Mock()
    task.instance.id = 1
    task.update_model = mock.Mock(return_value=task.instance)

    def fake_acquire(project, unified_job_id=None, exclusive=True):
        task.lock_fd = lock_fd
        return True

    return task, fake_acquire


@mock.patch('fcntl.lockf')
@mock.patch('ascender.main.tasks.jobs.BaseTask.release_lock')
@mock.patch('ascender.main.tasks.jobs.SourceControlMixin.sync_and_copy_without_lock')
@mock.patch('ascender.main.tasks.jobs.SourceControlMixin.get_sync_needs', side_effect=[['update_git'], []])
def test_sync_and_copy_downgrades_lock_when_sync_done_elsewhere(get_sync_needs, sync_without_lock, release_lock, fcntl_lockf, mock_me):
    """If the re-check under LOCK_EX finds the sync already done by another process,
    the lock is downgraded in place to LOCK_SH so concurrent copies are not serialized."""
    project = mock.Mock()
    project.pk = 1
    project.get_reason_if_failed.return_value = None
    project.scm_type = 'git'
    project.scm_branch = 'main'

    task, fake_acquire = _make_sync_and_copy_task(lock_fd=7)
    with mock.patch('ascender.main.tasks.jobs.BaseTask.acquire_lock', side_effect=fake_acquire):
        task.sync_and_copy(project, '/fake/private_data_dir')

    fcntl_lockf.assert_called_once_with(7, fcntl.LOCK_SH)
    sync_without_lock.assert_called_once()


@mock.patch('fcntl.lockf')
@mock.patch('ascender.main.tasks.jobs.BaseTask.release_lock')
@mock.patch('ascender.main.tasks.jobs.SourceControlMixin.sync_and_copy_without_lock')
@mock.patch('ascender.main.tasks.jobs.SourceControlMixin.get_sync_needs', side_effect=[['update_git'], ['update_git']])
def test_sync_and_copy_no_downgrade_when_sync_still_needed(get_sync_needs, sync_without_lock, release_lock, fcntl_lockf, mock_me):
    """If the re-check under LOCK_EX still reports a needed sync, the exclusive lock is kept."""
    project = mock.Mock()
    project.pk = 1
    project.get_reason_if_failed.return_value = None
    project.scm_type = 'git'
    project.scm_branch = 'main'

    task, fake_acquire = _make_sync_and_copy_task(lock_fd=7)
    with mock.patch('ascender.main.tasks.jobs.BaseTask.acquire_lock', side_effect=fake_acquire):
        task.sync_and_copy(project, '/fake/private_data_dir')

    fcntl_lockf.assert_not_called()
    sync_without_lock.assert_called_once()


@mock.patch('os.close')
@mock.patch('fcntl.lockf')
def test_release_lock_clears_fd_on_error(fcntl_lockf, os_close, mock_me):
    """A failed unlock closes the fd and clears lock_fd, so a later release_lock
    (e.g. from a finally clause) is a no-op instead of acting on a stale descriptor."""
    err = IOError()
    err.errno = 5
    err.strerror = 'dummy message'
    fcntl_lockf.side_effect = err

    task = jobs.RunProjectUpdate()
    task.lock_fd = 3
    project = mock.Mock()
    project.get_lock_file.return_value = '/tmp/test.lock'

    with pytest.raises(IOError):
        task.release_lock(project)
    os_close.assert_called_once_with(3)
    assert task.lock_fd is None

    # second call must be a no-op, not EBADF on the closed fd
    fcntl_lockf.reset_mock()
    task.release_lock(project)
    fcntl_lockf.assert_not_called()


@mock.patch('os.open')
@mock.patch('os.close')
@mock.patch('fcntl.lockf')
def test_acquire_lock_clears_fd_on_error(fcntl_lockf, os_close, os_open, mock_me):
    """A non-retryable lockf failure closes the fd and clears lock_fd, so a later
    release_lock (e.g. from a finally clause) does not act on a stale descriptor."""
    err = IOError()
    err.errno = 5
    err.strerror = 'dummy message'

    instance = mock.Mock()
    instance.get_lock_file.return_value = '/tmp/test.lock'
    os_open.return_value = 3
    fcntl_lockf.side_effect = err

    task = jobs.RunProjectUpdate()
    with pytest.raises(IOError):
        task.acquire_lock(instance)
    os_close.assert_called_once_with(3)
    assert task.lock_fd is None


def test_project_update_post_run_hook_skips_release_when_no_lock(mock_me):
    """post_run_hook does not call release_lock when lock_fd is None (lock was never acquired)."""
    task = jobs.RunProjectUpdate()
    task.lock_fd = None
    task.runner_callback = mock.Mock()
    task.runner_callback.playbook_new_revision = None
    task.job_private_data_dir = None

    instance = mock.Mock()
    instance.launch_type = 'manual'
    instance.job_type = 'run'
    instance.job_tags = ''
    instance.get_cache_path.return_value = '/tmp/nonexistent_cache_path'

    with mock.patch('os.path.exists', return_value=False):
        task.post_run_hook(instance, 'failed')

    # release_lock should never have been called
    assert task.lock_fd is None


@pytest.mark.parametrize('injector_cls', [cls for cls in ManagedCredentialType.registry.values() if cls.injectors])
def test_managed_injector_redaction(injector_cls):
    """See ascender.main.models.inventory.PluginFileInjector._get_shared_env
    The ordering within ascender.main.tasks.jobs.BaseTask and contract with build_env
    requires that all managed injectors are safely redacted by the
    static method build_safe_env without having to employ the safe namespace
    as in inject_credential

    This test enforces that condition uniformly to prevent password leakages
    """
    secrets = set()
    for element in injector_cls.inputs.get('fields', []):
        if element.get('secret', False):
            secrets.add(element['id'])
    env = {}
    for env_name, template in injector_cls.injectors.get('env', {}).items():
        for secret_field_name in secrets:
            if secret_field_name in template:
                env[env_name] = 'very_secret_value'
    assert 'very_secret_value' not in str(build_safe_env(env))


def test_job_run_no_ee(mock_me, mock_create_partition, mocker):
    org = Organization(pk=1)
    proj = Project(pk=1, organization=org)
    job = Job(project=proj, organization=org, inventory=Inventory(pk=1))
    job.execution_environment = None
    task = jobs.RunJob()
    task.instance = job
    task.update_model = mock.Mock(return_value=job)
    mocker.patch.object(task.model.objects, 'get', return_value=job)

    with mock.patch('ascender.main.tasks.jobs.shutil.copytree'):
        with pytest.raises(RuntimeError) as e:
            task.pre_run_hook(job, private_data_dir)

    update_model_call = task.update_model.call_args[1]
    assert update_model_call['status'] == 'error'
    assert 'Job could not start because no Execution Environment could be found' in str(e.value)


def test_project_update_no_ee(mock_me):
    org = Organization(pk=1)
    proj = Project(pk=1, organization=org)
    project_update = ProjectUpdate(pk=1, project=proj, scm_type='git')
    project_update.execution_environment = None
    task = jobs.RunProjectUpdate()
    task.instance = project_update

    with pytest.raises(RuntimeError) as e:
        task.build_env(job, {})

    assert 'The ProjectUpdate could not run because there is no Execution Environment' in str(e.value)


@pytest.mark.parametrize(
    'work_unit_data, expected_function_call',
    [
        [
            # if (extra_data is None): continue
            {
                'zpdFi4BX': {
                    'ExtraData': None,
                }
            },
            False,
        ],
        [
            # Extra data is a string and StateName is None
            {
                "y4NgMKKW": {
                    "ExtraData": "Unknown WorkType",
                }
            },
            False,
        ],
        [
            # Extra data is a string and StateName in RECEPTOR_ACTIVE_STATES
            {
                "y4NgMKKW": {
                    "ExtraData": "Unknown WorkType",
                    "StateName": "Running",
                }
            },
            False,
        ],
        [
            # Extra data is a string and StateName not in RECEPTOR_ACTIVE_STATES
            {
                "y4NgMKKW": {
                    "ExtraData": "Unknown WorkType",
                    "StateName": "Succeeded",
                }
            },
            True,
        ],
        [
            # Extra data is a dict but RemoteWorkType is not ansible-runner
            {
                "y4NgMKKW": {
                    'ExtraData': {
                        'RemoteWorkType': 'not-ansible-runner',
                    },
                }
            },
            False,
        ],
        [
            # Extra data is a dict and its an ansible-runner but we have no params
            {
                'zpdFi4BX': {
                    'ExtraData': {
                        'RemoteWorkType': 'ansible-runner',
                    },
                }
            },
            False,
        ],
        [
            # Extra data is a dict and its an ansible-runner but params is not --worker-info
            {
                'zpdFi4BX': {
                    'ExtraData': {'RemoteWorkType': 'ansible-runner', 'RemoteParams': {'params': '--not-worker-info'}},
                }
            },
            False,
        ],
        [
            # Extra data is a dict and its an ansible-runner but params starts without cleanup
            {
                'zpdFi4BX': {
                    'ExtraData': {'RemoteWorkType': 'ansible-runner', 'RemoteParams': {'params': 'not cleanup stuff'}},
                }
            },
            False,
        ],
        [
            # Extra data is a dict and its an ansible-runner w/ params but still running
            {
                'zpdFi4BX': {
                    'ExtraData': {'RemoteWorkType': 'ansible-runner', 'RemoteParams': {'params': '--worker-info'}},
                    "StateName": "Running",
                }
            },
            False,
        ],
        [
            # Extra data is a dict and its an ansible-runner w/ params and completed
            {
                'zpdFi4BX': {
                    'ExtraData': {'RemoteWorkType': 'ansible-runner', 'RemoteParams': {'params': '--worker-info'}},
                    "StateName": "Succeeded",
                }
            },
            True,
        ],
    ],
)
def test_administrative_workunit_reaper(work_unit_data, expected_function_call):
    # Mock the get_receptor_ctl call and let it return a dummy object
    # It does not matter what file name we return as the socket because we won't actually call receptor (unless something is broken)
    with mock.patch('ascender.main.tasks.receptor.get_receptor_ctl') as mock_get_receptor_ctl:
        mock_get_receptor_ctl.return_value = ReceptorControl('/var/run/ascender-receptor/receptor.sock')
        with mock.patch('receptorctl.socket_interface.ReceptorControl.simple_command') as simple_command:
            receptor.administrative_workunit_reaper(work_list=work_unit_data)

    if expected_function_call:
        simple_command.assert_called()
    else:
        simple_command.assert_not_called()


def _source_control_project(revision='abc123'):
    project = mock.Mock()
    project.get_project_path.return_value = '/projects/_8__demo'
    project.get_cache_path.return_value = '/projects/.__awx_cache/_8__demo'
    project.scm_type = 'git'
    project.scm_branch = 'main'
    project.scm_revision = revision
    project.cache_id = revision
    return project


# (task class, dependency project update present, revision checked out on disk, expected sync needs)
@pytest.mark.parametrize(
    'task_class,has_dependency,local_revision,expected',
    [
        (jobs.RunInventoryUpdate, False, 'abc123', ['update_git', 'install_roles', 'install_collections']),
        (jobs.RunInventoryUpdate, True, 'abc123', []),
        (jobs.RunInventoryUpdate, True, 'old456', ['update_git', 'install_roles', 'install_collections']),
        (jobs.RunJob, False, 'abc123', []),
        (jobs.RunJob, False, 'old456', ['update_git', 'install_roles', 'install_collections']),
    ],
)
@mock.patch.object(jobs.RunProjectUpdate, 'recorded_requirements_generation', return_value=0)
@mock.patch('ascender.main.tasks.jobs.os.path.exists', return_value=True)
@mock.patch('ascender.main.tasks.jobs.git.Repo')
def test_get_sync_needs_reuses_dependency_project_update(repo, path_exists, recorded_generation, task_class, has_dependency, local_revision, expected):
    repo.return_value.head.commit.hexsha = local_revision
    task = task_class()
    task.instance = mock.Mock(spec=InventoryUpdate if task_class is jobs.RunInventoryUpdate else Job)
    dependency = mock.Mock(spec=ProjectUpdate) if has_dependency else None

    with mock.patch.object(jobs.SourceControlMixin, 'get_dependency_project_update', return_value=dependency):
        assert task.get_sync_needs(_source_control_project()) == expected


def test_get_dependency_project_update_is_none_for_jobs():
    task = jobs.RunJob()
    task.instance = mock.Mock(spec=Job)

    assert task.get_dependency_project_update(_source_control_project()) is None


@mock.patch('ascender.main.tasks.jobs.RunProjectUpdate.make_local_copy')
@mock.patch('ascender.main.tasks.jobs.SourceControlMixin.get_sync_needs', return_value=[])
def test_sync_and_copy_without_lock_links_reused_dependency(get_sync_needs, make_local_copy):
    """An inventory update that reuses its dependency's sync points source_project_update at it."""
    project = _source_control_project()
    dependency = mock.Mock(spec=ProjectUpdate)
    task = jobs.RunInventoryUpdate()
    task.instance = mock.Mock(spec=InventoryUpdate)
    task.instance.pk = 42
    task.update_model = mock.Mock(return_value=task.instance)

    with mock.patch.object(jobs.SourceControlMixin, 'get_dependency_project_update', return_value=dependency):
        task.sync_and_copy_without_lock(project, '/fake/private_data_dir')

    task.update_model.assert_called_once_with(42, scm_revision='abc123', source_project_update=dependency)
    make_local_copy.assert_called_once_with(project, '/fake/private_data_dir')


@mock.patch('ascender.main.tasks.jobs.RunProjectUpdate.make_local_copy')
@mock.patch('ascender.main.tasks.jobs.SourceControlMixin.get_sync_needs', return_value=[])
def test_sync_and_copy_without_lock_job_sets_only_revision(get_sync_needs, make_local_copy):
    project = _source_control_project()
    task = jobs.RunJob()
    task.instance = mock.Mock(spec=Job)
    task.instance.pk = 7
    task.update_model = mock.Mock(return_value=task.instance)

    task.sync_and_copy_without_lock(project, '/fake/private_data_dir')

    task.update_model.assert_called_once_with(7, scm_revision='abc123')


REQ_HASH = 'a' * 64
OTHER_HASH = 'b' * 64


def _make_tree(root, files):
    for relpath, content in files.items():
        path = os.path.join(root, relpath)
        os.makedirs(os.path.dirname(path), exist_ok=True)
        with open(path, 'w') as f:
            f.write(content)


class TestClearProjectCacheReqcache:
    def test_reqcache_entries_preserved(self, tmp_path):
        for entry in ('abc123', f'reqcache_{REQ_HASH}', f'reqcache_{OTHER_HASH}', 'old_revision', 'stage'):
            (tmp_path / entry).mkdir()

        jobs.RunProjectUpdate.clear_project_cache(str(tmp_path), 'abc123')

        assert set(os.listdir(tmp_path)) == {'abc123', 'stage', f'reqcache_{REQ_HASH}', f'reqcache_{OTHER_HASH}'}

    def test_leftover_temp_dirs_removed(self, tmp_path):
        (tmp_path / 'keep').mkdir()
        (tmp_path / '.~~delete~~reqcache_tmp_x').mkdir()

        jobs.RunProjectUpdate.clear_project_cache(str(tmp_path), 'keep')

        assert os.listdir(tmp_path) == ['keep']

    def test_evicts_least_recently_used_when_over_limit(self, tmp_path):
        (tmp_path / 'current').mkdir()
        for i in range(12):
            entry = tmp_path / f'reqcache_{i:064x}'
            entry.mkdir()
            os.utime(entry, (1000 + i, 1000 + i))

        jobs.RunProjectUpdate.clear_project_cache(str(tmp_path), 'current', max_reqcache=10)

        remaining = set(os.listdir(tmp_path))
        assert f'reqcache_{0:064x}' not in remaining
        assert f'reqcache_{1:064x}' not in remaining
        assert len([e for e in remaining if e.startswith('reqcache_')]) == 10

    @pytest.mark.parametrize('referenced_by', ['stage', 'current'])
    def test_eviction_protects_reqcache_of_kept_directories(self, tmp_path, referenced_by):
        """Neither the reqcache this update reused nor the one the kept revision relies on may go"""
        (tmp_path / 'current').mkdir()
        (tmp_path / 'stage').mkdir()
        oldest = f'{0:064x}'
        (tmp_path / referenced_by / '.requirements_hash').write_text(oldest)
        for i in range(12):
            entry = tmp_path / f'reqcache_{i:064x}'
            entry.mkdir()
            os.utime(entry, (1000 + i, 1000 + i))

        jobs.RunProjectUpdate.clear_project_cache(str(tmp_path), 'current', max_reqcache=10)

        remaining = set(os.listdir(tmp_path))
        assert f'reqcache_{oldest}' in remaining
        # the next two oldest are evicted instead, keeping the count at the limit
        assert f'reqcache_{1:064x}' not in remaining
        assert f'reqcache_{2:064x}' not in remaining
        assert len([e for e in remaining if e.startswith('reqcache_')]) == 10


class TestReadRequirementsHash:
    @pytest.mark.parametrize(
        'content,expected',
        [
            (REQ_HASH, REQ_HASH),
            (REQ_HASH + '\n', REQ_HASH),
            ('', None),
            ('../../etc', None),
            ('A' * 64, None),
        ],
    )
    def test_only_hex_digests_accepted(self, tmp_path, content, expected):
        (tmp_path / '.requirements_hash').write_text(content)
        assert jobs.RunProjectUpdate.read_requirements_hash(str(tmp_path)) == expected

    def test_missing_file(self, tmp_path):
        assert jobs.RunProjectUpdate.read_requirements_hash(str(tmp_path)) is None


class TestSyncRequirementsCache:
    def _promoted_stage(self, tmp_path, req_hash=REQ_HASH, files=None):
        cache_path = tmp_path / 'rev1'
        _make_tree(str(cache_path), files if files is not None else {'requirements_collections/ansible_collections/ns/coll/MANIFEST.json': '{}'})
        cache_path.mkdir(exist_ok=True)
        if req_hash is not None:
            (cache_path / '.requirements_hash').write_text(req_hash)
        return cache_path

    def test_saves_installed_content_with_archive(self, tmp_path):
        cache_path = self._promoted_stage(tmp_path)

        jobs.RunProjectUpdate.sync_requirements_cache(str(tmp_path), str(cache_path))

        reqcache = tmp_path / f'reqcache_{REQ_HASH}'
        assert (reqcache / 'requirements_collections/ansible_collections/ns/coll/MANIFEST.json').read_text() == '{}'
        assert not (reqcache / 'requirements_roles').exists()
        with tarfile.open(reqcache / 'requirements_collections.tar') as tar:
            assert 'requirements_collections/ansible_collections/ns/coll/MANIFEST.json' in tar.getnames()
        # the revision keeps its own copy
        assert (cache_path / 'requirements_collections/ansible_collections/ns/coll/MANIFEST.json').exists()

    def test_hard_links_instead_of_copying(self, tmp_path):
        cache_path = self._promoted_stage(tmp_path)

        jobs.RunProjectUpdate.sync_requirements_cache(str(tmp_path), str(cache_path))

        relpath = 'requirements_collections/ansible_collections/ns/coll/MANIFEST.json'
        assert os.stat(cache_path / relpath).st_ino == os.stat(tmp_path / f'reqcache_{REQ_HASH}' / relpath).st_ino

    def test_publishes_empty_cache_when_nothing_was_installed(self, tmp_path):
        """Otherwise requirements that install nothing would miss the cache on every update"""
        cache_path = self._promoted_stage(tmp_path, files={})

        jobs.RunProjectUpdate.sync_requirements_cache(str(tmp_path), str(cache_path))

        assert os.listdir(tmp_path / f'reqcache_{REQ_HASH}') == []

    def test_skips_without_hash(self, tmp_path):
        cache_path = self._promoted_stage(tmp_path, req_hash=None)

        jobs.RunProjectUpdate.sync_requirements_cache(str(tmp_path), str(cache_path))

        assert not [e for e in os.listdir(tmp_path) if 'reqcache' in e]

    def test_reuse_marks_cache_used_without_rewriting(self, tmp_path):
        cache_path = self._promoted_stage(tmp_path, files={})
        reqcache = tmp_path / f'reqcache_{REQ_HASH}'
        _make_tree(str(reqcache), {'requirements_collections/old': 'old'})
        os.utime(reqcache, (1000, 1000))

        jobs.RunProjectUpdate.sync_requirements_cache(str(tmp_path), str(cache_path))

        assert (reqcache / 'requirements_collections/old').read_text() == 'old'
        assert os.path.getmtime(reqcache) > 1000

    def test_refresh_replaces_existing_cache(self, tmp_path):
        cache_path = self._promoted_stage(tmp_path, files={'requirements_collections/new': 'new'})
        reqcache = tmp_path / f'reqcache_{REQ_HASH}'
        _make_tree(str(reqcache), {'requirements_collections/old': 'old', 'requirements_roles/r/x': 'x'})

        jobs.RunProjectUpdate.sync_requirements_cache(str(tmp_path), str(cache_path), refresh=True)

        assert sorted(os.listdir(reqcache)) == ['requirements_collections', 'requirements_collections.tar']
        assert os.listdir(reqcache / 'requirements_collections') == ['new']
        assert not [e for e in os.listdir(tmp_path) if e.startswith('.~~delete~~')]

    def test_failed_copy_publishes_nothing_and_does_not_raise(self, tmp_path):
        """A partial reqcache would be taken as complete, and raising would skip the job's copy"""
        cache_path = self._promoted_stage(tmp_path, files={'requirements_collections/a': 'a', 'requirements_roles/r/b': 'b'})
        real_copytree = shutil.copytree

        def copytree(src, dst, **kw):
            if src.endswith('requirements_roles'):
                raise OSError('disk full')
            return real_copytree(src, dst, **kw)

        with mock.patch('ascender.main.tasks.jobs.shutil.copytree', side_effect=copytree):
            jobs.RunProjectUpdate.sync_requirements_cache(str(tmp_path), str(cache_path))

        assert os.listdir(tmp_path) == ['rev1']

    def test_failed_archive_still_publishes_folder(self, tmp_path):
        cache_path = self._promoted_stage(tmp_path)

        with mock.patch('ascender.main.tasks.jobs.tarfile.open', side_effect=OSError('nope')):
            jobs.RunProjectUpdate.sync_requirements_cache(str(tmp_path), str(cache_path))

        assert os.listdir(tmp_path / f'reqcache_{REQ_HASH}') == ['requirements_collections']


class TestMakeLocalCopyReqcache:
    @pytest.fixture
    def project(self, tmp_path):
        project_path = tmp_path / 'projects' / '_1__demo'
        _make_tree(str(project_path), {'site.yml': '---'})
        base_path = tmp_path / 'projects' / '.__awx_cache' / '_1__demo'
        base_path.mkdir(parents=True)
        project = mock.Mock(pk=1, cache_id='rev2')
        project.get_project_path.return_value = str(project_path)
        project.get_cache_path.return_value = str(base_path)
        return project

    @pytest.fixture(autouse=True)
    def enabled(self, settings):
        settings.ASCENDER_COLLECTIONS_ENABLED = True
        settings.ASCENDER_ROLES_ENABLED = True

    def _reuse_revision(self, project, req_hash=REQ_HASH):
        base_path = project.get_cache_path()
        cache_path = os.path.join(base_path, project.cache_id)
        os.makedirs(cache_path)
        with open(os.path.join(cache_path, '.requirements_hash'), 'w') as f:
            f.write(req_hash)

    def _publish(self, project, files):
        rev1 = os.path.join(project.get_cache_path(), 'rev1')
        _make_tree(rev1, files)
        with open(os.path.join(rev1, '.requirements_hash'), 'w') as f:
            f.write(REQ_HASH)
        jobs.RunProjectUpdate.sync_requirements_cache(project.get_cache_path(), rev1)

    def test_uses_archive_from_reqcache(self, project, tmp_path):
        self._publish(project, {'requirements_collections/ansible_collections/ns/c/x': 'x', 'requirements_roles/r/tasks/main.yml': '---'})
        self._reuse_revision(project)
        dest = tmp_path / 'job'

        with mock.patch('ascender.main.tasks.jobs.shutil.copytree', wraps=shutil.copytree) as copytree:
            jobs.RunProjectUpdate.make_local_copy(project, str(dest))

        assert (dest / 'requirements_collections/ansible_collections/ns/c/x').read_text() == 'x'
        assert (dest / 'requirements_roles/r/tasks/main.yml').exists()
        assert (dest / 'project/site.yml').exists()
        # only the project itself was copied file by file
        assert [c.args[0] for c in copytree.call_args_list] == [project.get_project_path.return_value]

    def test_falls_back_to_folder_when_archive_cannot_be_extracted(self, project, tmp_path):
        self._publish(project, {'requirements_collections/ansible_collections/ns/c/x': 'x'})
        self._reuse_revision(project)
        dest = tmp_path / 'job'

        def partial_extract(*a, **kw):
            os.makedirs(dest / 'requirements_collections' / 'partial')
            raise tarfile.TarError('broken')

        with mock.patch('ascender.main.tasks.jobs.tarfile.open', side_effect=partial_extract):
            jobs.RunProjectUpdate.make_local_copy(project, str(dest))

        assert sorted(os.listdir(dest / 'requirements_collections')) == ['ansible_collections']

    def test_folder_used_when_no_archive(self, project, tmp_path):
        self._publish(project, {'requirements_collections/ansible_collections/ns/c/x': 'x'})
        os.remove(os.path.join(project.get_cache_path(), f'reqcache_{REQ_HASH}', 'requirements_collections.tar'))
        self._reuse_revision(project)
        dest = tmp_path / 'job'

        jobs.RunProjectUpdate.make_local_copy(project, str(dest))

        assert (dest / 'requirements_collections/ansible_collections/ns/c/x').read_text() == 'x'

    def test_revision_with_own_content_ignores_reqcache(self, project, tmp_path):
        self._publish(project, {'requirements_collections/from_reqcache': 'stale'})
        cache_path = os.path.join(project.get_cache_path(), project.cache_id)
        _make_tree(cache_path, {'requirements_collections/direct': 'direct'})
        with open(os.path.join(cache_path, '.requirements_hash'), 'w') as f:
            f.write(REQ_HASH)
        dest = tmp_path / 'job'

        jobs.RunProjectUpdate.make_local_copy(project, str(dest))

        assert os.listdir(dest / 'requirements_collections') == ['direct']


class TestProjectCacheIsComplete:
    @pytest.fixture(autouse=True)
    def no_refresh_since_upgrade(self):
        with mock.patch.object(jobs.RunProjectUpdate, 'recorded_requirements_generation', return_value=0):
            yield

    @pytest.fixture
    def project(self, tmp_path):
        project = mock.Mock(cache_id='rev2')
        project.get_cache_path.return_value = str(tmp_path)
        return project

    def test_missing_revision(self, project):
        assert jobs.RunProjectUpdate.project_cache_is_complete(project) is False

    @pytest.mark.parametrize('recorded,current,expected', [(7, 7, True), (7, 9, False), (0, 0, True)])
    def test_revision_installed_before_a_refresh_on_any_node(self, project, tmp_path, recorded, current, expected):
        (tmp_path / 'rev2').mkdir()
        (tmp_path / 'rev2' / '.requirements_generation').write_text(str(recorded))
        with mock.patch.object(jobs.RunProjectUpdate, 'current_requirements_generation', return_value=current):
            assert jobs.RunProjectUpdate.project_cache_is_complete(project) is expected

    @pytest.mark.parametrize('recorded,expected', [(0, True), (38526, False)])
    def test_revision_from_before_the_upgrade(self, project, tmp_path, recorded, expected):
        """Usable as on earlier releases until a refresh after the upgrade, on any node, records a generation"""
        (tmp_path / 'rev2').mkdir()
        with (
            mock.patch.object(jobs.RunProjectUpdate, 'recorded_requirements_generation', return_value=recorded),
            mock.patch.object(jobs.RunProjectUpdate, 'current_requirements_generation') as current,
        ):
            assert jobs.RunProjectUpdate.project_cache_is_complete(project) is expected
        # job history alone would make every node reinstall every project right after the upgrade
        current.assert_not_called()

    def test_revision_with_unreadable_generation(self, project, tmp_path):
        (tmp_path / 'rev2').mkdir()
        (tmp_path / 'rev2' / '.requirements_generation').write_text('garbage')
        with mock.patch.object(jobs.RunProjectUpdate, 'current_requirements_generation', return_value=5):
            assert jobs.RunProjectUpdate.project_cache_is_complete(project) is False

    def test_revision_without_requirements_hash(self, project, tmp_path):
        (tmp_path / 'rev2').mkdir()
        assert jobs.RunProjectUpdate.project_cache_is_complete(project) is True

    def test_revision_reusing_existing_reqcache(self, project, tmp_path):
        (tmp_path / 'rev2').mkdir()
        (tmp_path / 'rev2' / '.requirements_hash').write_text(REQ_HASH)
        (tmp_path / f'reqcache_{REQ_HASH}').mkdir()
        assert jobs.RunProjectUpdate.project_cache_is_complete(project) is True

    def test_revision_reusing_evicted_reqcache(self, project, tmp_path):
        """Jobs would otherwise run without the collections the project requires"""
        (tmp_path / 'rev2').mkdir()
        (tmp_path / 'rev2' / '.requirements_hash').write_text(REQ_HASH)
        assert jobs.RunProjectUpdate.project_cache_is_complete(project) is False

    def test_revision_with_own_content_after_reqcache_evicted(self, project, tmp_path):
        _make_tree(str(tmp_path / 'rev2'), {'requirements_collections/x': 'x', '.requirements_hash': REQ_HASH})
        assert jobs.RunProjectUpdate.project_cache_is_complete(project) is True


@mock.patch.object(jobs.RunProjectUpdate, 'recorded_requirements_generation', return_value=0)
@mock.patch('ascender.main.tasks.jobs.git.Repo')
def test_get_sync_needs_installs_when_reused_reqcache_was_evicted(repo, recorded_generation, tmp_path):
    repo.return_value.head.commit.hexsha = 'abc123'
    project = _source_control_project()
    project.get_project_path.return_value = str(tmp_path)
    project.get_cache_path.return_value = str(tmp_path / 'cache')
    _make_tree(str(tmp_path / 'cache' / 'abc123'), {'.requirements_hash': REQ_HASH})
    task = jobs.RunJob()
    task.instance = mock.Mock(spec=Job)

    assert task.get_sync_needs(project) == ['install_roles', 'install_collections']

    (tmp_path / 'cache' / f'reqcache_{REQ_HASH}').mkdir()
    assert task.get_sync_needs(project) == []


@pytest.mark.parametrize(
    'launch_type,refresh', [('manual', True), ('scheduled', True), ('relaunch', True), ('dependency', False), ('sync', False), ('workflow', False)]
)
def test_project_update_post_run_hook_requirements_cache_refresh(tmp_path, launch_type, refresh, mock_me):
    task = jobs.RunProjectUpdate()
    task.lock_fd = None
    task.runner_callback = mock.Mock(playbook_new_revision=None)
    task.job_private_data_dir = None
    instance = mock.Mock(
        launch_type=launch_type, job_type='run', job_tags='update_git,install_roles,install_collections', branch_override=False, cache_id='rev1'
    )
    instance.get_cache_path.return_value = str(tmp_path)
    (tmp_path / 'stage').mkdir()

    instance.pk = 42
    instance.project_id = 7
    task.requirements_generation = 42 if refresh else 30
    lock_released = []
    task.release_lock = lambda project: lock_released.append(True)
    task.lock_fd = 3
    instance.launch_type = launch_type

    def record_generation(**kwargs):
        # the refresh must be visible to other jobs before they can take the project lock
        assert not lock_released
        return mock.Mock(update=mock.Mock())

    with mock.patch.object(jobs.RunProjectUpdate, 'sync_requirements_cache') as sync, mock.patch.object(jobs.Project, 'objects') as projects:
        projects.filter.side_effect = record_generation
        task.post_run_hook(instance, 'successful')

    sync.assert_called_once_with(str(tmp_path), str(tmp_path / 'rev1'), refresh=refresh)
    assert jobs.RunProjectUpdate.read_requirements_generation(str(tmp_path / 'rev1')) == task.requirements_generation
    if refresh:
        projects.filter.assert_called_once_with(pk=7, requirements_generation__lt=42)
    else:
        projects.filter.assert_not_called()


@pytest.mark.parametrize(
    'launch_type,job_type,mutable,refresh',
    [
        # an update that fetched the project and installed a git requirement on a branch
        ('dependency', 'check', True, True),
        # already a refresh, keyed by itself as before
        ('manual', 'check', True, True),
        # pinned requirements: the project revision still decides the content
        ('dependency', 'check', False, False),
        # a job's local sync installs for a revision another update published, so it must not invalidate other nodes
        ('sync', 'run', True, False),
    ],
)
def test_project_update_post_run_hook_mutable_requirements_refresh(tmp_path, launch_type, job_type, mutable, refresh, mock_me):
    """A git requirement on a branch changes without the project revision, the cache key of every node"""
    task = jobs.RunProjectUpdate()
    task.runner_callback = mock.Mock(playbook_new_revision=None)
    task.job_private_data_dir = None
    task.lock_fd = 3
    task.release_lock = lambda project: None
    task.requirements_generation = 42 if launch_type in jobs.REQUIREMENTS_CACHE_REFRESH_LAUNCH_TYPES else 30
    instance = mock.Mock(
        launch_type=launch_type, job_type=job_type, job_tags='update_git,install_roles,install_collections', branch_override=False, cache_id='rev1'
    )
    instance.get_cache_path.return_value = str(tmp_path)
    instance.pk = 42
    instance.project_id = 7
    (tmp_path / 'stage').mkdir()
    if mutable:
        (tmp_path / 'stage' / '.requirements_mutable').write_text('git requirement')

    with mock.patch.object(jobs.RunProjectUpdate, 'sync_requirements_cache') as sync, mock.patch.object(jobs.Project, 'objects') as projects:
        task.post_run_hook(instance, 'successful')

    sync.assert_called_once_with(str(tmp_path), str(tmp_path / 'rev1'), refresh=refresh)
    if refresh:
        projects.filter.assert_called_once_with(pk=7, requirements_generation__lt=42)
        assert jobs.RunProjectUpdate.read_requirements_generation(str(tmp_path / 'rev1')) == 42
    else:
        projects.filter.assert_not_called()
        assert jobs.RunProjectUpdate.read_requirements_generation(str(tmp_path / 'rev1')) == 30


@pytest.mark.parametrize('enabled', [True, False])
def test_project_update_post_run_hook_drops_reqcaches_when_reuse_disabled(tmp_path, enabled, mock_me):
    """Turning reuse off leaves only the requirements cache the kept revision still relies on"""
    task = jobs.RunProjectUpdate()
    task.lock_fd = None
    task.runner_callback = mock.Mock(playbook_new_revision=None)
    task.job_private_data_dir = None
    instance = mock.Mock(
        launch_type='dependency', job_type='run', job_tags='update_git,install_roles,install_collections', branch_override=False, cache_id='rev1'
    )
    instance.project.reuse_requirements = enabled
    instance.get_cache_path.return_value = str(tmp_path)
    (tmp_path / 'stage').mkdir()
    (tmp_path / 'stage' / '.requirements_hash').write_text(REQ_HASH)
    (tmp_path / f'reqcache_{REQ_HASH}').mkdir()
    (tmp_path / f'reqcache_{OTHER_HASH}').mkdir()

    task.post_run_hook(instance, 'successful')

    reqcaches = sorted(e for e in os.listdir(tmp_path) if e.startswith('reqcache_'))
    if enabled:
        assert reqcaches == [f'reqcache_{REQ_HASH}', f'reqcache_{OTHER_HASH}']
    else:
        assert reqcaches == [f'reqcache_{REQ_HASH}']
