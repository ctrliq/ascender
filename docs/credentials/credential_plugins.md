# Credential Plugins

By default, the secret values of a credential (SSH passwords and private keys,
API tokens for cloud services, and so on) are stored in Ascender's database,
encrypted with AES-256 in CBC mode and authenticated with an HMAC-SHA256 (see
[Extracting Credential Values](extract_credentials.md)).

Instead of storing a secret, a credential can have it looked up in a
third-party secret management system, such as HashiCorp Vault or Microsoft
Azure Key Vault. A looked-up value is never stored: it is fetched every time
something that uses the credential starts, generally a job, a project update
or an inventory update, just before the playbook or the inventory plugin runs.

The lookups are in `src/internal/credplugins` (one file per secret store, and
the list of plugins in `plugins.go`). Resolving a credential's looked-up fields
and the test endpoints are in `src/internal/api/credentials_external.go`, and
the input sources that link a field to a lookup in
`src/internal/api/credential_input_sources.go`. The lookup credential types
themselves, with their inputs and metadata fields, are among the managed
types in `src/internal/models/managed_credential_types.json`.

## Supported plugins

Each plugin is a managed credential type of the `external` kind. A credential
of that type holds what is needed to reach and log in to the secret store; the
*metadata*, given where a field is linked to it, says which secret to fetch.

| Credential type | Namespace | Metadata |
|---|---|---|
| HashiCorp Vault Secret Lookup | `hashivault_kv` | `secret_backend`, `secret_path`, `auth_path`, `secret_key`, `secret_version` |
| HashiCorp Vault Secret Lookup (OIDC) | `hashivault_kv_oidc` | the same |
| HashiCorp Vault Signed SSH | `hashivault_ssh` | `public_key`, `secret_path`, `auth_path`, `role`, `valid_principals` |
| HashiCorp Vault Signed SSH (OIDC) | `hashivault_ssh_oidc` | the same |
| CyberArk Central Credential Provider Lookup | `aim` | `object_query`, `object_query_format` (`Exact` or `Regexp`), `object_property`, `reason` |
| CyberArk Conjur Secrets Manager Lookup | `conjur` | `secret_path`, `secret_version` |
| Centrify Vault Credential Provider Lookup | `centrify_vault_kv` | `account-name`, `system-name` |
| Thycotic DevOps Secrets Vault | `thycotic_dsv` | `path`, `secret_field`, `secret_decoding` (`No Decoding` or `Decode Base64`) |
| Thycotic Secret Server | `thycotic_tss` | `secret_id`, `secret_field` |
| AWS Secrets Manager lookup | `aws_secretsmanager_credential` | `region_name`, `secret_name` |
| Microsoft Azure Key Vault | `azure_kv` | `secret_field`, `secret_version` |
| Bitwarden Secrets Manager Lookup | `bitwarden_sm` | `secret_id`, `secret_field` (`value`, `key` or `note`) |
| 1Password Connect Server Lookup | `onepassword_connect` | `vault`, `item`, `field`, `section` |
| Doppler Secrets Lookup | `doppler` | `project`, `config`, `secret` |
| Doppler Short-Lived Service Token Lookup | `doppler_service_token` | `project`, `config`, `ttl` |
| Infisical Secrets Lookup | `infisical` | `project_id`, `environment`, `secret_path`, `secret_name`, `secret_version` |
| Infisical Secrets Lookup (OIDC) | `infisical_oidc` | the same |
| GitHub App Installation Access Token Lookup | `github_app_lookup` | `description` (see [github_app.md](github_app.md)) |

`GET /api/v2/credential_types/<id>/` shows a type's input fields under
`inputs.fields`, its metadata fields under `inputs.metadata`, and which of
both are required under `inputs.required`.

The list is fixed. Ascender does not load plugins from anywhere else, and a
custom credential type cannot be an external one (custom types are `cloud`
or `net`, see [Custom Credential Types](custom_credential_types.md)).

## Linking a field to a secret store

Pulling a secret from a secret store generally takes three steps. To give a
Machine credential with the static username `example-user` a password kept in
HashiCorp Vault's key/value store:

1. Create the Machine credential with the username `example-user`.
2. Create a second credential, of the HashiCorp Vault Secret Lookup type, that
   *authenticates* with Vault: in this example, its URL and a Vault token.
3. *Link* the Machine credential's `password` field to the Vault credential,
   with metadata saying where the secret is (for example the path
   `/kv/example` and the key `password`).

A link is a *credential input source*:
`POST /api/v2/credentials/<target id>/input_sources/` (or
`POST /api/v2/credential_input_sources/` with `target_credential`), with the
`source_credential`, the `input_field_name` and the `metadata`. Creating one
takes admin on the target credential and use on the source credential. A link
is refused when:

* the source is not of an external type (`Source must be an external
  credential`);
* the source and the target are the same credential (`Target and source
  credentials must be different`);
* the field is not one of the target type's fields (`Input field must be
  defined on target credential (options are ...).`);
* the field is already linked: each field has at most one input source;
* the metadata does not match the source type's metadata fields: a field of
  the wrong type, a value that is not among its choices, a required field left
  empty (`required for <type name>`), or a key the type does not declare;
* the link would close a loop (`This would create a circular dependency
  between credentials`).

Any field of any credential can be linked, including the fields of custom
credential types: an AWS credential could take its access key and secret key
from a secret store just as well.

Through the API, the three steps of the example above are (with an OAuth2
token in `$TOKEN`, and the ids the answers give):

```shell
# The ids of the Machine and HashiCorp Vault Secret Lookup types
curl -s -H "Authorization: Bearer $TOKEN" \
    "https://ascender.example.com/api/v2/credential_types/?namespace=ssh"
curl -s -H "Authorization: Bearer $TOKEN" \
    "https://ascender.example.com/api/v2/credential_types/?namespace=hashivault_kv"

# 1. The Machine credential, with only the username
curl -s -H "Authorization: Bearer $TOKEN" -H "Content-Type: application/json" \
    -X POST "https://ascender.example.com/api/v2/credentials/" \
    -d '{"name": "Example Machine", "organization": 1, "credential_type": <machine type id>,
         "inputs": {"username": "example-user"}}'

# 2. The Vault credential
curl -s -H "Authorization: Bearer $TOKEN" -H "Content-Type: application/json" \
    -X POST "https://ascender.example.com/api/v2/credentials/" \
    -d '{"name": "Example Vault", "organization": 1, "credential_type": <vault lookup type id>,
         "inputs": {"url": "https://vault.example.com", "token": "<vault token>", "api_version": "v2"}}'

# 3. The link: the Machine credential's password comes from the Vault credential
curl -s -H "Authorization: Bearer $TOKEN" -H "Content-Type: application/json" \
    -X POST "https://ascender.example.com/api/v2/credentials/<machine credential id>/input_sources/" \
    -d '{"source_credential": <vault credential id>, "input_field_name": "password",
         "metadata": {"secret_path": "/kv/example", "secret_key": "password"}}'
```

To have Vault sign an SSH key instead, create a HashiCorp Vault Signed SSH
credential the same way (its inputs are the URL and how to log in) and link
the Machine credential's `ssh_public_key_data` field to it, with the public key
to sign and the role in the metadata:

```shell
curl -s -H "Authorization: Bearer $TOKEN" -H "Content-Type: application/json" \
    -X POST "https://ascender.example.com/api/v2/credentials/<machine credential id>/input_sources/" \
    -d '{"source_credential": <signed ssh credential id>, "input_field_name": "ssh_public_key_data",
         "metadata": {"public_key": "ssh-ed25519 AAAA... example", "secret_path": "ssh", "role": "example-role"}}'
```

The Machine credential holds the private key that goes with the public key.
When a job uses it, Vault signs the key and the job loads both (see
[HashiCorp Vault](#hashicorp-vault) below).

An external credential's own fields can be linked too, for instance to keep
the Vault token of a HashiCorp Vault credential in Azure Key Vault. The lookup
then runs first, and its value fills the field when the external credential
stores no value of its own for it.

## When lookups run

Each time a credential with linked fields is used, all of its linked fields
are looked up, when the credential is loaded for the job: a lookup that fails
fails the job, even for a field the job would not have used. The job's
traceback names the field and the credential it belongs to (the one the job
uses, not the lookup credential), followed by the error, for example:

```
Traceback (most recent call last):
  Looking up password of credential Example Machine
RuntimeError: password is not present at /kv/example
```

The old application left Python's full traceback there; its last line, the
error, is the same, and the line above it stands in for the frames.

A Vault credential's `vault_id` that comes from a lookup is also looked up
whenever credentials are compared by type and vault ID: attaching a
credential to a job template, launching with credentials, saving credentials
on a schedule or workflow node, and combining a workflow node's credentials
with the workflow's (see
[Multi-Credential Assignment](multi_credential_assignment.md#multiple-vault-credentials)).
Listing or showing credentials runs no lookup.

Lookups run with the **Extra Environment Variables** setting
(`ASCENDER_TASK_ENV`, **Settings > Jobs**) laid over the process environment.
A lookup belongs to no instance group, so a group's own `task_env` does not
apply to it (see
[Execution Settings of an Instance Group](../instance_group_execution_settings.md)).
That is where a lookup takes its proxy (`HTTPS_PROXY`, `HTTP_PROXY`,
`ALL_PROXY`, `NO_PROXY`) and, for a plugin with no CA certificate of its own,
its CA bundle (`REQUESTS_CA_BUNDLE` or `CURL_CA_BUNDLE`, which replace the
system's trusted roots).

A lookup never connects to a link-local address (`169.254.0.0/16`, where the
cloud providers serve instance metadata and credentials) or to one of the
other cloud metadata addresses (`fd00:ec2::254`, `100.100.100.200`,
`192.0.0.192`, `168.63.129.16`). The check is made on the address actually
dialed, so a name that resolves there is refused too; through a proxy, the
host the request is for is checked before it is sent (`src/internal/netguard`). The one exception is
the AWS plugin looking for the controller's own AWS identity (see below).
A lookup reads at most 16 MB of a server's answer.

## Testing a lookup

Two endpoints try a lookup without saving anything:

* `POST /api/v2/credentials/<id>/test/` tries a saved external credential.
  The body holds `metadata` (what to look up) and optionally `inputs`, the
  changes to try: the inputs that are not sent, or sent as `$encrypted$`, are
  the stored ones. Testing takes use of the credential; changing an input for
  the test takes admin, as changing the credential itself does (`You do not
  have permission to test this credential with changed inputs.`). Only the
  type's declared metadata fields are accepted in `metadata`, so the metadata
  can never stand in for an input such as the URL. The one other key taken is
  `job_template_id`, the template a test of a credential that logs in as the
  job signs its token for (see [Logging in as the job](#logging-in-as-the-job)).
  It never reaches the lookup, and for any other type it is ignored.
* `POST /api/v2/credential_types/<id>/test/` tries a credential that has not
  been saved yet, with every input in `inputs` and the metadata in `metadata`.
  Only superusers can use it. This test runs without the Extra Environment
  Variables.

A lookup that works answers `202 Accepted`. One that fails answers
`400 Bad Request` with `{"inputs": "<message>"}`, where the message is
`HTTP <status>` when the secret store answered with an error, and otherwise
the name of the error, such as `ConnectionError`, `SSLError` or `KeyError` (or
the connect timeout, `Connection to <host> timed out. (connect timeout=<seconds>)`).
The body of the server's answer is never shown, since the URL is whatever the
credential names. The full error message is in the traceback of a job that
uses the credential.

> **Note:** a credential test refuses metadata keys the credential type does
> not declare, other than `job_template_id`
> (`Additional properties are not allowed ('<key>' was unexpected)`). The old
> application merged any key into the lookup's arguments, which let a user who
> could only use a credential replace its URL through the metadata and have
> its secret sent elsewhere.

## Logging in as the job

The two OIDC variants of the HashiCorp Vault types store no secret to log in
with. For each lookup, Ascender signs a workload identity token for the job,
with the credential's `url` as the audience, logs in with it to Vault's JWT
authentication method (mounted at the metadata's `auth_path`, or
the credential's `default_auth_path`, `jwt` when empty) as the credential's
`jwt_role`, uses the Vault token it gets back for the lookup, and revokes that
token when the lookup is done (`withWorkloadIdentityLogin` in
`src/internal/credplugins/hashivault.go`). The Vault role decides, from the
claims in the job's token (its template, organization, project, inventory and
so on), which jobs may log in and with which policies. How the token is issued
and verified is described on the Workload Identity page of the administration
guide (`docs/docsite/admin-guide/workload-identity/index.md`).

These types declare an internal field, `workload_identity_token`, that the
token is handed over in. The API does not show it among the type's fields and
refuses a value for it. A token can only be issued for a running job: outside
one the lookup fails with `A workload identity token can only be issued for a
running job.` For the same reason a Vault credential's `vault_id` cannot come
from a lookup that logs in as the job (`A vault id cannot be looked up as the
job: it is needed before any job runs.`).

When Vault refuses the login, the error keeps Vault's reasons: `Vault turned
down the workload identity login with role <role>: HTTP <status>, <errors>`.
A test of such a credential shows that message rather than only the status.

**Infisical Secrets Lookup (OIDC)** logs in as the job in the same way, to
the JWT Auth method of the machine identity the credential names
(`identity_id`), with the credential's `url`, exactly as it is written
there, as the token's audience; see [Infisical](#infisical).

A test has no running job, so it signs the token for a job template the user
picks, given as `job_template_id` in the test's `metadata`, with either test
endpoint. The user must be able to launch that template (`You cannot launch
job template <id>.`), and without one the test answers `Pick the job template
to test this credential as.`. The answer carries the claims the token was
signed with, under `details.sent_jwt_payload`, to compare with what the Vault
role, or the Infisical identity, expects.

## Notes on the plugins

### HashiCorp Vault

A HashiCorp Vault credential logs in with the first of these that is set: a
`token`; a `username` and `password` (posted to
`<url>/v1/auth/<auth path>/login/<username>`, so set the auth path to where
the userpass or LDAP method is mounted); an AppRole `role_id` and `secret_id`;
a `kubernetes_role`, with the service account token mounted where Ascender
runs (`/var/run/secrets/kubernetes.io/serviceaccount/token`); or a TLS
client certificate and key, with `client_cert_role`. Otherwise the lookup
fails with `Token, Username/Password, AppRole, Kubernetes, or TLS
authentication parameters must be set`. The auth path is the metadata's
`auth_path`, or the credential's `default_auth_path` (`approle` by default).
`namespace` is sent as `X-Vault-Namespace` for Vault Enterprise. A request
that an Enterprise performance standby answers with `412` is retried, up to
five times.

The key/value lookup reads `<secret_backend>/<secret_path>` (with
`api_version` `v2`, `<secret_backend>/data/<secret_path>`, and the
`secret_version` if one is given). Without a `secret_backend`, the first
segment of the path is the mount. The value is the secret's `secret_key`; a
key the secret does not have fails with `<key> is not present at <path>`.

The SSH lookup signs `public_key` with the `role` of the SSH secrets engine
mounted at `secret_path`, optionally for `valid_principals`, and returns the
signed certificate. Link it to the **Signed SSH Certificate** field
(`ssh_public_key_data`) of a Machine credential that holds the matching
private key: the job writes the certificate next to the key, and `ssh-add`
loads both into the job's SSH agent.

### AWS Secrets Manager

The lookup returns the secret's `SecretString`, or its decoded `SecretBinary`.
With the access key and secret key left empty, it would use the AWS identity
of the Ascender controller itself, which is only allowed when **Allow AWS
Secrets Manager Lookups Without Keys**
(`AWS_SECRETS_MANAGER_ALLOW_DEFAULT_CREDENTIALS`, **Settings > System**) is on;
otherwise the lookup fails without contacting AWS. Read the setting's help
text before turning it on: every user who can create a credential gets that
identity's Secrets Manager permissions. The identity is looked for in the
`AWS_*` environment variables, a web identity token (IRSA on EKS), the shared
credentials and config files (static keys only: SSO, `credential_process` and
assume-role profiles are not supported), the container credentials endpoint,
and the EC2 instance metadata service (IMDSv2).

### Microsoft Azure Key Vault

The credential logs in as a Microsoft Entra application (`client`, `secret`
and `tenant`, all three needed once `secret` is set) in the cloud chosen by
`cloud_name`, and reads the secret named by `secret_field`, at
`secret_version` or the current version. The vault URL must be `https`, and
the token goes to it only for a resource its own domain belongs to (the
challenge the vault answers the first, unauthenticated request with names
the resource).

With `secret` left empty, it authenticates as the Azure identity of the
Ascender controller instead (`azure_identity.go`), which is only allowed when
**Allow Azure Key Vault Lookups Without a Client Secret**
(`AZURE_KEYVAULT_ALLOW_MANAGED_IDENTITY`, **Settings > System**) is on;
otherwise the lookup fails without contacting Azure. As for AWS, every user
who can create a credential gets that identity's Key Vault permissions, and
`client`, when set, picks any user-assigned identity the controller can use.
The identity source is chosen as azure-identity's ManagedIdentityCredential
chooses it, from the environment (the task environment over the process's):
App Service and Container Apps (`IDENTITY_ENDPOINT` and `IDENTITY_HEADER`),
Workload Identity (`AZURE_AUTHORITY_HOST`, `AZURE_TENANT_ID` and
`AZURE_FEDERATED_TOKEN_FILE`, with `AZURE_CLIENT_ID` when `client` is empty),
or else the instance metadata service (`AZURE_POD_IDENTITY_AUTHORITY_HOST` or
169.254.169.254), asked once more after a failure, each attempt
limited to 10 seconds from connecting to the end of the answer. Service Fabric, Azure Arc,
Azure Machine Learning and Cloud Shell identities are refused as unsupported.
The controller's identity is only ever asked for a Key Vault token
(`https://vault.azure.net/.default`, or the same for the China, US Government
and German clouds): a vault URL whose challenge names any other resource
fails with `ManagedIdentityLookupError` before a token is requested.
The identity endpoint is reached directly, past the metadata guard and any
proxy, and without following redirects. Failures carry messages of their own,
never Azure's error text, which could describe the controller's identity:
`ManagedIdentityNotAllowed`, `ManagedIdentityUnavailable`,
`ManagedIdentityAuthenticationFailed`, `ManagedIdentityAccessDenied` (403
from the vault) and `ManagedIdentityLookupError`.

### Bitwarden Secrets Manager

The old application had no Bitwarden plugin. This one reads secrets from
[Bitwarden Secrets Manager](https://bitwarden.com/products/secrets-manager/),
the Bitwarden product for machines, with the access token of a *machine
account*; it does not read the items of a Password Manager vault. It speaks
the protocol of Bitwarden's Secrets Manager SDK (the client behind `sdk-go`,
the `bws` CLI and the `bitwarden.secrets` Ansible collection) itself, in
`src/internal/credplugins/bitwarden.go`, so no Bitwarden library is linked in:

1. The access token, `0.<access token id>.<client secret>:<key>`, is split
   into the machine account's OAuth client credentials and a 16-byte key
   seed. A token in any other shape fails with `ValueError` before anything
   is sent, and the error never quotes the token.
2. `POST <identity URL>/connect/token` logs the machine account in
   (`grant_type=client_credentials`, `scope=api.secrets`). The answer holds
   a bearer token and `encrypted_payload`, the organization's key encrypted
   with a key derived from the seed (HMAC-SHA256 keyed `bitwarden-accesstoken`,
   then HKDF-SHA256 with info `sm-access-token`).
3. `GET <API URL>/secrets/<secret_id>` reads the secret. Its key, value and
   note are each encrypted with the organization's key (AES-256-CBC with an
   HMAC-SHA256, Bitwarden's type 2 encrypted strings); only the field
   `secret_field` names is decrypted and returned, the value by default.

The identity and API URLs are the credential's `identity_url` and `api_url`,
or else `<server_url>/identity` and `<server_url>/api`, which is where both
the cloud (`https://vault.bitwarden.com`, or `https://vault.bitwarden.eu`)
and a self-hosted server serve them. `cacert` replaces the trusted roots for
a self-hosted server. Neither request follows a redirect, since the first
carries the client secret and the second the bearer token. `secret_id` must
be a UUID, so it can never add a path to the request. A secret the machine
account cannot read answers `404`, as one that does not exist does; a login
refused (a wrong or revoked token) answers `400`. A token whose key does not
match its organization, or a secret encrypted with another key, fails its
integrity check with `ValueError`.

Each lookup logs in again: nothing is cached between lookups, so a job with
three linked fields logs in three times.

The plugin's tests decrypt the access token, login payload and secret that
Bitwarden's own fake server (`crates/fake-server` in
`github.com/bitwarden/sdk-sm`) answers with, so the key derivation and
decryption match the SDK's. `tools/bitwarden` runs an emulator of the
Secrets Manager endpoints to try the plugin against (see
`tools/bitwarden/README.md`).

### 1Password Connect

The old application had no 1Password plugin. This one reads items through a
[1Password Connect server](https://developer.1password.com/docs/connect/),
which an organization runs itself and which serves, over a REST API, the
items of the vaults its access token may read, already decrypted
(`src/internal/credplugins/onepassword.go`). It does not use 1Password
service accounts, which have no such API.

A lookup makes up to three requests, with the token as a bearer token:

1. The vault: `vault` is used as is when it is an ID (26 lower-case letters
   and digits). Otherwise `GET <url>/v1/vaults` lists the vaults the token
   may read, and the one whose name is `vault`, exactly, is used. No filter
   is sent: 1Password's own clients do not agree on the vault filter (the
   API reference documents `name eq`, `connect-sdk-go` sends `title eq` and
   checks the names it gets back, the `onepassword.connect` Ansible
   collection lists the vaults as this plugin does). Anything but exactly one
   vault so named fails with `ValueError`.
2. The item: an `item` shaped like an ID is read straight away,
   `GET <url>/v1/vaults/<vault id>/items/<item>`; a title, or an ID-shaped
   title that is not an item's ID (`404`), is looked up with
   `GET <url>/v1/vaults/<vault id>/items?filter=title eq "<item>"`, then read.
   Anything but exactly one item fails with `ValueError`. Titles
   are quoted in the filter as JSON strings, so they may hold quotes.
3. The field: a field whose ID is `field` wins; otherwise the one field
   whose label is `field`, in any case. With a `section` (its ID or label),
   only that section's fields count. A label more than one field has fails
   with `ValueError`, naming the section as the way to choose; no match fails
   with `KeyError`. An empty `field` is `password`, the password of a Login
   item (its other built-in fields are `username` and `notesPlain`).

These are the rules of 1Password's own Connect clients (`connect-sdk-go` and
the `onepassword.connect` Ansible collection), except that a label two fields
share is an error rather than the first of them.

A wrong or revoked token answers `401`, and a vault the token may not read
`403`. `cacert` replaces the trusted roots for a server with a private CA. No
redirect is followed, since every request carries the token.

`tools/onepassword` runs an emulator of the Connect API's read endpoints, or a
real Connect server for a 1Password account (see
`tools/onepassword/README.md`).

### Doppler

The old application had no Doppler plugin. This one reads a secret through
[Doppler's API](https://docs.doppler.com/reference/api) with a static token,
sent as a bearer token (`src/internal/credplugins/doppler.go`). The
credential's `url` is `https://api.doppler.com` when empty.

A lookup reads `GET <url>/v3/configs/config/secret?project=&config=&name=`
and returns the secret's `computed` value, the one with references to other
secrets resolved. A service token (`dp.st.`) reads one config, so a lookup
with one may leave `project` and `config` empty, and they are then not sent:
Doppler reads the token's own config (which its API reference does not say,
but Doppler does). Every other token (a service account's `dp.sa.`, a
personal `dp.pt.`, a CLI `dp.ct.`) needs both; without them the lookup fails
with `ValueError` before asking Doppler. So do a `project` without a `config`
(or the other way round), and an empty or null token or secret name (a null
`project`, `config` or `url` counts as empty). Names are sent as given.

Doppler answers a secret the config does not have with `200` and every field
of the value `null`, its visibility included: that fails with `KeyError`. A
secret whose visibility is restricted has a visibility but no value: that
fails with `ValueError`.

Doppler answers a wrong or revoked token with `401`, a project or config the
token may not read with `400` (not `403`), and a project or config that does
not exist with `404`. No redirect is followed, since every request carries
the token.

Doppler says why it turned a request down in its answer,
`{"messages": [...]}`. Both Doppler lookups keep those messages, and only
them (at most 500 characters): the error is `Doppler turned down the request
to <read the secret | make a service token>: HTTP <status>, <messages>`, and
a credential test shows it whole rather than only the status (the
`reasoned` flag of `HTTPError`; the plugins the old application had keep
its bare `HTTP <status>`). An answer without messages keeps the usual
error.

#### Short-lived service tokens for a job

The **Doppler** credential type (`doppler_token`, kind `cloud`) gives a job a
Doppler token, in the environment variables Doppler's CLI and SDKs read: the
token in `DOPPLER_TOKEN`; `project` and `config`, when set, in
`DOPPLER_PROJECT` and `DOPPLER_CONFIG`; and its `url`, when it is not
`https://api.doppler.com`, in `DOPPLER_API_HOST` (a built-in injector in
`src/internal/tasks/credentials.go`). A credential with a `project` but no
`config`, or the other way round, fails the job (`The Project and the Config
of a Doppler credential must be given together.`): the CLI takes neither or
both. Its token can be stored, a service
token, or linked to a **Doppler Short-Lived Service Token Lookup** credential
(`doppler_service_token`), which makes a new service token each time the
job's credentials are looked up.

That lookup holds a token allowed to create service tokens (a service
account's, typically), which never reaches the job. It makes the token as
Doppler's CLI does for `doppler configs tokens create --max-age`:
`POST <url>/v3/configs/config/tokens?project=&config=` with
`{"name", "expire_at", "access": "read"}`, `expire_at` in Unix seconds, and
returns the new token's `key`: a read-only token for that one config. Its
name is `ascender-job-<job id>`. It expires after the metadata's `ttl`
(seconds), or the job's timeout when that is empty, or an hour when the job
has none, plus five minutes for the job to start (pulling the execution
environment's image, starting a container group's pod); Doppler deletes it
then. Nothing revokes it when the job ends sooner. The lifetime, the five
minutes included, is at most 30 days: a longer one is cut to that, and a
`ttl` that is not a number from 1 to 2592000 fails with `ValueError`, as
does an empty or null `token`, `project` or `config`.

A credential test (either test view) makes a token named
`ascender-credential-test` that expires in a minute, and deletes it straight
away (`DELETE <url>/v3/configs/config/tokens/token?project=&config=` with
`{"slug"}`), so the test shows the token can make service tokens for that
config. A failed delete is not reported; the token expires anyway. When the
tested credential's own field is linked to this lookup (a Doppler Secrets
Lookup whose token it makes), the token made for that field is also named
`ascender-credential-test` and lasts a minute, but is not deleted: the tested
lookup uses it.

The lookup learns what it runs for from the context it is looked up in
(`lookupRun` in `src/internal/api/credentials_external.go`):

- `Env.JobID` and `Env.JobTimeout`, from the workload scope of the job,
  project update or inventory update whose credentials are loaded. Where the
  task runner loads credentials for a job without its timeout (a container
  group's pod, its logs, a remote work unit), the timeout is 0, so the token
  lasts the default hour; reading a container group's pod logs loads its
  credentials again, and makes another token.
- `Env.Test` and `Env.TestDiscard`, which the test views set: `TestDiscard`
  for the tested lookup only.

Lookups with neither (the sweep of container group pods, for one, and a
Vault credential's `vault_id` from an input source, which the API looks up
when it shows or compares credentials) get a token named `ascender`, made as
for a job without a timeout, and kept.
Linking those fields to this lookup serves no purpose, since a Doppler token
is not what they need.

`tools/doppler` runs an emulator of these endpoints (see
`tools/doppler/README.md`).

### Infisical

The old application had no Infisical plugin. This one reads a secret through
[Infisical's API](https://infisical.com/docs/api-reference/overview/introduction)
as a machine identity (`src/internal/credplugins/infisical.go`).

A lookup logs in, reads the secret and revokes its access token:

1. It logs the identity in. **Infisical Secrets Lookup** sends the
   credential's `client_id` and `client_secret`, from the identity's
   Universal Auth method, to `POST <url>/api/v1/auth/universal-auth/login`.
   **Infisical Secrets Lookup (OIDC)** stores no secret: it sends the
   credential's `identity_id` and a workload identity token Ascender signs
   for the job to `POST <url>/api/v1/auth/jwt-auth/login`, the identity's JWT
   Auth method (see [Logging in as the job](#logging-in-as-the-job)). With an
   `organization_slug`, either login is to that sub-organization (a feature
   of Infisical Enterprise).
2. It reads the secret with the access token that comes back,
   `GET <url>/api/v4/secrets/<secret_name>?projectId=&environment=&secretPath=&version=`,
   and returns its `secretValue` as it is.
3. It revokes the access token (`POST <url>/api/v1/auth/token/revoke`),
   whether or not the read worked. A revocation that fails does not fail the
   lookup; the token then lasts as long as the identity's access token TTL,
   30 days by default. A TTL of a few minutes is enough for a lookup.

The credential's `url` is the address Infisical's web interface answers at:
`https://app.infisical.com` for Infisical Cloud. It has no default, in the
credential form or in the lookup. A trailing `/`, or a path of `/api`, is
dropped. A `url` with a user name, a query or a fragment fails with
`ValueError`. `http://` is accepted; outside a trusted network, give an
`https://` address.

`project_id` is the project's ID (a UUID, on the project's settings page),
not its name or slug. `environment` is the environment's slug (`dev`, `prod`).
`secret_path` is the folder, `/` when empty; `secret_version` a version
number, the latest when empty. Names are sent as given, and Infisical's are
case-sensitive. The value comes with references to other secrets
(`${OTHER}`, `${env.folder.OTHER}`) resolved, and a secret the folder imports
from another one is found there too.

Infisical before September 2025 has no `/api/v4/secrets`. When Infisical
answers `404` with a message that begins `Route GET:`, its answer for a route
it does not have, the lookup reads
`GET <url>/api/v3/secrets/raw/<secret_name>` in its place, with the project as
`workspaceId` and with `expandSecretReferences` and `include_imports` on.

Before anything is sent, the backend refuses with `ValueError` a `url`,
`project_id`, `environment`, `secret_name`, `client_id`, `client_secret` or
`identity_id` that is empty, null or not text, an `organization_slug` that is
not text, and a `secret_name` of `.` or `..`; a missing one of the first seven
is a `KeyError`. A null `secret_path`, `secret_version` or `organization_slug`
counts as empty. The client ID, the client secret and the identity ID are sent
without the spaces or line breaks around them.

Each lookup logs in once, which with Universal Auth is one use of the client
secret. No request is retried, a login included: a login or a read Infisical
refuses for the rate (`429`) fails the lookup, and Infisical locks an
identity's Universal Auth for a while after a few failed logins (five minutes
after three, by default).

Infisical says why it turned a request down in its answer, `{"message":
...}`. The lookups keep that message, and only it (at most 500 bytes): the
error is `Infisical turned down the request to <log in | read the secret>:
HTTP <status>, <message>`, and a credential test shows it whole rather than
only the status. It tells apart a secret, a folder or environment and a
project that do not exist (`404`), an identity that is not a member of the
project or may not read its secrets or their values (`403`), wrong
credentials (`401` `Invalid credentials`) and, for the OIDC type, a token
whose audience or issuer the identity does not accept. An answer without a
message keeps the usual error. Three more failures are spelled out in the
same way:

- An answer that is not the API's, such as the web page Infisical serves
  outside `/api` or a login answer without a token: `<url> did not answer as
  the Infisical API does: check the URL`.
- A redirect. None is followed.
- A value Infisical marks as hidden (`secretValueHidden`), with a placeholder
  in its place. The lookup fails; the placeholder is not returned.

`cacert` replaces the trusted roots for an Infisical with a private CA.

For the OIDC type, setting up the identity's JWT Auth method is on the
Workload Identity page of the administration guide.

`tools/infisical` runs a real Infisical with a project, secrets and an
identity for each of the two types (see `tools/infisical/README.md`).

### CyberArk

The Central Credential Provider lookup queries
`<url>/<webservice_id>/api/Accounts` (`AIMWebService` when no web service ID
is given) with the application ID and the object query, optionally with a
client certificate and key, and returns the account's `Content` (the
password), or the `UserName` or `Address` when `object_property` asks for
`username` or `address`. With `verify` off, the server's certificate is not
checked.
