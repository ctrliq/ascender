import subprocess
import base64
from collections import namedtuple

from unittest import mock  # noqa
import pytest

from django.test.utils import override_settings

from ascender.main.tasks.receptor import AWXReceptorJob
from ascender.main.scheduler.kubernetes import PodManager
from ascender.main.utils import (
    create_temporary_fifo,
)

from ascender.main.scheduler import TaskManager

from . import create_job


@pytest.fixture
def containerized_job(default_instance_group, kube_credential, job_template_factory):
    default_instance_group.credential = kube_credential
    default_instance_group.is_container_group = True
    default_instance_group.save()
    objects = job_template_factory('jt', organization='org1', project='proj', inventory='inv', credential='cred', jobs=['my_job'])
    jt = objects.job_template
    jt.instance_groups.add(default_instance_group)

    j1 = objects.jobs['my_job']
    j1.instance_group = default_instance_group
    j1.status = 'pending'
    j1.save()
    return j1


@pytest.mark.django_db
def test_containerized_job(containerized_job):
    assert containerized_job.is_container_group_task
    assert containerized_job.instance_group.is_container_group
    assert containerized_job.instance_group.credential.kubernetes


@pytest.mark.django_db
def test_max_concurrent_jobs_blocks_start_of_new_jobs(controlplane_instance_group, containerized_job, mocker):
    """Construct a scenario where only 1 job will fit within the max_concurrent_jobs of the container group.

    Since max_concurrent_jobs is set to 1, even though 2 jobs are in pending
    and would be launched into the container group, only one will be started.
    """
    containerized_job.unified_job_template.allow_simultaneous = True
    containerized_job.unified_job_template.save()
    default_instance_group = containerized_job.instance_group
    default_instance_group.max_concurrent_jobs = 1
    default_instance_group.save()
    task_impact = 1
    # Create a second job that should not be scheduled at first, blocked by the other
    create_job(containerized_job.unified_job_template)
    tm = TaskManager()
    with mock.patch('ascender.main.models.Job.task_impact', new_callable=mock.PropertyMock) as mock_task_impact:
        mock_task_impact.return_value = task_impact
        with mock.patch.object(TaskManager, "start_task", wraps=tm.start_task) as mock_job:
            tm.schedule()
            mock_job.assert_called_once()


@pytest.mark.django_db
def test_max_forks_blocks_start_of_new_jobs(controlplane_instance_group, containerized_job, mocker):
    """Construct a scenario where only 1 job will fit within the max_forks of the container group.

    In this case, we set the container_group max_forks to 10, and make the task_impact of a job 6.
    Therefore, only 1 job will fit within the max of 10.
    """
    containerized_job.unified_job_template.allow_simultaneous = True
    containerized_job.unified_job_template.save()
    default_instance_group = containerized_job.instance_group
    default_instance_group.max_forks = 10
    # Create a second job that should not be scheduled
    create_job(containerized_job.unified_job_template)
    tm = TaskManager()
    with mock.patch('ascender.main.models.Job.task_impact', new_callable=mock.PropertyMock) as mock_task_impact:
        mock_task_impact.return_value = 6
        with mock.patch("ascender.main.scheduler.TaskManager.start_task"):
            tm.schedule()
            tm.start_task.assert_called_once()


@pytest.mark.django_db
def test_kubectl_ssl_verification(containerized_job, default_job_execution_environment):
    containerized_job.execution_environment = default_job_execution_environment
    cred = containerized_job.instance_group.credential
    cred.inputs['verify_ssl'] = True
    key_material = subprocess.run('openssl genrsa 2> /dev/null', shell=True, check=True, stdout=subprocess.PIPE)
    key = create_temporary_fifo(key_material.stdout)
    cmd = f"""
    openssl req -x509 -sha256 -new -nodes \
      -key {key} -subj '/C=US/ST=North Carolina/L=Durham/O=Ansible/OU=AWX Development/CN=awx.localhost'
    """
    cert = subprocess.run(cmd.strip(), shell=True, check=True, stdout=subprocess.PIPE)
    cred.inputs['ssl_ca_cert'] = cert.stdout
    cred.save()
    RunJob = namedtuple('RunJob', ['instance', 'build_execution_environment_params'])
    rj = RunJob(instance=containerized_job, build_execution_environment_params=lambda x: {})
    receptor_job = AWXReceptorJob(rj, runner_params={'settings': {}})
    ca_data = receptor_job.kube_config['clusters'][0]['cluster']['certificate-authority-data']
    assert cert.stdout == base64.b64decode(ca_data.encode())


@pytest.mark.django_db
@pytest.mark.parametrize(
    'verify_ssl, ssl_ca_cert, expected',
    [
        # a CA was supplied, so pin verification to it
        (True, 'my-ca-data', {'certificate-authority-data': base64.b64encode(b'my-ca-data').decode()}),
        # verification is on but no CA was supplied, whether the input is absent
        # or merely empty: neither key is set, so the client verifies against the
        # container's system trust store instead of whichever bundle it happens
        # to default to
        (True, '', {}),
        (True, None, {}),
        (False, '', {'insecure-skip-tls-verify': True}),
        # an explicitly disabled verify_ssl wins over a stored CA
        (False, 'my-ca-data', {'insecure-skip-tls-verify': True}),
    ],
)
def test_kube_config_tls_verification(containerized_job, default_job_execution_environment, verify_ssl, ssl_ca_cert, expected):
    containerized_job.execution_environment = default_job_execution_environment
    cred = containerized_job.instance_group.credential
    cred.inputs['verify_ssl'] = verify_ssl
    if ssl_ca_cert is None:
        cred.inputs.pop('ssl_ca_cert', None)
    else:
        cred.inputs['ssl_ca_cert'] = ssl_ca_cert
    cred.save()

    RunJob = namedtuple('RunJob', ['instance', 'build_execution_environment_params'])
    rj = RunJob(instance=containerized_job, build_execution_environment_params=lambda x: {})
    cluster = AWXReceptorJob(rj, runner_params={'settings': {}}).kube_config['clusters'][0]['cluster']

    assert {key: value for key, value in cluster.items() if key != 'server'} == expected


@pytest.mark.django_db
def test_kube_api_ignores_proxy_environment(containerized_job, default_job_execution_environment):
    """HTTP(S)_PROXY must not divert cluster API calls unless explicitly opted into.

    kubernetes >= 34.1 reads those variables in Configuration.__init__, which
    silently routes API traffic through a proxy whose certificate the cluster CA
    cannot validate.
    """
    pm = PodManager(containerized_job)

    with mock.patch.dict('os.environ', {'HTTPS_PROXY': 'http://proxy.example.com:3128'}):
        assert pm.kube_api.api_client.configuration.proxy is None

        del pm.__dict__['kube_api']  # drop the cached_property
        with override_settings(ASCENDER_CONTAINER_GROUP_K8S_API_USE_PROXY=True):
            assert pm.kube_api.api_client.configuration.proxy == 'http://proxy.example.com:3128'


@pytest.mark.django_db
@pytest.mark.parametrize(
    'group_paths, expected_mounts',
    [
        # the group follows the global setting until it sets its own list
        (None, [('/etc/pki', '/etc/pki', False)]),
        (['/srv/certs:/etc/pki:ro'], [('/srv/certs', '/etc/pki', True)]),
        ([], []),
    ],
)
def test_pod_mounts_the_group_isolation_show_paths(containerized_job, default_job_execution_environment, group_paths, expected_mounts):
    containerized_job.execution_environment = default_job_execution_environment
    containerized_job.instance_group.isolation_show_paths = group_paths
    containerized_job.instance_group.save()

    RunJob = namedtuple('RunJob', ['instance', 'build_execution_environment_params'])
    rj = RunJob(instance=containerized_job, build_execution_environment_params=lambda x: {})
    with override_settings(ASCENDER_MOUNT_ISOLATED_PATHS_ON_K8S=True, ASCENDER_ISOLATION_SHOW_PATHS=['/etc/pki']):
        pod_spec = AWXReceptorJob(rj, runner_params={'settings': {}}).pod_definition['spec']

    volumes = {v['name']: v['hostPath']['path'] for v in pod_spec.get('volumes', [])}
    mounts = [(volumes[m['name']], m['mountPath'], m['readOnly']) for m in pod_spec['containers'][0].get('volumeMounts', [])]
    assert mounts == expected_mounts
