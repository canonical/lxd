---
myst:
  html_meta:
    description: Release notes for LXD 4.0.18, including bugfixes and other updates from the LXD project.
---

(ref-release-notes-4.0.18)=
# LXD 4.0.18 release notes

This is a {ref}`LTS release <ref-releases-lts>` and is recommended for production use.

```{admonition} Release notes content
:class: note
These release notes cover updates in the [core LXD repository](https://github.com/canonical/lxd) and the [LXD snap package](https://snapcraft.io/lxd).
```

This is a maintenance release for the 4.0 LTS series. It includes security fixes and hardening, bug fixes backported from the main development branch, and snap packaging updates.

(ref-release-notes-4.0.18-highlights)=
## Highlights

This section highlights notable improvements in this release.

### Security hardening

This release includes a large set of security fixes and hardening backports addressing project restrictions, device and network isolation, storage and migration handling, and authentication:

- Stricter enforcement of project restrictions for profiles, instances, snapshots, storage volumes, networks and cluster operations.
- Confined access to instance and storage paths, validation of snapshot names and backup/image metadata, and hardening of archive extraction and migration streams across storage drivers.
- Stricter validation of disk, Unix, proxy and NIC device settings, improved MAC filtering and firewall handling.
- Hardened authentication and certificate handling, including certificate revocation list (CRL) validity checks.
- Resource limits and bounds for API requests, events, VM agent authentication and other daemon inputs.
- Client fixes in `lxc` for image export and recursive file pull.

Documentation: {ref}`exp-security`, {ref}`projects`, {ref}`authentication-revoke-certificates`, {ref}`devices-disk`, {ref}`devices-nic`, {ref}`devices-proxy`.

(ref-release-notes-4.0.18-bugfixes)=
## Bug fixes

The following bug fixes are included in this release.

- [{spellexception}`Migration peers can force unbounded memory allocation on the receiving daemon (CVE-2026-127159)`](https://github.com/canonical/lxd/security/advisories/GHSA-27jm-9qw5-jr8w)
- [{spellexception}`Parent-entry traversal in recursive lxc file pull (CVE-2026-136976)`](https://github.com/canonical/lxd/security/advisories/GHSA-2gw2-jfr3-p874)
- [{spellexception}`Restricted projects can reach host files and host root through disk devices and virtual machine disks (CVE-2026-135373)`](https://github.com/canonical/lxd/security/advisories/GHSA-4q9m-c399-26hg)
- [{spellexception}`Privileged helpers, syscall interception and local users (CVE-2026-153048)`](https://github.com/canonical/lxd/security/advisories/GHSA-5h9g-7j79-82q4)
- [{spellexception}`LXD CLI image export can overwrite .bashrc through a filename collision (CVE-2026-135368)`](https://github.com/canonical/lxd/security/advisories/GHSA-64p3-3x96-r32r)
- [{spellexception}`Restricted clients can read, replace and destroy other projects' images (CVE-2026-135374)`](https://github.com/canonical/lxd/security/advisories/GHSA-7rmq-8p53-99m4)
- [{spellexception}`Instance-controlled files and container root can reach the host through the file API helper, syscall interception and hot-plugged disks (CVE-2026-135375)`](https://github.com/canonical/lxd/security/advisories/GHSA-7w4q-6726-h2w5)
- [{spellexception}`Restricted project users can read and write host block devices through a device node in an image's templates directory (CVE-2026-136972)`](https://github.com/canonical/lxd/security/advisories/GHSA-8gf7-9vvc-x36m)
- [{spellexception}`Root RCE via unvalidated NIC host_name in xtables firewall-rule teardown (sh -c command injection) (CVE-2026-153034)`](https://github.com/canonical/lxd/security/advisories/GHSA-9423-rjr5-j2vw)
- [{spellexception}`Malicious simplestreams fingerprint writes and deletes files outside the lxc image export target directory (CVE-2026-135369)`](https://github.com/canonical/lxd/security/advisories/GHSA-c2m3-wjwj-x2jm)
- [{spellexception}`Restricted projects and instances can manipulate host interfaces, other projects' networks and DNS (CVE-2026-135378)`](https://github.com/canonical/lxd/security/advisories/GHSA-ch2g-rpx5-6fhp)
- [{spellexception}`Host root or host files through disk devices, VM disks and ID maps (CVE-2026-153051)`](https://github.com/canonical/lxd/security/advisories/GHSA-cjjm-89w7-h7hc)
- [{spellexception}`Images and instance configuration can inject container runtime configuration and bypass project restrictions (CVE-2026-135379)`](https://github.com/canonical/lxd/security/advisories/GHSA-cqmv-vjc9-5h35)
- [{spellexception}`Expired CRLs leave revoked LXD client certificates trusted (CVE-2026-153038)`](https://github.com/canonical/lxd/security/advisories/GHSA-cwgv-qhvr-87w4)
- [{spellexception}`Archive-supplied device node gives an unprivileged container raw access to host block devices (CVE-2026-127156)`](https://github.com/canonical/lxd/security/advisories/GHSA-f886-r3x9-fp2r)
- [{spellexception}`Instances can intercept and deny a neighbour's traffic despite security.mac_filtering (CVE-2026-136975)`](https://github.com/canonical/lxd/security/advisories/GHSA-f969-h6pc-hjv9)
- [{spellexception}`Resource exhaustion and cross-project denial of service (CVE-2026-153057)`](https://github.com/canonical/lxd/security/advisories/GHSA-ffpr-72fp-7qmj)
- [{spellexception}`Arbitrary file write on host via symlink in migration stream (CVE-2026-87799)`](https://github.com/canonical/lxd/security/advisories/GHSA-fmc3-3cpq-6whr)
- [{spellexception}`Restricted project users can read or overwrite host files through special files, hard links or symlinks in backup or image metadata (CVE-2026-137114)`](https://github.com/canonical/lxd/security/advisories/GHSA-fvhv-5r5f-xx7c)
- [{spellexception}`Local users can gain root on the host through transfer sockets, instance directories and disk staging mounts (CVE-2026-135381)`](https://github.com/canonical/lxd/security/advisories/GHSA-fxg7-8r76-78r5)
- [{spellexception}`Instances can still intercept a neighbor's traffic despite security.mac_filtering, using link-local frames (CVE-2026-153039)`](https://github.com/canonical/lxd/security/advisories/GHSA-gwfc-v34g-cgvr)
- [{spellexception}`Arbitrary file write during recursive file pull on case-insensitive file systems (GHSA-j7j6-8prc-c4g6)`](https://github.com/canonical/lxd/security/advisories/GHSA-j7j6-8prc-c4g6)
- [{spellexception}`Guest API answers a connection as another instance after a pid is reused (CVE-2026-136977)`](https://github.com/canonical/lxd/security/advisories/GHSA-jqcw-fqh2-qjpm)
- [{spellexception}`Host file read and write through backups, images, storage volumes and migration (CVE-2026-135382)`](https://github.com/canonical/lxd/security/advisories/GHSA-p9wc-rm6w-fg66)
- [{spellexception}`Daemon crash by restricted clients (CVE-2026-153055)`](https://github.com/canonical/lxd/security/advisories/GHSA-pv89-jf8c-f8gw)
- [{spellexception}`NIC devices and host networking (CVE-2026-153050)`](https://github.com/canonical/lxd/security/advisories/GHSA-pvgj-qmxc-244m)
- [{spellexception}`Restricted and revoked TLS clients can gain unrestricted access through certificate trust handling (CVE-2026-135383)`](https://github.com/canonical/lxd/security/advisories/GHSA-q3xj-r9qq-p638)
- [{spellexception}`Migration rsync receive passes --devices as root, letting a source peer plant a device node in the rootfs (CVE-2026-153033)`](https://github.com/canonical/lxd/security/advisories/GHSA-vgqq-8mqx-j7j3)
- [{spellexception}`Unauthenticated denial of service (CVE-2026-153052)`](https://github.com/canonical/lxd/security/advisories/GHSA-vqjf-3g4w-qff3)
- [{spellexception}`Host file access through storage import, migration and backup (CVE-2026-153054)`](https://github.com/canonical/lxd/security/advisories/GHSA-wg3h-2cvm-6756)
- [{spellexception}`Restricted project users can read and write host devices through the file transfer API (CVE-2026-136978)`](https://github.com/canonical/lxd/security/advisories/GHSA-xhf6-9xgm-cjrc)
- [{spellexception}`Exclude offline cluster members from operation listings`](https://github.com/canonical/lxd/commit/e8eec2c18dfefd5d51a0f6afddfaa348fe25fe1c)
- [{spellexception}`Use a separate, smaller timeout for gateway client requests`](https://github.com/canonical/lxd/commit/670a479b2ec2131d000c2f13a6de6d34c0b67a45)
- [{spellexception}`Use the instance lock when updating an instance`](https://github.com/canonical/lxd/commit/1770054f7181bd5517fc4815517879ccd297900a)
- [{spellexception}`Fix nil pointer dereference race when cancelling operations`](https://github.com/canonical/lxd/commit/a574862f2c5d98b5c519c822eef1f1ef71c5afce)
- [{spellexception}`Validate snapshot names received during custom volume migration`](https://github.com/canonical/lxd/commit/fa92d05dade488c5ee2bdb7f24795926759b3d45)
- [{spellexception}`Check the migration control connection before reading from it`](https://github.com/canonical/lxd/commit/4080ad71c36ea62e0b5fa701ecc71539e2f480ef)
- [{spellexception}`Perform a security scan after image unpack`](https://github.com/canonical/lxd/commit/b1df0f23d2297dc15ade0870b952e79c13a3b6df)
- [{spellexception}`Perform a security scan on backup import`](https://github.com/canonical/lxd/commit/c1068d833954b147626f738f3494a2a97a32ac8d)
- [{spellexception}`Skip files under /dev when unpacking SquashFS images`](https://github.com/canonical/lxd/commit/df30748329c94a83f45ea8c343d53371d3b19d53)
- [{spellexception}`Scan backups after btrfs optimized import`](https://github.com/canonical/lxd/commit/59d4201866b979afe4da1d6cf3e7c2c5a3f95d4f)
- [{spellexception}`Restrict the arguments of the compression command`](https://github.com/canonical/lxd/commit/62d050e941a8791261588c1b48942468de64f698)
- [{spellexception}`Scan backups after ZFS optimized import`](https://github.com/canonical/lxd/commit/63fc61b6817efb8777afb477c7dcca0c19efbb7e)
- [{spellexception}`Validate the whole compression command before running it`](https://github.com/canonical/lxd/commit/d5e1318b20fc1c6dd7e7edac92742073adbef305)
- [{spellexception}`Validate snapshot names when creating or renaming a custom volume snapshot`](https://github.com/canonical/lxd/commit/78ce9090ccb8e06cbd994c30e5a465ac62d79e95)
- [{spellexception}`Refresh VM filesystem volume on LVM thinpool refresh`](https://github.com/canonical/lxd/commit/4ac21d9b733c69f14b22ee6dc0e95e5ecae6163a)
- [{spellexception}`Close exported image files before removing or renaming`](https://github.com/canonical/lxd/commit/87b83034e6a03ab3ffbb493ba129679e1abac339)
- [{spellexception}`Check project restrictions during snapshot restore`](https://github.com/canonical/lxd/commit/92d4dc68ab5b2b2794a98c436920981f0288a304)
- [{spellexception}`Roll back custom volume reference updates on failure`](https://github.com/canonical/lxd/commit/b52cb4b178134cde581f8135d9a68ee06f120218)

(ref-release-notes-4.0.18-incompatible)=
## Backwards-incompatible changes

These changes are not compatible with older versions of LXD or its clients.

### Minimum system requirement changes

The minimum supported version of some components has changed:

- Preserving unprivileged overlayfs whiteout files during AppArmor-confined `rsync` migration requires Linux kernel 5.8 or later.

### Stricter validation and permissions

Several inputs are now validated more strictly, and some permissions have been tightened as part of security hardening. Requests that previously succeeded with malformed or unexpected values may now be rejected:

- `limits.cpu` values that list a CPU more than once (for example, `1-3,3`) are refused.
- Requests with HTTP headers larger than 32 KiB are rejected with HTTP 431.
- A VM whose `agent-client.key` is not an EC key, or whose agent TLS files are larger than 64 KiB, does not start.
- A container user that is not root cannot traverse `/dev/.lxd-mounts`; an upgrade patch changes the access permissions of existing instances.
- An instance with `security.ipv4_filtering` or `security.ipv6_filtering` enabled on an Open vSwitch bridge does not start. Full support for MAC filtering requires the `nftables` firewall driver, and IP filtering requires a native Linux bridge.
- The IPv4 wildcard proxy listen address `0.0.0.0` listens on IPv4 only; use `[::]` to listen on both IPv4 and IPv6.
- Custom volume snapshot names are validated when snapshots are created, renamed or received during migration.
- Disk and Unix device paths reject parent-directory components.
- Compression commands accept only supported compression levels and options.
- When `ca.crl` is present, LXD relies on it only during its validity period. If the list has expired or is not valid yet, LXD rejects all clients that authenticate with a TLS certificate, including already trusted clients, until the list is replaced and the daemon is restarted. The local Unix socket, Candid authentication and communication between cluster members are not affected.

(ref-release-notes-4.0.18-snap)=
## Snap packaging changes

- The `squashfs-tools-ng` part was bumped to version 1.3.2 and gained the build dependencies needed for extended attribute support.
- The snap daemon now uses a private `HOME` directory at `$SNAP_COMMON/home` with mode `0700`.
- The snap disables the Python per-user site directory, and the `run-host` wrapper unsets `PYTHONHOME` and `PYTHONSTARTUP`.

(ref-release-notes-4.0.18-changelog)=
## Change log

View the [complete list of all changes in this release](https://github.com/canonical/lxd/compare/lxd-4.0.17...lxd-4.0.18).

(ref-release-notes-4.0.18-downloads)=
## Downloads

The source tarballs and binary clients can be found on our [download page](https://github.com/canonical/lxd/releases/tag/lxd-4.0.18).

Binary packages are also available for:

- **Linux:** `snap install lxd --channel=4.0/stable`
- **macOS client:** `brew install lxc`
- **Windows client:** `choco install lxc`
