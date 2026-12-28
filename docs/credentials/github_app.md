# GitHub App Installation Access Token Lookup

## Overview

The **GitHub App Installation Access Token Lookup** credential type lets
Ascender authenticate with GitHub as a GitHub App instead of with a personal
access token or a deploy key. It is the recommended way to reach private
GitHub repositories for source control, since GitHub App tokens are scoped,
short-lived and auditable.

It is one of the [credential plugins](credential_plugins.md): the credential
holds the App's identity and private key, and a field of another credential
(the password of a Source Control credential) is linked to it. The lookup is
`githubAppBackend` in `src/internal/credplugins/github.go`.

## Prerequisites

1. **A GitHub App** created by your GitHub organization admin.
   - See [Creating GitHub Apps](https://docs.github.com/en/apps/creating-github-apps/about-creating-github-apps/about-creating-github-apps).
2. **The App installed** on the target organization or repository.
   - See [Installing GitHub Apps](https://docs.github.com/en/apps/using-github-apps/installing-your-own-github-app).
3. The following information from your GitHub admin:
   - **App ID** (or Client ID), found on `https://github.com/settings/apps/<app-name>`
   - **Installation ID**, the number at the end of the installation URL, e.g.
     `https://github.com/settings/installations/12345678`
   - **Private RSA key**, the PEM file generated for the App

## Setting up the lookup credential

1. Navigate to **Resources > Credentials** and click **Add**.
2. Select **GitHub App Installation Access Token Lookup** as the **Credential Type**.
3. Fill in the following fields:

   | Field | Description |
   |-------|-------------|
   | **GitHub API endpoint URL** (`github_api_url`) | The GitHub API URL: `https://api.github.com` (the default, also used when the field is empty) for github.com, `https://gh.example.com/api/v3` for a self-hosted GitHub Enterprise Server, or `https://api.SUBDOMAIN.ghe.com` for GitHub Enterprise Cloud. |
   | **GitHub App ID or Client ID** (`app_or_client_id`) | The App ID (e.g. `123456`) or Client ID (e.g. `Iv23liEXAMPLE00000000`) from your GitHub App settings. |
   | **GitHub App Installation ID** (`install_id`) | The Installation ID (e.g. `12345678`) from the installation link. |
   | **RSA Private Key** (`private_rsa_key`) | The full contents of the PEM file provided by the GitHub admin, an RSA key in PKCS#1 (`BEGIN RSA PRIVATE KEY`) or PKCS#8 (`BEGIN PRIVATE KEY`) form. |

4. Click **Save**.

## Using the token for source control (private repositories)

To use the GitHub App token to sync a private repository as a project:

1. **Create a Source Control credential** (Credential Type: **Source Control**):
   - **Username**: `x-access-token`
   - **Password**: Click the **key** icon next to the field, select the
     GitHub App lookup credential you created above, and click **Next**. Enter
     an optional description and click **OK** (or **Test** first, to try the
     lookup).
   - Click **Save**.

2. **Create or edit a Project**:
   - **Source Control Type**: Git
   - **Source Control URL**: The HTTPS URL of your private repository (e.g. `https://github.com/example-org/example-repo.git`)
   - **Source Control Credential**: Select the Source Control credential you created in step 1.
   - Click **Save**. The project sync starts automatically.

Through the API, step 1 is an input source on the Source Control credential,
with only the optional `description` as metadata:

```
POST /api/v2/credentials/<source control credential id>/input_sources/

{
    "source_credential": <github app lookup credential id>,
    "input_field_name": "password",
    "metadata": {}
}
```

## How it works

Each time a project sync (or anything else that uses the linked credential)
starts, Ascender reuses a token it made earlier, if it can (see below), or:

1. Signs a JWT with the App's private key, with the App or Client ID as its
   issuer, dated a minute in the past and expiring five minutes from now.
2. Exchanges it for an installation access token at
   `<GitHub API endpoint URL>/app/installations/<installation ID>/access_tokens`.
   The token is scoped to what the installation can reach.
3. Uses the token as the password for the `x-access-token` user, which GitHub
   accepts for HTTPS Git operations.

GitHub lets the token expire after an hour, so it is safer than a long-lived
personal access token.

### Token reuse

A token is reused instead of making a new one for each sync. A sync uses its
token within seconds, and a token used within seconds of being made is the
one GitHub sometimes answers `404 Repository not found` for. A site that
syncs many projects on every launch would also otherwise make one token per
sync. The cache is `githubTokenCache` in
`src/internal/credplugins/github_tokens.go`:

- Tokens are kept only in the memory of the process that runs the lookup:
  `ascender-task`, for every job on its node. They are never written to the
  database or to a shared cache, and a restart forgets them.
- A token is kept for the API URL, App or Client ID, installation ID and
  private key it was made with. Its cache key is a SHA-256 digest of all four, so
  two credentials that differ in any of them never share a token. An edited
  lookup credential gets a new token at its next use. The token of a deleted
  one is never served again, and it is dropped from memory by the first
  lookup after it expires.
- Its expiry is GitHub's `expires_at`, but no later than an hour after it was
  asked for, in case GitHub's clock is ahead.
- It is reused while enough of its life is left for the job that looks it
  up, because the job may use it for as long as it runs: 30 minutes for a job
  without a timeout (its own, or the default timeout setting for its kind),
  or the job's timeout plus 5 minutes (at least 10 minutes and at most 55)
  for one with a timeout. Otherwise, a new token replaces it.
- How often GitHub is asked depends on what that leaves of the hour. With
  lookups coming often, the cache asks about twice an hour for jobs without
  a timeout, and less than twice for jobs with a timeout of up to 20
  minutes. A job with a timeout of 50 minutes or more takes a token only in
  its first 5 minutes, so jobs like that ask about every 5 minutes, twelve
  times an hour. Each node keeps its own cache, so these rates are per node
  for each installation, App, API URL and private key.
- Lookups for the same key that need a new token together wait for one
  token between them, and a lookup whose job is canceled stops waiting.
  While a new token is made, a lookup that the kept token is good enough
  for takes it without waiting.
- A failed request drops the kept token. A response without a usable
  `expires_at` is not kept.
- **Test** always asks GitHub, so that it shows that the key and
  installation work now. Its token is not kept.

A token that GitHub revokes early, for example when the App is uninstalled,
is still served until it is replaced, so syncs fail on the git step rather
than with the error below for up to 50 minutes.

## Troubleshooting

The **Test** button, on the lookup credential's form or in the dialog that
links the password to it, only reports the kind of error. A failed project sync shows the
full message in its traceback, for example:

```
ValueError: Failed to retrieve a GitHub installation token from https://api.github.com using app_or_client_id: 123456, install_id: 12345678. Is the app installed? ...
```

- **`Failed to retrieve a GitHub installation token ... Is the app installed?`**
  (`ValueError`): GitHub answered 404. Make sure the App is installed on the
  organization or repository, and that the Installation ID is the one of that
  installation. A wrong API endpoint URL can also give a 404.
- **`An unexpected error happened while talking to GitHub API ... Is the app or
  client ID correct? And the private RSA key?`** (`RuntimeError`): GitHub
  refused the JWT (usually 401). Check the App or Client ID, and that the
  private key belongs to that App and has not been revoked. GitHub's own
  message follows, after the status code.
- **`Could not deserialize key data ...`** (`ValueError`): the private key is
  not an unencrypted RSA key in PEM form. Paste the whole PEM file, including
  its `BEGIN` and `END` lines.
- **`private_key must not be empty`**: the private key is missing.
- **Clone or fetch is refused**: verify the GitHub App has **Contents: Read**
  permission on the target repository, and that the Source Control
  credential's username is `x-access-token`.

## References

- [GitHub: Generating an installation access token](https://docs.github.com/en/apps/creating-github-apps/authenticating-with-a-github-app/generating-an-installation-access-token-for-a-github-app)
- [GitHub: Managing private keys for GitHub Apps](https://docs.github.com/en/apps/creating-github-apps/authenticating-with-a-github-app/managing-private-keys-for-github-apps)
