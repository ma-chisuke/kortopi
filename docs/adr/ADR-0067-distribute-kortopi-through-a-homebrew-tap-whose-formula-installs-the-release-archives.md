---
status: accepted
date: 2026-12-05
---

# ADR-0067: Distribute kortopi through a Homebrew tap whose formula installs the archives of a release

## Context and Problem Statement

ADR-0030 publishes each release on GitHub: an archive for Linux, macOS, and Windows, each on amd64 and arm64, a checksum file, and an attestation of the provenance of each file.
`README.md` shows how to download an archive, check it with `sha256sum` and `gh attestation verify`, and unpack it, and how to build a release from source with `go install`.
Each of these ways leaves the user to put the binary on the `PATH` and to repeat the steps for every new release.

Homebrew installs and upgrades programs on macOS and Linux with one command each.
It installs a formula: a file of Ruby that names the URL of what to download, its SHA-256, and how to install it.
A tap is a repository that holds formulae. For a repository `<owner>/homebrew-<name>` on GitHub, `brew install <owner>/<name>/<formula>` adds the tap and installs the formula from it.

kortopi v0.3.0 is released, and the maintainer decided to distribute kortopi through a Homebrew tap under the maintainer's account, and to say so in the install instructions.
What does the formula install, where do its checksums come from, who updates the tap, and how does this repository test what it writes?

## Decision Drivers

- A user on macOS or Linux, on amd64 or arm64, installs kortopi with one command and upgrades it with another.
- Homebrew installs the bytes that the release workflow built and attested (ADR-0030), so that `gh attestation verify` holds for them.
- The checksums in the formula come from a published release that this repository has verified, not from a download that nothing checked and not from a person who copies them.
- The tap holds releases only.
- No workflow of this repository holds a credential that can write to another repository, and the jobs of the release keep the permissions that ADR-0030 gave them (ADR-0005).
- No new pinned tool: Homebrew and Ruby are not tools of this repository (ADR-0004).

## Considered Options

- A tap of the maintainer, with a generated formula that installs the archives of a release, updated by hand
- A formula that builds kortopi from source
- A formula in the central repository of formulae of Homebrew
- The release workflow updates the tap with a token
- Packages for other package managers

## Decision Outcome

Chosen option: "A tap of the maintainer, with a generated formula that installs the archives of a release, updated by hand", because Homebrew then installs the bytes that the release workflow built and attested, the user needs no Go toolchain, the checksums come from a release that this repository has verified, and no workflow holds a credential that writes elsewhere.

The tap follows these rules.

- The tap is the public repository `ma-chisuke/homebrew-kortopi` under the maintainer's account. It holds one formula, `Formula/kortopi.rb`, a `README.md`, and the `LICENSE` of this repository, and it has no workflow.
- A user installs kortopi with `brew install ma-chisuke/kortopi/kortopi`, and upgrades it with `brew upgrade`.
- The formula covers macOS and Linux on amd64 and arm64. A block `on_macos` and a block `on_linux` each hold a block `on_arm` and a block `on_intel`, with the `url` of the archive of that platform in the release and its `sha256`. Windows keeps the archives.
- The `sha256` of an archive is its line in the checksum file of the published release. Homebrew checks that checksum alone. A user who wants the provenance verifies the archive that Homebrew downloaded with `gh attestation verify`, as `README.md` shows.
- The formula installs the binary into `bin`, and `THIRD_PARTY_NOTICES.txt` into the prefix of the formula, next to the `LICENSE` and the `README.md` that Homebrew installs from the archive itself, so that the notices travel with the binary. Its test runs `kortopi version` and compares the version with the one of the formula.
- The formula states no `version`: Homebrew reads it from the URLs, and `brew audit --strict` finds a `version` that repeats them redundant.

The formula is generated, not written by hand.

- `make release-formula VERSION=vX.Y.Z` runs `tools/release/release.sh formula`. It refuses a version with a pre-release part. It downloads the published release and verifies it with the code of `make release-verify`: the checksums, the provenance of each file, the attestation of the release, and each asset. Then `tools/cmd/release formula` writes the formula from the verified checksum file to `dist/kortopi.rb`, or to the directory in `DIST`.
- The program refuses a checksum file that lacks one of the four archives of the formula or holds a line that is not in the format of `sha256sum`. It accepts only a version without a pre-release part and a name of a repository of the form `owner/name`, so that no value can end a string of Ruby.

The maintainer updates the tap by hand after each release, as `docs/guides/release.md` shows: after `make release-verify`, run `make release-formula`, copy `dist/kortopi.rb` to `Formula/kortopi.rb` of the tap, commit, push, then install or upgrade kortopi from the tap and run `brew test` as the check.
Automation from the release workflow is not chosen now, because it would need a credential in this repository that can write to another repository.

### Consequences

- Good, because a user on macOS or Linux installs kortopi with one command, upgrades it with `brew upgrade`, and needs neither Go nor `gh`.
- Good, because the archive that Homebrew downloads is an asset of the release, byte for byte, so `gh attestation verify` checks its provenance as it does for any download of the release.
- Good, because the checksums in the formula come from a release that `make release-formula` verified with the code of `make release-verify`, and nobody copies them by hand.
- Good, because the release workflow and its permissions do not change, and no secret of this repository can write to the tap.
- Good, because the generator is a part of `tools/cmd/release`, whose unit tests run in `make check`.
- Bad, because the tap lags a release until the maintainer updates it, and an update that the maintainer forgets leaves the users of Homebrew on the previous release.
- Bad, because Homebrew checks only the checksum of the formula, and whoever can push to the tap decides what `brew install` downloads. The tap is one more repository whose access the maintainer must protect, and only a user who runs `gh attestation verify` notices a formula that points elsewhere.
- Bad, because the formula covers neither Windows nor a processor other than amd64 and arm64.
- Bad, because no check of this repository runs Homebrew. The unit tests compare the formula with the expected text, and only the maintainer's `brew install` and `brew test` after an update show that Homebrew accepts it.

### Confirmation

- The unit tests of `tools/internal/release` and `tools/cmd/release` compare the formula of a fixed checksum file with the expected formula in `tools/internal/release/testdata/formula.golden`. They check that the generator refuses a version with a pre-release part, a version or a repository of another form, a checksum file that lacks an archive of the formula, and a line of a checksum file in another format. They take less than a second and need no network, so `test-go` runs them in `make check`; `make test-release`, which builds six binaries twice, stays in `make check-all`.
- `make release-formula` verifies the release with the code of `make release-verify` before it writes the formula.
- After each update of the tap, the maintainer installs or upgrades kortopi from it and runs `brew test`, as `docs/guides/release.md` shows. Before the tap was published, `brew style`, `brew audit --strict --online` (also with `--os all --arch all`), `brew install`, and `brew test` passed on the formula of v0.3.0, in containers of Linux on arm64 and on amd64. After it was published, `brew install` and `brew test` passed from the tap on macOS on arm64.
- Review confirms that the tap has no workflow, and that no workflow of this repository holds a credential that can write to it.

## Pros and Cons of the Options

### A tap of the maintainer, with a generated formula that installs the archives of a release, updated by hand

- Good, because Homebrew installs the attested bytes, and the user needs no toolchain.
- Good, because the maintainer decides when a release reaches the tap, which can be the day of the release.
- Bad, because each release needs a step by hand, and the tap is one more repository to keep.

### A formula that builds kortopi from source

- Good, because the formula would hold one checksum, that of the archive of the source, for every platform.
- Bad, because the binary would not be the one that the release workflow built and attested, so `gh attestation verify` would not apply to it, and its bytes would depend on the Go toolchain that Homebrew provides.
- Bad, because every install would download a Go toolchain and the modules, and compile kortopi.

### A formula in the central repository of formulae of Homebrew

- Good, because a user would install kortopi with `brew install kortopi`, without the name of a tap, and the maintainers of that repository would build it for each platform.
- Bad, because that repository reviews each submission and accepts a new package only when it shows public interest beyond its author, with a higher bar when the author submits it, which a project at version 0 may not meet.
- Bad, because that repository builds each formula from source, with the drawbacks of the option above, and its maintainers, not this repository, decide when a release reaches users.

### The release workflow updates the tap with a token

- Good, because the tap would follow each release without a step by hand.
- Bad, because this repository would store a credential that can write to another repository, and a compromised step of a job that holds it could change what `brew install` downloads. ADR-0005 and ADR-0030 give each job only the permissions that it needs to build and publish the release on GitHub.

### Packages for other package managers

- Good, because they would reach users who do not use Homebrew, such as those on Windows and those on a distribution of Linux with a package manager of its own.
- Bad, because each needs a format, a repository, and often a review of its own, and the archives of the release already serve those users.

## More Information

- [How to Create and Maintain a Tap](https://docs.brew.sh/How-to-Create-and-Maintain-a-Tap), the [Formula Cookbook](https://docs.brew.sh/Formula-Cookbook), [Acceptable Formulae](https://docs.brew.sh/Acceptable-Formulae), and the [Package Acceptance Policy](https://docs.brew.sh/Package-Acceptance-Policy), in the documentation of Homebrew
- The maintainer's steps are in [Update the Homebrew tap](../guides/release.md#update-the-homebrew-tap) of `docs/guides/release.md`.
