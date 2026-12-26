#!/usr/bin/env python3
"""Set up the development Infisical for the infisical credential plugins.

Run by `make infisical-seed` against the Infisical `make infisical-start`
brings up, this makes what a lookup needs: the instance's admin and
organization, a project with secrets in two environments, folders, an
import and references, a second project, a third the identities are not
in, a machine identity that logs in with Universal Auth (a client ID and
secret, for the Infisical Secrets Lookup type) and one that logs in with a
token Ascender signs for the job (JWT Auth, for the OIDC type), both
allowed to read the first two projects. It ends by printing what goes in
the credentials.

Standard library only, so it runs from the host with nothing installed.
Re-running it is safe: what exists is left alone, apart from the OIDC
identity's settings, which follow Ascender's issuer, and a new client
secret, since Infisical shows one only when it is made. It works as the
admin identity Infisical makes when the instance is set up, whose token it
keeps in .bootstrap.json beside this script.

    tools/infisical/seed.py
    tools/infisical/seed.py --url http://localhost:8089 --ascender-url http://localhost:8070
"""

from __future__ import annotations

import argparse
import json
import pathlib
import sys
import time
import urllib.error
import urllib.parse
import urllib.request

DEFAULT_URL = 'http://localhost:8089'
DEFAULT_ASCENDER_URL = 'http://localhost:8070'
# Where the containers of the development stack's network reach each other:
# the URL of the credential, which is also the audience of the token Ascender
# signs, and where Infisical fetches Ascender's signing keys.
CREDENTIAL_URL = 'http://infisical:8080'
DEFAULT_JWKS_URL = 'http://ascender_web:8070/api/o/.well-known/jwks.json'
# The instance's admin: development values, not secrets.
EMAIL = 'admin@example.com'
PASSWORD = 'ascender-dev-infisical'
ORGANIZATION = 'Ascender Development'
PROJECT = 'Ascender'
IDENTITY = 'ascender'
OIDC_IDENTITY = 'ascender-oidc'
# What setting the instance up answered, kept beside this script (git-ignored):
# the token of the instance's admin identity, which does not expire and is
# shown only then, and the organization's id.
STATE = pathlib.Path(__file__).with_name('.bootstrap.json')

SSH_KEY = (
    '-----BEGIN OPENSSH PRIVATE KEY-----\n'
    'bm90IGEga2V5OiBhIG11bHRpLWxpbmUgdmFsdWUgdG8gbG9vayB1cA==\n'
    '-----END OPENSSH PRIVATE KEY-----\n'
)
# (environment, path, name), a parent before what is inside it.
FOLDERS = [('dev', '/', 'app'), ('dev', '/app', 'db'), ('dev', '/', 'shared')]
# (environment, path, name, value). REFERENCE and PROD_REFERENCE show that a
# lookup gets the value a reference stands for, in another environment too.
SECRETS = [
    ('dev', '/', 'DB_PASSWORD', 'dev-db-password'),
    ('dev', '/', 'API_TOKEN', 'dev-api-token'),
    ('dev', '/', 'SSH_KEY', SSH_KEY),
    ('dev', '/', 'REFERENCE', 'postgres://app:${DB_PASSWORD}@db/app'),
    ('dev', '/', 'PROD_REFERENCE', 'postgres://app:${prod.DB_PASSWORD}@db/app'),
    ('dev', '/app', 'DB_PASSWORD', 'dev-app-db-password'),
    ('dev', '/app/db', 'DB_PASSWORD', 'dev-app-db-db-password'),
    ('dev', '/shared', 'SMTP_PASSWORD', 'dev-shared-smtp-password'),
    ('prod', '/', 'DB_PASSWORD', 'prod-db-password'),
]
# (environment, path, the environment and path it imports): a lookup in
# dev:/app finds SMTP_PASSWORD.
IMPORTS = [('dev', '/app', 'dev', '/shared')]
# What API_TOKEN gets as its second version.
API_TOKEN_2 = 'dev-api-token-2'
# The other projects: (name, whether the identities may read it, secrets).
# A lookup in Finance is refused.
OTHER_PROJECTS = [
    ('Network', True, [
        ('dev', '/', 'SWITCH_PASSWORD', 'dev-switch-password'),
        ('prod', '/', 'SWITCH_PASSWORD', 'prod-switch-password'),
        ('prod', '/', 'ENABLE_SECRET', 'prod-enable-secret'),
    ]),
    ('Finance', False, [('prod', '/', 'LEDGER_KEY', 'prod-ledger-key')]),
]


class InfisicalError(RuntimeError):
    def __init__(self, message: str, status: int = 0) -> None:
        super().__init__(message)
        self.status = status


class _NoRedirect(urllib.request.HTTPRedirectHandler):
    """Refuse redirects: urllib would send the Authorization header on to
    whatever host the redirect names, and turn a POST into a GET."""

    def redirect_request(self, req, fp, code, msg, headers, newurl):
        return None


_opener = urllib.request.build_opener(_NoRedirect)


def fetch(method: str, url: str, body=None, token: str = ''):
    data = json.dumps(body).encode() if body is not None else None
    req = urllib.request.Request(url, data=data, method=method)
    req.add_header('Accept', 'application/json')
    if data is not None:
        req.add_header('Content-Type', 'application/json')
    if token:
        req.add_header('Authorization', f'Bearer {token}')
    try:
        with _opener.open(req, timeout=60) as resp:
            raw = resp.read()
    except urllib.error.HTTPError as exc:
        if 300 <= exc.code < 400:
            raise InfisicalError(f'{method} {url} was redirected ({exc.code}): not followed; pass the address the service answers on', exc.code) from None
        detail = exc.read().decode('utf-8', 'replace')[:1000]
        raise InfisicalError(f'{method} {url} returned {exc.code}\n{detail}', exc.code) from None
    except (urllib.error.URLError, OSError) as exc:
        raise InfisicalError(f'cannot reach {url}: {getattr(exc, "reason", exc)}') from None
    try:
        return json.loads(raw) if raw else None
    except ValueError:
        raise InfisicalError(f'{method} {url} did not answer with JSON: is this the right address?') from None


class Infisical:
    def __init__(self, url: str, verbose: bool = False) -> None:
        self.url = url.rstrip('/')
        self.token = ''
        self.verbose = verbose
        self.created = 0
        self.existing = 0

    def call(self, method: str, path: str, body=None, /, **params):
        if params:
            path = f'{path}?{urllib.parse.urlencode(params)}'
        return fetch(method, f'{self.url}/api{path}', body, self.token)

    def find(self, path: str, /, **params):
        """The answer to a GET, or None when Infisical has no such thing."""
        try:
            return self.call('GET', path, **params)
        except InfisicalError as exc:
            if exc.status == 404:
                return None
            raise

    def note(self, made: bool, what: str) -> None:
        if made:
            self.created += 1
        else:
            self.existing += 1
        if self.verbose:
            print(f'  {"+" if made else "="} {what}')


def wait_for(inf: Infisical, attempts: int = 60) -> None:
    """Infisical runs its migrations on first boot, so give it time to answer."""
    for attempt in range(attempts):
        try:
            inf.call('GET', '/status')
            return
        except InfisicalError:
            if attempt == attempts - 1:
                raise
            if attempt == 0:
                print(f'Waiting for Infisical at {inf.url} ...')
            time.sleep(5)


def sign_in(inf: Infisical) -> str:
    """Set a new instance up, take the token of its admin identity and
    return the organization's id."""
    try:
        answer = inf.call('POST', '/v1/admin/bootstrap', {'email': EMAIL, 'password': PASSWORD, 'organization': ORGANIZATION})
    except InfisicalError as exc:
        # An instance takes this once, and shows the token only then.
        if exc.status != 400:
            raise
        try:
            state = json.loads(STATE.read_text())
        except (OSError, ValueError):
            state = {}
        # The token is only ever sent to the Infisical that issued it.
        if state.get('url') != inf.url:
            raise InfisicalError(f'The Infisical at {inf.url} was not set up by this script ({STATE} is not there, or is another one\'s): make infisical-reset starts a new one.') from None
        inf.note(False, 'instance already set up')
    else:
        state = {'url': inf.url, 'token': answer['identity']['credentials']['token'], 'organization': answer['organization']['id']}
        STATE.touch(mode=0o600)
        STATE.write_text(json.dumps(state))
        inf.note(True, f'admin {EMAIL} and organization {ORGANIZATION}')
    inf.token = state['token']
    return state['organization']


def seed_project(inf: Infisical, name: str, folders: list, secrets: list, imports: list) -> str:
    for project in inf.call('GET', '/v1/projects')['projects']:
        if project['name'] == name:
            inf.note(False, f'project {name}')
            break
    else:
        project = inf.call('POST', '/v1/projects', {'projectName': name, 'type': 'secret-manager'})['project']
        inf.note(True, f'project {name}')
    pid = project['id']
    # The admin identity made the project: the admin user is added to it,
    # to see it in a browser.
    members = inf.call('GET', f'/v1/projects/{pid}/memberships')['memberships']
    made = not any(m['user'].get('email') == EMAIL for m in members)
    if made:
        inf.call('POST', f'/v1/projects/{pid}/memberships', {'emails': [EMAIL], 'roleSlugs': ['admin']})
    inf.note(made, f'{EMAIL} in project {name}')
    for environment, path, folder in folders:
        made = not any(f['name'] == folder for f in inf.call('GET', '/v2/folders', projectId=pid, environment=environment, path=path)['folders'])
        if made:
            inf.call('POST', '/v2/folders', {'projectId': pid, 'environment': environment, 'path': path, 'name': folder})
        inf.note(made, f'folder {environment}:{path.rstrip("/")}/{folder}')
    for environment, path, secret, value in secrets:
        made = inf.find(f'/v4/secrets/{secret}', projectId=pid, environment=environment, secretPath=path) is None
        if made:
            inf.call('POST', f'/v4/secrets/{secret}', {'projectId': pid, 'environment': environment, 'secretPath': path, 'secretValue': value, 'type': 'shared'})
        inf.note(made, f'secret {environment}:{path} {secret}')
    for environment, path, source, source_path in imports:
        there = inf.call('GET', '/v2/secret-imports', projectId=pid, environment=environment, path=path)['secretImports']
        made = not any(i['importEnv']['slug'] == source and i['importPath'] == source_path for i in there)
        if made:
            inf.call('POST', '/v2/secret-imports', {'projectId': pid, 'environment': environment, 'path': path, 'import': {'environment': source, 'path': source_path}})
        inf.note(made, f'import of {source}:{source_path} in {environment}:{path}')
    return pid


def seed_version(inf: Infisical, pid: str) -> None:
    """Give API_TOKEN a second version, for a lookup of its first."""
    where = {'projectId': pid, 'environment': 'dev', 'secretPath': '/'}
    made = inf.call('GET', '/v4/secrets/API_TOKEN', **where)['secret']['version'] == 1
    if made:
        inf.call('PATCH', '/v4/secrets/API_TOKEN', dict(where, secretValue=API_TOKEN_2))
    inf.note(made, 'second version of API_TOKEN')


def seed_identity(inf: Infisical, organization: str, projects: dict, name: str) -> tuple[str, list]:
    """A machine identity that may read the secrets of the projects (ids
    by name): its id and the login methods it has."""
    identity = None
    for membership in inf.call('GET', f'/v2/organizations/{organization}/identity-memberships')['identityMemberships']:
        if membership['identity']['name'] == name:
            identity = membership['identity']
    made = identity is None
    if made:
        identity = inf.call('POST', '/v1/identities', {'name': name, 'organizationId': organization, 'role': 'no-access'})['identity']
    inf.note(made, f'identity {name}')
    for project, pid in projects.items():
        made = inf.find(f'/v1/projects/{pid}/memberships/identities/{identity["id"]}') is None
        if made:
            inf.call('POST', f'/v1/projects/{pid}/memberships/identities/{identity["id"]}', {'role': 'viewer'})
        inf.note(made, f'identity {name} reads project {project}')
    return identity['id'], identity.get('authMethods') or []


def seed_universal_auth(inf: Infisical, identity: str, methods: list) -> tuple[str, str]:
    path = f'/v1/auth/universal-auth/identities/{identity}'
    made = 'universal-auth' not in methods
    auth = inf.call('POST' if made else 'GET', path, {} if made else None)
    inf.note(made, 'Universal Auth')
    client_id = auth['identityUniversalAuth']['clientId']
    secret = inf.call('POST', f'{path}/client-secrets', {'description': 'tools/infisical/seed.py'})['clientSecret']
    return client_id, secret


def seed_jwt_auth(inf: Infisical, identity: str, methods: list, issuer: str, jwks_url: str) -> None:
    made = 'jwt-auth' not in methods
    inf.call('POST' if made else 'PATCH', f'/v1/auth/jwt-auth/identities/{identity}', {
        'configurationType': 'jwks',
        'jwksUrl': jwks_url,
        'jwksCaCert': '',
        'publicKeys': [],
        'boundIssuer': issuer,
        'boundAudiences': CREDENTIAL_URL,
        'boundClaims': {},
        'boundSubject': '',
    })
    inf.note(made, f'JWT Auth for issuer {issuer}')


def ascender_issuer(url: str) -> str:
    """The issuer of the tokens Ascender signs for its jobs."""
    try:
        return fetch('GET', f'{url.rstrip("/")}/api/o/.well-known/openid-configuration')['issuer']
    except InfisicalError as exc:
        if exc.status == 404:
            raise InfisicalError(f'workload identity is off in the Ascender at {url}: set Base URL of the service and Enable Workload Identity in Settings, Miscellaneous System settings') from None
        raise


def main() -> int:
    parser = argparse.ArgumentParser(description=__doc__, formatter_class=argparse.RawDescriptionHelpFormatter)
    parser.add_argument('--url', default=DEFAULT_URL, help=f'Infisical base URL (default {DEFAULT_URL})')
    parser.add_argument('--ascender-url', default=DEFAULT_ASCENDER_URL, help=f'where this host reaches Ascender, to read its issuer (default {DEFAULT_ASCENDER_URL})')
    parser.add_argument('--jwks-url', default=DEFAULT_JWKS_URL, help=f"where Infisical reaches Ascender's signing keys (default {DEFAULT_JWKS_URL})")
    parser.add_argument('--verbose', action='store_true', help='print every object')
    args = parser.parse_args()

    inf = Infisical(args.url, verbose=args.verbose)
    oidc = None
    try:
        wait_for(inf)
        organization = sign_in(inf)
        projects = {PROJECT: seed_project(inf, PROJECT, FOLDERS, SECRETS, IMPORTS)}
        seed_version(inf, projects[PROJECT])
        refused = {}
        for name, readable, secrets in OTHER_PROJECTS:
            (projects if readable else refused)[name] = seed_project(inf, name, [], secrets, [])
        try:
            issuer = ascender_issuer(args.ascender_url)
        except InfisicalError as exc:
            skipped = str(exc).splitlines()[0]
        else:
            oidc, methods = seed_identity(inf, organization, projects, OIDC_IDENTITY)
            seed_jwt_auth(inf, oidc, methods, issuer, args.jwks_url)
        # Last, so that the client secret, which is shown once, is printed.
        client_id, client_secret = seed_universal_auth(inf, *seed_identity(inf, organization, projects, IDENTITY))
    except InfisicalError as exc:
        print(f'\n{exc}', file=sys.stderr)
        return 1

    print(f'{inf.created} created, {inf.existing} already there.')
    print(f'Infisical at {inf.url}: log in as {EMAIL} with the password {PASSWORD}.')
    print('\nInfisical Secrets Lookup credential:')
    print(f'  Infisical URL   {CREDENTIAL_URL}')
    print(f'  Client ID       {client_id}')
    print(f'  Client Secret   {client_secret}')
    print('\nInfisical Secrets Lookup (OIDC) credential:')
    if oidc:
        print(f'  Infisical URL   {CREDENTIAL_URL}')
        print(f'  Identity ID     {oidc}')
        print(f'  (trusts tokens issued by {issuer}, with keys from {args.jwks_url})')
    else:
        print(f'  not set up: {skipped}')
        print('  Run this again once Ascender publishes its issuer.')
    print(f'\nTo link a field to either, in the project {PROJECT}:')
    print(f'  Project ID      {projects[PROJECT]}')
    print('  Environment     dev or prod')
    print('  Secret Path     /; in dev also /app, /app/db and /shared')
    print('  Secret Name     DB_PASSWORD; in dev / also API_TOKEN (two versions), SSH_KEY, REFERENCE and PROD_REFERENCE;')
    print('                  SMTP_PASSWORD in dev /shared, and in dev /app, which imports it')
    print('\nThe other projects:')
    for name, _, secrets in OTHER_PROJECTS:
        where = ', '.join(f'{secret} ({environment})' for environment, _, secret, _ in secrets)
        print(f'  {name:15} {(projects | refused)[name]}  {where}' + ('' if name in projects else '  (the identities are not in it)'))
    return 0


if __name__ == '__main__':
    sys.exit(main())
