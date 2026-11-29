---
status: accepted
date: 2026-11-29
---

# ADR-0061: Save a new cache of CI on every run of main and every day, and only restore it elsewhere

## Context and Problem Statement

The jobs `fast` and `full` of `.github/workflows/ci.yml` restored one cache: the stores of pnpm and uv, the build cache of Go, the cache of golangci-lint, and the module cache of Go.
Its key was `deps-<os>-<hash of the lockfiles>`; the job `coverage` had a cache of the build cache and the module cache under `go-<os>-<hash>` of the same kind.
The action `actions/cache` saves at the end of a job only when the exact key missed: on a hit, it logs `Cache hit occurred on the primary key ..., not saving cache.`
While the lockfiles stayed the same, the cache therefore kept what the first run after their change had left in it.

The go command keeps the build cache small by the times of its files.
It sets the time of an entry when it uses the entry, at most once an hour, and, at most once a day, it removes the entries whose time is more than five days and one hour old.
It runs that trim when a command ends, and `trim.txt` in the cache holds the time of the last one.
golangci-lint 2.15.0 has a copy of the same code with the same limits.
A restore keeps the times of the files, so from five days after the save, the first go command of a job uses its own entries, then removes every other one, and the commands after it compile again.
Issue 87 shows the cost: the cache of `main` was saved on 2026-11-23, and on 2026-11-29 `make check` took 63 to 73 seconds against its budget of 60 with every check passed (27 seconds with a fresh cache), `make setup` 63 seconds for 12, `make check-all` 788 for 464, and `make coverage` 407 for 312.

The caches of GitHub Actions work as follows, by the documentation of GitHub and of the action at the commit that the workflows pin.

- A run restores the caches of its own branch and of the default branch, and a run of a pull request also those of its base branch. A run of a pull request saves into the scope of `refs/pull/<number>/merge`, which only the later runs of that pull request can read.
- A restore searches the scope of the run first, then that of the default branch. In each, it tries the exact key, then the key as a prefix, then each restore key as a prefix, and of the caches that a prefix matches, it takes the one created last.
- A cache never changes. New content needs a new key.
- The caches of a repository may take 10 GB. Above that, GitHub keeps the new cache and evicts caches in the order of their last access, the oldest first. A cache that nothing accessed for seven days goes whatever the total.
- The action has two parts that can be used alone: `actions/cache/restore` restores and saves nothing, and `actions/cache/save` saves, with the key that the output `cache-primary-key` of the restore gives.

On 2026-11-29 the repository held 29 caches of 9.7 GiB in all: the cache of `main` that `fast` saved (441 MiB), copies of it that pull requests saved, one that `full` saved on a pull request (741 MiB), the caches `go-` (376 MiB), and the caches of the tools that `jdx/mise-action` saves (121 to 431 MiB).

How do the caches of CI stay fresh however long the lockfiles stay the same and however long `main` stays quiet, within the size of the caches of the repository and within the rule that a step after the setup of mise calls `make`?

## Decision Drivers

- The time of a job depends neither on the day on which the lockfiles last changed nor on the days since the last push to `main`.
- A pull request reads only caches that a run on `main` saved.
- The caches of the repository stay within their limit without evicting the cache that the next run needs.
- Each step after the checkout and the setup of mise calls `make`, or is an action pinned to a commit (ADR-0004, ADR-0005). A key comes from expressions of the workflow, and no command computes it.

## Considered Options

- A new cache from every run of `main` and from a run every day, which every job restores
- Set the times of the entries after the restore
- One cache for each day, under a key that a `make` target writes
- Keep the key of the lockfiles, and delete the cache of `main` when it goes stale

## Decision Outcome

Chosen option: "A new cache from every run of `main` and from a run every day, which every job restores", because it keeps the trim of the go command and of golangci-lint working as their authors meant, needs no command in a step and no new permission, and bounds the age of the newest cache by a day.

The rules are as follows.

- The key of the cache of `fast` and `full` is `deps-v2-<os>-<hash of the lockfiles>-<id of the run>-<attempt>`, and that of `coverage` is `go-v2-<os>-<hash of mise.lock and the go.sum files>-<id of the run>-<attempt>`. Every part is an expression: `runner.os`, `hashFiles`, `github.run_id`, and `github.run_attempt`.
- The restore keys are the key up to the hash with a hyphen, then the prefix alone (`deps-v2-<os>-`). The key of a run exists only once the run saves it, so a restore takes the newest cache of the same lockfiles, or, on a pull request that changes a lockfile, the newest of any.
- `v2` marks the scheme of these keys. No key of the earlier scheme matches the new restore keys, so a pull request that saved caches of its own under the earlier scheme, whose scope a restore searches first, does not keep restoring them. The price is one start from nothing: the first run of `main` under this scheme finds no cache. Raising the number again starts every cache from nothing.
- Every job restores with `actions/cache/restore`, which saves nothing.
- The last step of `full`, and that of `coverage`, saves with `actions/cache/save` when the ref is `refs/heads/main` and the job was not cancelled, under the key that the restore gives in `cache-primary-key`. No job saves on a pull request.
- A job saves when a check failed. A failed check leaves the caches as good as a passed one, and a check that fails on `main` for days, such as a new advisory whose fix has not waited its three days yet (ADR-0005), must not let the caches go stale. A job that is cancelled, by a newer run of `main`, by hand, or by its timeout, saves nothing.
- `full` saves the cache that `fast` reads, and `fast` saves none. On `main`, `full` runs every check of `make check` and `make check-all` on every file, so its cache holds what `fast` uses, and also the builds that only `full` makes, such as those of the integration tests. One cache for each run of `main` takes less space than one for each of the two jobs. The cache of `full` is larger, which costs `fast` a few seconds more in its restore, a step outside the budget of `make check`.
- CI also runs at 04:13 UTC every day. The run is that of a push to `main`: the same jobs on the last commit of `main`, which save new caches. Once a day, because a run every week would leave seven days between two saves, more than five, and because GitHub can delay or drop a scheduled run when it is busy; a run every day leaves four days for runs that fail to save in a row. The schedule is a trigger of `ci.yml`, not a workflow of its own, so the jobs that save a cache are the jobs that read it, with the same paths and keys.
- A scheduled run has a group of concurrency of its own (`github.event_name` is part of the group), so it neither cancels the run of a push to `main` nor is cancelled by one.
- The newest cache of `main` therefore comes from the last run of `main` that was not cancelled, which the schedule makes at most about a day old, and every entry that this run used is fresh in it.
- Each run of `main` adds a cache from `full` and one from `coverage`, and the total stays at the limit of the repository. A restore always takes the newest cache, so an older cache of `main` is no longer accessed once a newer one exists, and it is the first that GitHub evicts. The newest caches, and the caches of the tools, are accessed by every job of every run.
- The caches of the tools that `jdx/mise-action` saves stay as they are. They hold installed tools, which nothing trims, under a key that changes only with `mise.lock`, the version of mise, or the period of 30 days of the action. A pull request that changes `mise.lock` still saves one of them in its own scope, which GitHub evicts before the caches that every run accesses.
- The other workflows have no cache with this weakness. CodeQL saves no cache of dependencies by default in a workflow of its own (`dependency-caching`), and its job uses only the cache of the tools. The release restores no cache (ADR-0030), and Scorecard uses none.
- ADR-0004 lets the steps that restore the caches stand between the setup of mise and the steps of `make`. This record adds the steps that save them, which are actions pinned to a commit as the restore is (ADR-0005), and run no command of the workflow.
- When every check passed and `make check` is over its budget, `tools/scripts/check.sh` adds to its message that a busy machine or a cold build cache can be the cause, and that in CI the step that restores the caches names the run that saved them.

### Consequences

- Good, because the time of every job depends on the code and the machine, not on the day on which the lockfiles last changed or on the days since the last push to `main`.
- Good, because pull requests no longer save caches of their own beside those of `main`: on 2026-11-29, such caches of five pull requests took 4.1 GiB of the 9.7 GiB. A pull request saves only the caches of the tools, and only when it changes `mise.lock`.
- Good, because the entries that no run uses any more still leave the build cache after five days, so it does not grow with every update of a dependency.
- Good, because the scheduled run checks `main` every day against what changes outside the repository: new advisories (`vuln-go`, `scan-deps`) and remote links.
- Bad, because the caches of the repository stay at their limit, and most saves on `main` make GitHub evict a cache: on a busy day, an older cache of `main` lasts hours, not days.
- Bad, because the scheduled run costs about 20 minutes of runners each day, also when nothing changed: about 12 for `full`, 7 for `coverage`, and 1 for `fast`.
- Bad, because a scheduled run reports the check `check` on the last commit of `main` again, and the gate of a release reads the latest result (ADR-0030): a scheduled run that fails, on a new advisory or on a test that fails now and then, stops the release of that commit until the failed run is run again and passes.
- Bad, because a pull request that changes a lockfile starts every run from the cache of the lockfiles of `main`, since it saves none of its own.
- Bad, because between a push to `main` and the end of its `full`, about 12 minutes, the runs of pull requests restore the cache of the run before it.
- Bad, because the stores of pnpm and uv and the module cache of Go are never trimmed, and each update of a dependency adds to them, as it did under the earlier key. Only a new number in the prefix, such as `deps-v3-`, empties them.
- Bad, because the first run of `main` after the change starts from nothing, so its `fast` can go over the budget once, and so can the runs of pull requests until its `full` has saved.
- Bad, because GitHub turns off the schedule of a public repository after 60 days without activity in it. The caches then go after seven days, and the first runs after that start cold.

### Confirmation

- `make check` runs `lint-actions`, whose actionlint fails when the key of a save names a step that does not exist, and `lint-actions-security` (zizmor), `lint-actions-policy` (ghalint), and `lint-actions-pins` (pinact), each of which fails when the restore or the save is not pinned to a commit.
- Review confirms that every job restores with `actions/cache/restore`, that only `full` and `coverage` save and only on `main`, and that every part of a key is an expression.
- No check can run the workflows before a merge. The first runs after it confirm the rest, in the logs of their steps:
  - The first run on `main`: "Restore the dependency and build caches" prints `Cache not found for input keys: deps-v2-Linux-...`, since no cache of the new scheme exists yet, and the jobs take about the times of issue 87; `fast` can fail on its budget, and a second attempt of it after `full` has saved passes. "Save the dependency and build caches" of `full` prints `Cache saved with key: deps-v2-Linux-<hash>-<id of the run>-1`, and "Save the Go caches" of `coverage` prints `Cache saved with key: go-v2-Linux-...`.
  - The next runs, on `main` and on pull requests: the restore prints `Cache restored from key:` with the key that the last run of `main` saved, and `make setup` takes about 12 to 16 seconds and `make check` about 27 to 45, the times of the runs of 2026-11-29 with a fresh cache.
  - In a run of a pull request, the steps "Save the dependency and build caches" and "Save the Go caches" show as skipped.
  - The first scheduled run, the day after the merge at 04:13 UTC or somewhat later, has the event `schedule`, and its `full` and `coverage` save caches as a push does.
  - `gh cache list` shows new caches only for `refs/heads/main`, under `deps-v2-` and `go-v2-`.

## Pros and Cons of the Options

### A new cache from every run of `main` and from a run every day, which every job restores

- Good, because the keys are expressions, the steps are those of the action that the workflow pins already, and no job needs a new permission.
- Good, because the go command and golangci-lint keep trimming what no run uses.
- Bad, because every run of `main` takes about a gigabyte of the space of the caches, and the scheduled run costs runner time every day.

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

- The documentation of the action at the commit that the workflows pin, `actions/cache` `55cc8345863c7cc4c66a329aec7e433d2d1c52a9` (v6.1.0): `README.md` ("Cache scopes", "Cache Limits"), `tips-and-workarounds.md` ("Update a cache"), `caching-strategies.md`, `restore/README.md`, `save/README.md`, and `src/saveImpl.ts`, which skips the save on a hit of the exact key.
- The [dependency caching reference](https://docs.github.com/en/actions/reference/workflows-and-actions/dependency-caching) of GitHub: "Cache key matching", "Restrictions for accessing a cache", and "Usage limits and eviction policy". Its key `cache-mode`, which sets the access of a job to the caches, is not used: actionlint 1.7.12, which the repository pins, rejects it.
- The trim of the build cache: `src/cmd/go/internal/cache/cache.go` of Go 1.27.4 (`mtimeInterval`, `trimInterval`, `trimLimit`), and `internal/go/cache/cache.go` of golangci-lint 2.15.0.
- An experiment on 2026-11-29 confirmed the trim, with Go 1.27.4 on macOS (arm64), in a build cache of its own, and a module that imports `net/http` and `encoding/json`. Each case set the time of every entry, set the last trim to two days before unless the row says otherwise, and then ran the two commands of `make setup` (`make/go.mk`), `go build ./...` and `go test -race -run '^$' ./...`, which need 205 and 220 packages compiled from nothing:

  | Every entry last used | `go build` compiled | `go test -race` compiled |
  |---|---|---|
  | 4 days before | 0 | 0 |
  | 5 days and 30 minutes before | 0 | 0 |
  | 5 days and 1 hour and 30 minutes before | 0 | 220 |
  | 6 days before | 0 | 220 |
  | 6 days before, then set to the present | 0 | 0 |
  | 6 days before, with the last trim an hour before | 0 | 0 |

  The first command uses its own entries, which sets their times, and removes the others when it ends, so the second compiles every package again.
