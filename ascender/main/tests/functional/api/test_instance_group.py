import random

import pytest

from ascender.api.versioning import reverse
from ascender.main.models import (
    ActivityStream,
    Instance,
    InstanceGroup,
    ProjectUpdate,
)
from ascender.main.utils import camelcase_to_underscore


@pytest.fixture
def tower_instance_group():
    ig = InstanceGroup(name='default')
    ig.save()
    return ig


@pytest.fixture
def instance():
    return Instance.objects.create(hostname='instance')


@pytest.fixture
def node_type_instance():
    def fn(hostname, node_type):
        return Instance.objects.create(hostname=hostname, node_type=node_type)

    return fn


@pytest.fixture
def instance_group(job_factory):
    ig = InstanceGroup(name="east")
    ig.save()
    return ig


@pytest.fixture
def containerized_instance_group(instance_group, kube_credential):
    ig = InstanceGroup(name="container")
    ig.credential = kube_credential
    ig.is_container_group = True
    ig.save()
    return ig


@pytest.fixture
def create_job_factory(job_factory, instance_group):
    def fn(status='running'):
        j = job_factory()
        j.status = status
        j.instance_group = instance_group
        j.save()
        return j

    return fn


@pytest.fixture
def create_project_update_factory(instance_group, project):
    def fn(status='running'):
        pu = ProjectUpdate(project=project)
        pu.status = status
        pu.instance_group = instance_group
        pu.save()
        return pu

    return fn


@pytest.fixture
def instance_group_jobs_running(instance_group, create_job_factory, create_project_update_factory):
    jobs_running = [create_job_factory(status='running') for i in range(0, 2)]
    project_updates_running = [create_project_update_factory(status='running') for i in range(0, 2)]
    return jobs_running + project_updates_running


@pytest.fixture
def instance_group_jobs_successful(instance_group, create_job_factory, create_project_update_factory):
    jobs_successful = [create_job_factory(status='successful') for i in range(0, 2)]
    project_updates_successful = [create_project_update_factory(status='successful') for i in range(0, 2)]
    return jobs_successful + project_updates_successful


@pytest.fixture(scope='function')
def source_model(request):
    return request.getfixturevalue(request.param)


@pytest.mark.django_db
def test_delete_instance_group_jobs(delete, instance_group_jobs_successful, instance_group, admin):
    url = reverse("api:instance_group_detail", kwargs={'pk': instance_group.pk})
    delete(url, None, admin, expect=204)


@pytest.mark.django_db
def test_delete_instance_group_jobs_running(delete, instance_group_jobs_running, instance_group_jobs_successful, instance_group, admin):
    def sort_keys(x):
        return (x['type'], str(x['id']))

    url = reverse("api:instance_group_detail", kwargs={'pk': instance_group.pk})
    response = delete(url, None, admin, expect=409)

    expect_transformed = [dict(id=j.id, type=j.model_to_str()) for j in instance_group_jobs_running]
    response_sorted = sorted(response.data['active_jobs'], key=sort_keys)
    expect_sorted = sorted(expect_transformed, key=sort_keys)

    assert response.data['error'] == "Resource is being used by running jobs."
    assert response_sorted == expect_sorted


@pytest.mark.django_db
def test_delete_rename_tower_instance_group_prevented(
    delete, options, tower_instance_group, instance_group, user, patch, control_plane_execution_environment, default_job_execution_environment
):
    url = reverse("api:instance_group_detail", kwargs={'pk': tower_instance_group.pk})
    super_user = user('bob', True)

    delete(url, None, super_user, expect=403)

    resp = options(url, None, super_user, expect=200)
    assert len(resp.data['actions'].keys()) == 2
    assert 'DELETE' not in resp.data['actions']
    assert 'GET' in resp.data['actions']
    assert 'PUT' in resp.data['actions']

    # Rename 'default' instance group denied
    patch(url, {'name': 'default_prime'}, super_user, expect=400)

    # Rename, other instance group OK
    url = reverse("api:instance_group_detail", kwargs={'pk': instance_group.pk})
    patch(url, {'name': 'foobar'}, super_user, expect=200)


@pytest.mark.django_db
@pytest.mark.parametrize('source_model', ['job_template', 'inventory', 'organization', 'inventory_source'], indirect=True)
def test_instance_group_order_persistence(get, post, admin, source_model):
    # create several instance groups in random order
    total = 5
    pks = list(range(total))
    random.shuffle(pks)
    instances = [InstanceGroup.objects.create(name='group-%d' % i) for i in pks]
    view_name = camelcase_to_underscore(source_model.__class__.__name__)
    url = reverse('api:{}_instance_groups_list'.format(view_name), kwargs={'pk': source_model.pk})

    # associate them all
    for instance in instances:
        post(url, {'associate': True, 'id': instance.id}, admin, expect=204)

    for _ in range(10):
        # remove them all
        for instance in instances:
            post(url, {'disassociate': True, 'id': instance.id}, admin, expect=204)
        resp = get(url, admin)
        assert resp.data['count'] == 0

        # add them all in random order
        before = sorted(instances, key=lambda x: random.random())
        for instance in before:
            post(url, {'associate': True, 'id': instance.id}, admin, expect=204)
        resp = get(url, admin)
        assert resp.data['count'] == total
        assert [ig['name'] for ig in resp.data['results']] == [ig.name for ig in before]


@pytest.mark.django_db
def test_inventory_source_instance_group_attach_permissions(get, post, rando, inventory_source, instance_group):
    url = reverse('api:inventory_source_instance_groups_list', kwargs={'pk': inventory_source.pk})
    inventory_source.inventory.admin_role.members.add(rando)
    # inventory admin without use permission on the instance group cannot attach it
    post(url, {'associate': True, 'id': instance_group.id}, rando, expect=403)
    assert list(inventory_source.instance_groups.all()) == []
    instance_group.use_role.members.add(rando)
    post(url, {'associate': True, 'id': instance_group.id}, rando, expect=204)
    assert list(inventory_source.instance_groups.all()) == [instance_group]
    post(url, {'disassociate': True, 'id': instance_group.id}, rando, expect=204)
    assert list(inventory_source.instance_groups.all()) == []


@pytest.mark.django_db
def test_instance_group_update_fields(patch, instance, instance_group, admin, containerized_instance_group):
    # policy_instance_ variables can only be updated in instance groups that are NOT containerized
    # instance group (not containerized)
    ig_url = reverse("api:instance_group_detail", kwargs={'pk': instance_group.pk})
    assert not instance_group.is_container_group
    resp = patch(ig_url, {'policy_instance_percentage': 15}, admin, expect=200)
    assert 15 == resp.data['policy_instance_percentage']
    resp = patch(ig_url, {'policy_instance_minimum': 15}, admin, expect=200)
    assert 15 == resp.data['policy_instance_minimum']
    resp = patch(ig_url, {'policy_instance_list': [instance.hostname]}, admin)
    assert [instance.hostname] == resp.data['policy_instance_list']

    # containerized instance group
    cg_url = reverse("api:instance_group_detail", kwargs={'pk': containerized_instance_group.pk})
    assert containerized_instance_group.is_container_group
    resp = patch(cg_url, {'policy_instance_percentage': 15}, admin, expect=400)
    assert ["Containerized instances may not be managed via the API"] == resp.data['policy_instance_percentage']
    resp = patch(cg_url, {'policy_instance_minimum': 15}, admin, expect=400)
    assert ["Containerized instances may not be managed via the API"] == resp.data['policy_instance_minimum']
    resp = patch(cg_url, {'policy_instance_list': [instance.hostname]}, admin)
    assert ["Containerized instances may not be managed via the API"] == resp.data['policy_instance_list']


@pytest.mark.django_db
def test_containerized_group_default_fields(instance_group, kube_credential):
    ig = InstanceGroup(name="test_policy_field_defaults")
    ig.policy_instance_list = [1]
    ig.policy_instance_minimum = 5
    ig.policy_instance_percentage = 5
    ig.save()
    assert ig.policy_instance_list == [1]
    assert ig.policy_instance_minimum == 5
    assert ig.policy_instance_percentage == 5
    ig.credential = kube_credential
    ig.is_container_group = True
    ig.save()
    assert ig.policy_instance_list == []
    assert ig.policy_instance_minimum == 0
    assert ig.policy_instance_percentage == 0


@pytest.mark.django_db
@pytest.mark.parametrize('node_type', ['control', 'hybrid', 'execution'])
def test_instance_attach_to_instance_group(post, instance_group, node_type_instance, admin, node_type):
    instance = node_type_instance(hostname=node_type, node_type=node_type)

    count = ActivityStream.objects.count()

    url = reverse('api:instance_group_instance_list', kwargs={'pk': instance_group.pk})
    post(url, {'associate': True, 'id': instance.id}, admin, expect=204 if node_type != 'control' else 400)

    new_activity = ActivityStream.objects.all()[count:]
    if node_type != 'control':
        assert len(new_activity) == 2  # the second is an update of the instance group policy
        new_activity = new_activity[0]
        assert new_activity.operation == 'associate'
        assert new_activity.object1 == 'instance_group'
        assert new_activity.object2 == 'instance'
        assert new_activity.instance.first() == instance
        assert new_activity.instance_group.first() == instance_group
    else:
        assert not new_activity


@pytest.mark.django_db
@pytest.mark.parametrize('node_type', ['control', 'hybrid', 'execution'])
def test_instance_unattach_from_instance_group(post, instance_group, node_type_instance, admin, node_type):
    instance = node_type_instance(hostname=node_type, node_type=node_type)
    instance_group.instances.add(instance)

    count = ActivityStream.objects.count()

    url = reverse('api:instance_group_instance_list', kwargs={'pk': instance_group.pk})
    post(url, {'disassociate': True, 'id': instance.id}, admin, expect=204 if node_type != 'control' else 400)

    new_activity = ActivityStream.objects.all()[count:]
    if node_type != 'control':
        assert len(new_activity) == 1
        new_activity = new_activity[0]
        assert new_activity.operation == 'disassociate'
        assert new_activity.object1 == 'instance_group'
        assert new_activity.object2 == 'instance'
        assert new_activity.instance.first() == instance
        assert new_activity.instance_group.first() == instance_group
    else:
        assert not new_activity


@pytest.mark.django_db
@pytest.mark.parametrize('node_type', ['control', 'hybrid', 'execution'])
def test_instance_group_attach_to_instance(post, instance_group, node_type_instance, admin, node_type):
    instance = node_type_instance(hostname=node_type, node_type=node_type)

    count = ActivityStream.objects.count()

    url = reverse('api:instance_instance_groups_list', kwargs={'pk': instance.pk})
    post(url, {'associate': True, 'id': instance_group.id}, admin, expect=204 if node_type != 'control' else 400)

    new_activity = ActivityStream.objects.all()[count:]
    if node_type != 'control':
        assert len(new_activity) == 2  # the second is an update of the instance group policy
        new_activity = new_activity[0]
        assert new_activity.operation == 'associate'
        assert new_activity.object1 == 'instance'
        assert new_activity.object2 == 'instance_group'
        assert new_activity.instance.first() == instance
        assert new_activity.instance_group.first() == instance_group
    else:
        assert not new_activity


@pytest.mark.django_db
@pytest.mark.parametrize('node_type', ['control', 'hybrid', 'execution'])
def test_instance_group_unattach_from_instance(post, instance_group, node_type_instance, admin, node_type):
    instance = node_type_instance(hostname=node_type, node_type=node_type)
    instance_group.instances.add(instance)

    count = ActivityStream.objects.count()

    url = reverse('api:instance_instance_groups_list', kwargs={'pk': instance.pk})
    post(url, {'disassociate': True, 'id': instance_group.id}, admin, expect=204 if node_type != 'control' else 400)

    new_activity = ActivityStream.objects.all()[count:]
    if node_type != 'control':
        assert len(new_activity) == 1
        new_activity = new_activity[0]
        assert new_activity.operation == 'disassociate'
        assert new_activity.object1 == 'instance'
        assert new_activity.object2 == 'instance_group'
        assert new_activity.instance.first() == instance
        assert new_activity.instance_group.first() == instance_group
    else:
        assert not new_activity


@pytest.mark.django_db
def test_cannot_remove_controlplane_hybrid_instances(post, controlplane_instance_group, node_type_instance, admin_user):
    instance = node_type_instance(hostname='hybrid_node', node_type='hybrid')
    controlplane_instance_group.instances.add(instance)

    url = reverse('api:instance_group_instance_list', kwargs={'pk': controlplane_instance_group.pk})
    r = post(url, {'disassociate': True, 'id': instance.id}, admin_user, expect=400)
    assert 'Cannot disassociate hybrid node' in str(r.data)

    url = reverse('api:instance_instance_groups_list', kwargs={'pk': instance.pk})
    r = post(url, {'disassociate': True, 'id': controlplane_instance_group.id}, admin_user, expect=400)
    assert 'Cannot disassociate hybrid instance' in str(r.data)


@pytest.mark.django_db
class TestMeshNode:
    @pytest.fixture
    def hop(self):
        return Instance.objects.create(hostname='receptor.remote.example.com', node_type='hop', node_state='ready')

    def test_container_group_runs_behind_a_hop(self, post, admin, hop):
        url = reverse('api:instance_group_list')
        resp = post(url, {'name': 'remote', 'is_container_group': True, 'mesh_node': hop.pk}, admin, expect=201)
        assert resp.data['mesh_node'] == hop.pk
        assert resp.data['summary_fields']['mesh_node'] == {'id': hop.pk, 'hostname': hop.hostname, 'node_state': 'ready'}
        assert resp.data['related']['mesh_node'] == reverse('api:instance_detail', kwargs={'pk': hop.pk})

    @pytest.mark.parametrize('node_type', ['control', 'hybrid', 'execution'])
    def test_only_hop_nodes(self, post, admin, node_type_instance, node_type):
        node = node_type_instance(hostname=node_type, node_type=node_type)
        resp = post(reverse('api:instance_group_list'), {'name': 'remote', 'is_container_group': True, 'mesh_node': node.pk}, admin, expect=400)
        assert 'Only hop nodes can run the pods of a container group.' in str(resp.data['mesh_node'])

    def test_only_container_groups(self, post, patch, admin, hop, containerized_instance_group, instance_group):
        resp = post(reverse('api:instance_group_list'), {'name': 'remote', 'mesh_node': hop.pk}, admin, expect=400)
        assert 'Only container groups can run their pods on a mesh node.' in str(resp.data['mesh_node'])

        resp = patch(reverse('api:instance_group_detail', kwargs={'pk': instance_group.pk}), {'mesh_node': hop.pk}, admin, expect=400)
        assert 'Only container groups can run their pods on a mesh node.' in str(resp.data['mesh_node'])

    def test_not_together_with_a_credential(self, post, patch, admin, hop, kube_credential, containerized_instance_group):
        resp = post(
            reverse('api:instance_group_list'),
            {'name': 'remote', 'is_container_group': True, 'credential': kube_credential.pk, 'mesh_node': hop.pk},
            admin,
            expect=400,
        )
        assert 'cannot have a credential' in str(resp.data['mesh_node'])

        # the group already has a credential, so adding the node alone is refused as well
        resp = patch(reverse('api:instance_group_detail', kwargs={'pk': containerized_instance_group.pk}), {'mesh_node': hop.pk}, admin, expect=400)
        assert 'cannot have a credential' in str(resp.data['mesh_node'])

        # dropping the credential in the same request is fine
        patch(
            reverse('api:instance_group_detail', kwargs={'pk': containerized_instance_group.pk}),
            {'mesh_node': hop.pk, 'credential': None},
            admin,
            expect=200,
        )

    def test_not_on_a_node_being_deprovisioned(self, post, admin, hop):
        hop.node_state = 'deprovisioning'
        hop.save()
        resp = post(reverse('api:instance_group_list'), {'name': 'remote', 'is_container_group': True, 'mesh_node': hop.pk}, admin, expect=400)
        assert 'Cannot run the pods of a container group on a node that is being deprovisioned.' in str(resp.data['mesh_node'])

    def test_only_system_admins_move_a_group_to_a_node(self, patch, put, rando, hop):
        other = Instance.objects.create(hostname='other.remote.example.com', node_type='hop', node_state='ready')
        group = InstanceGroup.objects.create(name='remote', is_container_group=True, mesh_node=hop)
        group.admin_role.members.add(rando)
        url = reverse('api:instance_group_detail', kwargs={'pk': group.pk})

        # the group's own admin can still edit it, as long as the node stays the same
        patch(url, {'max_forks': 10}, rando, expect=200)
        put(url, {'name': 'remote', 'is_container_group': True, 'mesh_node': hop.pk}, rando, expect=200)

        patch(url, {'mesh_node': other.pk}, rando, expect=403)
        patch(url, {'mesh_node': None}, rando, expect=403)
        group.refresh_from_db()
        assert group.mesh_node == hop

    def test_group_cannot_stop_being_a_container_group(self, patch, admin, hop):
        group = InstanceGroup.objects.create(name='remote', is_container_group=True, mesh_node=hop)
        url = reverse('api:instance_group_detail', kwargs={'pk': group.pk})
        patch(url, {'is_container_group': False}, admin, expect=400)
        patch(url, {'is_container_group': False, 'mesh_node': None}, admin, expect=200)


@pytest.mark.django_db
class TestExecutionSettings:
    def test_new_groups_follow_the_global_settings(self, post, admin):
        resp = post(reverse('api:instance_group_list'), {'name': 'east'}, admin, expect=201)
        assert resp.data['container_run_options'] is None
        assert resp.data['isolation_show_paths'] is None
        assert resp.data['task_env'] is None

    def test_set_and_clear(self, patch, admin, instance_group):
        url = reverse('api:instance_group_detail', kwargs={'pk': instance_group.pk})
        data = {
            'container_run_options': ['--network', 'pasta'],
            'isolation_show_paths': ['/etc/pki/ca-trust:/etc/pki/ca-trust:O'],
            'task_env': {'HTTPS_PROXY': 'proxy.lab:3128', 'RETRIES': 3},
        }
        resp = patch(url, data, admin, expect=200)
        assert resp.data['container_run_options'] == ['--network', 'pasta']
        assert resp.data['isolation_show_paths'] == ['/etc/pki/ca-trust:/etc/pki/ca-trust:O']
        # stored the way the global setting stores them, as strings
        assert resp.data['task_env'] == {'HTTPS_PROXY': 'proxy.lab:3128', 'RETRIES': '3'}

        # an empty list is a real value, distinct from following the global setting
        resp = patch(url, {'container_run_options': []}, admin, expect=200)
        assert resp.data['container_run_options'] == []

        patch(url, {'container_run_options': None, 'isolation_show_paths': None, 'task_env': None}, admin, expect=200)
        instance_group.refresh_from_db()
        assert instance_group.container_run_options is None
        assert instance_group.isolation_show_paths is None
        assert instance_group.task_env is None

    @pytest.mark.parametrize(
        'field, value',
        [
            ('container_run_options', '--network pasta'),
            ('container_run_options', [{'network': 'pasta'}]),
            ('isolation_show_paths', ['relative/path']),
            ('isolation_show_paths', ['/src:/dest:bogus']),
            ('task_env', ['FOO=bar']),
            ('task_env', {'FOO': {'nested': 'value'}}),
        ],
    )
    def test_invalid_values(self, patch, admin, instance_group, field, value):
        url = reverse('api:instance_group_detail', kwargs={'pk': instance_group.pk})
        resp = patch(url, {field: value}, admin, expect=400)
        assert field in resp.data

    def test_container_groups_take_no_podman_options(self, post, patch, admin, containerized_instance_group):
        url = reverse('api:instance_group_detail', kwargs={'pk': containerized_instance_group.pk})
        resp = patch(url, {'container_run_options': ['--network', 'pasta']}, admin, expect=400)
        assert 'pod_spec_override' in str(resp.data['container_run_options'])
        post(reverse('api:instance_group_list'), {'name': 'pods', 'is_container_group': True, 'container_run_options': []}, admin, expect=400)

        # the paths and the environment do reach their pods
        patch(url, {'isolation_show_paths': ['/etc/pki'], 'task_env': {'FOO': 'bar'}}, admin, expect=200)

    def test_cannot_turn_into_a_container_group_with_podman_options(self, patch, admin, instance_group):
        instance_group.container_run_options = ['--network', 'pasta']
        instance_group.save()
        url = reverse('api:instance_group_detail', kwargs={'pk': instance_group.pk})
        patch(url, {'is_container_group': True}, admin, expect=400)
        patch(url, {'is_container_group': True, 'container_run_options': None}, admin, expect=200)

    @pytest.mark.parametrize(
        'field, value',
        [
            ('container_run_options', ['--privileged']),
            ('isolation_show_paths', ['/:/host']),
            ('task_env', {'LD_PRELOAD': '/tmp/evil.so'}),
        ],
    )
    def test_only_system_admins_change_them(self, patch, put, rando, instance_group, field, value):
        instance_group.container_run_options = ['--network', 'pasta']
        instance_group.save()
        instance_group.admin_role.members.add(rando)
        url = reverse('api:instance_group_detail', kwargs={'pk': instance_group.pk})

        # the group's own admin can still edit the rest of it, and send these back unchanged
        patch(url, {'max_forks': 10}, rando, expect=200)
        put(url, {'name': instance_group.name}, rando, expect=200)
        put(url, {'name': instance_group.name, 'container_run_options': ['--network', 'pasta']}, rando, expect=200)

        patch(url, {field: value}, rando, expect=403)
        instance_group.refresh_from_db()
        assert getattr(instance_group, field) != value

    def test_options_shows_the_global_settings_to_system_admins(self, options, admin, rando, instance_group, settings, default_job_execution_environment):
        settings.DEFAULT_CONTAINER_RUN_OPTIONS = ['--network', 'slirp4netns:enable_ipv6=true']
        settings.ASCENDER_ISOLATION_SHOW_PATHS = ['/etc/pki']
        url = reverse('api:instance_group_detail', kwargs={'pk': instance_group.pk})

        put_meta = options(url, admin, expect=200).data['actions']['PUT']
        assert put_meta['container_run_options']['default'] == ['--network', 'slirp4netns:enable_ipv6=true']
        assert put_meta['isolation_show_paths']['default'] == ['/etc/pki']

        instance_group.admin_role.members.add(rando)
        put_meta = options(url, rando, expect=200).data['actions']['PUT']
        assert 'default' not in put_meta['container_run_options']

    def test_shown_to_whoever_reads_the_global_settings(self, get, admin, rando, system_auditor, instance_group):
        instance_group.task_env = {'HTTPS_PROXY': 'http://user:sekrit@proxy.lab:3128'}
        instance_group.save()
        instance_group.read_role.members.add(rando)
        url = reverse('api:instance_group_detail', kwargs={'pk': instance_group.pk})

        for user in (admin, system_auditor):
            assert get(url, user, expect=200).data['task_env'] == {'HTTPS_PROXY': 'http://user:sekrit@proxy.lab:3128'}

        resp = get(url, rando, expect=200)
        for field in InstanceGroup.EXECUTION_SETTINGS_FIELDS:
            assert field not in resp.data
        assert 'sekrit' not in str(get(reverse('api:instance_group_list'), rando, expect=200).data)
