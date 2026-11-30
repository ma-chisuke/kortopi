---
status: accepted
date: 2026-11-29
---

# ADR-0061: Save a new cache of CI on every run of main and every day, and on a pull request for lockfiles that main has no cache of

## Context and Problem Statement

The jobs `fast` and `full` of `.github/workflows/ci.yml` restored one cache: the stores of pnpm and uv, the build cache of Go, the cache of golangci-lint, and the module cache of Go.
Its key was `deps-<os>-<hash of the lockfiles>`; the job `coverage` had a cache of the build cache and the module cache under `go-<os>-<hash>` of the same kind.
The action `actions/cache` saves at the end of a job only when the job succeeded and the exact key missed: on a hit, it logs `Cache hit occurred on the primary key ..., not saving cache.`
While the lockfiles stayed the same, the cache therefore kept what the first run after their change had left in it.

The go command keeps the build cache small by the times of its files.
It sets the time of an entry when it uses the entry, at most once an hour, and, at most once a day, it removes the entries whose time is more than five days and one hour old.
It runs that trim when a command ends, and `trim.txt` in the cache holds the time of the last one.
golangci-lint 2.15.0 has a copy of the same code with the same limits.
A restore keeps the times of the files, so from five days after the save, the first go command of a job uses its own entries, then removes every other one, and the commands after it compile again.
Issue 87 shows the cost: the cache of `main` was saved on 2026-11-23, and on 2026-11-29 `make check` took 63 to 73 seconds against its budget of 60 with every check passed (27 seconds with a fresh cache), `make setup` 63 seconds for 12, `make check-all` 788 for 464, and `make coverage` 407 for 312.

The caches of GitHub Actions work as follows, by the documentation of GitHub and of the action at the commit that the workflows pin.

- A run restores the caches of its own branch and of the default branch, and a run of a pull request also those of its base branch. A run of a pull request saves into the scope of `refs/pull/<number>/merge`, which only the later runs of that pull request can read. A run of a pull request from a fork may be refused the save: the step then logs a warning, and the job goes on.
- A restore searches the scope of the run first, then that of the default branch. In each, it tries the exact key, then the key as a prefix, then each restore key as a prefix, and of the caches that a prefix matches, it takes the one created last.
- A cache matches only a restore with the same version, a hash of the list of paths, as written and in their order, and of the method of compression.
- A cache never changes. New content needs a new key.
- The caches of a repository may take 10 GB. Above that, GitHub keeps the new cache and evicts caches in the order of their last access, the oldest first. A cache that nothing accessed for seven days goes whatever the total.
- The action has two parts that can be used alone: `actions/cache/restore` restores and saves nothing, and `actions/cache/save` saves. The restore gives `cache-primary-key`, its key, and `cache-matched-key`, the key of the cache that it restored, which is empty when it restored none.

On 2026-11-29 the repository held 29 caches of 9.7 GiB in all: the cache of `main` that `fast` saved (441 MiB), copies of it that pull requests saved, one that `full` saved on a pull request (741 MiB), the caches `go-` (376 MiB), and the caches of the tools that `jdx/mise-action` saves (121 to 431 MiB).

How do the caches of CI stay fresh however long the lockfiles stay the same and however long `main` stays quiet, within the size of the caches of the repository and within the rule that a step after the setup of mise calls `make`?

## Decision Drivers

- The time of a job depends neither on the day on which the lockfiles last changed nor on the days since the last push to `main`.
- A pull request that changes the lockfiles can still pass `fast` by running it again once `full` has run, as it could before.
- No cache that a run restores goes stale while the run keeps restoring it, in the scope of `main` or of a pull request.
- The caches of the repository stay within their limit without evicting the cache that the next run needs.
- After the checkout and the setup of mise, a step calls `make`, apart from the steps that ADR-0004 and the records after it list, such as those that restore the caches. A key comes from expressions of the workflow, and no command computes it (ADR-0004, ADR-0005).

## Considered Options

- A new cache on every run of `main` and every day, and on a pull request that found no cache of `main` for its lockfiles
- Only runs of `main` save, and pull requests only restore
- A pull request saves once for each set of lockfiles
- Set the times of the entries after the restore
- One cache for each day, under a key that a `make` target writes
- Keep the key of the lockfiles, and delete the cache of `main` when it goes stale

## Decision Outcome

Chosen option: "A new cache on every run of `main` and every day, and on a pull request that found no cache of `main` for its lockfiles", because it keeps the trim of the go command and of golangci-lint working as their authors meant, lets a pull request that changes the lockfiles pass by a run again, needs no command in a step and no new permission, and bounds the age of every cache that a run restores.

The rules are as follows.

- The key of the cache of `fast` and `full` is `deps-<os>-<hash of the lockfiles>-<id of the run>-<attempt>-<event>`, and that of `coverage` is `go-<os>-<hash of mise.lock and the go.sum files>-<id of the run>-<attempt>-<event>`. Every part is an expression: `runner.os`, `hashFiles`, `github.run_id`, `github.run_attempt`, and `github.event_name` (`push`, `schedule`, or `pull_request`).
- The restore keys are the key up to the hash with a hyphen, then the prefix alone (`deps-<os>-`). The key of a run exists only once the run saves it, so a restore takes the newest cache of the same lockfiles in the scope of the run, else in that of `main`, else the newest cache of any lockfiles.
- The keys keep the prefixes `deps-` and `go-` and the lists of paths, byte for byte, so the caches that `main` holds under the earlier keys still match. An earlier key, such as `deps-Linux-8536…`, has no hyphen after the hash: it matches the restore key `deps-<os>-`, not the one with the hash, and the runs take it as a cache of other lockfiles.
- Every job restores with `actions/cache/restore`, which saves nothing. `fast` never saves.
- The last step of `full` saves with `actions/cache/save`, under the key that the restore gives in `cache-primary-key`, when the job was not cancelled, `make setup` passed, and one of these holds:
  - the ref is `refs/heads/main`;
  - `cache-matched-key` does not start with `deps-<os>-<hash>-`, so the restore found no cache of these lockfiles under these keys;
  - `cache-matched-key` ends with `-pull_request`, so the cache of these lockfiles is one that this pull request saved, and it would go stale if the pull request kept restoring it without saving.
- The last step of `coverage` saves on the same conditions with the prefix `go-`, when `make coverage` passed. The job has no `make setup`: `make coverage` downloads the modules and compiles.
- The conditions compute the hash again at the end of the job. The lockfiles do not change during a job (`--frozen-lockfile`, `--locked`, `-mod=readonly`, and `locked = true`), no step writes a `go.sum` into the workspace, and the self-test makes its copies under `TMPDIR`. Were the hash to differ, a pull request would only save more often.
- A job saves when a check failed, since a failed check leaves the caches as good as a passed one, and a check that fails on `main` for days, such as a new advisory whose fix has not waited its three days yet (ADR-0005), must not let the caches go stale. A job saves nothing after a failed `make setup` (or `make coverage`), since that would save the restored entries again under a newer key without refreshing them, and a cache that caused the failure would pass on to every later run.
- A bad cache is removed by deleting every cache of its prefix in the scope of `main` (`gh cache list --ref refs/heads/main --key deps-`, then `gh cache delete` for each), and in the scopes of the pull requests that saved one, or by changing the text before `<os>` in the keys and the restore keys. Deleting the newest cache alone does not help: the restore then takes the cache before it, which the newest was made from.
- `full` saves the cache that `fast` reads. On `main`, `full` runs every check of `make check` and `make check-all` on every file, so its cache holds what `fast` uses, and also the builds that only `full` makes, such as those of the integration tests. One cache for each run of `main` takes less space than one for each of the two jobs. The cache of `full` is larger, which costs `fast` a few seconds more in its restore, a step outside the budget of `make check`.
- CI also runs at 04:13 UTC every day. The run is that of a push to `main`: the same jobs on the last commit of `main`, which save new caches. Once a day, because a run every week would leave seven days between two saves, more than five, and because GitHub can delay or drop a scheduled run when it is busy; a run every day leaves four days for runs that fail to save in a row. The schedule is a trigger of `ci.yml`, not a workflow of its own, so the jobs that save a cache are the jobs that read it, with the same paths and keys.
- A scheduled run has a group of concurrency of its own (`github.event_name` is part of the group), so it neither cancels the run of a push to `main` nor is cancelled by one.
- GitHub sends the notice of a scheduled run that failed to the person who created the workflow, or, once another person changes the line of the schedule, to that person, or to the person who turned the workflow on again after GitHub turned it off.

The runs find and save these caches. The rows for `deps-` hold for `go-` as well, whose hash covers only `mise.lock` and the `go.sum` files, so a pull request that changes only `pnpm-lock.yaml` or `uv.lock` saves a cache of `deps-` but not one of `go-`.

| Run | The restore takes | `full` saves |
|---|---|---|
| A push to `main`, or the daily run | the newest cache of `main` with these lockfiles, else the newest of `main` | yes |
| A pull request that does not change the lockfiles | the newest cache of `main` with its lockfiles | no |
| A pull request that changes the lockfiles, its first run | the newest cache of `main`, of other lockfiles: cold for an update of Go or of golangci-lint, whose entries do not carry over | yes, into its own scope |
| The same pull request, `fast` run again after `full`, or a later run | the newest cache of its own scope | `fast` saves never; `full` saves again on each run |
| A pull request whose first run comes between a change of the lockfiles on `main` and the save of the `full` of that change | the newest cache of `main`, of the lockfiles before the change | yes, and from then on it is like a pull request that changes the lockfiles |
| A pull request from a fork | as a pull request of the repository | it tries, and when GitHub refuses the save, every run of it is like its first |
| A pull request of the dependency bot | as any pull request; an update changes the lockfiles | as a pull request that changes the lockfiles |
| The pull request of this change, and the first run of `main` after it | the caches that `main` saved under the earlier keys, through the restore key `deps-<os>-`: `deps-Linux-8536…` of 2026-11-29 and `go-Linux-4420…` of 2026-11-23 | yes |

- The pull request of this change and the first run of `main` after it are therefore not cold: `deps-Linux-8536…` stays fresh until about 2026-12-04 11:00 UTC, five days and one hour after the run that saved it. `go-Linux-4420…` is already stale, which slows `coverage`, a job without a budget, until its first save.
- Pull request 77, open at the change, holds caches under the earlier keys in its own scope, which its restore searches first. Its first run after the change restores the newest of them and then saves one under the new keys. The maintainer deletes its earlier caches by hand after the merge, to free their space; the workflow deletes no cache.
- Each run of `main`, and each saving run of a pull request, adds a cache from `full` (441 to 741 MiB on 2026-11-29) and one from `coverage` (about 376 MiB), and the total stays at the limit of the repository. A pull request that does not change the lockfiles adds none. A restore always takes the newest cache of its lockfiles, so an older cache is no longer accessed once a newer one exists, and it is among the first that GitHub evicts. The newest cache of `main` is accessed by every run of `main`, at least once a day, and by every pull request that does not change the lockfiles.
- The self-test of `make check-all` runs the checks of Go in copies of the repository under a new temporary directory, and the go command keys a package by its directory, so each run of `full` adds entries that no later run uses. Built at a second path, the build and the tests with `-race` of the root module added 65 MB to the build cache, before compression, and the review of this change measured about 40 MB for the root module and 9 MB for the tools module. The trim removes them after five days, so a cache holds those of the runs of the last five days: at four runs of `full` a day, about 1 GB before compression. The cache grows to that bound and stays there.
- The caches of the tools that `jdx/mise-action` saves stay as they are. They hold installed tools, which nothing trims, under a key of the platform and the runner image (`linux-x64-ubuntu24`), the version of mise, a hash of `install_args`, the number of the period of 30 days (`p692`, until 2026-12-03), and a hash of the files of mise. A pull request saves one into its own scope whenever `main` has no cache of its key: when it changes `mise.lock`, `install_args`, or the version of mise, and when it runs before `main` in a new period or on a new image of the runner. The action has a cache of the binary of mise as well, keyed by the runner image, which it uses only when `version` is not set; these workflows set it.
- The other workflows have no cache with this weakness. CodeQL saves no cache of dependencies by default in a workflow of its own (`dependency-caching`), and its job uses only the cache of the tools. The release restores no cache (ADR-0030), and Scorecard uses none.
- ADR-0004 lets the steps that check out the code, set up mise, and restore the caches stand before the steps of `make`, and makes exceptions of the job `check` and of the steps of CodeQL and Scorecard; ADR-0030 adds the steps of the release that move and attest its archives. This record changes the steps that restore the caches from `actions/cache` to `actions/cache/restore` at the same commit, and adds two steps to those exceptions: "Save the dependency and build caches" of `full` and "Save the Go caches" of `coverage`, each `actions/cache/save` at the same commit (ADR-0005), after the steps of `make`.
- When every check passed and `make check` is over its budget, `tools/scripts/check.sh` adds to its message that a busy machine or a cold build cache can be the cause, and that in CI the step that restores the caches names the run that saved them.

### Consequences

- Good, because the time of every job depends on the code and the machine, not on the day on which the lockfiles last changed or on the days since the last push to `main`.
- Good, because a pull request that does not change the lockfiles saves no cache: on 2026-11-29, caches that five pull requests had saved took 4.1 GiB of the 9.7 GiB.
- Good, because a pull request that changes the lockfiles passes `fast` by a run again once `full` has saved, and its cache stays fresh for as long as it lives.
- Good, because the scheduled run checks `main` every day against what changes outside the repository: new advisories (`vuln-go`, `scan-deps`) and remote links.
- Bad, because the caches of the repository stay at their limit, and most saves make GitHub evict a cache: on a busy day, an older cache of `main` lasts hours, not days.
- Bad, because a pull request that changes the lockfiles, or that ran in the minutes after a change of them on `main`, saves two caches on every run of it, about 1.1 GB.
- Bad, because the first run of a pull request that updates Go or golangci-lint starts cold, so its `fast` can fail on the budget, and the automatic merge of the dependency bot waits until someone runs `fast` again after `full` has saved.
- Bad, because the scheduled run costs about 20 minutes of runners each day, also when nothing changed: about 12 for `full`, 7 for `coverage`, and 1 for `fast`.
- Bad, because a scheduled run reports the check `check` on the last commit of `main` again, and the gate of a release reads the newest run of it on the commit (`filter=latest`, ADR-0030), so a scheduled run that fails stops the release of that commit. A test that fails now and then passes when the failed jobs run again; a new advisory fails again, and only a newer commit, with the fix, can be released.
- Bad, because between a push to `main` and the end of its `full`, about 12 minutes, the runs of pull requests restore the cache of the run before it.
- Bad, because the stores of pnpm and uv and the module cache of Go are never trimmed, and each update of a dependency adds to them, as it did under the earlier key. Only a change of the prefix empties them.
- Bad, because the copies of the self-test keep about five days of entries that no run uses in every cache.
- Bad, because GitHub turns off the schedule of a public repository after 60 days without activity in it. The caches then go after seven days, and the first runs after that start cold.

### Confirmation

- `make check` runs `lint-actions`, whose actionlint fails when a key or a condition of a save names a step that does not exist, and `lint-actions-security` (zizmor), `lint-actions-policy` (ghalint), and `lint-actions-pins` (pinact), each of which fails when the restore or the save is not pinned to a commit.
- `make check-all` runs the case `check (budget)` of the self-test, which fails unless `make check` fails over its budget with every check passed and prints both lines of its message.
- Review confirms that every job restores with `actions/cache/restore`, that only `full` and `coverage` save, on the conditions above, and that every part of a key is an expression.
- No check can run the workflows before a merge. The runs confirm the rest, in the logs of their steps:
  - The run of the pull request of this change: "Restore the dependency and build caches" prints `Cache restored from key: deps-Linux-8536…` (the earlier key, with no run after the hash), `fast` passes within its budget while that cache is fresh, and "Save the dependency and build caches" of `full` prints `Cache saved with key: deps-Linux-<hash>-<id of the run>-1-pull_request`. "Save the Go caches" of `coverage` prints `Cache saved with key: go-Linux-<hash>-<id of the run>-1-pull_request`.
  - The first run of `main` after the merge: the same restore of the earlier keys, and saves under `deps-Linux-<hash>-<id of the run>-1-push` and `go-Linux-<hash>-<id of the run>-1-push`.
  - The runs after that, on `main` and on pull requests that do not change the lockfiles: the restore prints `Cache restored from key:` with a key that ends with `-push` or `-schedule`, `make setup` takes about 12 to 16 seconds and `make check` about 27 to 45, the times of the runs of 2026-11-29 with a fresh cache, and on a pull request both steps that save show as skipped.
  - A pull request that changes the lockfiles: its first `full` and `coverage` save, with keys that end with `-pull_request`, and a second attempt of `fast` restores that key.
  - The first scheduled run, at the next 04:13 UTC after the merge or somewhat later (the same day when the merge lands before 04:13 UTC), has the event `schedule`, and its `full` and `coverage` save under keys that end with `-schedule`.
  - `gh cache list` shows new caches for `refs/heads/main` under every run of `main`, and for a pull request only when it changed the lockfiles.

## Pros and Cons of the Options

### A new cache on every run of `main` and every day, and on a pull request that found no cache of `main` for its lockfiles

- Good, because the keys and the conditions are expressions, the steps are those of the action that the workflow pins already, and no job needs a new permission.
- Good, because the go command and golangci-lint keep trimming what no run uses, and every cache that a run restores was saved by the last run that could read it.
- Bad, because every run of `main`, and every run of a pull request that changes the lockfiles, takes about a gigabyte of the space of the caches, and the scheduled run costs runner time every day.

### Only runs of `main` save, and pull requests only restore

- Good, because no pull request takes any of the space of the caches.
- Bad, because a pull request that changes the lockfiles restores a cache of other lockfiles on every run, so after an update of Go or of golangci-lint, `fast` is cold on every attempt and cannot pass by a run again, and the automatic merge of the dependency bot stays blocked on the required check. Before this record, the action saved such a cache into the scope of the pull request once `full` had passed.

### A pull request saves once for each set of lockfiles

- Good, because a pull request that changes the lockfiles saves one cache for each set of them, not one for each run.
- Bad, because the pull request then restores its own cache from its scope first, on every later run, and never saves again, so after five days its cache is as stale as that of issue 87, for as long as the pull request lives.

### Set the times of the entries after the restore

- Good, because the cache could keep the key of the lockfiles, and a `make` target would do it in a step that the rule allows.
- Bad, because no entry would ever leave the build cache: every entry would look as if a run had just used it, and the cache would grow with every change of the code and of a dependency for as long as the lockfiles stay the same, and beyond, through the restore keys.
- Bad, because it works against the trim of two tools from outside them, and a later version of either that trims by other means would break it unseen.

### One cache for each day, under a key that a `make` target writes

- Good, because a day would hold one cache for each set of lockfiles, not one for each run, so fewer caches would be evicted.
- Bad, because no expression of a workflow gives the date of the run, so a step would run a `make` target that writes the date as an output, one more target and step for each job that restores.
- Bad, because the cache of a day would keep the code of the first run of the day, and a later push that day would leave the cache as it was.

### Keep the key of the lockfiles, and delete the cache of `main` when it goes stale

- Good, because the workflows would stay as they were.
- Bad, because a person would have to see the slow runs and delete the cache, as was done on 2026-11-29, every five days.
- Bad, because a job that deletes caches on a schedule needs a token that may write to the actions of the repository, which no workflow holds now, and that token would need a job of its own that runs no code of dependencies, as the tokens that write in the release have (ADR-0030).

## More Information

- The documentation of the action at the commit that the workflows pin, `actions/cache` `55cc8345863c7cc4c66a329aec7e433d2d1c52a9` (v6.1.0): `README.md` ("Cache scopes", "Read-only access", "Cache Limits", "Cache Version"), `tips-and-workarounds.md` ("Update a cache"), `caching-strategies.md`, `restore/README.md`, `save/README.md`, `src/saveImpl.ts`, which skips the save on a hit of the exact key, `src/stateProvider.ts`, which gives the outputs of the restore, and `getCacheVersion` in `dist/restore-only/index.js`.
- The [dependency caching reference](https://docs.github.com/en/actions/reference/workflows-and-actions/dependency-caching) of GitHub: "Cache key matching", "Restrictions for accessing a cache", and "Usage limits and eviction policy". Its key `cache-mode`, which sets the access of a job to the caches, is not used: actionlint 1.7.12, which the repository pins, rejects it. The notices of scheduled runs: [notifications for workflow runs](https://docs.github.com/en/actions/concepts/workflows-and-actions/notifications-for-workflow-runs).
- The trim of the build cache: `src/cmd/go/internal/cache/cache.go` of Go 1.27.4 (`mtimeInterval`, `trimInterval`, `trimLimit`), and `internal/go/cache/cache.go` of golangci-lint 2.15.0. The keys of `jdx/mise-action`: `src/index.ts` and `src/cache-period.ts` at the commit that the workflows pin.
- An experiment on 2026-11-29 confirmed the trim, with Go 1.27.4 on macOS (arm64), in a build cache of its own, and a module that imports `net/http` and `encoding/json`. Each case set the time of every entry, set the last trim to two days before unless the row says otherwise, and then ran the two commands of `make setup` (`make/go.mk`), `go build ./...` and `go test -race -run '^$' ./...`, which need 205 and 220 packages compiled from nothing:

  | Every entry last used | `go build` compiled | `go test -race` compiled |
  |---|---|---|
  | 4 days before | 0 | 0 |
  | 5 days and 30 minutes before | 0 | 0 |
  | 5 days and 1 hour and 30 minutes before | 0 | 220 |
  | 6 days before | 0 | 220 |
  | 6 days before, then set to the present | 0 | 0 |
  | 6 days before, with the last trim an hour before | 0 | 0 |

  The first command uses its own entries, which sets their times, and removes the others when it ends, so the second compiles every package again. The same module built again from a second directory compiled its own two packages again, and none of the standard library.
