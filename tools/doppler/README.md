# Doppler API emulator

For developing and testing the `doppler` and `doppler_service_token`
credential plugins (the **Doppler Secrets Lookup** and **Doppler Short-Lived
Service Token Lookup** credential types, with the **Doppler** type they give
jobs a token through; see `docs/credentials/credential_plugins.md`).

This is not Doppler, which is a hosted service with no server to run
locally. It is a small emulator (`emulator/main.go`, Go's standard library
only) of the endpoints a client reads secrets through and makes service
tokens with, with tokens shaped like Doppler's: a service token (`dp.st.`)
that reads one config, and a personal token (`dp.pt.`) that reads every
config and may make service tokens that expire. Its answers and error codes are the ones Doppler gives, checked
against the real API, except for a restricted secret (which follows
Doppler's API reference: a visibility of `restricted` and no value).

To try the plugin against the real service, a free Doppler account is
enough: create a project with a secret, generate a service token for one of
its configs, and leave the Doppler API URL at its default,
`https://api.doppler.com`.

## Use

From `tools/`, with the development stack running (`make start` at the top
level):

```shell
make doppler-start    # build and start it: http://doppler:8080 from the containers
make doppler-info     # the tokens and every secret (project, config, name, value)
make doppler-secret PROJECT=example CONFIG=dev NAME=DB_PASSWORD VALUE='s3cret'   # set one
make doppler-logs     # the requests it answers
make doppler-stop     # stop it, keeping its secrets
make doppler-reset    # stop it and delete its volume: new tokens and secrets next start
```

On its first start it makes a project, `example`, with two configs, `dev`
and `prd`, a service token for `example`'s `dev` config, a personal token,
and a few secrets (`DB_PASSWORD` in both configs, and `API_TOKEN`,
`MULTI_LINE` and `RESTRICTED`, whose value is never revealed, in `dev`), kept
in the `doppler-data` volume across restarts.

Then, in Ascender:

1. Create a credential of the type **Doppler Secrets Lookup**, with
   **Doppler API URL** `http://doppler:8080` and one of the tokens that
   `make doppler-info` shows.
2. Link a field of another credential (a Machine credential's password, for
   instance) to it, with the **Secret Name** `DB_PASSWORD`, and click
   **Test**. With the service token, leave **Project** and **Config** empty;
   with the personal token, give `example` and `dev` or `prd`.

To give jobs short-lived tokens, create a **Doppler Short-Lived Service Token
Lookup** credential with the same URL and the personal token, and a
**Doppler** credential with the URL whose **Token** is linked to it, with
**Project** `example` and **Config** `dev` or `prd`. Each job then gets a
service token of its own, which `make doppler-info` lists until it expires.

The test from the credential form runs in the web container and a job's
lookups in the task container; both reach the emulator by its name on the
development stack's network. From the host it answers on
`http://localhost:8088` (`DOPPLER_PORT`), the Doppler API URL to use for an
`ascender-web` run from source (`make run-web`).

## What it answers

| Request | What it does |
|---------|--------------|
| `GET /v3/configs/config/secret?project=&config=&name=` | The secret, its `raw` and `computed` values (the same: references are not emulated); both `null` for a restricted secret, and every field `null` for one the config does not have, as Doppler answers; `project` and `config` may be left out with the service token |
| `GET /v3/configs/config/secrets/download?format=json` | The config's secrets as one JSON object, only those named in `secrets=` (comma-separated) when given, with `DOPPLER_PROJECT`, `DOPPLER_CONFIG` and `DOPPLER_ENVIRONMENT` added as Doppler adds them; `project` and `config` may be left out with the service token |
| `POST /v3/configs/config/tokens?project=&config=` | Makes a read-only service token for the config, from `{"name", "expire_at" (Unix seconds), "access"}`, as Doppler's CLI sends it; only the personal token may. It is deleted when it expires |
| `DELETE /v3/configs/config/tokens/token?project=&config=` | Deletes a service token made through the API, named by `{"slug"}` or `{"token"}` |
| `GET /emulator/` | The tokens, the service tokens made through the API, and every secret (the emulator's own, with no login) |
| `POST /emulator/secrets` | Sets a secret from `{"project", "config", "name", "value"}` |
| `DELETE /emulator/secrets?project=&config=&name=` | Removes a secret |

A wrong token answers `401`, a project or config the service token may not
read `400` (as Doppler does, rather than `403`), and a project or config that
does not exist `404`, each with Doppler's error body,
`{"messages": [...], "success": false}`.

## Settings

In `tools/.env` (see `tools/.env.example`):

| Variable | Meaning | Default |
|----------|---------|---------|
| `DOPPLER_BIND` | The host address the emulator is published on | `127.0.0.1` |
| `DOPPLER_PORT` | The host port | `8088` |
| `DOPPLER_URL` | Where the `doppler-info` and `doppler-secret` targets reach it | from the two above |
