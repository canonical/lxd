---
myst:
  html_meta:
    description: Release notes for LXD 5.21.12, including highlights about new features, bugfixes, and other updates from the LXD project.
---

(ref-release-notes-5.21.12)=
# LXD 5.21.12 release notes

This is a {ref}`LTS release <ref-releases-lts>` and is recommended for production use.

```{admonition} Release notes content
:class: note
These release notes cover updates in the [core LXD repository](https://github.com/canonical/lxd) and the [LXD snap package](https://snapcraft.io/lxd).
```

This is a maintenance release for the 5.21 LTS series. It includes security fixes backported from the main development branch, OIDC and OVN ACL improvements, updated Go requirements and dependencies, and bug fixes.

(ref-release-notes-5.21.12-highlights)=
## Highlights

This section highlights new and improved features in this release.

### Configurable OIDC email verification claim

Added the `oidc_email_verification_claim` API extension and the `oidc.email.verification_claim` server configuration option to control which claim LXD inspects to verify an authenticating user's email address during {ref}`OpenID Connect authentication <authentication-openid>`.

The option defaults to `email_verified`. On authentication, LXD verifies that the claim value is `true` or a case-insensitive string matching `true`, `yes`, `on`, or `1`. For identity providers that do not set an email verification claim, verification can be disabled by setting the key to `none`. Changing the value does not re-verify existing OIDC identities.

- Documentation: {ref}`authentication-openid`
- API extension: {ref}`extension-oidc-email-verification-claim`

### Improved OVN ACL egress enforcement

Added the `network_ovn_acl_egress_from_lport` API extension. OVN networks now apply the egress rules of network ACLs and the egress default rules of instance NICs as traffic leaves the instance NIC, rather than as it reaches its destination. In a cluster, upgraded members wait until all members are upgraded, since members running different versions would apply conflicting rules.

- Documentation: {ref}`network-acls`
- API extension: {ref}`extension-network-ovn-acl-egress-from-lport`

(ref-release-notes-5.21.12-bugfixes)=
## Bug fixes

The following bug fixes are included in this release.

- [{spellexception}`Push-mode storage-volume migration trusts the peer's snapshot names, letting a project-restricted user create a volume snapshot at an arbitrary filesystem path as root (the migration receive path is the one place snapshot names are never validated — an incomplete fix alongside the index.yaml and btrfs-metadata traversals) (CVE-2026-115843)`](https://github.com/canonical/lxd/security/advisories/GHSA-hfwr-h8hx-pw2g)
- [{spellexception}`VM backup config symlink makes the root daemon bind-mount host directories into the guest (CVE-2026-122225)`](https://github.com/canonical/lxd/security/advisories/GHSA-33c5-5rqh-hpmf)
- [{spellexception}`A restricted project user redirects LXD's root image extraction to an arbitrary host directory with a rootfs symlink in the image metadata tarball (CVE-2026-127154)`](https://github.com/canonical/lxd/security/advisories/GHSA-f5f6-6x9q-gh3f)
- [{spellexception}`Archive-supplied device node gives an unprivileged container raw access to host block devices (CVE-2026-127156)`](https://github.com/canonical/lxd/security/advisories/GHSA-f886-r3x9-fp2r)
- [{spellexception}`Token operations exposed through the event stream and cancellable by any client (CVE-2026-127157)`](https://github.com/canonical/lxd/security/advisories/GHSA-3vw7-m6cc-q5rj)
- [{spellexception}`Profile update propagation applies config to cross-project instances without restricted-project checks, enabling host root (CVE-2026-127164)`](https://github.com/canonical/lxd/security/advisories/GHSA-rc2q-6638-4368)
- [{spellexception}`Restricted projects can reach host files and host root through disk devices and virtual machine disks (CVE-2026-135373)`](https://github.com/canonical/lxd/security/advisories/GHSA-4q9m-c399-26hg)
- [{spellexception}`Instance-controlled files and container root can reach the host through the file API helper, syscall interception and hot-plugged disks (CVE-2026-135375)`](https://github.com/canonical/lxd/security/advisories/GHSA-7w4q-6726-h2w5)
- [{spellexception}`Restricted projects and instances can manipulate host interfaces, other projects' networks and DNS (CVE-2026-135378)`](https://github.com/canonical/lxd/security/advisories/GHSA-ch2g-rpx5-6fhp)
- [{spellexception}`Images and instance configuration can inject container runtime configuration and bypass project restrictions (CVE-2026-135379)`](https://github.com/canonical/lxd/security/advisories/GHSA-cqmv-vjc9-5h35)
- [{spellexception}`Host file read and write through backups, images, storage volumes and migration (CVE-2026-135382)`](https://github.com/canonical/lxd/security/advisories/GHSA-p9wc-rm6w-fg66)
- [{spellexception}`Restricted and revoked TLS clients can gain unrestricted access through certificate trust handling (CVE-2026-135383)`](https://github.com/canonical/lxd/security/advisories/GHSA-q3xj-r9qq-p638)
- [{spellexception}`Restricted project users can read and write host block devices through a device node in an image's templates directory (CVE-2026-136972)`](https://github.com/canonical/lxd/security/advisories/GHSA-8gf7-9vvc-x36m)
- [{spellexception}`Restricted project users can mount data over any host path through an optimized ZFS import (CVE-2026-136973)`](https://github.com/canonical/lxd/security/advisories/GHSA-8mqp-3g9q-46p2)
- [{spellexception}`Restricted project bypass: LXC config injection through environment.* key names leads to host root command execution (CVE-2026-136974)`](https://github.com/canonical/lxd/security/advisories/GHSA-h48h-p7xx-x84p)
- [{spellexception}`Restricted project users can read and write host devices through the file transfer API (CVE-2026-136978)`](https://github.com/canonical/lxd/security/advisories/GHSA-xhf6-9xgm-cjrc)
- [{spellexception}`Restricted project users can read or overwrite host files through special files, hard links or symlinks in backup or image metadata (CVE-2026-137114)`](https://github.com/canonical/lxd/security/advisories/GHSA-fvhv-5r5f-xx7c)
- [{spellexception}`Fine-grained project users on LXD 5.21 can create resources in the default project, bypassing project isolation (host root via raw.dnsmasq) (CVE-2026-140084)`](https://github.com/canonical/lxd/security/advisories/GHSA-5gr7-4h6h-98w4)
- [{spellexception}`Migration rsync receive passes --devices as root, letting a source peer plant a device node in the rootfs (CVE-2026-153033)`](https://github.com/canonical/lxd/security/advisories/GHSA-vgqq-8mqx-j7j3)
- [{spellexception}`Root RCE via unvalidated NIC host_name in xtables firewall-rule teardown (sh -c command injection) (CVE-2026-153034)`](https://github.com/canonical/lxd/security/advisories/GHSA-9423-rjr5-j2vw)
- [{spellexception}`OVN cross-project addresses, routes and peering (CVE-2026-153047)`](https://github.com/canonical/lxd/security/advisories/GHSA-5xhv-jp7g-fwpq)
- [{spellexception}`NIC devices and host networking (CVE-2026-153050)`](https://github.com/canonical/lxd/security/advisories/GHSA-pvgj-qmxc-244m)
- [{spellexception}`Host root or host files through disk devices, VM disks and ID maps (CVE-2026-153051)`](https://github.com/canonical/lxd/security/advisories/GHSA-cjjm-89w7-h7hc)
- [{spellexception}`Authentication, certificates and authorization drivers (CVE-2026-153053)`](https://github.com/canonical/lxd/security/advisories/GHSA-wv58-grgp-4xjh)
- [{spellexception}`Host file access through storage import, migration and backup (CVE-2026-153054)`](https://github.com/canonical/lxd/security/advisories/GHSA-wg3h-2cvm-6756)
- [{spellexception}`Project restriction bypass (CVE-2026-153056)`](https://github.com/canonical/lxd/security/advisories/GHSA-6vv6-2xcf-pj85)
- [{spellexception}`A restricted-project user deletes arbitrary host paths as root through an unencoded tpm device name (tpm.Remove() misses PathNameEncode) (CVE-2026-114454)`](https://github.com/canonical/lxd/security/advisories/GHSA-39g7-pjhx-p454)
- [{spellexception}`Local users can hijack VM NBD migration and disk-export sockets (CVE-2026-127151)`](https://github.com/canonical/lxd/security/advisories/GHSA-9q32-28xc-rj2v)
- [{spellexception}`Path traversal in proxy and GPU device names leads to arbitrary file write, deletion and process termination on the host (CVE-2026-127153)`](https://github.com/canonical/lxd/security/advisories/GHSA-9p5f-cj8j-2gvw)
- [{spellexception}`LXD exposes migration websocket secrets to project event listeners, allowing migration hijack (CVE-2026-127158)`](https://github.com/canonical/lxd/security/advisories/GHSA-w75w-3wf7-g5pg)
- [{spellexception}`Restricted projects can inject QEMU configuration through a virtual machine disk device path (CVE-2026-127160)`](https://github.com/canonical/lxd/security/advisories/GHSA-4qmm-cj9m-mmwr)
- [{spellexception}`Live migration state secret exposed to event and operation viewers (incomplete fix of GHSA-h2j8-4crh-vhfc) (CVE-2026-127161)`](https://github.com/canonical/lxd/security/advisories/GHSA-3p86-jgmm-hp96)
- [{spellexception}`VM guest root can inject arbitrary labels into the host /1.0/metrics output and break the whole Prometheus scrape (label values are never escaped when rendering the OpenMetrics text format) (CVE-2026-127162)`](https://github.com/canonical/lxd/security/advisories/GHSA-25w7-6vhq-9xqg)
- [{spellexception}`Argument injection in LXD backup compression via unvalidated fields[1:] in IsCompressionAlgorithm (CVE-2026-127165)`](https://github.com/canonical/lxd/security/advisories/GHSA-r2g4-9gv4-w6cx)
- [{spellexception}`LXC Fish completion command injection via remote image aliases (CVE-2026-135362)`](https://github.com/canonical/lxd/security/advisories/GHSA-g3v3-3jg9-gxh7)
- [{spellexception}`CA-valid fingerprint mismatch bypass in lxc remote add (CVE-2026-135364)`](https://github.com/canonical/lxd/security/advisories/GHSA-9gmg-gmgj-437v)
- [{spellexception}`LXC PowerShell completion command injection via remote image aliases (CVE-2026-135366)`](https://github.com/canonical/lxd/security/advisories/GHSA-294g-rpgw-rff8)
- [{spellexception}`VM backup import follows attacker-supplied root.img symlink outside the storage volume (CVE-2026-135367)`](https://github.com/canonical/lxd/security/advisories/GHSA-h67g-8rmw-h3j4)
- [{spellexception}`LXD CLI image export can overwrite .bashrc through a filename collision (CVE-2026-135368)`](https://github.com/canonical/lxd/security/advisories/GHSA-64p3-3x96-r32r)
- [{spellexception}`lxd-convert sends a certificate trust token after server certificate rotation (CVE-2026-135371)`](https://github.com/canonical/lxd/security/advisories/GHSA-56hv-f7cx-cvpm)
- [{spellexception}`Project and per-object authorization bypasses on storage volumes, backups and buckets (CVE-2026-135372)`](https://github.com/canonical/lxd/security/advisories/GHSA-2x8c-5pfm-m9pg)
- [{spellexception}`Restricted clients can read, replace and destroy other projects' images (CVE-2026-135374)`](https://github.com/canonical/lxd/security/advisories/GHSA-7rmq-8p53-99m4)
- [{spellexception}`Restricted projects can bypass their restrictions through instance moves, imports, received snapshots and volatile keys (CVE-2026-135376)`](https://github.com/canonical/lxd/security/advisories/GHSA-897f-jx8m-f3mh)
- [{spellexception}`Credentials and other projects' details disclosed to lower-privileged clients (CVE-2026-135377)`](https://github.com/canonical/lxd/security/advisories/GHSA-9ggh-g7fm-7fjj)
- [{spellexception}`Project and per-object authorization bypasses on instances, snapshots and images (CVE-2026-135380)`](https://github.com/canonical/lxd/security/advisories/GHSA-cwhg-p49m-r95r)
- [{spellexception}`Local users can gain root on the host through transfer sockets, instance directories and disk staging mounts (CVE-2026-135381)`](https://github.com/canonical/lxd/security/advisories/GHSA-fxg7-8r76-78r5)
- [{spellexception}`OIDC tokens are not bound to the LXD client or to a verified user (CVE-2026-135384)`](https://github.com/canonical/lxd/security/advisories/GHSA-v3m9-p36m-qjqc)
- [{spellexception}`Instances can intercept and deny a neighbour's traffic despite security.mac_filtering (CVE-2026-136975)`](https://github.com/canonical/lxd/security/advisories/GHSA-f969-h6pc-hjv9)
- [{spellexception}`Parent-entry traversal in recursive lxc file pull (CVE-2026-136976)`](https://github.com/canonical/lxd/security/advisories/GHSA-2gw2-jfr3-p874)
- [{spellexception}`Guest API answers a connection as another instance after a pid is reused (CVE-2026-136977)`](https://github.com/canonical/lxd/security/advisories/GHSA-jqcw-fqh2-qjpm)
- [{spellexception}`snap: HOME=/tmp/ is inherited by host commands run via run-host; root pro (Python) uses a per-user site directory under world-writable /tmp (CVE-2026-140085)`](https://github.com/canonical/lxd/security/advisories/GHSA-mm7v-2mcg-5fjg)
- [{spellexception}`lxc image export short-fingerprint symlink traversal (CVE-2026-140086)`](https://github.com/canonical/lxd/security/advisories/GHSA-5jh2-v77p-jr6q)
- [{spellexception}`Container TPM resource manager node can refer to another TPM (CVE-2026-141355)`](https://github.com/canonical/lxd/security/advisories/GHSA-jgqp-w77q-4m87)
- [{spellexception}`Expired CRLs leave revoked LXD client certificates trusted (CVE-2026-153038)`](https://github.com/canonical/lxd/security/advisories/GHSA-cwgv-qhvr-87w4)
- [{spellexception}`Instances can still intercept a neighbor's traffic despite security.mac_filtering, using link-local frames (CVE-2026-153039)`](https://github.com/canonical/lxd/security/advisories/GHSA-gwfc-v34g-cgvr)
- [{spellexception}`Cross-site request forgery through a browser's client certificate (CVE-2026-153040)`](https://github.com/canonical/lxd/security/advisories/GHSA-6mv9-287p-w8fc)
- [{spellexception}`Privileged helpers, syscall interception and local users (CVE-2026-153048)`](https://github.com/canonical/lxd/security/advisories/GHSA-5h9g-7j79-82q4)
- [{spellexception}`Project limits bypass (CVE-2026-153049)`](https://github.com/canonical/lxd/security/advisories/GHSA-3c2x-m6h4-vw6w)
- [{spellexception}`Unauthenticated denial of service (CVE-2026-153052)`](https://github.com/canonical/lxd/security/advisories/GHSA-vqjf-3g4w-qff3)
- [{spellexception}`Daemon crash by restricted clients (CVE-2026-153055)`](https://github.com/canonical/lxd/security/advisories/GHSA-pv89-jf8c-f8gw)
- [{spellexception}`Resource exhaustion and cross-project denial of service (CVE-2026-153057)`](https://github.com/canonical/lxd/security/advisories/GHSA-ffpr-72fp-7qmj)
- [{spellexception}`Arbitrary file write during recursive file pull on case-insensitive file systems (GHSA-j7j6-8prc-c4g6)`](https://github.com/canonical/lxd/security/advisories/GHSA-j7j6-8prc-c4g6)
- [{spellexception}`Push-mode instance migration lets a user restricted to a project with restricted.snapshots=block create snapshots in that project (the limits.AllowSnapshotCreation check is missing on the migration receive path — an incomplete fix for the cross-project restriction bypass) (CVE-2026-115842)`](https://github.com/canonical/lxd/security/advisories/GHSA-m976-4gjw-7vhp)
- [{spellexception}`Migration peers can force unbounded memory allocation on the receiving daemon (CVE-2026-127159)`](https://github.com/canonical/lxd/security/advisories/GHSA-27jm-9qw5-jr8w)
- [{spellexception}`Malicious simplestreams fingerprint writes and deletes files outside the lxc image export target directory (CVE-2026-135369)`](https://github.com/canonical/lxd/security/advisories/GHSA-c2m3-wjwj-x2jm)
- [{spellexception}`Memory leak in container starting on a new rootfs or restoring from one (CVE-2026-153035)`](https://github.com/canonical/lxd/security/advisories/GHSA-3256-5vrr-c829)
- [{spellexception}`OVN ACL enforcement gaps (CVE-2026-153041)`](https://github.com/canonical/lxd/security/advisories/GHSA-6p7x-8hf4-q9c9)
- [{spellexception}`Fix nil pointer dereference race when cancelling operations`](https://github.com/canonical/lxd/commit/e5330259b272e14738cfdafa0336588b432f0594)
- [{spellexception}`Allow whiteout devices when extracting images`](https://github.com/canonical/lxd/commit/edc5df3776d900d9b3a7936b402cedb74d2ab1ab)

(ref-release-notes-5.21.12-incompatible)=
## Backwards-incompatible changes

These changes are not compatible with older versions of LXD or its clients.

### OIDC authentication restrictions

- LXD now checks the email verification claim configured by `oidc.email.verification_claim` (`email_verified` by default) during OIDC authentication. If your identity provider does not include this claim or sets it to `false`, logins are rejected until you configure an appropriate claim or set `oidc.email.verification_claim` to `none`.
- {config:option}`server-oidc:oidc.issuer` can no longer be changed while OIDC identities exist.
- Changing the subject of an existing OIDC identity is rejected.

### Certificate revocation list validity

When `ca.crl` is present, LXD relies on it only during its validity period. If the list has expired or is not valid yet, LXD rejects all clients that authenticate with a TLS certificate, including already trusted clients, metrics clients, and attempts to add new client certificates, until the list is replaced and the daemon is restarted.

The local Unix socket, OIDC authentication, and communication between cluster members are not affected.

### Stricter restricted-project and storage behavior

- In a restricted project, stopping a container with `--stateful`, taking a snapshot with `--stateful`, and live migration of containers are blocked unless {config:option}`project-restricted:restricted.containers.lowlevel` is set to `allow`. Virtual machines are not affected.
- A custom storage volume must be detached from all instances and profiles before it can be moved to another project.
- On OVN networks, NIC-level default ACL actions cannot differ from those of a network that has ACLs of its own.

(ref-release-notes-5.21.12-go)=
## Updated minimum Go version

If you are building LXD from source instead of using a package manager, the minimum version of Go required to build LXD is now 1.27.5 (previously 1.27.4).

(ref-release-notes-5.21.12-snap)=
## Snap packaging changes

- The snap is now built with Go 1.27.5.
- Bundled ZFS versions were updated to `2.2.12` and `2.4.5`.
- Go module dependencies were updated, including `github.com/openfga/openfga` to `v1.23.0`, `github.com/zitadel/oidc/v3` to `v3.53.2`, `github.com/pkg/sftp` to `v1.13.13`, `github.com/miekg/dns` to `v1.1.74`, `golang.org/x/crypto` to `v0.60.0`, and `golang.org/x/sys` to `v0.51.0`.
- The snap daemon now uses a root-only `HOME` directory under `$SNAP_COMMON/home` with mode `0700`, and strips inherited Python environment variables and disables user-site Python packages for host tools.

(ref-release-notes-5.21.12-changelog)=
## Change log

View the [complete list of all changes in this release](https://github.com/canonical/lxd/compare/lxd-5.21.11...lxd-5.21.12).

(ref-release-notes-5.21.12-downloads)=
## Downloads

The source tarballs and binary clients can be found on our [download page](https://github.com/canonical/lxd/releases/tag/lxd-5.21.12).

Binary packages are also available for:

- **Linux:** `snap install lxd --channel=5.21/stable`
- **macOS client:** `brew install lxc`
- **Windows client:** `choco install lxc`
