# Ascender Federated

Ascender Federated is the identity provider of the Ascender suite: the
authentication methods (local accounts, LDAP, OAuth2 and OpenID Connect
providers, SAML) and the role mappings are configured there once, and each
application trusts it for its sign-ins. Ascender uses it in two ways, each
with its own switch:

* **Password logins**: the login form, `POST /api/login/` and HTTP Basic
  authentication check the username and password with Ascender Federated's
  authenticate API before Ascender's own LDAP servers and local accounts.
* **Single sign-on**: the login page shows **Sign in with Ascender
  Federated**, which runs the OpenID Connect authorization code flow against
  Ascender Federated.

Either way the user comes back with the same claims, and Ascender finds or
creates the account and gives it the grants of the `ascender` claim:
superuser and system auditor, organization roles and team memberships.

The settings live under **Settings > Ascender Federated**, and all of them
start with `FEDERATED_AUTH_`. The code is in
`src/internal/api/sso_federated.go`; the OpenID Connect flow is the generic
OIDC one in `src/internal/sso/social.go` (the `federated` backend).

## Registering Ascender

In Ascender Federated, under Administration > Applications, register an
application of kind `ascender`:

* add the callback URL `FEDERATED_AUTH_CALLBACK_URL` (shown on the settings
  page, it is `<base url>/sso/complete/federated/`) to its redirect URIs, for
  single sign-on;
* allow it the password API (`password_api`), for password logins.

Then fill in:

| Setting | Default | What it is |
| --- | --- | --- |
| `FEDERATED_AUTH_URL` | `""` | Ascender Federated's base URL (its issuer), such as `https://federated.example.com`. A trailing slash is ignored. |
| `FEDERATED_AUTH_CLIENT_ID` | `""` | The application's client ID |
| `FEDERATED_AUTH_CLIENT_SECRET` | `""` | The application's client secret, stored encrypted and shown as `$encrypted$` |
| `FEDERATED_AUTH_VERIFY_SSL` | on | Check Ascender Federated's TLS certificate |
| `FEDERATED_AUTH_PASSWORD_LOGIN` | off | Check passwords with Ascender Federated first |
| `FEDERATED_AUTH_SSO` | on | Offer the single sign-on button |
| `FEDERATED_AUTH_CALLBACK_URL` | read-only | The redirect URI to register |
| `FEDERATED_AUTH_AUTO_CREATE_OBJECTS` | on | Create the organizations and teams the claims name when they do not exist |
| `FEDERATED_AUTH_REMOVE_SUPERUSERS` | off | Take superuser status away from a user the claims do not make one |
| `FEDERATED_AUTH_REMOVE_SYSTEM_AUDITORS` | off | Take system auditor status away from a user the claims do not make one |
| `FEDERATED_AUTH_REMOVE_ORGANIZATIONS` | off | Take away the organization roles the claims do not grant |
| `FEDERATED_AUTH_REMOVE_TEAMS` | off | Take away the team memberships the claims do not list |

Nothing happens until the URL, the client ID and the secret are all set. With
them set, the single sign-on button appears (unless `FEDERATED_AUTH_SSO` is
turned off), while password logins only go to Ascender Federated once
`FEDERATED_AUTH_PASSWORD_LOGIN` is turned on: that changes how every password
is checked, so it is a decision of its own. The read-only
`AUTHENTICATION_BACKENDS` setting lists
`ascender.sso.federated.FederatedPasswordBackend` and
`ascender.sso.federated.FederatedOIDC` when each is in use. Turning either
off ends the sessions it started: they are no longer accepted.

## Password logins

With `FEDERATED_AUTH_PASSWORD_LOGIN` on, the password chain
(`authenticatePassword`, see [the overview](README.md#password-logins)) starts
with Ascender Federated:

```
POST <FEDERATED_AUTH_URL>/api/federation/v1/authenticate
Authorization: Basic base64(client_id:client_secret)
Content-Type: application/json

{"username": "jdoe", "password": "..."}
```

* `200` with the claims signs the user in (see [the account](#the-account)).
* `401` with `invalid_credentials` (unknown user, wrong password, inactive
  account at Ascender Federated) passes the login on to the LDAP servers and
  then the local accounts.
* Anything else passes the login on too, and is logged as an error (logger
  `ascender.sso.federated`): Ascender Federated cannot be reached or does not
  answer within 10 seconds, answers with a server error, refuses the client
  (`invalid_client`: a wrong client ID or secret, or an application not
  allowed the password API) or is rate limiting the username (`429`).

So Ascender Federated being down does not lock out LDAP users or local
accounts, it only makes their logins wait for the call to fail.

A local account's username is never sent. A local account is one with a
usable password and no external login (no LDAP DN, no SAML, OAuth2, OIDC or
Ascender Federated link); the username is compared trimmed and without regard
to case, as for LDAP, so `Admin ` does not send the local `admin`'s
password either. Only Ascender checks those passwords.

HTTP Basic authentication checks the password on every request, so with it in
use every such API request of a Federated user calls the authenticate API.

## Single sign-on

`POST /sso/login/federated/` (the button) sends the browser to the
authorization endpoint of Ascender Federated's discovery document
(`<FEDERATED_AUTH_URL>/.well-known/openid-configuration`) with the scopes
`openid profile email groups ascender`, a state and a nonce; the user signs
in at Ascender Federated, or goes straight back when already signed in there,
and returns to `/sso/complete/federated/` with a code. Ascender exchanges it
at the token endpoint (HTTP Basic client authentication unless the discovery
document only offers `client_secret_post`), checks the ID token as for
[generic OIDC](oidc.md#connecting-to-the-provider) (signature against the
JWKS, issuer, audience, `iat`, the nonce, used once) and reads the userinfo
endpoint, whose `sub` must match. The claims are the ID token's with
userinfo's laid over them.

As for the other providers, the `redirect_uri` is built from the address the
browser used, so a proxy in front must pass the original `Host` on, and a
login started by a browser already signed in to Ascender links the Federated
identity to that account instead of signing anyone in. Logging out of
Ascender does not end the Ascender Federated session.

The generic OIDC settings, maps, login rules and user flags
(`SOCIAL_AUTH_OIDC_*`, `SOCIAL_AUTH_ORGANIZATION_MAP`,
`SOCIAL_AUTH_TEAM_MAP`, `SOCIAL_AUTH_USER_FIELDS`) do not apply: Ascender
Federated's role mappings decide the grants.

## The account

Both ways share one mapping (`federatedUser`):

1. The account linked to the claims' `sub` (a social auth row of provider
   `federated` whose `uid` is the `sub`) is the user's, whatever its username
   is now. Ascender Federated never reuses a `sub`, and a user renamed there
   keeps their Ascender account and its name.
2. Otherwise, the account whose username is `preferred_username`, compared
   without regard to case, is linked when it has no usable password and is
   not linked to another Ascender Federated identity. That covers an account
   an administrator made without a password before the first login, and
   accounts that LDAP, SAML or another provider created, which move to
   Ascender Federated when it takes over their directory.
3. When no account has that username, one is created with it (cleaned as for
   other external logins), and with no usable password.

A username that belongs to any other account, a local account with a
password above all, refuses the login: Ascender Federated never takes over a
local account and never makes a second account beside it. A refused single
sign-on shows "Sign-in could not be completed because your username is
already in use by another Ascender account" with a request ID that the
warning logged by `ascender.sso.social_base_pipeline` repeats; a refused
password login passes on to LDAP and the local accounts like any refusal. To
let that person in, rename the local account, or sign in to it and start
the single sign-on from that session to link it.

An inactive account is not signed in and is not updated.

At each login the first and last name come from `given_name` and
`family_name`, and the email from `email`. The account's `external_account`
is `social` (or `enterprise` for one SAML created), and like every external
account it has no Ascender password and cannot be given one through the API.

## Grants

The `ascender` claim is what Ascender Federated's role mappings give this
application:

```json
"ascender": {
  "is_superuser": false,
  "is_system_auditor": false,
  "organizations": [{"name": "Default", "roles": ["member", "admin"]}],
  "teams": [{"name": "Operators", "organization": "Default"}]
}
```

At each login:

* `is_superuser` and `is_system_auditor` set the flags when they are true.
* Each organization gets the roles listed, `member`, `admin` and `auditor`
  (other names are ignored with a warning). The organizations are matched by
  name.
* Each team, matched by its name within its organization, gets the user as a
  member.

Organizations and teams the claim names that do not exist are created, as
the organization and team maps of the other logins do, unless
`FEDERATED_AUTH_AUTO_CREATE_OBJECTS` is off; then grants in them are ignored.

The claim only lists grants. By default nothing is taken away: a user keeps
roles given in Ascender, and keeps roles that Ascender Federated no longer
grants. The `FEDERATED_AUTH_REMOVE_` settings make the claim authoritative,
each for its kind:

* `FEDERATED_AUTH_REMOVE_SUPERUSERS` and
  `FEDERATED_AUTH_REMOVE_SYSTEM_AUDITORS`: the flag is turned off when the
  claim does not set it.
* `FEDERATED_AUTH_REMOVE_ORGANIZATIONS`: every member, admin and auditor role
  the user holds directly in any organization and the claim does not grant is
  taken away.
* `FEDERATED_AUTH_REMOVE_TEAMS`: the user leaves every team they are a
  direct member of that the claim does not list.

They are off by default because, unlike an organization map, which only
touches the organizations it names, the claim does not name what it does not
grant: removal applies to every organization and team in Ascender, including
roles granted by hand. Roles held through a team, and other roles (on
projects, inventories, a team's admin role), are never touched.

A login whose claims carry no `ascender` object (the application was not
given the `ascender` scope, or Ascender Federated sent none) changes no grant
and removes nothing, whatever the `FEDERATED_AUTH_REMOVE_` settings say.

Keep a local superuser with a password: it never depends on Ascender
Federated.
