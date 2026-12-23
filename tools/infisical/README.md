# Infisical

An [Infisical](https://infisical.com) to develop and test the `infisical` and
`infisical_oidc` credential plugins against (the **Infisical Secrets Lookup**
and **Infisical Secrets Lookup (OIDC)** credential types; see
`docs/credentials/credential_plugins.md`). It is the real server, the image
Infisical publishes for self-hosting, with no license.

| File | What it is |
|------|------------|
| `compose.yml` | Infisical, its PostgreSQL and Valkey: the compose project `ascender-infisical` |
| `seed.py` | Makes the instance's admin, three projects with secrets, and a machine identity for each credential type (standard library only; safe to re-run) |
| `.bootstrap.json` | Made by the seed and git-ignored: the token of the instance's admin identity, and the address of the instance it belongs to |
| `infisical.mk` | The targets below, included by `tools/Makefile` |

## Use

From `tools/`, with the development stack running (`make start` at the top
level):

```shell
make infisical-start   # Infisical at http://localhost:8089
make infisical-seed    # the admin, the projects, secrets and identities; prints what goes in the credentials
make infisical-logs
make infisical-stop    # its database volume is kept
make infisical-reset   # stop it, delete its volume and the admin token: a new instance on the next start
```

The first start of a new Infisical spends a minute or so on its database
migrations before it answers; `make infisical-seed` waits for it. The seed
makes:

- The instance's admin, `admin@example.com` with the password
  `ascender-dev-infisical`, to look at it in a browser, and the organization
  `Ascender Development`.
- The project `Ascender`, with `DB_PASSWORD` in its `dev` and `prod`
  environments and, in `dev`:

  | Path | Secrets |
  |------|---------|
  | `/` | `DB_PASSWORD`, `API_TOKEN` (two versions), `SSH_KEY` (several lines), `REFERENCE` (refers to `DB_PASSWORD`) and `PROD_REFERENCE` (refers to the `DB_PASSWORD` of `prod`) |
  | `/app` | `DB_PASSWORD`, and `SMTP_PASSWORD` through an import of `/shared` |
  | `/app/db` | `DB_PASSWORD` |
  | `/shared` | `SMTP_PASSWORD` |

- The project `Network`, with `SWITCH_PASSWORD` in `dev` and `prod` and
  `ENABLE_SECRET` in `prod`.
- The project `Finance`, with `LEDGER_KEY` in `prod`. The identities are not
  in it: a lookup there is refused.
- The machine identity `ascender`, which logs in with Universal Auth and may
  read `Ascender` and `Network`. Each run makes it a new client secret; the
  earlier ones keep working.
- The machine identity `ascender-oidc`, which logs in with JWT Auth: it
  trusts tokens Ascender signs, with `http://infisical:8080` as their
  audience, and may read `Ascender` and `Network`. It is bound to no subject or claim:
  any job of the development Ascender may log in as it. It needs workload identity turned on
  in Ascender (Settings, Miscellaneous System settings: **Base URL of the
  service** and **Enable Workload Identity**); until then the seed says so
  and leaves the identity out. Run it again after a change of Ascender's base
  URL: the issuer the identity trusts is that URL followed by `/api/o`. Each
  run also clears a subject or claims set on the identity by hand.

Then, in Ascender:

1. Create a credential of the type **Infisical Secrets Lookup**, with
   **Infisical URL** `http://infisical:8080` and the client ID and client
   secret that `make infisical-seed` prints.
2. Link a field of another credential (a Machine credential's password, for
   instance) to it, with the **Project ID** the seed prints, the
   **Environment** `dev` and the **Secret Name** `DB_PASSWORD`, and click
   **Test**.

For the OIDC type, create an **Infisical Secrets Lookup (OIDC)** credential
with the same URL and the identity ID the seed prints. Its test asks for a
job template to test as.

The test from the credential form runs in the web container and a job's
lookups in the task container; both reach Infisical by its name on the
development stack's network. From the host it answers on
`http://localhost:8089` (`INFISICAL_PORT`), the Infisical URL to use for an
`ascender-web` run from source (`make run-web`). The OIDC identity only
accepts the audience `http://infisical:8080`, the URL the containers use.

Infisical fetches Ascender's signing keys from the web container
(`http://ascender_web:8070/api/o/.well-known/jwks.json`; `SEED_ARGS=--jwks-url
...` changes it). It refuses a key URL on a private address unless it runs
with `ALLOW_INTERNAL_IP_CONNECTIONS=true`, which `compose.yml` sets.

## Settings

In `tools/.env` (see `tools/.env.example`):

| Variable | Meaning | Default |
|----------|---------|---------|
| `INFISICAL_BIND` | Host address Infisical is published on | `127.0.0.1` |
| `INFISICAL_PORT` | Host port Infisical is published on | `8089` |
| `INFISICAL_URL` | Where `make infisical-seed` reaches Infisical from this host | `http://<INFISICAL_BIND>:<INFISICAL_PORT>`, with `localhost` for a wildcard or loopback `INFISICAL_BIND` |
| `INFISICAL_ASCENDER_URL` | Where `make infisical-seed` reaches Ascender from this host, to read its issuer | `http://localhost:8070` |
