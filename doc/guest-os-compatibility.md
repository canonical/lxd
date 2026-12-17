---
myst:
  html_meta:
    description: Compatibility matrix for guest operating systems in LXD virtual machines and containers.
---

(guest-os-compatibility)=
# Guest OS compatibility

## Virtual machines

The following operating systems (OS) were tested as virtual machine guest running on top of on LXD `5.21/stable`. Each OS was tested by doing a manual installation using the official ISO as provided by the vendor.

OS vendor | OS version         | OS support | [LXD agent](#lxd-agent) | VirtIO-SCSI | VirtIO-BLK | NVMe    | CSM (BIOS) | UEFI | Secure Boot
:---      | :---               | :---       | :---                    | :---        | :---       | :---    | :---       | :--- | :---
CentOS    | CentOS 6.10 [^1]   | EOL        | ❌ [^2]                 | ✅          | ❌ [^6]    | 🟢      | ✅         | ❌   | ❌
CentOS    | CentOS 7.9         | EOL        | ❌ [^2]                 | ✅          | 🟢         | 🟢      | 🟢         | ✅   | ✅
CentOS    | CentOS 8.5         | EOL        | ✅                      | ✅          | 🟢         | 🟢      | 🟢         | ✅   | ✅
CentOS    | CentOS 8-Stream    | EOL        | ✅                      | ✅          | 🟢         | 🟢      | 🟢         | ✅   | ✅
CentOS    | CentOS 9-Stream    | Supported  | ✅                      | ✅          | 🟢         | 🟢      | 🟢         | ✅   | ✅
Red Hat   | RHEL 7.9           | EOL        | ❌ [^2]                 | ✅          | 🟢         | 🟢      | 🟢         | ✅   | ✅
Red Hat   | RHEL 8.10          | Supported  | ✅                      | ✅          | 🟢         | 🟢      | 🟢         | ✅   | ✅
Red Hat   | RHEL 9.4           | Supported  | ✅                      | ✅          | 🟢         | 🟢      | 🟢         | ✅   | ✅
SUSE      | SLES 12 SP5        | Supported  | ✅                      | ✅          | 🟢         | 🟢      | 🟢         | ✅   | ✅
SUSE      | SLES 15 SP6        | Supported  | ✅                      | ✅          | 🟢         | 🟢      | 🟢         | ✅   | ✅
Ubuntu    | 14.04.6 LTS        | EOL        | ❌ [^7]                 | ✅          | 🟢         | 🟢      | 🟢         | ✅   | ✅
Ubuntu    | 16.04.7 LTS        | ESM        | ✅ [^8][^9]             | ✅          | 🟢         | 🟢      | 🟢         | ✅   | ✅
Ubuntu    | 18.04.6 LTS        | ESM        | ✅ [^9]                 | ✅          | 🟢         | 🟢      | 🟢         | ✅   | ✅
Ubuntu    | 20.04.6 LTS        | Supported  | ✅                      | ✅          | 🟢         | 🟢      | 🟢         | ✅   | ✅
Ubuntu    | 22.04.4 LTS        | Supported  | ✅                      | ✅          | 🟢         | 🟢      | 🟢         | ✅   | ✅
Ubuntu    | 24.04.1 LTS        | Supported  | ✅                      | ✅          | 🟢         | 🟢      | 🟢         | ✅   | ✅
Windows   | Server 2012        | Supported  | ➖                      | ✅          | 🟢         | ❌      | 🟢         | ✅   | ✅
Windows   | Server 2016        | Supported  | ➖                      | ✅          | 🟢         | 🟢 [^3] | ❌ [^5]    | ✅   | ✅
Windows   | Server 2019        | Supported  | ➖                      | ✅          | 🟢         | 🟢      | ❌ [^5]    | ✅   | ✅
Windows   | Server 2022        | Supported  | ➖                      | ✅          | 🟢         | 🟢      | ❌ [^5]    | ✅   | ✅
Windows   | 10 22H2            | Supported  | ➖                      | ✅          | 🟢         | 🟢      | ❌ [^5]    | ✅   | ✅
Windows   | 11 23H2 [^4]       | Supported  | ➖                      | ✅          | 🟢         | 🟢      | ❌         | ✅   | ✅

[^1]: No network support despite having VirtIO-NET module.
[^2]: Support for 9P or `virtiofs` not available. Note: CentOS 7 has a `kernel-plus` kernel with 9P support allowing LXD agent to work (with `selinux=0`).
[^3]: NVMe disks are visible but the installer lists all 255 namespaces slowing down the initialization.
[^4]: A virtual TPM is required.
[^5]: The OS installer stalls when booting in CSM/BIOS mode.
[^6]: The OS installer stalls when booting with VirtIO-BLK despite having VirtIO-BLK supported by the kernel.
[^7]: This Linux version does not use `systemd` which the LXD agent requires.
[^8]: Requires the HWE kernel (`4.15`) for proper `vsock` support which is required by the LXD agent.
[^9]: The `lxd-agent-installer` package is not available so `lxd-agent` has to be manually setup (see {ref}`lxd-agent-manual-install`) or through `cloud-init` (see {ref}`vm-cloud-init-config`).

Legend         | Icon
:---           | :---
recommended    | ✅
supported      | 🟢
not applicable | ➖
not supported  | ❌

## Notes

### LXD agent

The LXD agent provides the ability to execute commands inside of the virtual machine guest without relying on traditional access solution like secure shell (SSH) or Remote Desktop Protocol (RDP). This agent is only supported on Linux guests using `systemd`.
For how to manually setup the agent, see {ref}`lxd-agent-manual-install`.

### BIOS boot

```bash
lxc config set v1 boot.mode=bios
```

### Virtual TPM

```bash
lxc config device add v1 vtpm tpm path=/dev/tpm0
```

### VirtIO-BLK or NVMe

```bash
lxc config device override v1 root io.bus=virtio-blk
# or
lxc config device override v1 root io.bus=nvme
```

### Disconnect the ISO

```bash
lxc config device remove v1 iso
```

## Containers

System containers share the host kernel. Their init system and any software that manages resource limits must work with the host's cgroup hierarchy.

The table shows **cgroup compatibility** for this version of LXD on the Ubuntu 24.04 LTS minimum host and the Ubuntu 26.04 LTS compatibility baseline for LXD 6.10 LTS (see {ref}`ref-releases-lts-kernel-support`).
Both hosts use unified cgroup v2 by default. A compatible entry means the guest can use that hierarchy. Individual applications and custom images can have additional requirements.

Host OS (GA kernel)    | Ubuntu 16.04 LTS | Ubuntu 18.04 LTS | Ubuntu 20.04 LTS | Ubuntu 22.04 LTS | Ubuntu 24.04 LTS | Ubuntu 24.10 | Ubuntu 26.04 LTS
:---                   | :---             | :---             | :---             | :---             | :---             | :---         | :---
Ubuntu 24.04 LTS (6.8) | Requires v1      | Compatible       | Compatible       | Compatible       | Compatible       | Compatible   | Compatible
Ubuntu 26.04 LTS (7.0) | Requires v1      | Compatible       | Compatible       | Compatible       | Compatible       | Compatible   | Compatible

### Upgrading a host that uses cgroup v1

On a default Ubuntu 24.04 host (kernel 6.8, systemd 255.4), containers that already work with cgroup v2 can continue to use it.
Earlier LXD versions could also run Ubuntu 16.04 and CentOS 7 system containers on that host if the administrator booted it with `systemd.unified_cgroup_hierarchy=0`.
LXD now requires unified cgroup v2 at daemon startup. On a host configured for v1 or hybrid mode, move workloads that need v1 to a VM or update their userspace before switching the host to v2 and upgrading LXD.
For an image marked `requirements.cgroup=v1`, LXD rejects the container at startup. An unmarked legacy image can appear to be running even though PID 1 has frozen while mounting `/sys/fs/cgroup/systemd`.
Also check applications that read or write v1 controller files even when the container's init system can boot on v2.
Profiles using v1-specific `raw.lxc` resource limits also need v2 equivalents. The legacy `limits.memory.swap.priority` setting is accepted but has no effect on v2.
A VM boots its own kernel and can use v1 internally.

Ubuntu switched to unified v2 by default in 21.10. Ubuntu 24.10's systemd 256 first required an explicit override to boot in legacy or hybrid mode.
Upstream systemd 258 removed both modes. Ubuntu 26.04, which ships systemd 259, therefore already requires v2.
See the [Ubuntu 21.10 release notes](https://documentation.ubuntu.com/release-notes/21.10/#base-system), the [Ubuntu 24.10 release notes](https://documentation.ubuntu.com/release-notes/24.10/#systemd-v256-5), and the [Ubuntu 26.04 removal notice](https://documentation.ubuntu.com/release-notes/26.04/changes-since-previous-interim/#cgroup-v1-support-has-been-removed).

### LXD 5.21 LTS

The following table records the earlier container compatibility results for `5.21/stable`, including hosts that use the v1 fallback.

Host OS   /  Guest OS             | Ubuntu 16.04 LTS | Ubuntu 18.04 LTS | Ubuntu 20.04 LTS | Ubuntu 22.04 LTS | Ubuntu 24.04 LTS | Ubuntu 24.10
:---                              | :---             | :---             | :---             | :---             | :---             | :---
Ubuntu 20.04 LTS 5.4.0      [^10] |  🟢              | 🟢               | 🟢               | 🟢               | 🟢               | ❌ [^11]
Ubuntu 20.04 LTS 5.15.0 (HWE)     |  ✅              | ✅               | ✅               | ✅               | ✅               | 🟢 [^12]
Ubuntu 22.04 LTS 5.15.0           |  🟢 [^13]        | ✅               | ✅               | ✅               | ✅               | ✅
Ubuntu 22.04 LTS 6.8.0 (HWE)      |  🟢 [^13]        | ✅               | ✅               | ✅               | ✅               | ✅
Ubuntu 24.04 LTS 6.8.0            |  🟢 [^13]        | ✅               | ✅               | ✅               | ✅               | ✅

[^10]: The 5.4.0 kernel is below the minimum supported by LXD 5.21.
[^11]: The Ubuntu 24.10 guest requires cgroup v2. On a 20.04 host, use the HWE kernel with v2 enabled.
[^12]: Requires enabling `cgroupv2` support by booting with `systemd.unified_cgroup_hierarchy=1`
[^13]: Requires enabling `cgroupv1` support by booting with `systemd.unified_cgroup_hierarchy=0`

Legend         | Icon
:---           | :---
recommended    | ✅
supported      | 🟢
not applicable | ➖
not supported  | ❌
