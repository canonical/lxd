---
myst:
  html_meta:
    description: Configure LXD to authenticate using authentik via OpenID Connect (OIDC) for the LXD UI and CLI.
---

(oidc-authentik)=
# How to configure authentik as login method for the LXD UI and CLI

[authentik](https://goauthentik.io/) is a self-hosted open source identity provider. authentik supports OIDC and can be used to authenticate users for the LXD UI and CLI. This guide shows you how to set up authentik as the login method for the LXD UI and CLI.

The LXD UI and CLI share a single public authentik provider. By default, authentik uses a different issuer URL for each provider, and LXD only accepts tokens from the issuer set in {config:option}`server-oidc:oidc.issuer`. The provider must be public because the LXD CLI cannot keep a client secret. The LXD UI login is protected by {abbr}`PKCE (Proof Key for Code Exchange)` instead.

This guide assumes that authentik is available over HTTPS, and that LXD is initialized and accessible over HTTPS (see {ref}`server-expose`).

## Using authentik to access LXD

1. Set up [authentik](https://goauthentik.io/) using their [installation guide](https://docs.goauthentik.io/install-config/), then open the authentik Admin Console and sign in as an administrator.

1. Create the provider. From the main navigation, select {guilabel}`Applications` > {guilabel}`Providers`, then click {guilabel}`New Provider` and select {guilabel}`OAuth2/OpenID Provider`.
   - Enter a {guilabel}`Name`, such as `LXD`.
   - Select an {guilabel}`Authorization flow`, either implicit or explicit consent.
   - Set the {guilabel}`Client type` to {guilabel}`Public`. Public clients have no client secret.
   - Set the {guilabel}`Grant types` to {guilabel}`Authorization Code`, {guilabel}`Refresh Token` and {guilabel}`Device Code`. The LXD UI uses the authorization code, and the LXD CLI uses the device code.
   - Under {guilabel}`Redirect URIs/Origins`, click {guilabel}`Add Entry` and enter your LXD UI address, followed by `/oidc/callback`.
     - Example: `https://example.com:8443/oidc/callback`
     - An IP address can be used instead of a domain name.
     - Note `:8443` is the default listening port for the LXD server. It might differ for your setup. You can verify the LXD configuration value `core.https_address` to find the correct port for your LXD server.
   - Click {guilabel}`Create`, then reopen the provider and copy the {guilabel}`Client ID`. You need it in a later step.

1. Configure authentik to verify email addresses. LXD only accepts logins from users whose email address is verified, but the default `email` scope mapping in authentik always sets the `email_verified` claim to `False`. Follow [Verify email addresses](https://docs.goauthentik.io/add-secure-apps/providers/oauth2/verify-email-address/) in the authentik documentation, and apply the resulting scope mapping to the `LXD` provider.

1. Make sure that a device code flow is configured on the active brand. The LXD CLI needs it to complete the device code login. If your brand already has a device code flow, skip this step.
   - Select {guilabel}`Flows & Stages` > {guilabel}`Flows`, then click {guilabel}`New Flow`.
     - Enter `default-device-code-flow` as the {guilabel}`Name`, {guilabel}`Title` and {guilabel}`Slug`.
     - Set the {guilabel}`Designation` to {guilabel}`Stage Configuration`.
     - Set the {guilabel}`Authentication` to {guilabel}`Require authentication`.
     - Click {guilabel}`Create Flow`.
   - Select {guilabel}`System` > {guilabel}`Brands`, edit the active brand and under {guilabel}`Default Flows` set its {guilabel}`Device code flow` to `default-device-code-flow`.

1. Create an application for the provider. From the main navigation, select {guilabel}`Applications` > {guilabel}`Applications`, then use {guilabel}`New Application with Existing Provider`.
   - Create an application named `LXD` and select the `LXD` provider.
   - Note the {guilabel}`Slug` of the application. It is part of the issuer URL in the next step.

1. Configure your LXD server with the values that you collected above. For `<authentik-url>`, use the URL of your authentik server, for `<lxd-application-slug>`, use the slug of the `LXD` application, and for `<client-id>`, use the client ID of the `LXD` provider.

   ```bash
   lxc config set oidc.issuer=https://<authentik-url>/application/o/<lxd-application-slug>/
   lxc config set oidc.client.id=<client-id>
   lxc config set oidc.audience=<client-id>
   ```

   {config:option}`server-oidc:oidc.client.id` is used by both the LXD UI and CLI. {config:option}`server-oidc:oidc.audience` makes LXD reject tokens that authentik issued for other applications. Leave {config:option}`server-oidc:oidc.client.secret` and {config:option}`server-oidc:oidc.device.client.id` unset.

Now you can access the LXD UI with any browser and use {abbr}`SSO (single sign-on)` login. Enter the credentials for authentik.

To use OIDC on the LXD CLI, run:

    lxc remote add <remote-name> <LXD address> --auth-type oidc

This displays a login code and opens a browser. Confirm the code and log in with the credentials for authentik.

Users will have no permissions by default. You must set up {ref}`LXD authorization groups <manage-permissions>` to grant access to projects and instances. For connecting the LXD authorization groups to a user you have two options:

1. Map a LXD authorization group to the user directly. Note, that the user object in LXD will only be created on the first login of that user to LXD.

1. Configure groups in authentik and use automatic mapping to LXD authorization groups as described below.

(oidc-authentik-automatic-group-mapping)=
## Set up automatic group mappings

An admin can set up groups in authentik and add users to those groups. When a user in a group logs in via OIDC, their authentik groups can be mapped to LXD authorization groups. This section details the steps for configuring groups in authentik so that LXD can map them to its authorization groups.

1. In the authentik Admin Console, select {guilabel}`Directory` > {guilabel}`Groups`, then click {guilabel}`New Group`. Enter a {guilabel}`Name`, such as `lxd-admins`, and click {guilabel}`Create`.

1. Open the new group and select its {guilabel}`Users` tab. Add the users that should be part of this group.

1. Tell LXD which claim contains the groups. authentik includes a `groups` claim in the default `authentik default OAuth Mapping: OpenID 'profile'` scope, and LXD requests the `profile` scope by default (see {config:option}`server-oidc:oidc.scopes`):

   ```bash
   lxc config set oidc.groups.claim=groups
   ```

1. Map the authentik group from step 1 to a LXD authorization group. The name of the {ref}`identity provider group <identity-provider-groups>` must match the authentik group name exactly:

   ```bash
   lxc auth identity-provider-group create <authentik-group-name>
   lxc auth identity-provider-group group add <authentik-group-name> <LXD-group-name>
   ```

During the OIDC flow, LXD automatically extracts the claim from the user's `id_token` based on the LXD `oidc.groups.claim` configuration value. The extracted claim is an array of the authentik groups for your user. Those groups are then mapped to LXD authorization groups using the identity provider group created in step 4.
