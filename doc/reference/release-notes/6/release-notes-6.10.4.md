---
myst:
  html_meta:
    description: Release notes for LXD 6.10.4, including highlights about new features, bugfixes, and other updates from the LXD project.
---

(ref-release-notes-6.10.4)=
# LXD 6.10.4 release notes

This is a {ref}`LTS release <ref-releases-lts>` and is recommended for production use.

```{admonition} Release notes content
:class: note
These release notes cover updates in the [core LXD repository](https://github.com/canonical/lxd) and the [LXD snap package](https://snapcraft.io/lxd).
```

This is a maintenance release for the 6 LTS series. It includes a bug fix for the TLS authorization driver backported from the main development branch.

(ref-release-notes-6.10.4-security-fixes)=
## Security fixes

Any security fixes in this release will be disclosed after embargo.
LXD security advisories posted on [Discourse](https://discourse.ubuntu.com/tags/c/project/lxd/126/release/88) provide the most up-to-date information about security fixes.

(ref-release-notes-6.10.4-bugfixes)=
## Bug fixes

The following bug fixes are included in this release.

<!-- vale off -->

- [Fix HTTP 500 errors when restricted TLS clients view, edit, or delete instance snapshots, instance backups, storage volume snapshots, or storage volume backups](https://github.com/canonical/lxd/pull/19721)

<!-- vale on -->

(ref-release-notes-6.10.4-changelog)=
## Change log

View the [complete list of all changes in this release](https://github.com/canonical/lxd/compare/lxd-6.10.3...lxd-6.10.4).

(ref-release-notes-6.10.4-downloads)=
## Downloads

The source tarballs and binary clients can be found on our [download page](https://github.com/canonical/lxd/releases/tag/lxd-6.10.4).

Binary packages are also available for:

- **Linux:** `snap install lxd --channel=6/stable`
- **macOS client:** `brew install lxc`
- **Windows client:** `choco install lxc`
