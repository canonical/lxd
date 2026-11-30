# Contributing

<!-- Include start contributing -->

The LXD team welcomes contributions through pull requests, issue reports, and discussions.

- Contribute to the code or documentation, report bugs, or request features in the [GitHub repository](https://github.com/canonical/lxd)
- Ask questions or join discussions in the [LXD forum](https://discourse.ubuntu.com/c/project/lxd/126).

Review the following guidelines before contributing to the project.

## Code of Conduct

All contributors must adhere to the [Ubuntu Code of Conduct](https://ubuntu.com/community/docs/ethos/code-of-conduct).

## License and copyright

All contributors must sign the [Canonical contributor license agreement (CCLA)](https://canonical.com/legal/contributors), which grants Canonical permission to use the contributions.

- You retain copyright ownership of your contributions (no copyright assignment).
- By default, contributions are licensed under the project's **AGPL-3.0-only** license.
- Exceptions:
  - Canonical may import code under AGPL-3.0-only compatible licenses, such as Apache-2.0.
  - Such code retains its original license and is marked as such in commit messages or file headers.
  - Some files and commits are licensed under Apache-2.0 rather than AGPL-3.0-only. These are indicated in their package-level COPYING file, file header, or commit message.

## Pull requests

Submit pull requests on GitHub at: [`https://github.com/canonical/lxd`](https://github.com/canonical/lxd).

All pull requests undergo review and must be approved before being merged into the main branch.

### Commit structure

See [`COMMITS.md`](https://github.com/canonical/lxd/blob/main/COMMITS.md) for the full commit prefix table, message wrapping, and signing requirements.

Depending on complexity, large changes might be further split into smaller, logical commits. This commit structure facilitates the review process and simplifies backporting fixes to stable branches.

### Developer Certificate of Origin sign-off

To ensure transparency and accountability in contributions to this project, all contributors must include a **Signed-off-by** line in their commits in accordance with DCO 1.1:

```text
Developer Certificate of Origin
Version 1.1

Copyright (C) 2004, 2006 The Linux Foundation and its contributors.
660 York Street, Suite 102,
San Francisco, CA 94110 USA

Everyone is permitted to copy and distribute verbatim copies of this
license document, but changing it is not allowed.

Developer's Certificate of Origin 1.1

By making a contribution to this project, I certify that:

(a) The contribution was created in whole or in part by me and I
    have the right to submit it under the open source license
    indicated in the file; or

(b) The contribution is based upon previous work that, to the best
    of my knowledge, is covered under an appropriate open source
    license and I have the right under that license to submit that
    work with modifications, whether created in whole or in part
    by me, under the same open source license (unless I am
    permitted to submit under a different license), as indicated
    in the file; or

(c) The contribution was provided directly to me by some other
    person who certified (a), (b) or (c) and I have not modified
    it.

(d) I understand and agree that this project and the contribution
    are public and that a record of the contribution (including all
    personal information I submit with it, including my sign-off) is
    maintained indefinitely and may be redistributed consistent with
    this project or the open source license(s) involved.
```

#### Including a Signed-off-by line in your commits

Every commit must include a **Signed-off-by** line, even when part of a larger set of contributions. To do this, use the `-s` flag when committing:

```sh
git commit -s -m "Your commit message"
```

This automatically adds the following to your commit message:

```text
Signed-off-by: Your Name <your.email@example.com>
```

By including this line, you acknowledge your agreement to the DCO 1.1 for that specific contribution.

- Use a valid name and email address—anonymous contributions are not accepted.
- Ensure your email matches the one associated with your GitHub account.

If you forgot to sign off on one or more commits and the DCO check fails, you can retroactively add the sign-off to all commits on your branch with:

```sh
git rebase --signoff main
git push --force-with-lease
```

### Commit signature verification

In addition to the sign-off requirement, contributors must also cryptographically sign their commits to verify authenticity. See: [GitHub's documentation on commit signature verification](https://docs.github.com/en/authentication/managing-commit-signature-verification).

### Pre-push hook

LXD provides a `pre-push` Git hook in [`.githooks/pre-push`](https://github.com/canonical/lxd/blob/main/.githooks/pre-push). Before a push goes out, it checks every commit being pushed and rejects the push if a commit lacks a **Signed-off-by** line or a cryptographic signature, or if it is a `fixup!`, `squash!` or `amend!` commit that has not been folded into the commit it belongs to. Merge commits are exempt from the **Signed-off-by** requirement because Git creates them without one, but they still need a cryptographic signature. The hook is a reminder to review each commit before you adopt it with your sign-off and signature. It does not replace review.

Enable the hook once in your clone:

```sh
git config core.hooksPath .githooks
```

This setting is per clone and applies to all of its worktrees. To disable it, run `git config --unset core.hooksPath`.

Because `core.hooksPath` hides `.git/hooks` from Git, the hook also runs `.git/hooks/pre-push` in the clone, if that file exists and is executable, once its own checks pass. The clone's hook receives the same arguments and ref list. If the hook's own checks fail, the clone's hook does not run.

If the hook rejects a push, review the commits, then add your sign-off and signature to them:

```sh
git rebase -i --exec "git commit --amend --no-edit -s -S" <base>
```

Fold any `fixup!`, `squash!` or `amend!` commits first with `git rebase -i --autosquash <base>`. Replace `<base>` with the commit your branch is based on, such as `upstream/main`. Use `git push --no-verify` only when you have a good reason to skip the check.

### Updating a pull request

If a change fixes a commit that is already on a pull request, rewrite that commit and force-push the branch. Do not add a commit on top of the branch to correct it, and do not avoid the rewrite because the commit was already pushed. Forced pushes are expected for this.

Fold the fix into the commit it belongs to, for example with `git commit --fixup=<sha>` and `git rebase -i --autosquash <base>`. Then sign off and sign the rewritten commits, as described under [Pre-push hook](#pre-push-hook), and push with a lease so that you only overwrite the commits you have seen:

```sh
git push --force-with-lease
```

The pre-push hook checks every rewritten commit, so each one needs a sign-off and a signature, and no `fixup!` commits may remain, before the push goes through.

### Make-generated files

Some changes require regenerating certain files using Makefile commands.

After you run any of the commands below, you'll be prompted whether to commit the changes. If you respond `Y`, only the re-generated files are committed—any other staged files are ignored.

#### Formatting

If you modify any Go source files, format them:

```sh
make update-fmt
```

#### API updates

If you modify the LXD API (`shared/api`), regenerate and commit the Swagger YAML file (`doc/rest-api.yaml`) used for API reference documentation:

```sh
make update-api
```

#### Configuration options updates

If you add or update configuration options, regenerate and commit the documentation metadata files (`lxd/metadata/configuration.json` and `doc/metadata.txt`):

```sh
make update-metadata
```

#### Development environment setup

Several pieces of software are needed in order to build and test LXD. Here is an easy way to create a virtual-machine to use as a development environment. LXD itself is needed to power that virtual-machine so install it first: {ref}`installing`.

Once LXD is installed and {ref}`initialized <initialize>`, a special profile (`lxd-test`) needs to be loaded. The profile includes a `lxd-git` device (see {ref}`devices-disk-types` for details) that will share LXD's git repository with the virtual-machine. Since this path is specific to your environment you need to adjust it when loading the profile:

```sh
# this needs to be run from inside the git repository
GIT_ROOT="$(git rev-parse --show-toplevel)"
# create or edit the profile based on the provided template
lxc profile list | grep -qwF lxd-test || lxc profile create lxd-test
sed "s|@@PATH_TO_LXD_GIT@@|${GIT_ROOT}|" "${GIT_ROOT}/doc/lxd-test.yaml" | lxc profile edit lxd-test
```

The `lxd-test` profile assigns CPU and memory limits similar to those available in free GitHub Action runners. Those can be adapted to the specifications of a more modest physical machine:

```sh
lxc profile set lxd-test limits.cpu=2
lxc profile set lxd-test limits.memory=4GiB
lxc profile device set lxd-test root size=8GiB
```

This profile can then be used to launch an Ubuntu VM and start using it:

```sh
lxc launch ubuntu-minimal-daily:26.04 v1 --vm -p lxd-test
sleep 30
# this may take a while as many packages need to be installed
lxc exec v1 -- cloud-init status --wait --long
```

If testing with the `ceph` storage backend, it is also possible to attach an ephemeral disk to be assigned to MicroCeph automatically during tests:

```sh
# The volume name must **end** with `lxd-ephemeral` to be considered for auto-assignment to MicroCeph
lxc storage volume create default v1-lxd-ephemeral --type=block size=32GiB
lxc storage volume attach default v1-lxd-ephemeral v1
```

Then it is possible to build all the dependencies, LXD binaries and even run tests either automatically or manually:

```sh
# start a root shell in the VM
lxc exec v1 -- bash

# go into the git repo
cd lxd

# build deps and LXD binaries
make deps && make

# get an interactive test shell session with all the needed environment variables to use and test LXD
make test-shell

# run the `exec` and `query` tests
./main.sh exec
./main.sh query

# or manually interact with LXD, for example:
lxc launch ubuntu:24.04 u1
lxc exec u1 -- hostname
lxc delete --force u1

# for a barebones test instance with just busybox (note: no IP automatically configured)
./deps/import-busybox --alias testimage
lxc launch testimage c1
```

At this point you might want to learn more on {doc}`debugging`.

#### Copilot instructions file updates

The LXD repository includes a [Copilot instructions file](https://github.com/canonical/lxd/blob/main/.github/copilot-instructions.md) to improve Copilot Code Review responses. When updating this file, include concise context about LXD's architecture, coding standards, and best practices. Clear guidance helps Copilot produce accurate, relevant suggestions. For details and tips, see the documentation on [GitHub Copilot repository custom instructions](https://docs.github.com/en/copilot/how-tos/copilot-on-github/customize-copilot/add-custom-instructions/add-repository-instructions).

<!-- Include end contributing -->

## More information

For more information, including details about contributing to the code as well as the documentation for LXD, see [How to contribute to LXD](https://canonical.com/lxd/docs/latest/contributing/) in the documentation.
