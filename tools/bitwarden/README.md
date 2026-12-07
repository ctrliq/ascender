# Bitwarden Secrets Manager emulator

For developing and testing the `bitwarden_sm` credential plugin (the
**Bitwarden Secrets Manager Lookup** credential type, see
`docs/credentials/credential_plugins.md`).

This is not Bitwarden. A real self-hosted Bitwarden serves Secrets Manager
only to an organization with a paid Secrets Manager license, and Vaultwarden
does not implement Secrets Manager. So this is a small emulator
(`emulator/main.go`, Go's standard library only) of the endpoints a Secrets
Manager client reads secrets through. It mints access tokens, answers the
login with the organization's key encrypted under the token's key, and
encrypts every secret with the organization's key, all as Bitwarden's
servers do, so the plugin runs its real code path against it. It also
answers the requests Bitwarden's `bws` CLI makes for `bws secret list` and
`bws secret get` (`BWS_SERVER_URL=http://localhost:8085`), though that has
not been tried with `bws` itself.

To try the plugin against the real service, a free Bitwarden cloud
organization includes Secrets Manager: create a machine account and an
access token there, and use `https://vault.bitwarden.com` as the Server URL.

## Use

From `tools/`, with the development stack running (`make start` at the top
level):

```shell
make bitwarden-start    # build and start it: http://bitwarden:8080 from the containers
make bitwarden-info     # the access token and every secret (ID, key, value, note)
make bitwarden-secret KEY=db-password VALUE='s3cret' NOTE='optional'   # add one; prints its ID
make bitwarden-logs     # the requests it answers
make bitwarden-stop     # stop it, keeping its secrets
make bitwarden-reset    # stop it and delete its volume: a new token and secrets next start
```

On its first start it makes an organization, a machine account with an
access token, and three secrets (`machine-password`, `api-token` and
`multi-line`), kept in the `bitwarden-data` volume across restarts.

Then, in Ascender:

1. Create a credential of the type **Bitwarden Secrets Manager Lookup**, with
   **Server URL** `http://bitwarden:8080` and the **Access Token** that
   `make bitwarden-info` shows.
2. Link a field of another credential (a Machine credential's password, for
   instance) to it, with a **Secret ID** from `make bitwarden-info`, and
   click **Test**.

The test from the credential form runs in the web container and a job's
lookups in the task container; both reach the emulator by its name on the
development stack's network. From the host it answers on
`http://localhost:8085` (`BITWARDEN_PORT`), the Server URL to use for an
`ascender-web` run from source (`make run-web`).

## What it answers

| Request | What it does |
|---------|--------------|
| `POST /identity/connect/token` | Logs the machine account in (`client_credentials`, scope `api.secrets`); a wrong client ID or secret answers `400` with `invalid_client` |
| `GET /api/secrets/{id}` | The secret, its key, value and note encrypted; `404` for an unknown ID |
| `POST /api/secrets/get-by-ids` | Several secrets |
| `GET /api/organizations/{id}/secrets` | The list of secrets (what `bws secret list` reads) |
| `GET /emulator/` | The access token and every secret, decrypted (the emulator's own, with no login) |
| `POST /emulator/secrets` | Adds a secret from `{"key", "value", "note"}` |
| `DELETE /emulator/secrets/{id}` | Removes a secret |

The machine account can read every secret: projects and per-project access
are not emulated, so a secret it may not read can be tried only as an
unknown ID (Bitwarden answers both with `404`).

## Settings

In `tools/.env` (see `tools/.env.example`):

| Variable | Meaning | Default |
|----------|---------|---------|
| `BITWARDEN_BIND` | The host address the emulator is published on | `127.0.0.1` |
| `BITWARDEN_PORT` | The host port | `8085` |
| `BITWARDEN_URL` | Where the `bitwarden-info` and `bitwarden-secret` targets reach it | from the two above |
