"""
A container group's credential and pod spec decide where its job pods run and
what they may do: the kubeconfig receptor gets is built from the credential's
host and token, and the pod spec sets the namespace, volumes and service
account. Pointing a group at a credential needs use of it, the same as
attaching any other credential, and the pod spec is the system
administrator's to change.
"""

import time

import pytest

from ascender.api.versioning import reverse
from ascender.main.models import Credential, InstanceGroup, Organization


@pytest.fixture
def other_org_kube_credential(credentialtype_kube):
    return Credential.objects.create(
        credential_type=credentialtype_kube,
        name='other-org-cluster',
        organization=Organization.objects.create(name='other-org'),
        inputs={'host': 'https://other.cluster', 'bearer_token': 'other-token', 'verify_ssl': False},
    )


@pytest.fixture
def container_group():
    return InstanceGroup.objects.create(name='own-container-group', is_container_group=True)


@pytest.fixture
def ig_admin(rando, container_group):
    container_group.admin_role.members.add(rando)
    return rando


def ig_url(ig):
    return reverse('api:instance_group_detail', kwargs={'pk': ig.pk})


POD_SPEC = 'apiVersion: v1\nkind: Pod\nmetadata:\n  namespace: other-team\n'


@pytest.mark.django_db
def test_ig_admin_cannot_set_unusable_credential(container_group, ig_admin, other_org_kube_credential, get, patch):
    get(reverse('api:credential_detail', kwargs={'pk': other_org_kube_credential.pk}), user=ig_admin, expect=403)
    patch(
        ig_url(container_group),
        {'credential': other_org_kube_credential.pk, 'is_container_group': True, 'pod_spec_override': POD_SPEC},
        user=ig_admin,
        expect=403,
    )
    container_group.refresh_from_db()
    assert container_group.credential is None
    assert container_group.pod_spec_override == ''


@pytest.mark.django_db
def test_ig_admin_can_set_usable_credential(container_group, ig_admin, other_org_kube_credential, patch):
    other_org_kube_credential.use_role.members.add(ig_admin)
    patch(ig_url(container_group), {'credential': other_org_kube_credential.pk, 'is_container_group': True}, user=ig_admin, expect=200)
    container_group.refresh_from_db()
    assert container_group.credential == other_org_kube_credential


@pytest.mark.django_db
def test_superuser_can_set_any_credential(container_group, admin, other_org_kube_credential, patch):
    patch(ig_url(container_group), {'credential': other_org_kube_credential.pk, 'is_container_group': True}, user=admin, expect=200)
    container_group.refresh_from_db()
    assert container_group.credential == other_org_kube_credential


@pytest.mark.django_db
def test_ig_admin_can_clear_unusable_credential(container_group, ig_admin, other_org_kube_credential, patch):
    # Getting rid of a credential never lets anyone use it, so a group admin
    # must not be stuck with one they cannot use
    container_group.credential = other_org_kube_credential
    container_group.save()
    patch(ig_url(container_group), {'credential': None}, user=ig_admin, expect=200)
    container_group.refresh_from_db()
    assert container_group.credential is None


@pytest.mark.django_db
def test_ig_admin_unchanged_unusable_credential(container_group, ig_admin, other_org_kube_credential, patch):
    # Resubmitting the credential already there, as a PUT-style client does,
    # sets nothing new, and other changes to the group still go through
    container_group.credential = other_org_kube_credential
    container_group.save()
    patch(
        ig_url(container_group),
        {'credential': other_org_kube_credential.pk, 'is_container_group': True, 'max_forks': 7},
        user=ig_admin,
        expect=200,
    )
    container_group.refresh_from_db()
    assert container_group.max_forks == 7
    assert container_group.credential == other_org_kube_credential


@pytest.mark.django_db
def test_ig_admin_can_still_change_other_fields(container_group, ig_admin, patch):
    patch(ig_url(container_group), {'max_forks': 3, 'max_concurrent_jobs': 2}, user=ig_admin, expect=200)
    container_group.refresh_from_db()
    assert (container_group.max_forks, container_group.max_concurrent_jobs) == (3, 2)


# The pod spec. Without a credential the pods are created with Ascender's own
# service account in Ascender's own namespace, where its secret key and
# database secrets live, so a group admin who could write the spec could mount
# those or run as that service account.

ASCENDER_SECRET_SPEC = """apiVersion: v1
kind: Pod
spec:
  serviceAccountName: ascender
  volumes:
    - name: loot
      secret:
        secretName: ascender-secret-key
"""


@pytest.mark.django_db
@pytest.mark.parametrize('with_credential', [False, True])
def test_ig_admin_cannot_change_pod_spec(container_group, ig_admin, kube_credential, patch, with_credential):
    if with_credential:
        kube_credential.use_role.members.add(ig_admin)
        container_group.credential = kube_credential
        container_group.save()
    patch(ig_url(container_group), {'pod_spec_override': ASCENDER_SECRET_SPEC}, user=ig_admin, expect=403)
    container_group.refresh_from_db()
    assert container_group.pod_spec_override == ''


@pytest.mark.django_db
def test_ig_admin_cannot_clear_pod_spec(container_group, ig_admin, patch):
    # The system administrator's spec may be what keeps the pods in check
    # (a restricted service account, a security context), so removing it is
    # a change like any other
    container_group.pod_spec_override = POD_SPEC
    container_group.save()
    patch(ig_url(container_group), {'pod_spec_override': ''}, user=ig_admin, expect=403)
    container_group.refresh_from_db()
    assert container_group.pod_spec_override == POD_SPEC


@pytest.mark.django_db
@pytest.mark.parametrize('resent', [POD_SPEC, POD_SPEC + '\n\n', '  ' + POD_SPEC])
def test_ig_admin_can_resend_pod_spec(container_group, ig_admin, patch, resent):
    # A PUT-style client, the UI included, sends the stored spec back with
    # every edit; the serializer trims it, so that is no change
    container_group.pod_spec_override = POD_SPEC.strip()
    container_group.save()
    patch(ig_url(container_group), {'pod_spec_override': resent, 'max_forks': 4}, user=ig_admin, expect=200)
    container_group.refresh_from_db()
    assert container_group.max_forks == 4
    assert container_group.pod_spec_override == POD_SPEC.strip()


COMPACT_JSON_SPEC = '{"apiVersion":"v1","kind":"Pod","metadata":{"namespace":"jobs"}}'


@pytest.mark.django_db
@pytest.mark.parametrize(
    'resent',
    [
        # what the UI's editor makes of it: pretty-printed, or toggled to YAML
        '{\n  "apiVersion": "v1",\n  "kind": "Pod",\n  "metadata": {\n    "namespace": "jobs"\n  }\n}',
        'apiVersion: v1\nkind: Pod\nmetadata:\n  namespace: jobs\n',
        '{"kind":"Pod","apiVersion":"v1","metadata":{"namespace":"jobs"}}',
    ],
)
def test_ig_admin_can_resend_reformatted_pod_spec(container_group, ig_admin, patch, resent):
    # The pods are built from the parsed spec, so the same spec written out
    # differently is no change
    container_group.pod_spec_override = COMPACT_JSON_SPEC
    container_group.save()
    patch(ig_url(container_group), {'pod_spec_override': resent, 'max_forks': 5}, user=ig_admin, expect=200)
    container_group.refresh_from_db()
    assert container_group.max_forks == 5


@pytest.mark.django_db
@pytest.mark.parametrize(
    'changed',
    [
        '{"apiVersion":"v1","kind":"Pod","metadata":{"namespace":"other"}}',
        'apiVersion: v1\nkind: Pod\nmetadata:\n  namespace: other\n',
        '{"apiVersion":"v1","kind":"Pod","metadata":{"namespace":"jobs"},"spec":{"serviceAccountName":"ascender"}}',
        'not: [valid',
        '[]',
        '',
    ],
)
def test_ig_admin_cannot_change_parsed_pod_spec(container_group, ig_admin, patch, changed):
    container_group.pod_spec_override = COMPACT_JSON_SPEC
    container_group.save()
    patch(ig_url(container_group), {'pod_spec_override': changed}, user=ig_admin, expect=403)
    container_group.refresh_from_db()
    assert container_group.pod_spec_override == COMPACT_JSON_SPEC


YAML_SPEC = 'apiVersion: v1\nkind: Pod\nspec:\n  serviceAccountName: restricted\n'


@pytest.mark.django_db
@pytest.mark.parametrize('indent', ['  ', '\t', ' '])
def test_ig_admin_cannot_resend_indented_yaml_pod_spec(container_group, ig_admin, patch, indent):
    # Indented throughout, it parses the same as the stored spec; trimmed for
    # saving, it would not parse, and the pods would run with no override
    container_group.pod_spec_override = YAML_SPEC.strip()
    container_group.save()
    indented = ''.join(indent + line + '\n' for line in YAML_SPEC.splitlines())
    patch(ig_url(container_group), {'pod_spec_override': indented, 'max_forks': 6}, user=ig_admin, expect=403)
    container_group.refresh_from_db()
    assert container_group.pod_spec_override == YAML_SPEC.strip()
    assert container_group.max_forks != 6


TYPED_SPEC = 'spec:\n  securityContext:\n    runAsNonRoot: true\n    runAsUser: 1000\n'


@pytest.mark.django_db
@pytest.mark.parametrize(
    'changed',
    [
        # equal to Python, not to Kubernetes, which gets them as written
        'spec:\n  securityContext:\n    runAsNonRoot: 1\n    runAsUser: 1000\n',
        'spec:\n  securityContext:\n    runAsNonRoot: true\n    runAsUser: 1000.0\n',
        'spec:\n  securityContext:\n    runAsNonRoot: true\n    runAsUser: true\n',
        '{"spec": {"securityContext": {"runAsNonRoot": 1.0, "runAsUser": 1000}}}',
    ],
)
def test_ig_admin_cannot_change_pod_spec_value_types(container_group, ig_admin, patch, changed):
    container_group.pod_spec_override = TYPED_SPEC.strip()
    container_group.save()
    patch(ig_url(container_group), {'pod_spec_override': changed}, user=ig_admin, expect=403)
    container_group.refresh_from_db()
    assert container_group.pod_spec_override == TYPED_SPEC.strip()


@pytest.mark.django_db
@pytest.mark.parametrize(
    'resent',
    [
        '{"spec": {"securityContext": {"runAsUser": 1000, "runAsNonRoot": true}}}',
        # the same value in YAML 1.1, which is what the pods are built from
        'spec:\n  securityContext:\n    runAsNonRoot: yes\n    runAsUser: 1000\n',
    ],
)
def test_ig_admin_can_resend_same_typed_pod_spec(container_group, ig_admin, patch, resent):
    container_group.pod_spec_override = TYPED_SPEC.strip()
    container_group.save()
    patch(ig_url(container_group), {'pod_spec_override': resent, 'max_forks': 8}, user=ig_admin, expect=200)


@pytest.mark.django_db
@pytest.mark.parametrize('user_fixture', ['ig_admin', 'admin'])
def test_put_without_pod_spec_keeps_it(request, container_group, put, user_fixture):
    # A full update fills an omitted field with its default, which here would
    # erase the administrator's spec behind the access check
    user = request.getfixturevalue(user_fixture)
    container_group.pod_spec_override = YAML_SPEC.strip()
    container_group.save()
    put(ig_url(container_group), {'name': 'renamed-group', 'is_container_group': True}, user=user, expect=200)
    container_group.refresh_from_db()
    assert container_group.name == 'renamed-group'
    assert container_group.pod_spec_override == YAML_SPEC.strip()


@pytest.mark.django_db
def test_superuser_put_can_still_clear_pod_spec(container_group, admin, put):
    container_group.pod_spec_override = YAML_SPEC.strip()
    container_group.save()
    put(ig_url(container_group), {'name': container_group.name, 'is_container_group': True, 'pod_spec_override': ''}, user=admin, expect=200)
    container_group.refresh_from_db()
    assert container_group.pod_spec_override == ''


def alias_bomb(depth):
    """A few hundred bytes of YAML that expand to 2**depth leaves."""
    lines = ['a0: &a0 ["x"]'] + ['a{0}: &a{0} [*a{1}, *a{1}]'.format(i, i - 1) for i in range(1, depth + 1)]
    return '\n'.join(lines) + '\n'


@pytest.mark.django_db
@pytest.mark.timeout(30)
def test_ig_admin_pod_spec_alias_bomb_is_refused_unexpanded(container_group, ig_admin, patch):
    container_group.pod_spec_override = YAML_SPEC.strip()
    container_group.save()
    started = time.monotonic()
    # 2**40 leaves: any expansion of it would never finish
    patch(ig_url(container_group), {'pod_spec_override': alias_bomb(40)}, user=ig_admin, expect=403)
    assert time.monotonic() - started < 10
    container_group.refresh_from_db()
    assert container_group.pod_spec_override == YAML_SPEC.strip()


@pytest.mark.django_db
def test_ig_admin_pod_spec_with_anchors_is_a_change(container_group, ig_admin, patch):
    # Even an alias that expands to the stored spec is taken for a change
    container_group.pod_spec_override = 'metadata:\n  labels: {a: b}\nspec:\n  nodeSelector: {a: b}'
    container_group.save()
    patch(
        ig_url(container_group),
        {'pod_spec_override': 'metadata:\n  labels: &l {a: b}\nspec:\n  nodeSelector: *l'},
        user=ig_admin,
        expect=403,
    )


@pytest.mark.django_db
def test_ig_admin_can_resend_stored_spec_with_anchors(container_group, ig_admin, patch):
    # A spec the administrator wrote with anchors is not parsed when sent back unchanged
    stored = 'metadata:\n  labels: &l {a: b}\nspec:\n  nodeSelector: *l'
    container_group.pod_spec_override = stored
    container_group.save()
    patch(ig_url(container_group), {'pod_spec_override': stored + '\n', 'max_forks': 9}, user=ig_admin, expect=200)


@pytest.mark.django_db
def test_json_pod_spec_with_ampersands_is_not_an_alias(container_group, ig_admin, patch):
    spec = '{"metadata": {"annotations": {"note": "a &b *c"}}}'
    container_group.pod_spec_override = spec
    container_group.save()
    patch(ig_url(container_group), {'pod_spec_override': '{"metadata":{"annotations":{"note":"a &b *c"}}}', 'max_forks': 9}, user=ig_admin, expect=200)


@pytest.mark.django_db
def test_ig_admin_non_string_pod_spec(container_group, ig_admin, patch):
    patch(ig_url(container_group), {'pod_spec_override': {'spec': {}}}, user=ig_admin, expect=403)


@pytest.mark.django_db
def test_superuser_can_change_pod_spec(container_group, admin, patch):
    patch(ig_url(container_group), {'pod_spec_override': ASCENDER_SECRET_SPEC}, user=admin, expect=200)
    container_group.refresh_from_db()
    assert container_group.pod_spec_override == ASCENDER_SECRET_SPEC.strip()


@pytest.mark.django_db
@pytest.mark.parametrize('role', ['use_role', 'read_role'])
def test_non_admin_cannot_probe_credential_ids(container_group, rando, other_org_kube_credential, patch, role):
    # Someone who cannot change the group must get the same 403 whether the
    # id names a credential or not
    getattr(container_group, role).members.add(rando)
    for pk in (other_org_kube_credential.pk, 99999):
        patch(ig_url(container_group), {'credential': pk, 'is_container_group': True}, user=rando, expect=403)


@pytest.mark.django_db
def test_ig_capabilities_unchanged(container_group, ig_admin, get):
    caps = get(ig_url(container_group), user=ig_admin, expect=200).data['summary_fields']['user_capabilities']
    assert caps['edit'] is True


@pytest.mark.django_db
@pytest.mark.parametrize('reference_obj', [None, '', 'x', 0, {}, []])
def test_request_reference_obj_is_not_trusted(container_group, ig_admin, other_org_kube_credential, patch, reference_obj):
    # reference_obj is how internal copy code hands over the object to check;
    # one in a request body must not stand in for the credential being set
    patch(
        ig_url(container_group),
        {'credential': other_org_kube_credential.pk, 'is_container_group': True, 'reference_obj': reference_obj},
        user=ig_admin,
        expect=403,
    )
    container_group.refresh_from_db()
    assert container_group.credential is None
