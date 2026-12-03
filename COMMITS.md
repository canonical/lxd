# Commit format

All commits must be signed off (`git commit -s`) and cryptographically signed.
See [GitHub's documentation on commit signature verification](https://docs.github.com/en/authentication/managing-commit-signature-verification).

## Prefix table

Use a prefix that reflects the primary directory or area changed:

| Type                 | Affects files                                    | Commit message format               |
|----------------------|--------------------------------------------------|-------------------------------------|
| **API extensions**   | `doc/api-extensions.md`, `shared/version/api.go` | `api: Add XYZ extension`            |
| **Documentation**    | Files in `doc/`                                  | `doc: Update XYZ`                   |
| **API structure**    | Files in `shared/api/`                           | `shared/api: Add XYZ`               |
| **Go client package**| Files in `client/`                               | `client: Add XYZ`                   |
| **CLI changes**      | Files in `lxc/`                                  | `lxc/<command>: Change XYZ`         |
| **LXD daemon**       | Files in `lxd/`                                  | `lxd/<package>: Add support for XYZ`|
| **Snap packaging**   | Files in `snap/`                                 | `snap/<part>: Change XYZ` or `snap/local/<dir>: Change XYZ` |
| **Tests**            | Files in `test/`                                 | `test/<path>: Add test for XYZ`     |
| **GitHub**           | Files in `.github/`                              | `github: Update XYZ`                |
| **Makefile**         | `Makefile`                                       | `Makefile: Update XYZ`              |

Depending on complexity, large changes should be split into smaller, logical commits to facilitate review and backporting.

## Signing and attribution

`Signed-off-by` is a Developer Certificate of Origin (DCO) certification — a legal assertion that you wrote or have the right to submit the code. Only a human submitter can make this certification. AI agents must not add a `Signed-off-by` line.

A `pre-push` hook (`.githooks/pre-push`) rejects pushes that contain commits without a sign-off or a signature, or `fixup!`, `squash!` and `amend!` commits that were not folded into their target. Merge commits are exempt from the sign-off requirement but still need a signature. Enable it once per clone with `git config core.hooksPath .githooks`. See [CONTRIBUTING.md](CONTRIBUTING.md) for details.

## Commit message

- Commit message title should be a single line, usually limited to 120 chars.
- Commit message title and body should be separated by a blank line.
- Commit message body should usually be line-wrapped to 80 chars.
  - Git does not wrap for you, so set your editor's text width to 80 or wrap by hand.
  - Leave lines that cannot be broken without losing meaning, such as URLs and pasted command output, unwrapped.
- Markdown is allowed in the commit message body: inline code in backticks, `-` or `*` bullet lists, and fenced code blocks for commands, reproducers, log snippets, and diffs. Git shows the message unrendered, so keep it readable as plain text.
  - Do not wrap lines inside a fenced code block, since wrapping would change the command or output. A language tag such as `bash` or `diff` on the opening fence is optional.
- Add a `GHSA: https://github.com/canonical/lxd/security/advisories/GHSA-<id>`
  trailer to every commit that is part of an advisory fix, including tests and
  follow-up commits. If the commit fixes a sub-issue, append
  ` (issue <number>[letter])` to the trailer, for example `(issue 1a)`.
  Pull requests that are not security fixes must carry the `severity-none`
  label instead, which exempts them from the GHSA link and trailer checks.
  Private security fixes must carry one `severity-*` label and an
  `embargo-YYYY-MM-DD` label before merging. Use `embargo-no-date` while an
  embargo wave has not been scheduled yet; it blocks merging until replaced with
  an `embargo-YYYY-MM-DD` label. A `severity-none` pull request can omit the
  embargo label, or carry an `embargo-YYYY-MM-DD` label to coordinate its public
  replay.
