---
title: Ascender Federated Authentication
description: Sign in to Ascender through Ascender Federated, with passwords checked by its authenticate API or with single sign-on, and take superuser, organization and team grants from its role mappings.
weight: 7
---

Ascender Federated is the identity provider of the Ascender suite. The authentication methods (local accounts, LDAP, OAuth2 and OpenID Connect providers, SAML) and the role mappings are configured there once, and Ascender trusts it for sign-ins in two ways:

- **Password logins**: the login form, `POST /api/login/` and HTTP Basic authentication check passwords with Ascender Federated before Ascender's own LDAP servers and local accounts.
- **Single sign-on**: the login page shows **Sign in with Ascender Federated**, which signs users in through Ascender Federated's OpenID Connect provider.

Either way, the user's account is found or created, and given the superuser and system auditor status, organization roles and team memberships that Ascender Federated's role mappings grant.

## Register Ascender in Ascender Federated

In Ascender Federated, under **Administration > Applications**, register an application of kind `ascender`. Note its client ID and the client secret, which is shown once. Add Ascender's callback URL, `https://<ascender>/sso/complete/federated/` (shown as **Ascender Federated Callback URL** on Ascender's settings page), to its redirect URIs, and allow it the password API if Ascender should check passwords with it.

## Configure Ascender

1. Click **Settings** from the left navigation bar.
2. Click **Ascender Federated settings** from the list of Authentication options.
3. Click **Edit** and fill in:

    - **Ascender Federated URL**: the base URL of Ascender Federated, such as `https://federated.example.com`.
    - **Ascender Federated Client ID** and **Ascender Federated Client Secret**: the application's credentials.
    - **Verify the Ascender Federated Certificate**: on by default; turn it off only for testing.
    - **Check Passwords with Ascender Federated**: off by default. Turn it on to check passwords with Ascender Federated first.
    - **Sign in with Ascender Federated**: on by default. The button appears on the login page once the URL, the client ID and the secret are set.
    - **Automatically Create Organizations and Teams on Ascender Federated Login**: on by default. Organizations and teams that a user's grants name are created when they do not exist.
    - **Remove Superuser Status**, **Remove System Auditor Status**, **Remove Organization Roles** and **Remove Team Memberships Not Granted by Ascender Federated**: off by default, so Ascender Federated only adds grants. Each one turned on takes away, at the user's next login, what Ascender Federated no longer grants of its kind, in every organization and team, including roles given in Ascender.

4. Click **Save**.

## How users sign in

With password logins on, a username and password go to Ascender Federated first. When it refuses them, or cannot be reached within 10 seconds, the login goes on to the LDAP servers and then the local accounts, so an outage does not lock anyone out. The username of a local account, one with a password and no external login, is never sent to Ascender Federated: only Ascender checks those passwords.

The first time someone signs in through Ascender Federated, Ascender uses an existing account with the same username if it has no password (an account created by LDAP, SAML or another provider, or by an administrator ahead of the first login). Otherwise it creates one. If the username belongs to a local account with a password, the login is refused rather than given a second account. After that, the user is recognized by their Ascender Federated identity, even if their username changes there.

At every login, the user's name and email are updated, and the grants are applied. Keep a local superuser account with a password, which never depends on Ascender Federated.

See [`docs/auth/federated.md`](https://github.com/ctrliq/ascender/blob/main/docs/auth/federated.md) in the Ascender repository for the details of the account matching, the grants and the setting names.
