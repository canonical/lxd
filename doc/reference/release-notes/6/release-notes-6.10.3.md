---
myst:
  html_meta:
    description: Release notes for LXD 6.10.3, including highlights about new features, bugfixes, and other updates from the LXD project.
---

(ref-release-notes-6.10.3)=
# LXD 6.10.3 release notes

This is a {ref}`LTS release <ref-releases-lts>` and is recommended for production use.

```{admonition} Release notes content
:class: note
These release notes cover updates in the [core LXD repository](https://github.com/canonical/lxd) and the [LXD snap package](https://snapcraft.io/lxd).
```

This is a maintenance release for the 6 LTS series. It includes bug fixes, OIDC authentication improvements, and updates to Go module dependencies and bundled snap components.

(ref-release-notes-6.10.3-update-instructions)=
## Update instructions

For instructions on how to update the LXD snap, see {ref}`howto-snap`.

Certain updates in this release require instances to be rebooted to take effect.
For details on how to stop and start instances, see {ref}`instances-manage`.

(ref-release-notes-6.10.3-highlights)=
## Highlights

This section highlights new and improved features in this release.

### Configurable OIDC email verification claim

Added the `extension-oidc-email-verification-claim` API extension and the `oidc.email.verification_claim` server configuration option to control which claim LXD inspects to verify an authenticating user's email address during {ref}`OpenID Connect authentication <authentication-openid>`.

The option defaults to `email_verified`, or `xms_edov` when using Microsoft Entra ID (see {ref}`oidc-entra-id`). On authentication, LXD verifies that the claim value is `true` or a case-insensitive string matching `true`, `yes`, `on`, or `1`. For identity providers that do not set an email verification claim, verification can be disabled by setting the key to `none`. Changing the value from `none` to any other value revokes all existing OIDC sessions.

(ref-release-notes-6.10.3-bugfixes)=
## Bug fixes

The following bug fixes are included in this release.

- [{spellexception}`test/suites/storage: Delete LVM config-validation pools immediately`](https://github.com/canonical/lxd/pull/19663)
- `lxd/device/cdi: Skip NVIDIA device list volume mounts in CDI specs`

(ref-release-notes-6.10.3-incompatible)=
## Backwards-incompatible changes

These changes are not compatible with older versions of LXD or its clients.

### OIDC email verification and issuer restrictions

- LXD now checks the email verification claim configured by `oidc.email.verification_claim` (`email_verified` by default, or `xms_edov` for Microsoft Entra ID) during OIDC authentication. If your identity provider does not include this claim or sets it to `false`, logins will be rejected until you configure an appropriate claim or set `oidc.email.verification_claim` to `none`.
- {config:option}`server-oidc:oidc.issuer` can no longer be changed while OIDC identities exist.

(ref-release-notes-6.10.3-snap)=
## Snap packaging changes

- `nvidia-container` (`libnvidia-container`) bumped to `v1.20.2`.
- `nvidia-container-toolkit` bumped to `v1.20.2`.
- Go module dependencies updated, including `github.com/openfga/openfga` bumped to `v1.23.0` (with OpenFGA 1.23 compatibility updates) and `github.com/zitadel/oidc/v3` bumped to `v3.53.0`.

(ref-release-notes-6.10.3-changelog)=
## Change log

View the [complete list of all changes in this release](https://github.com/canonical/lxd/compare/lxd-6.10.2...lxd-6.10.3).

(ref-release-notes-6.10.3-downloads)=
## Downloads

The source tarballs and binary clients can be found on our [download page](https://github.com/canonical/lxd/releases/tag/lxd-6.10.3).

Binary packages are also available for:

- **Linux:** `snap install lxd --channel=6/stable`
- **macOS client:** `brew install lxc`
- **Windows client:** `choco install lxc`
