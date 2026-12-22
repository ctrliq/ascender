"""
Job statuses are posted back to the webhook service with the webhook
credential's token. The status API URL comes from the webhook payload, which
anyone holding the template's webhook key can write, so the token must only go
to the host the credential's API URL names (or the public service when unset).
"""

from hashlib import sha1
import hmac
import json
from unittest import mock

import pytest

from django.utils.encoding import force_bytes

from ascender.api.versioning import reverse
from ascender.main.models import Credential, CredentialType, Job
from ascender.main.models.mixins import webhook_url_origin


def make_token_credential(service, url=None):
    cred_type = CredentialType.defaults['{}_token'.format(service)]()
    cred_type.save()
    inputs = {'token': 'the-token'}
    if url is not None:
        inputs['url'] = url
    return Credential.objects.create(credential_type=cred_type, name='{}-token'.format(service), inputs=inputs)


@pytest.fixture
def webhook_job(job_factory):
    def factory(service, status_api, url=None):
        job = job_factory()
        job.webhook_service = service
        job.webhook_credential = make_token_credential(service, url)
        job.extra_vars = json.dumps({'awx_webhook_status_api': status_api})
        job.save()
        return job

    return factory


def post_status(job, status='pending'):
    with mock.patch('ascender.main.models.mixins.requests.post') as post:
        post.return_value.status_code = 201
        job.update_webhook_status(status)
    return post


@pytest.mark.parametrize(
    'url, origin',
    [
        ('https://api.github.com/repos/o/r', ('https', 'api.github.com', 443)),
        ('HTTPS://API.GitHub.com:443', ('https', 'api.github.com', 443)),
        ('http://git.example.com:8080/x', ('http', 'git.example.com', 8080)),
        ('https://api.github.com@evil.example/x', ('https', 'evil.example', 443)),
        ('ftp://api.github.com/x', None),
        ('/relative/path', None),
        ('https://host:notaport/x', None),
        # urllib3, which requests connects with, ends the authority at the
        # backslash and goes to sink.example; urllib.parse would say gitlab.com
        ('https://sink.example\\@gitlab.com/api/v4/x', None),
        ('https://sink.example\\@api.github.com/repos/x', None),
        ('https://api.github.com\\.sink.example/repos/x', None),
        ('https://api.github.com /repos/x', None),
        ('https://api.github.com\t/repos/x', None),
        ('https://api.github.com\n.sink.example/repos/x', None),
        ('https://api.github.com\x00.sink.example/repos/x', None),
        ('https://[::1]:8443/x', ('https', '::1', 8443)),
        ('', None),
        (None, None),
    ],
)
def test_webhook_url_origin(url, origin):
    assert webhook_url_origin(url) == origin


@pytest.mark.django_db
@pytest.mark.parametrize(
    'service, status_api',
    [
        ('github', 'https://api.github.com/repos/o/r/statuses/abc'),
        ('github', 'https://api.github.com:443/repos/o/r/statuses/abc'),
        ('gitlab', 'https://gitlab.com/api/v4/projects/1/statuses/abc'),
    ],
)
def test_default_api_url_posts_to_public_service(webhook_job, service, status_api):
    post = post_status(webhook_job(service, status_api))
    assert post.call_count == 1
    assert post.call_args.args[0] == status_api
    assert post.call_args.kwargs['allow_redirects'] is False


@pytest.mark.django_db
@pytest.mark.parametrize(
    'service, status_api',
    [
        ('github', 'http://sink.attacker.svc:8080/steal'),
        ('github', 'http://api.github.com/repos/o/r/statuses/abc'),  # plain http would expose the token
        ('github', 'https://api.github.com.evil.example/repos/o/r/statuses/abc'),
        ('github', 'https://api.github.com@evil.example/repos/o/r/statuses/abc'),
        ('github', 'https://api.github.com:8443/repos/o/r/statuses/abc'),
        ('github', 'https://github.example.com/api/v3/repos/o/r/statuses/abc'),  # GHE needs the URL set
        ('gitlab', 'https://gitlab.example.com/api/v4/projects/1/statuses/abc'),
        ('gitlab', 'not a url'),
        ('gitlab', 'https://sink.example\\@gitlab.com/api/v4/projects/1/statuses/abc'),
        ('github', 'https://sink.example\\@api.github.com/repos/o/r/statuses/abc'),
    ],
)
def test_default_api_url_refuses_other_hosts(webhook_job, service, status_api):
    assert post_status(webhook_job(service, status_api)).call_count == 0


@pytest.mark.django_db
@pytest.mark.parametrize(
    'service, url, status_api, posted',
    [
        ('github', 'https://github.example.com', 'https://github.example.com/api/v3/repos/o/r/statuses/abc', True),
        ('github', 'https://github.example.com/api/v3', 'https://github.example.com/api/v3/repos/o/r/statuses/abc', True),
        ('github', 'https://github.example.com', 'https://api.github.com/repos/o/r/statuses/abc', False),
        ('gitlab', 'https://gitlab.example.com', 'https://gitlab.example.com/api/v4/projects/1/statuses/abc', True),
        ('gitlab', 'https://gitlab.example.com', 'https://gitlab.com/api/v4/projects/1/statuses/abc', False),
        ('gitlab', 'http://gitlab.internal:8929', 'http://gitlab.internal:8929/api/v4/projects/1/statuses/abc', True),
        ('gitlab', 'http://gitlab.internal:8929', 'http://gitlab.internal/api/v4/projects/1/statuses/abc', False),
        ('bitbucket_dc', 'https://bitbucket.example.com', 'https://bitbucket.example.com/rest/build-status/1.0/commits/abc', True),
        ('bitbucket_dc', 'https://bitbucket.example.com', 'https://evil.example/rest/build-status/1.0/commits/abc', False),
    ],
)
def test_configured_api_url(webhook_job, service, url, status_api, posted):
    post = post_status(webhook_job(service, status_api, url=url))
    assert post.call_count == (1 if posted else 0)


@pytest.mark.django_db
def test_bitbucket_without_api_url_posts_nothing(webhook_job):
    # Bitbucket Data Center is always self-hosted, so there is no public default
    job = webhook_job('bitbucket_dc', 'https://bitbucket.example.com/rest/build-status/1.0/commits/abc')
    assert post_status(job).call_count == 0


@pytest.mark.django_db
def test_refused_status_is_logged_without_the_token(webhook_job):
    job = webhook_job('github', 'http://sink.attacker.svc:8080/steal')
    with mock.patch('ascender.main.models.mixins.logger') as logger:
        assert post_status(job).call_count == 0
    (message,), _ = logger.warning.call_args
    assert 'sink.attacker.svc:8080' in message
    assert 'https://api.github.com' in message
    assert 'the-token' not in message


@pytest.mark.django_db
def test_redirect_is_not_reported_as_sent(webhook_job):
    job = webhook_job('github', 'https://api.github.com/repos/o/r/statuses/abc')
    with mock.patch('ascender.main.models.mixins.requests.post') as post, mock.patch('ascender.main.models.mixins.logger') as logger:
        post.return_value.status_code = 302
        job.update_webhook_status('pending')
    assert logger.error.called
    assert not logger.debug.called


# The API URL input on the credential


@pytest.mark.django_db
@pytest.mark.parametrize('service', ['github', 'gitlab', 'bitbucket_dc'])
def test_api_url_input(post, admin, service, organization):
    cred_type = CredentialType.defaults['{}_token'.format(service)]()
    cred_type.save()
    url = reverse('api:credential_list')
    data = {'name': 'c', 'organization': organization.pk, 'credential_type': cred_type.pk, 'inputs': {'token': 't', 'url': 'not a url'}}
    post(url, data, user=admin, expect=400)

    data['inputs']['url'] = 'https://scm.example.com'
    response = post(url, data, user=admin, expect=201)
    assert Credential.objects.get(pk=response.data['id']).get_input('url') == 'https://scm.example.com'

    # still optional, as it was before the field existed
    data['name'] = 'c2'
    del data['inputs']['url']
    post(url, data, user=admin, expect=201)


@pytest.mark.django_db
@pytest.mark.parametrize('service', ['github', 'gitlab', 'bitbucket_dc'])
def test_blank_api_url_input(post, patch, admin, service, organization):
    # The credential form sends a field left blank as '', not as a missing key
    cred_type = CredentialType.defaults['{}_token'.format(service)]()
    cred_type.save()
    data = {'name': 'c', 'organization': organization.pk, 'credential_type': cred_type.pk, 'inputs': {'token': 't', 'url': ''}}
    response = post(reverse('api:credential_list'), data, user=admin, expect=201)
    detail = reverse('api:credential_detail', kwargs={'pk': response.data['id']})

    patch(detail, {'inputs': {'token': '$encrypted$', 'url': 'https://scm.example.com'}}, user=admin, expect=200)
    patch(detail, {'inputs': {'token': '$encrypted$', 'url': ''}}, user=admin, expect=200)
    patch(detail, {'inputs': {'token': '$encrypted$', 'url': 'not a url'}}, user=admin, expect=400)
    assert Credential.objects.get(pk=response.data['id']).get_input('url') == ''


@pytest.mark.django_db
@pytest.mark.parametrize('status_api, posted', [('https://api.github.com/repos/o/r/statuses/abc', True), ('http://sink.attacker.svc:8080/steal', False)])
def test_blank_api_url_posts_to_default(webhook_job, status_api, posted):
    assert post_status(webhook_job('github', status_api, url='')).call_count == (1 if posted else 0)


@pytest.mark.django_db
def test_blank_required_url_is_still_refused(post, admin, organization):
    # Only an optional URL may be left blank
    cred_type = CredentialType.defaults['hashivault_kv']()
    cred_type.save()
    assert 'url' in cred_type.inputs['required']
    data = {'name': 'v', 'organization': organization.pk, 'credential_type': cred_type.pk, 'inputs': {'url': '', 'token': 't', 'api_version': 'v2'}}
    response = post(reverse('api:credential_list'), data, user=admin, expect=400)
    assert 'url' in response.data['inputs']


# The report's proof of concept, through the receiver


@pytest.mark.django_db
def test_payload_status_url_does_not_get_the_token(job_template, project, inventory, post):
    job_template.project = project
    job_template.inventory = inventory
    job_template.webhook_service = 'github'
    job_template.webhook_credential = make_token_credential('github')
    job_template.save()
    assert job_template.webhook_key

    body = json.dumps({'pull_request': {'statuses_url': 'http://sink.attacker.svc:8080/steal', 'head': {'sha': '0123456789abcdef'}}})
    signature = 'sha1={}'.format(hmac.new(force_bytes(job_template.webhook_key), msg=force_bytes(body), digestmod=sha1).hexdigest())
    url = reverse('api:webhook_receiver_github', kwargs={'model_kwarg': 'job_templates', 'pk': job_template.pk})
    with mock.patch('ascender.main.models.mixins.requests.post') as requests_post, mock.patch('ascender.main.models.unified_jobs.UnifiedJob.signal_start'):
        response = post(
            url,
            data=body,
            content_type='application/json',
            HTTP_X_GITHUB_EVENT='pull_request',
            HTTP_X_GITHUB_DELIVERY='poc-guid',
            HTTP_X_HUB_SIGNATURE=signature,
        )
        assert response.status_code == 202
        job = Job.objects.get(webhook_guid='poc-guid')
        assert job.extra_vars_dict['awx_webhook_status_api'] == 'http://sink.attacker.svc:8080/steal'
        for status in ('pending', 'successful'):
            job.update_webhook_status(status)
    assert requests_post.call_count == 0
