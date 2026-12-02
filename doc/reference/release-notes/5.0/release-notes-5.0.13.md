---
myst:
  html_meta:
    description: Release notes for LXD 5.0.13, including bugfixes and other updates from the LXD project.
---

(ref-release-notes-5.0.13)=
# LXD 5.0.13 release notes

This is a {ref}`LTS release <ref-releases-lts>` and is recommended for production use.

```{admonition} Release notes content
:class: note
These release notes cover updates in the [core LXD repository](https://github.com/canonical/lxd) and the [LXD snap package](https://snapcraft.io/lxd).
```

This is a maintenance release for the 5.0 LTS series. It includes bug fixes backported from the main development branch.

(ref-release-notes-5.0.13-update-instructions)=
## Update instructions

For instructions on how to update the LXD snap, see {ref}`howto-snap`.

Certain updates in this release require instances to be rebooted to take effect.
For details on how to stop and start instances, see {ref}`instances-manage`.

(ref-release-notes-5.0.13-bugfixes)=
## Bug fixes

The following bug fixes are included in this release.

- [{spellexception}`test/suites/storage: Delete LVM config-validation pools immediately`](https://github.com/canonical/lxd/pull/19664)
- `lxd/instance/drivers/edk2: Allow newer firmware vars names in IsFirmwareVarsCandidate`

(ref-release-notes-5.0.13-changelog)=
## Change log

View the [complete list of all changes in this release](https://github.com/canonical/lxd/compare/lxd-5.0.12...lxd-5.0.13).

(ref-release-notes-5.0.13-downloads)=
## Downloads

The source tarballs and binary clients can be found on our [download page](https://github.com/canonical/lxd/releases/tag/lxd-5.0.13).

Binary packages are also available for:

- **Linux:** `snap install lxd --channel=5.0/stable`
- **macOS client:** `brew install lxc`
- **Windows client:** `choco install lxc`
