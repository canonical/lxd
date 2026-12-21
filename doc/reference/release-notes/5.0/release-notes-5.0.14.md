---
myst:
  html_meta:
    description: Release notes for LXD 5.0.14, including bugfixes and other updates from the LXD project.
---

(ref-release-notes-5.0.14)=
# LXD 5.0.14 release notes

This is a {ref}`LTS release <ref-releases-lts>` and is recommended for production use.

```{admonition} Release notes content
:class: note
These release notes cover updates in the [core LXD repository](https://github.com/canonical/lxd) and the [LXD snap package](https://snapcraft.io/lxd).
```

This is a maintenance release for the 5.0 LTS series. It includes security fixes and hardening, bug fixes backported from the main development branch, and raises the minimum Go version.

(ref-release-notes-5.0.14-highlights)=
## Highlights

This section highlights notable improvements in this release.

### Security hardening

This release includes a large set of security fixes and hardening backports addressing project restrictions, device and network isolation, storage and migration handling, and authentication:

- Stricter enforcement of project restrictions for profiles, instances, snapshots, storage volumes, buckets, networks and cluster operations.
- Confined access to instance and storage paths, validation of snapshot names and backup/image metadata, and hardening of archive extraction and migration streams across storage drivers.
- Stricter validation of disk, Unix, TPM, proxy and NIC device settings, improved MAC filtering and firewall handling, and OVN route and address isolation.
- Hardened authentication and certificate handling, including CSRF protection, certificate revocation list (CRL) validity checks, token secret redaction and trust token fingerprint verification.
- Resource limits and bounds for API requests, events, exec output, VM agent authentication and other daemon inputs.
- Client fixes in `lxc` for image export, recursive file pull and remote trust token handling.

Documentation: {ref}`exp-security`, {ref}`projects`, {ref}`authentication-revoke-certificates`, {ref}`devices-disk`, {ref}`devices-nic`, {ref}`devices-proxy`, {ref}`network-ovn`.

(ref-release-notes-5.0.14-bugfixes)=
## Bug fixes

The following bug fixes are included in this release.

- [{spellexception}`Migration peers can force unbounded memory allocation on the receiving daemon (CVE-2026-127159)`](https://github.com/canonical/lxd/security/advisories/GHSA-27jm-9qw5-jr8w)
- [{spellexception}`Parent-entry traversal in recursive lxc file pull (CVE-2026-136976)`](https://github.com/canonical/lxd/security/advisories/GHSA-2gw2-jfr3-p874)
- [{spellexception}`Project and per-object authorization bypasses on storage volumes, backups and buckets (CVE-2026-135372)`](https://github.com/canonical/lxd/security/advisories/GHSA-2x8c-5pfm-m9pg)
- [{spellexception}`Project limits bypass (CVE-2026-153049)`](https://github.com/canonical/lxd/security/advisories/GHSA-3c2x-m6h4-vw6w)
- [{spellexception}`Token operations exposed through the event stream and cancellable by any client (CVE-2026-127157)`](https://github.com/canonical/lxd/security/advisories/GHSA-3vw7-m6cc-q5rj)
- [{spellexception}`Restricted projects can reach host files and host root through disk devices and virtual machine disks (CVE-2026-135373)`](https://github.com/canonical/lxd/security/advisories/GHSA-4q9m-c399-26hg)
- [{spellexception}`Restricted projects can inject QEMU configuration through a virtual machine disk device path (CVE-2026-127160)`](https://github.com/canonical/lxd/security/advisories/GHSA-4qmm-cj9m-mmwr)
- [{spellexception}`Privileged helpers, syscall interception and local users (CVE-2026-153048)`](https://github.com/canonical/lxd/security/advisories/GHSA-5h9g-7j79-82q4)
- [{spellexception}`OVN cross-project addresses, routes and peering (CVE-2026-153047)`](https://github.com/canonical/lxd/security/advisories/GHSA-5xhv-jp7g-fwpq)
- [{spellexception}`LXD CLI image export can overwrite .bashrc through a filename collision (CVE-2026-135368)`](https://github.com/canonical/lxd/security/advisories/GHSA-64p3-3x96-r32r)
- [{spellexception}`Cross-site request forgery through a browser's client certificate (CVE-2026-153040)`](https://github.com/canonical/lxd/security/advisories/GHSA-6mv9-287p-w8fc)
- [{spellexception}`Project restriction bypass (CVE-2026-153056)`](https://github.com/canonical/lxd/security/advisories/GHSA-6vv6-2xcf-pj85)
- [{spellexception}`Restricted clients can read, replace and destroy other projects' images (CVE-2026-135374)`](https://github.com/canonical/lxd/security/advisories/GHSA-7rmq-8p53-99m4)
- [{spellexception}`Instance-controlled files and container root can reach the host through the file API helper, syscall interception and hot-plugged disks (CVE-2026-135375)`](https://github.com/canonical/lxd/security/advisories/GHSA-7w4q-6726-h2w5)
- [{spellexception}`Restricted projects can bypass their restrictions through instance moves, imports, received snapshots and volatile keys (CVE-2026-135376)`](https://github.com/canonical/lxd/security/advisories/GHSA-897f-jx8m-f3mh)
- [{spellexception}`Restricted project users can read and write host block devices through a device node in an image's templates directory (CVE-2026-136972)`](https://github.com/canonical/lxd/security/advisories/GHSA-8gf7-9vvc-x36m)
- [{spellexception}`Restricted project users can mount data over any host path through an optimized ZFS import (CVE-2026-136973)`](https://github.com/canonical/lxd/security/advisories/GHSA-8mqp-3g9q-46p2)
- [{spellexception}`Root RCE via unvalidated NIC host_name in xtables firewall-rule teardown (sh -c command injection) (CVE-2026-153034)`](https://github.com/canonical/lxd/security/advisories/GHSA-9423-rjr5-j2vw)
- [{spellexception}`Credentials and other projects' details disclosed to lower-privileged clients (CVE-2026-135377)`](https://github.com/canonical/lxd/security/advisories/GHSA-9ggh-g7fm-7fjj)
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
- [{spellexception}`Restricted project bypass: LXC config injection through environment.* key names leads to host root command execution (CVE-2026-136974)`](https://github.com/canonical/lxd/security/advisories/GHSA-h48h-p7xx-x84p)
- [{spellexception}`Arbitrary file write during recursive file pull on case-insensitive file systems (GHSA-j7j6-8prc-c4g6)`](https://github.com/canonical/lxd/security/advisories/GHSA-j7j6-8prc-c4g6)
- [{spellexception}`Container TPM resource manager node can refer to another TPM (CVE-2026-141355)`](https://github.com/canonical/lxd/security/advisories/GHSA-jgqp-w77q-4m87)
- [{spellexception}`Guest API answers a connection as another instance after a pid is reused (CVE-2026-136977)`](https://github.com/canonical/lxd/security/advisories/GHSA-jqcw-fqh2-qjpm)
- [{spellexception}`Host file read and write through backups, images, storage volumes and migration (CVE-2026-135382)`](https://github.com/canonical/lxd/security/advisories/GHSA-p9wc-rm6w-fg66)
- [{spellexception}`Daemon crash by restricted clients (CVE-2026-153055)`](https://github.com/canonical/lxd/security/advisories/GHSA-pv89-jf8c-f8gw)
- [{spellexception}`NIC devices and host networking (CVE-2026-153050)`](https://github.com/canonical/lxd/security/advisories/GHSA-pvgj-qmxc-244m)
- [{spellexception}`Restricted and revoked TLS clients can gain unrestricted access through certificate trust handling (CVE-2026-135383)`](https://github.com/canonical/lxd/security/advisories/GHSA-q3xj-r9qq-p638)
- [{spellexception}`Profile update propagation applies config to cross-project instances without restricted-project checks, enabling host root (CVE-2026-127164)`](https://github.com/canonical/lxd/security/advisories/GHSA-rc2q-6638-4368)
- [{spellexception}`Migration rsync receive passes --devices as root, letting a source peer plant a device node in the rootfs (CVE-2026-153033)`](https://github.com/canonical/lxd/security/advisories/GHSA-vgqq-8mqx-j7j3)
- [{spellexception}`Unauthenticated denial of service (CVE-2026-153052)`](https://github.com/canonical/lxd/security/advisories/GHSA-vqjf-3g4w-qff3)
- [{spellexception}`Host file access through storage import, migration and backup (CVE-2026-153054)`](https://github.com/canonical/lxd/security/advisories/GHSA-wg3h-2cvm-6756)
- [{spellexception}`Authentication, certificates and authorization drivers (CVE-2026-153053)`](https://github.com/canonical/lxd/security/advisories/GHSA-wv58-grgp-4xjh)
- [{spellexception}`Restricted project users can read and write host devices through the file transfer API (CVE-2026-136978)`](https://github.com/canonical/lxd/security/advisories/GHSA-xhf6-9xgm-cjrc)
- [{spellexception}`Use an absolute path for filesystem custom volume devices in lxc`](https://github.com/canonical/lxd/commit/5919365b34dfad6e17b0a035bad4daa1a9953422)
- [{spellexception}`Extract certificate add token metadata from the remote member`](https://github.com/canonical/lxd/commit/6181815de291b707c31586fdd79b972d133254c0)
- [{spellexception}`Fix copying storage volumes between cluster nodes when target and project parameters are set`](https://github.com/canonical/lxd/commit/e61e56e030d55eaa39eca445723d6dc03cff0686)
- [{spellexception}`Parse DNS zone record TTLs as 32-bit unsigned integers`](https://github.com/canonical/lxd/commit/8f64de7b8a6df3e7e55a98910a04abef4a80c31b)
- [{spellexception}`Fix nil pointer dereference race when cancelling operations`](https://github.com/canonical/lxd/commit/0c399d95618daa93c224b01ebf20ec609c250858)
- [{spellexception}`Fix file descriptor double-close in the idmap shift helper`](https://github.com/canonical/lxd/commit/04bc1bce5b176c239a9605df97617bb460f2ac69)
- [{spellexception}`Fix TPM device name path traversal`](https://github.com/canonical/lxd/commit/5655e749b2b3441106b17e53414efbcd8aca9413)
- [{spellexception}`Remove stale TPM device files on stop`](https://github.com/canonical/lxd/commit/325ffb2a74e8e94d799371339fdf605713c0621f)
- [{spellexception}`Validate snapshot names received during custom volume migration`](https://github.com/canonical/lxd/commit/267fe9556e94d482c97e92994961f426ad3c7c84)
- [{spellexception}`Escape guest-controlled label values in metrics`](https://github.com/canonical/lxd/commit/1b2d96daf1db8974d1de0e02af3314a0136966bf)
- [{spellexception}`Drop interfaces with invalid UTF-8 names from network metrics`](https://github.com/canonical/lxd/commit/209f8f6526cfce6f4a60a30c0bde1d64a76553e3)
- [{spellexception}`Reject invalid UTF-8 names before JSON serialization in the agent`](https://github.com/canonical/lxd/commit/d160fe37e80c2d592c9e72cc3e12369df615fd40)
- [{spellexception}`Load the storage pool in disk device postStop when validation did not`](https://github.com/canonical/lxd/commit/b502453a7aa8af860bad85f260a9646a46d527f8)
- [{spellexception}`Check network management permission when creating, modifying or deleting networks`](https://github.com/canonical/lxd/commit/4d9ab3a8e3d0724da440e91591511ceca4af28fc)
- [{spellexception}`Hash forkproxy profile names for device names containing a slash`](https://github.com/canonical/lxd/commit/2732c1fed623d956d94d92bf10bee85f316d7e25)
- [{spellexception}`Hash forkproxy paths for device names containing a slash`](https://github.com/canonical/lxd/commit/eeee3cab758e409d987d0b9c52f9c90ee6f1ff7d)
- [{spellexception}`Perform a security scan on backup import`](https://github.com/canonical/lxd/commit/04fde09f18f1d9d64b1482b412bd7ba09345df80)
- [{spellexception}`Perform a security scan after archive unpack`](https://github.com/canonical/lxd/commit/9b61dae8cee1332a3f0a2cf6cf38e8c2399271db)
- [{spellexception}`Redact token operation secrets from API responses`](https://github.com/canonical/lxd/commit/e42d741e382c517e3fbe521b20d16e6ee4d42180)
- [{spellexception}`Skip files under /dev when unpacking SquashFS images`](https://github.com/canonical/lxd/commit/f1a1a2742768c0316f3d2e46e8bc31729b17c922)
- [{spellexception}`Render websocket operation secrets only in the operation create response`](https://github.com/canonical/lxd/commit/0f285346d7fd1ac9da3d5786a9b9f7a8d4a17bef)
- [{spellexception}`Set the new instance name in backup config when creating from backup`](https://github.com/canonical/lxd/commit/150f93f95eb34aa42467cbaf24790981ea2ec33e)
- [{spellexception}`Scan backups after ZFS optimized import`](https://github.com/canonical/lxd/commit/24004eb18b09ff8983e1c8da84e80a7a5d270cf9)
- [{spellexception}`Restrict arguments accepted in the compression command`](https://github.com/canonical/lxd/commit/91dfda62e0ff28636f2cc4bf5c541b06a7ebcc6e)
- [{spellexception}`Scan backups after btrfs optimized import`](https://github.com/canonical/lxd/commit/c09b2ea2cfb0385ce10739e32a101623c046a40f)
- [{spellexception}`Validate snapshot names when creating or renaming custom volume snapshots`](https://github.com/canonical/lxd/commit/23051278b6b31655d531d1169174e7c164b4d511)
- [{spellexception}`Pass QEMU migration NBD sockets as file descriptors`](https://github.com/canonical/lxd/commit/ef073758a47c84e4f736038b01b81227e9611be4)
- [{spellexception}`Only send trust tokens over HTTPS`](https://github.com/canonical/lxd/commit/1bfafbbef82f6cac95f8a8bec6acd9158349d260)
- [{spellexception}`Check trust token fingerprints when prompted or supplied as a password`](https://github.com/canonical/lxd/commit/5358f10bae33a35fa8c23c3539ba0cd8bc2645a6)
- [{spellexception}`Check trust token fingerprints on every connection`](https://github.com/canonical/lxd/commit/67bd9bbc9c7c91b06b8062018ac187850733af90)
- [{spellexception}`Remove the mknod capability from the archive AppArmor profile`](https://github.com/canonical/lxd/commit/25f11299c7312466045f5f8a105de3b9b58212f5)
- [{spellexception}`Enforce project restrictions on snapshots received during migration`](https://github.com/canonical/lxd/commit/cd968ac3c87d490c2d456c4c5245dfe9ee6f2619)
- [{spellexception}`Copy volume config, description and content type during migration`](https://github.com/canonical/lxd/commit/fb0817221f3c47c4c96da437b4c339ad81db1004)
- [{spellexception}`Redact token operation secrets from other cluster members`](https://github.com/canonical/lxd/commit/24b5df79797db30063830baa24ee4f79dd3758cb)
- [{spellexception}`Close exported image files before removing or renaming`](https://github.com/canonical/lxd/commit/3078dcb18b5eda5ebd9217306f4218f4adee8f80)
- [{spellexception}`Refresh VM filesystem volume on LVM thinpool refresh`](https://github.com/canonical/lxd/commit/d9d2dfa94feea9ae8db729a0ca5de8ef40b81b85)
- [{spellexception}`Copy source snapshot contents in generic VFS volume copies`](https://github.com/canonical/lxd/commit/eb313876750b8712efeccc66af23c3c8965bd91e)
- [{spellexception}`Roll back custom volume reference updates on failure`](https://github.com/canonical/lxd/commit/f3ea741e8af87e9cc3c133d70e8f2301ac9b803b)

(ref-release-notes-5.0.14-incompatible)=
## Backwards-incompatible changes

These changes are not compatible with older versions of LXD or its clients.

### Minimum system requirement changes

The minimum supported version of some components has changed:

- The minimum required version of Go to build LXD is now 1.27.5 (see [Updated minimum Go version](#ref-release-notes-5.0.14-go)).

### Stricter validation and permissions

Several inputs are now validated more strictly, and some permissions have been tightened as part of security hardening. Requests that previously succeeded with malformed or unexpected values may now be rejected:

- Custom volume snapshot names are validated when snapshots are created, renamed or received during migration.
- Disk, Unix, TPM and VM disk device paths reject parent-directory components, control characters, quotes and `/proc` process paths. Restricted projects also reject `raw.idmap` entries that map to container root.
- Configuration keys, devices and NIC address/route lists are subject to new limits; NIC host routing tables cannot be `0` or `255`.
- Compression commands accept only supported compression levels and options.
- Certificate management with `core.trust_ca_certificates` requires admin privileges, and expired or not-yet-valid certificate revocation lists cause all TLS-authenticated clients to be rejected until the list is replaced and the daemon is restarted.
- Moving a custom storage volume to another project is refused while it is still in use.
- Full MAC filtering support requires the `nftables` firewall driver, and IP filtering requires a native Linux bridge; the IPv4 wildcard proxy listen address `0.0.0.0` listens on IPv4 only.

(ref-release-notes-5.0.14-go)=
## Updated minimum Go version

If you are building LXD from source instead of using a package manager, the minimum version of Go required to build LXD is now 1.27.5 (previously 1.27.4).

(ref-release-notes-5.0.14-snap)=
## Snap packaging changes

- ZFS 2.2 bumped to 2.2.12.
- Added build dependencies for the `squashfs-tools-ng` part to build with extended attribute support.
- The daemon now uses a private `HOME` (`${SNAP_COMMON}/home`, mode `0700`) and disables the Python per-user site directory; `run-host` unsets `PYTHONHOME` and `PYTHONSTARTUP`.

(ref-release-notes-5.0.14-changelog)=
## Change log

View the [complete list of all changes in this release](https://github.com/canonical/lxd/compare/lxd-5.0.13...lxd-5.0.14).

(ref-release-notes-5.0.14-downloads)=
## Downloads

The source tarballs and binary clients can be found on our [download page](https://github.com/canonical/lxd/releases/tag/lxd-5.0.14).

Binary packages are also available for:

- **Linux:** `snap install lxd --channel=5.0/stable`
- **macOS client:** `brew install lxc`
- **Windows client:** `choco install lxc`
