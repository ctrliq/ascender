# 1Password Connect

For developing and testing the `onepassword_connect` credential plugin (the
**1Password Connect Server Lookup** credential type, see
`docs/credentials/credential_plugins.md`). There are two ways to run a
Connect server here:

- **The emulator** (`make onepassword-start`), which needs no 1Password
  account. It is not 1Password: it is a small program (`emulator/main.go`,
  Go's standard library only) that answers the Connect API's requests for
  reading vaults and items, in the API's shapes, from vaults and items of its
  own.
- **A real Connect server** (`make onepassword-connect-start`), 1Password's
  own `connect-api` and `connect-sync` containers, serving the vaults of
  your 1Password account. It needs the `1password-credentials.json` of a
  Connect server set up in that account, and an access token for it.

## The emulator

From `tools/`, with the development stack running (`make start` at the top
level):

```shell
make onepassword-start    # build and start it: http://onepassword:8080 from the containers
make onepassword-info     # the access token, and every vault and item with its fields
make onepassword-item TITLE='My login' USERNAME=me PASSWORD='s3cret'   # add a Login item; prints its ID
make onepassword-logs     # the requests it answers
make onepassword-stop     # stop it, keeping its items
make onepassword-reset    # stop it and delete its volume: a new token and items next start
```

On its first start it makes an access token and a vault, `Ascender Dev`,
with two Login items: `Machine credential`, and `Database`, which has a
second `password` field in a section called `Replica` (to try the Section
metadata). They are kept in the `onepassword-data` volume across restarts.
`onepassword-item` adds a Login item (`VAULT` names the vault, `Ascender Dev`
by default; a new name makes a new vault).

Then, in Ascender:

1. Create a credential of the type **1Password Connect Server Lookup**, with
   **Connect Server URL** `http://onepassword:8080` and the **Access Token**
   that `make onepassword-info` shows.
2. Link a field of another credential (a Machine credential's password, for
   instance) to it, with the **Vault** `Ascender Dev` and an **Item** such as
   `Machine credential`, and click **Test**.

The test from the credential form runs in the web container and a job's
lookups in the task container; both reach the emulator by its name on the
development stack's network. From the host it answers on
`http://localhost:8086` (`ONEPASSWORD_PORT`), the URL to use for an
`ascender-web` run from source (`make run-web`).

| Request | What it does |
|---------|--------------|
| `GET /v1/vaults` | The vaults, or with `filter=name eq "<name>"` the ones so named |
| `GET /v1/vaults/{vault}` | A vault |
| `GET /v1/vaults/{vault}/items` | The vault's items (without their fields), or with `filter=title eq "<title>"` the one so titled |
| `GET /v1/vaults/{vault}/items/{item}` | An item with its sections and fields |
| `GET /heartbeat`, `GET /health` | Liveness, as Connect answers them |
| `GET /emulator/` | The token, and every vault and item (the emulator's own, with no login) |
| `POST /emulator/items` | Adds a Login item from `{"vault", "title", "username", "password", "notes", "fields": [{"label", "value", "section"}]}` |
| `DELETE /emulator/items/{id}` | Removes an item |

A request without the token answers `401`. The token reads every vault:
per-vault access is not emulated, nor are filters other than `name eq` for
vaults and `title eq` for items, files, or writes.

## A real Connect server

1. In 1Password, set up a Connect server for the vaults to test with (under
   **Developer** in the 1Password web app), and save its
   `1password-credentials.json` as `tools/onepassword/1password-credentials.json`
   (git-ignored), or point `OP_CREDENTIALS_FILE` at it. Create an access
   token for the server as well.
2. From `tools/`:

   ```shell
   make onepassword-connect-start   # http://onepassword-connect:8080 from the containers
   make onepassword-connect-logs
   make onepassword-connect-stop
   ```

3. In Ascender, use **Connect Server URL** `http://onepassword-connect:8080`
   and the access token, and name your own vaults and items.

The credentials are handed to the containers in `OP_SESSION`, base64-encoded,
so the file needs no permissions for the containers' user. The two containers
share the `connect-data` volume and find each other by network broadcast,
which is why they are given the `NET_BROADCAST` capability. From the host the
API answers on `http://localhost:8087` (`ONEPASSWORD_CONNECT_PORT`).

## Settings

In `tools/.env` (see `tools/.env.example`):

| Variable | Meaning | Default |
|----------|---------|---------|
| `ONEPASSWORD_BIND` | The host address the emulator and the real server are published on | `127.0.0.1` |
| `ONEPASSWORD_PORT` | The emulator's host port | `8086` |
| `ONEPASSWORD_CONNECT_PORT` | The real Connect server's host port | `8087` |
| `ONEPASSWORD_URL` | Where the `onepassword-info` and `onepassword-item` targets reach the emulator | from `ONEPASSWORD_BIND` and `ONEPASSWORD_PORT` |
| `OP_CREDENTIALS_FILE` | The real Connect server's credentials file | `tools/onepassword/1password-credentials.json` |
