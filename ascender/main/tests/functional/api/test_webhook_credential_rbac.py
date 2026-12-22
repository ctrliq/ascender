"""
A template's webhook credential has its token sent with every status post a
webhook-triggered job makes, to a status URL taken from the (template admin
signed) payload. Attaching one therefore has to need use of the credential,
the same as any other credential on a template.
"""

import pytest

from ascender.api.versioning import reverse
from ascender.main.models import Credential, CredentialType, JobTemplate, Organization, WorkflowJobTemplate
from ascender.main.models.mixins import WebhookTemplateMixin

SERVICES = [s for s, _ in WebhookTemplateMixin.SERVICES]


def make_token_credential(service, organization, name='other-org-token'):
    cred_type = CredentialType.defaults['{}_token'.format(service)]()
    cred_type.save()
    return Credential.objects.create(credential_type=cred_type, name=name, organization=organization, inputs={'token': 'secret-token'})


@pytest.fixture
def other_org():
    return Organization.objects.create(name='other-org')


@pytest.fixture
def jt_user(rando, organization, project, inventory):
    """An organization member with use of a project and an inventory, and nothing else."""
    organization.member_role.members.add(rando)
    project.use_role.members.add(rando)
    inventory.use_role.members.add(rando)
    return rando


@pytest.fixture
def own_jt(jt_user, organization, project, inventory):
    jt = JobTemplate.objects.create(name='own-jt', organization=organization, project=project, inventory=inventory, playbook='helloworld.yml')
    jt.admin_role.members.add(jt_user)
    return jt


@pytest.fixture
def wf_admin(rando, organization):
    organization.workflow_admin_role.members.add(rando)
    return rando


# Job templates


@pytest.mark.django_db
@pytest.mark.parametrize('service', SERVICES)
def test_jt_admin_cannot_attach_unusable_webhook_credential(own_jt, jt_user, other_org, patch, service):
    cred = make_token_credential(service, other_org)
    url = reverse('api:job_template_detail', kwargs={'pk': own_jt.pk})
    patch(url, {'webhook_service': service, 'webhook_credential': cred.pk}, user=jt_user, expect=403)
    own_jt.refresh_from_db()
    assert own_jt.webhook_credential is None


@pytest.mark.django_db
@pytest.mark.parametrize('service', SERVICES)
def test_jt_admin_can_attach_usable_webhook_credential(own_jt, jt_user, other_org, patch, service):
    cred = make_token_credential(service, other_org)
    cred.use_role.members.add(jt_user)
    url = reverse('api:job_template_detail', kwargs={'pk': own_jt.pk})
    patch(url, {'webhook_service': service, 'webhook_credential': cred.pk}, user=jt_user, expect=200)
    own_jt.refresh_from_db()
    assert own_jt.webhook_credential == cred


@pytest.mark.django_db
def test_jt_create_with_unusable_webhook_credential(jt_user, project, inventory, other_org, post):
    cred = make_token_credential('github', other_org)
    url = reverse('api:job_template_list')
    data = {
        'name': 'new-jt',
        'project': project.pk,
        'inventory': inventory.pk,
        'playbook': 'helloworld.yml',
        'webhook_service': 'github',
        'webhook_credential': cred.pk,
    }
    post(url, data, user=jt_user, expect=403)
    assert not JobTemplate.objects.filter(name='new-jt').exists()

    cred.use_role.members.add(jt_user)
    post(url, data, user=jt_user, expect=201)
    assert JobTemplate.objects.get(name='new-jt').webhook_credential == cred


@pytest.mark.django_db
def test_jt_admin_can_clear_unusable_webhook_credential(own_jt, jt_user, other_org, patch):
    # Getting rid of a credential never hands out its token, so a template
    # admin must not be stuck with one they cannot use
    cred = make_token_credential('github', other_org)
    own_jt.webhook_service = 'github'
    own_jt.webhook_credential = cred
    own_jt.save()
    url = reverse('api:job_template_detail', kwargs={'pk': own_jt.pk})
    patch(url, {'webhook_credential': None}, user=jt_user, expect=200)
    own_jt.refresh_from_db()
    assert own_jt.webhook_credential is None


@pytest.mark.django_db
@pytest.mark.parametrize('cleared', [None, ''])
def test_jt_admin_without_project_or_inventory_use_can_clear_webhook_credential(own_jt, jt_user, project, inventory, other_org, patch, cleared):
    # Removing it grants nothing, so it must not need the use of the
    # template's other resources either
    project.use_role.members.remove(jt_user)
    inventory.use_role.members.remove(jt_user)
    cred = make_token_credential('github', other_org)
    own_jt.webhook_service = 'github'
    own_jt.webhook_credential = cred
    own_jt.save()
    url = reverse('api:job_template_detail', kwargs={'pk': own_jt.pk})
    patch(url, {'webhook_credential': cleared, 'description': 'cleared'}, user=jt_user, expect=200)
    own_jt.refresh_from_db()
    assert own_jt.webhook_credential is None
    # anything sensitive alongside it still needs those
    own_jt.webhook_credential = cred
    own_jt.save()
    patch(url, {'webhook_credential': cleared, 'playbook': 'alt-helloworld.yml'}, user=jt_user, expect=403)
    own_jt.refresh_from_db()
    assert own_jt.webhook_credential == cred


@pytest.mark.django_db
def test_jt_admin_unchanged_unusable_webhook_credential(own_jt, jt_user, other_org, patch):
    # Resubmitting the credential already there, as a PUT-style client does,
    # attaches nothing new
    cred = make_token_credential('github', other_org)
    own_jt.webhook_service = 'github'
    own_jt.webhook_credential = cred
    own_jt.save()
    url = reverse('api:job_template_detail', kwargs={'pk': own_jt.pk})
    patch(url, {'webhook_credential': cred.pk, 'playbook': 'alt-helloworld.yml'}, user=jt_user, expect=200)
    own_jt.refresh_from_db()
    assert own_jt.playbook == 'alt-helloworld.yml'
    assert own_jt.webhook_credential == cred


@pytest.mark.django_db
def test_jt_copy_with_unusable_webhook_credential(own_jt, jt_user, other_org, get, post):
    cred = make_token_credential('github', other_org)
    own_jt.webhook_service = 'github'
    own_jt.webhook_credential = cred
    own_jt.save()
    url = reverse('api:job_template_copy', kwargs={'pk': own_jt.pk})
    assert get(url, user=jt_user, expect=200).data['can_copy'] is False
    post(url, {'name': 'copied-jt'}, user=jt_user, expect=403)
    assert not JobTemplate.objects.filter(name='copied-jt').exists()

    cred.use_role.members.add(jt_user)
    assert get(url, user=jt_user, expect=200).data['can_copy'] is True


@pytest.mark.django_db
def test_jt_copy_capability_with_unusable_webhook_credential(own_jt, jt_user, other_org, get):
    cred = make_token_credential('github', other_org)
    own_jt.webhook_service = 'github'
    own_jt.webhook_credential = cred
    own_jt.save()
    url = reverse('api:job_template_detail', kwargs={'pk': own_jt.pk})
    assert get(url, user=jt_user, expect=200).data['summary_fields']['user_capabilities']['copy'] is False


@pytest.mark.django_db
def test_jt_list_copy_capability_with_unusable_webhook_credential(own_jt, jt_user, organization, project, inventory, other_org, get):
    # The list works its capabilities out for the whole page at once, apart
    # from the detail view's can_copy, and has to agree with it
    plain = JobTemplate.objects.create(name='plain-jt', organization=organization, project=project, inventory=inventory, playbook='helloworld.yml')
    plain.admin_role.members.add(jt_user)
    cred = make_token_credential('github', other_org)
    own_jt.webhook_service = 'github'
    own_jt.webhook_credential = cred
    own_jt.save()

    def copy_capabilities():
        results = get(reverse('api:job_template_list'), user=jt_user, expect=200).data['results']
        return {r['name']: r['summary_fields']['user_capabilities']['copy'] for r in results}

    assert copy_capabilities() == {'own-jt': False, 'plain-jt': True}
    cred.use_role.members.add(jt_user)
    assert copy_capabilities() == {'own-jt': True, 'plain-jt': True}


# Workflow job templates


@pytest.mark.django_db
@pytest.mark.parametrize('service', SERVICES)
def test_wfjt_admin_cannot_attach_unusable_webhook_credential(workflow_job_template, wf_admin, other_org, patch, service):
    cred = make_token_credential(service, other_org)
    url = reverse('api:workflow_job_template_detail', kwargs={'pk': workflow_job_template.pk})
    patch(url, {'webhook_service': service, 'webhook_credential': cred.pk}, user=wf_admin, expect=403)
    workflow_job_template.refresh_from_db()
    assert workflow_job_template.webhook_credential is None

    cred.use_role.members.add(wf_admin)
    patch(url, {'webhook_service': service, 'webhook_credential': cred.pk}, user=wf_admin, expect=200)
    workflow_job_template.refresh_from_db()
    assert workflow_job_template.webhook_credential == cred


@pytest.mark.django_db
def test_wfjt_create_with_unusable_webhook_credential(organization, wf_admin, other_org, post):
    cred = make_token_credential('github', other_org)
    url = reverse('api:workflow_job_template_list')
    data = {'name': 'new-wfjt', 'organization': organization.pk, 'webhook_service': 'github', 'webhook_credential': cred.pk}
    post(url, data, user=wf_admin, expect=403)
    assert not WorkflowJobTemplate.objects.filter(name='new-wfjt').exists()

    cred.use_role.members.add(wf_admin)
    post(url, data, user=wf_admin, expect=201)
    assert WorkflowJobTemplate.objects.get(name='new-wfjt').webhook_credential == cred


@pytest.mark.django_db
def test_wfjt_admin_can_clear_unusable_webhook_credential(workflow_job_template, wf_admin, other_org, patch):
    cred = make_token_credential('github', other_org)
    workflow_job_template.webhook_service = 'github'
    workflow_job_template.webhook_credential = cred
    workflow_job_template.save()
    url = reverse('api:workflow_job_template_detail', kwargs={'pk': workflow_job_template.pk})
    patch(url, {'webhook_credential': None}, user=wf_admin, expect=200)
    workflow_job_template.refresh_from_db()
    assert workflow_job_template.webhook_credential is None


@pytest.mark.django_db
def test_wfjt_copy_with_unusable_webhook_credential(workflow_job_template, wf_admin, other_org, post):
    cred = make_token_credential('github', other_org)
    workflow_job_template.webhook_service = 'github'
    workflow_job_template.webhook_credential = cred
    workflow_job_template.save()
    url = reverse('api:workflow_job_template_copy', kwargs={'pk': workflow_job_template.pk})
    post(url, {'name': 'copied-wfjt'}, user=wf_admin, expect=403)
    assert not WorkflowJobTemplate.objects.filter(name='copied-wfjt').exists()

    cred.use_role.members.add(wf_admin)
    post(url, {'name': 'copied-wfjt'}, user=wf_admin, expect=201)
    assert WorkflowJobTemplate.objects.get(name='copied-wfjt').webhook_credential == cred


@pytest.mark.django_db
def test_wfjt_copy_capabilities_with_unusable_webhook_credential(organization, workflow_job_template, wf_admin, other_org, get):
    # Everything that offers a copy has to agree with the copy endpoint's POST
    plain = WorkflowJobTemplate.objects.create(name='plain-wfjt', organization=organization)
    cred = make_token_credential('github', other_org)
    workflow_job_template.webhook_service = 'github'
    workflow_job_template.webhook_credential = cred
    workflow_job_template.save()
    copy_url = reverse('api:workflow_job_template_copy', kwargs={'pk': workflow_job_template.pk})
    detail_url = reverse('api:workflow_job_template_detail', kwargs={'pk': workflow_job_template.pk})

    def capabilities():
        copy = get(copy_url, user=wf_admin, expect=200).data
        detail = get(detail_url, user=wf_admin, expect=200).data['summary_fields']['user_capabilities']['copy']
        results = get(reverse('api:workflow_job_template_list'), user=wf_admin, expect=200).data['results']
        listed = {r['name']: r['summary_fields']['user_capabilities']['copy'] for r in results}
        return copy['can_copy'], copy['can_copy_without_user_input'], detail, listed

    assert capabilities() == (False, False, False, {workflow_job_template.name: False, plain.name: True})
    cred.use_role.members.add(wf_admin)
    assert capabilities() == (True, True, True, {workflow_job_template.name: True, plain.name: True})


@pytest.mark.django_db
def test_wfjt_non_admin_cannot_probe_credential_ids(workflow_job_template, rando, other_org, patch):
    # Someone who cannot change the template must get the same 403 whether the
    # id names a credential or not
    workflow_job_template.read_role.members.add(rando)
    cred = make_token_credential('github', other_org)
    url = reverse('api:workflow_job_template_detail', kwargs={'pk': workflow_job_template.pk})
    for pk in (cred.pk, 99999):
        patch(url, {'webhook_service': 'github', 'webhook_credential': pk}, user=rando, expect=403)


# reference_obj is how internal copy code hands over the object to check. One
# in a request body must not stand in for what the request sets, nor break the
# check of anything else.

FORGED_REFERENCE_OBJS = [None, '', 'x', 0, {}, []]


@pytest.mark.django_db
@pytest.mark.parametrize('reference_obj', FORGED_REFERENCE_OBJS)
def test_jt_request_reference_obj_is_not_trusted(own_jt, jt_user, project, inventory, other_org, patch, post, reference_obj):
    cred = make_token_credential('github', other_org)
    url = reverse('api:job_template_detail', kwargs={'pk': own_jt.pk})
    patch(url, {'webhook_service': 'github', 'webhook_credential': cred.pk, 'reference_obj': reference_obj}, user=jt_user, expect=403)
    own_jt.refresh_from_db()
    assert own_jt.webhook_credential is None

    data = {
        'name': 'new-jt',
        'project': project.pk,
        'inventory': inventory.pk,
        'playbook': 'helloworld.yml',
        'webhook_service': 'github',
        'webhook_credential': cred.pk,
        'reference_obj': reference_obj,
    }
    post(reverse('api:job_template_list'), data, user=jt_user, expect=403)
    assert not JobTemplate.objects.filter(name='new-jt').exists()


@pytest.mark.django_db
@pytest.mark.parametrize('reference_obj', FORGED_REFERENCE_OBJS)
def test_wfjt_request_reference_obj_is_not_trusted(organization, workflow_job_template, wf_admin, other_org, patch, post, reference_obj):
    cred = make_token_credential('github', other_org)
    url = reverse('api:workflow_job_template_detail', kwargs={'pk': workflow_job_template.pk})
    patch(url, {'webhook_service': 'github', 'webhook_credential': cred.pk, 'reference_obj': reference_obj}, user=wf_admin, expect=403)
    workflow_job_template.refresh_from_db()
    assert workflow_job_template.webhook_credential is None

    data = {'name': 'new-wfjt', 'organization': organization.pk, 'webhook_service': 'github', 'webhook_credential': cred.pk, 'reference_obj': reference_obj}
    post(reverse('api:workflow_job_template_list'), data, user=wf_admin, expect=403)
    assert not WorkflowJobTemplate.objects.filter(name='new-wfjt').exists()


@pytest.mark.django_db
@pytest.mark.parametrize('reference_obj', FORGED_REFERENCE_OBJS)
def test_request_reference_obj_is_ignored(own_jt, jt_user, organization, wf_admin, patch, post, reference_obj):
    # these used to fail with an AttributeError, a 500, for a value without
    # the attributes looked up on it
    url = reverse('api:job_template_detail', kwargs={'pk': own_jt.pk})
    patch(url, {'playbook': 'alt-helloworld.yml', 'reference_obj': reference_obj}, user=jt_user, expect=200)
    post(
        reverse('api:workflow_job_template_list'),
        {'name': 'plain-wfjt', 'organization': organization.pk, 'reference_obj': reference_obj},
        user=wf_admin,
        expect=201,
    )
