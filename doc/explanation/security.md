---
relatedlinks: "[Linux&#32;containers&#32;security](https://linuxcontainers.org/lxc/security/)"
myst:
  html_meta:
    description: Explanation of LXD security, including daemon access, container and network security, audit logging, cryptography, and vulnerability reporting.
---

(exp-security)=
(security)=
# Security

```{youtube} https://www.youtube.com/watch?v=cOOzKdYHkus
:title: LXD security
```

Security considerations are critical when you install and deploy LXD.
This page provides a high-level overview of information and concepts related to LXD security.
To further increase your security posture, see {ref}`howto-security-harden`.

## Reporting vulnerabilities

LXD adheres to the [Ubuntu disclosure policy](https://ubuntu.com/security/disclosure-policy).
If you discover a security issue, see the [LXD security policy](https://github.com/canonical/lxd/blob/main/SECURITY.md) for information about how to report the issue.

[LXD security advisories](https://github.com/canonical/lxd/security/advisories) are published on GitHub.
For additional information about LXD releases and development, refer to our {ref}`ref-release-notes` and [LXD news on Discourse](https://discourse.ubuntu.com/c/project/lxd/news/143).

## Supported versions

Never use unsupported LXD versions in a production environment.

% Include content from [../../SECURITY.md](../../SECURITY.md)
```{include} ../../SECURITY.md
    :start-after: <!-- Include start supported versions -->
    :end-before: <!-- Include end supported versions -->
```

See {ref}`ref-releases-snap` for the currently supported releases as well as information about updates and upgrades to the LXD snap.

(security-daemon-access)=
## Access to the LXD daemon

````{important}
% Include content from [../../README.md](../../README.md)
```{include} ../../README.md
    :start-after: <!-- Include start security note -->
    :end-before: <!-- Include end security note -->
```
````

LXD is a daemon that can be accessed locally over a Unix socket or, if configured, remotely over a {abbr}`TLS (Transport Layer Security)` socket.
The DevLXD API also allows limited interaction between guest instances and the host.

The {ref}`access-lxd-diagram` diagram illustrates access to the LXD API and DevLXD API, as well as log aggregation by Loki.
For details about communication between LXD and remote image sources, see {ref}`about-images`.

(access-lxd-diagram)=
```{figure} /images/security/access-lxd.svg
:width: 100%
:alt: Illustration of access to the LXD daemon from the host user space, over the network, and from within workloads.

Access to LXD
```

(security-local-access)=
### Local access to the LXD daemon

The LXD daemon runs as root and provides a Unix socket for local communication.
Access control for LXD is based on group membership.
The root user and all members of the `lxd` group can interact with the local daemon.
If you install LXD as a snap, you can also set the `daemon.user.group` configuration option to {ref}`confine members of a user group to a project via the Unix socket <projects-confine-users>`.

(security_remote_access)=
### Access to the remote API

By default, access to the daemon is only possible locally, but you can also {ref}`expose LXD to the network <server-expose>` on a {abbr}`TLS` (Transport Layer Security) socket. 
Remote clients can then connect to LXD and access any image that is marked for public use.

There are several ways to authenticate remote clients as trusted clients to allow them to access the API.
See {ref}`authentication` for details.
To increase your security posture in a production setup, you can also {ref}`harden remote API access <howto-security-harden-remote>` and {ref}`configure your firewall <network-bridge-firewall>`.

(security-devlxd-access)=
### Access to the DevLXD API

The DevLXD API is available inside each LXD guest as a Unix socket for communication with the host.
Queries on the socket only return information related to the requesting instance.
For details about the DevLXD implementation and authentication, see {ref}`dev-lxd`.

(container-security)=
## Container security

LXD containers can use a wide range of features for security.
For details on how to harden container security, see {ref}`howto-security-harden-instance`.

Also see the [LXC security page](https://linuxcontainers.org/lxc/security/) on `linuxcontainers.org` for details on LXC container security and the applied kernel features.

### Unprivileged containers

By default, containers are *unprivileged*, meaning that they operate inside a user namespace, restricting the abilities of users in the container to that of regular users on the host with limited privileges on the devices that the container owns.

Unprivileged containers are safe by design: The container UID 0 is mapped to an unprivileged user outside of the container.
It has extra rights only on resources that it owns itself.

This mechanism ensures that most security issues (for example, container escape or resource abuse) that might occur in a container apply just as well to a random unprivileged user, which means they are a generic kernel security bug rather than a LXD issue.

Unprivileged containers can also be configured to use unique UID/GID maps, as detailed in {ref}`howto-security-harden-isolate`.

### Privileged containers

LXD can also run *privileged* containers.
In privileged containers, the container UID 0 is mapped to the host's UID 0.

Such privileged containers are not root-safe, and a user with root access in such a container will be able to DoS the host as well as find ways to escape confinement.

LXC applies some protection measures to privileged containers to prevent accidental damage of the host (where damage is defined as things like reconfiguring host hardware, reconfiguring the host kernel, or accessing the host file system).
This protection of the host and prevention of escape is achieved through mandatory access control (`apparmor`, `selinux`), Seccomp filters, dropping of capabilities, and namespaces.
These measures are valuable when running trusted workloads, but they do not make privileged containers root-safe.

Therefore, you should not use privileged containers unless required.
If you use them, make sure to put appropriate security measures in place.

For details about how to restrict the use of privileged containers, see {ref}`howto-security-harden-unprivileged`.

## Network security

Make sure to configure your network interfaces to be secure.
Which aspects you should consider depends on the networking mode you decide to use.

(exp-security-bridged)=
### Bridged NIC security

The default networking mode in LXD is to provide a "managed" private network bridge that each instance connects to.
In this mode, there is an interface on the host called `lxdbr0` that acts as the bridge for the instances.

The host runs an instance of `dnsmasq` for each managed bridge, which is responsible for allocating IP addresses and providing both authoritative and recursive DNS services.

Instances using DHCPv4 will be allocated an IPv4 address, and a DNS record will be created for their instance name.
This prevents instances from being able to spoof DNS records by providing false host name information in the DHCP request.

The `dnsmasq` service also provides IPv6 router advertisement capabilities.
This means that instances will auto-configure their own IPv6 address using SLAAC, so no allocation is made by `dnsmasq`.
However, instances that are also using DHCPv4 will also get an AAAA DNS record created for the equivalent SLAAC IPv6 address.
This assumes that the instances are not using any IPv6 privacy extensions when generating IPv6 addresses.

In this default configuration, whilst DNS names cannot not be spoofed, the instance is connected to an Ethernet bridge and can transmit any layer 2 traffic that it wishes, which means an instance that is not trusted can effectively do MAC or IP spoofing on the bridge.

In the default configuration, it is also possible for instances connected to the bridge to modify the LXD host's IPv6 routing table by sending (potentially malicious) IPv6 router advertisements to the bridge.
This is because the `lxdbr0` interface is created with `/proc/sys/net/ipv6/conf/lxdbr0/accept_ra` set to `2`, meaning that the LXD host will accept router advertisements even though `forwarding` is enabled (see [`/proc/sys/net/ipv4/*` Variables](https://www.kernel.org/doc/Documentation/networking/ip-sysctl.txt) for more information).

However, LXD offers several bridged {abbr}`NIC (Network interface controller)` security features that can be used to control the type of traffic that an instance is allowed to send onto the network.
These NIC settings should be added to the profile that the instance is using, or they can be added to individual instances, as shown below.

The following security features are available for bridged NICs:

Key                      | Type      | Default           | Required  | Description
:--                      | :--       | :--               | :--       | :--
`security.mac_filtering` | bool      | `false`           | no        | Prevent the instance from spoofing another instance's MAC address
`security.ipv4_filtering`| bool      | `false`           | no        | Prevent the instance from spoofing another instance's IPv4 address (enables `mac_filtering`)
`security.ipv6_filtering`| bool      | `false`           | no        | Prevent the instance from spoofing another instance's IPv6 address (enables `mac_filtering`)

One can override the default bridged NIC settings from the profile on a per-instance basis using:

```
lxc config device override <instance> <NIC> security.mac_filtering=true
```

Used together, these features can prevent an instance connected to a bridge from spoofing MAC and IP addresses.
These options are implemented using either `xtables` (`iptables`, `ip6tables` and `ebtables`) or `nftables`, depending on what is available on the host.
Full support for MAC filtering, including when it is enabled by `security.ipv4_filtering` or `security.ipv6_filtering`, requires the `nftables` firewall driver.
IP filtering requires a native Linux bridge, and a NIC using it cannot be started on an Open vSwitch bridge.
On an Open vSwitch bridge, MAC filtering only enforces the source MAC address and requires the `nftables` firewall driver.

It's worth noting that those options effectively prevent nested containers from using the parent network with a different MAC address (i.e using bridged or `macvlan` NICs).

The IP filtering features block ARP and NDP advertisements that contain a spoofed IP, as well as blocking any packets that contain a spoofed source address.

If `security.ipv4_filtering` or `security.ipv6_filtering` is enabled and the instance cannot be allocated an IP address (because `ipvX.address=none` or there is no DHCP service enabled on the bridge), then all IP traffic for that protocol is blocked from the instance.

When `security.ipv6_filtering` is enabled, IPv6 router advertisements are blocked from the instance.

When `security.ipv4_filtering` or `security.ipv6_filtering` is enabled, any Ethernet frames that are not ARP, IPv4 or IPv6 are dropped.
This prevents stacked VLAN Q-in-Q (802.1ad) frames from bypassing the IP filtering.

### Routed NIC security

An alternative networking mode is available called "routed".
It provides a virtual Ethernet device pair between container and host.
In this networking mode, the LXD host functions as a router, and static routes are added to the host directing traffic for the container's IPs towards the container's `veth` interface.

By default, the `veth` interface created on the host has its `accept_ra` setting disabled to prevent router advertisements from the container modifying the IPv6 routing table on the LXD host.
In addition to that, the `rp_filter` on the host is set to `1` to prevent source address spoofing for IPs that the host does not know the container has.

(security-audit-events)=
## Security events and audit logging

LXD emits {ref}`security events <events-security>` that track important security-related actions in your system. These events provide a comprehensive audit trail of authentication attempts, authorization decisions, and administrative changes. This is essential for compliance, intrusion detection, and security incident investigation.

Security events include:

- **Authentication events**: Track login attempts, token lifecycle changes, and certificate modifications
- **Authorization events**: Track permission denials and any changes to identities, groups, and their privileges.
- **Daemon lifecycle events**: Track daemon startup/shutdown and changes to monitoring configuration
- **User lifecycle events**: Track identity creation, modification, and deletion

In a production environment, you can {ref}`monitor security events with Loki <howto-security-events-loki>` or another centralized logging system to maintain a persistent audit trail. To access security events with the CLI or REST API, consult {ref}`howto-security-events`.

For additional logging methods, consult the {ref}`Logging <howto-security-harden-logging>` section in {ref}`howto-security-harden`. For details on metrics, including how to gather metrics with Prometheus, consult {ref}`metrics`. You can also {ref}`set up Grafana <grafana>` to visualize metrics and logging data.

(security-cryptography)=
## Cryptography

LXD uses cryptographic technologies to authenticate, encrypt, and decrypt communication between servers, and to verify images copied from remote servers. For details, see {ref}`authentication` and {ref}`about-images`, as well as the guides to common operations related to {ref}`lxd-server` and {ref}`images`.

The remote API, cluster connections, and VM agent use TLS 1.3 and inherit the Go toolchain's default key exchange groups.
These defaults enable hybrid post-quantum key exchange with compatible peers, including `X25519` with `ML-KEM-768` (`X25519MLKEM768`) and `P-384` with `ML-KEM-1024` (`SecP384r1MLKEM1024`).
Classical peers can still negotiate a classical group. The negotiated group and the certificate signature algorithm are independent.
To verify which group a connection negotiated, check the handshake details reported by the TLS client.

TLS 1.3 peers can also authenticate with `ML-DSA` certificates, such as `ML-DSA-65` and `ML-DSA-87`.
Go currently advertises `ML-DSA` in `signature_algorithms` (for handshake signatures) while omitting it from `signature_algorithms_cert` (for certificate issuer signatures) for network compatibility.
Go clients such as `lxc` can present `ML-DSA` client certificates signed by an `ML-DSA` CA, whereas TLS clients that enforce `signature_algorithms_cert` (such as OpenSSL) require the client certificate to be signed by a classical CA, such as ECDSA.

Operations carried over an existing API connection inherit its transport security, while components that open separate connections negotiate their own.
For outbound HTTPS requests to storage appliances, drivers such as PowerFlex and PowerStore construct their own TLS client configurations and inherit the Go toolchain's default minimum TLS version and key exchange groups.
OVN database connections use the external OVN client's TLS stack.
Instance file transfers over `/1.0/instances/{name}/sftp` upgrade an existing HTTPS or Unix socket API connection, while the local SSH SFTP listener started by `lxc file mount` negotiates SSH key exchange independently.

## Related topics

How-to guides:

- {ref}`howto-security-harden`
- {ref}`server-expose`
- {ref}`howto-security-events`

Explanation:

- {ref}`authentication`
- {ref}`about-images`
