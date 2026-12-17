---
myst:
  html_meta:
    description: Explanation of how LXD uses local and remote images, including image registries, caching, auto-update, and special image properties.
---

(about-images)=
# Local and remote images

```{youtube} https://www.youtube.com/watch?v=wT7IDjo0Wgg
:title: Image servers and image handling in LXD
```

LXD uses an image-based workflow.
Each instance is based on an image, which contains a basic operating system (for example, a Linux distribution) and some LXD-related information.

To download images, LXD uses {ref}`image registries <ref-image-registries>`.
An image registry is a server-side entity that points to a source of images, such as a [simple streams](https://git.launchpad.net/simplestreams/tree/) server or another LXD server.
LXD comes pre-configured with a set of {ref}`built-in image registries <remote-image-servers>` for the most common image sources, and you can {ref}`add your own <howto-image-registries>`.
LXD uses the [Go TLS stack](https://pkg.go.dev/crypto/tls) to connect to the image sources.

You can also create your own images, either based on an existing instance or a rootfs image.

Because image registries are managed on the server, all clients of a LXD server (and all members of a cluster) share the same set of image sources.

```{note}
In earlier versions of LXD, images were downloaded through client-side *remotes*.
Downloading images now goes through image registries instead.
In the LXD command-line client, remotes are still used to connect to other LXD servers, but no longer to source images.
For backwards compatibility, older clients that still reference a remote image source keep working, as long as a matching image registry exists on the server (LXD auto-creates one for a small set of well-known public image sources).
```

Once an image is downloaded, it is stored in the local image store.
You can copy local images to other LXD servers and use a local image to create a remote instance.

Each image is identified by a fingerprint (SHA256).
To make it easier to manage images, LXD allows defining one or more aliases for each image.

(image-registries-diagram)=
```{figure} /images/security/image-registries.svg
:width: 100%
:alt: Illustration of how image registries point to image sources for image downloads.

Image registries
```

## Caching

When you create an instance using an image from a registry, LXD downloads the image and caches it locally.
It is stored in the local image store with the cached flag set.
The image is kept locally as a private image until either:

- The image has not been used to create a new instance for the number of days set in {config:option}`server-images:images.remote_cache_expiry`.
- The image's expiry date (one of the image properties; see {ref}`images-manage-edit` for information on how to change it) is reached.

LXD keeps track of the image usage by updating the `last_used_at` image property every time a new instance is spawned from the image.

## Auto-update

LXD can automatically keep images that come from an image registry up to date.

```{note}
Only images that are requested through an alias can be updated.
If you request an image through a fingerprint, you request an exact image version.
```

Whether auto-update is enabled for an image depends on how the image was downloaded:

- If the image was downloaded and cached when creating an instance, it is automatically updated if {config:option}`server-images:images.auto_update_cached` was set to `true` (the default) at download time.
- If the image was copied from another server using the [`lxc image copy`](lxc_image_copy.md) command, it is automatically updated only if the `--auto-update` flag was specified.

You can change this behavior for an image by [editing the `auto_update` property](images-manage-edit).

On startup and after every {config:option}`server-images:images.auto_update_interval` (by default, every six hours), the LXD daemon checks for more recent versions of all the images in the store that are marked to be auto-updated and have a recorded source registry.

When a new version of an image is found, it is downloaded into the image store.
Then any aliases pointing to the old image are moved to the new one, and the old image is removed from the store.

To not delay instance creation, LXD does not check if a new version is available when creating an instance from a cached image.
This means that the instance might use an older version of an image for the new instance until the image is updated at the next update interval.

## Special image properties

Image properties that begin with the prefix `requirements` (for example, `requirements.XYZ`) are used by LXD to determine the compatibility of the host system and the instance that is created based on the image.
If these are incompatible, LXD does not start the instance.

The following requirements are supported:

Key                                         | Type      | Default      | Description
:--                                         | :---      | :------      | :----------
`requirements.secureboot`                   | string    | -            | If set to `false`, indicates that the image cannot boot under secure boot.
`requirements.cgroup`                       | string    | -            | A value of `v1` identifies a legacy image that cannot start as a container on a cgroup v2 host.
`requirements.nesting`                      | bool      | -            | If set to `true`, indicates that the image cannot work without nesting enabled.

## Related topics

{{images_how}}

{{images_ref}}
