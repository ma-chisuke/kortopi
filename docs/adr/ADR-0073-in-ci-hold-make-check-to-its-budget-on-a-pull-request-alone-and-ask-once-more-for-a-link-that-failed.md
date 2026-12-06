---
status: accepted
date: 2026-12-06
---

# ADR-0073: In CI, hold `make check` to its time budget on a pull request alone, and ask once more, after a wait, for a link that failed

## Context and Problem Statement

Two checks of `.github/workflows/ci.yml` failed on pushes to `main` that broke nothing, and `main` stayed red until someone ran the failed jobs again.
A red `main` costs more than a red pull request: the release of a commit waits for a green check `check` on it (ADR-0030), and whoever pushes next cannot tell their own failure from this one without reading the log.

The first is the time budget of `make check`, 60 seconds (ADR-0004), in the job `fast`.
The push of `316311b` changed the largest Go packages, `cmd/kortopi` and `internal/postgres`, and its `make check` took 62 seconds with every check passed; the push of `e4f4400`, which changed the same packages, took 63.
The pull request of `316311b` had passed in 43 seconds.
Both runs restored the same kind of cache: the one that the last run of `main` saved, which lacks the builds of the packages that the change touched, since a pull request that does not change the lockfiles saves no cache, and `fast` starts before the `full` of its own run saves one (ADR-0061).
The difference was the runner: `lint-prose-ja`, which uses no Go cache, took 40 seconds on the pull request and 58 on the push.
A second attempt of the push, which restored the cache that the `full` of the same run had saved, passed in 40 seconds.

The second is `lint-links-remote`, which `make check-all` runs in the job `full`.
It asks for every link of the documents, 482 different ones on the push of `9e1e0ee`.
On that push, a page that ADR-0019 links to answered 404 once, and the check failed. The run of its pull request had passed ten minutes earlier, and so did the second attempt of the push, with nothing changed.
The same link failed once more that day on a machine of a developer, with a broken pipe, and passed when run again.

`lychee.toml` sets `max_retries = 2`, and the failure showed that lychee did not ask again.
The source of lychee 0.24.2, the version that `mise.toml` pins, says why.

- `retry_request` of `lychee-lib/src/checker/website.rs` asks again only while `status.should_retry()` holds. The first wait is `retry_wait_time`, 1 second by default, and each wait after it is twice the one before.
- `lychee-lib/src/retry.rs` decides it, and asks again after four kinds of failure:
  - a timeout;
  - a request error that the HTTP library reports as an incomplete message or as canceled;
  - an error of the operating system of the kind `ConnectionReset`, `ConnectionAborted`, or `TimedOut`;
  - a rejected status of 429.
- A status that lychee rejects, such as 404 or 503, carries no error of the HTTP library, so `ErrorKind::should_retry` gives `false` for every such status but 429. A connection that cannot be opened, and a broken pipe, are not asked again either.
- An experiment confirmed it: against a server on 127.0.0.1 that answers 503 once to one path and 404 once to another, then 200, `lychee --max-retries 2` asked for each path once and failed on both.

lychee also has a cache of answers on disk.

- `--cache` reads `.lycheecache` from the current directory before a run and writes it after. The help says "Use request cache stored on disk at `.lycheecache`", and the name is a constant of `lychee-bin/src/config/mod.rs`, with no option for another path.
- `Cache::store` of `lychee-bin/src/cache.rs` skips every answer whose status is an error ("Do not serialize errors to disk. We always want to recheck failing links."), and `Cache::load` drops any error that a file holds. A status of 429, which `lychee.toml` accepts, is written but read back as an error and dropped.
- A run with `--cache` takes a link from the cache, without a request, when the file holds an answer that passed and is younger than `--max-cache-age`, 1 day by default. It asks for every other link, and reports from its inputs as a run without the cache does.

`lint-links` of `make check` runs lychee offline, on the links between the files of the repository, and has neither problem.

How do pushes to `main` stay green when the runner is slow or a site answers an error once, while the budget keeps `make check` fast and a dead link still fails?

## Decision Drivers

- A push to `main` whose checks passed on its pull request does not fail on the speed of its runner or on one bad answer of a site.
- The budget keeps `make check` fast where people and agents wait for it: on their machines, and on the pull requests that they open (ADR-0004).
- A link that is dead still fails `lint-links-remote`, with the report of lychee as before.
- Asking again sends the sites as few requests as it can, and the output says which links were asked for twice.
- After the checkout and the setup of mise, a step calls `make`, and a value that depends on the event comes from an expression of the workflow (ADR-0004, ADR-0061). No new tool, action, or dependency.

## Considered Options

For the budget:

- No budget outside a pull request
- A larger budget everywhere in CI
- `fast` after `full` on `main`

For the links that leave the repository:

- Ask once more, after a wait, for the links that failed
- Check those links only in the files that a change touches, and report the rest from the daily run
- Accept more status codes

## Decision Outcome

Chosen options: "No budget outside a pull request", because every commit of `main` passed the budget on its pull request, and a push to `main` only measures the same change again on another runner; and "Ask once more, after a wait, for the links that failed", because it keeps the report of a dead link as it was, and asks the sites again only for the links that failed, through the cache of the pinned lychee.

The rules for the budget are as follows.

- The step `make check` of the job `fast` sets `CHECK_BUDGET` from the expression `github.event_name == 'pull_request' && '60' || '0'`. A pull request keeps the budget of the Makefile, 60 seconds; a push to `main` and the daily run have none. `tools/scripts/check.sh` already took 0 for no budget, and its summary still gives the time, as in `check: 26 passed, 0 failed in 62s`, without `(budget 60s)`.
- Every commit of `main` arrives through a pull request, since the ruleset requires the check `check`, so the budget measured each commit there. On the daily run, which checks the last commit of `main` again for what changed outside the repository (ADR-0061), a failure on the budget would only stop the release of that commit.
- A pull request can still go over the budget with every check passed: on a slow runner, after a change of a lockfile (ADR-0061), or when its base moved to a commit whose builds no cache holds yet. As before, someone runs the failed job again once `full` has passed. `AGENTS.md` now says so of a pull request alone.
- The workflow passes 60 itself: an empty value would leave `CHECK_BUDGET` empty in the Makefile, and no expression can leave a variable unset. The comment of the step names the Makefile as the source of the number.

The rules for the links are as follows.

- `lint-links-remote` runs `tools/scripts/links-remote.sh` on the Markdown files. The script runs lychee with the options that the target gave it before, `--include-fragments --no-progress --format compact`, and with `--cache`.
- The script removes `.lycheecache`, runs lychee, and passes on its status unless it is 2, the status of lychee for a link that failed. A pass, and an error of lychee itself such as a bad configuration, end the check at once.
- After a status of 2, the script prints that it asks again, waits `LINKS_REMOTE_WAIT` seconds, 30 by default, and runs lychee once more on the same files. The second run takes from the cache every link that passed, but those that answered 429, and asks the sites for the others. It decides the check: a link fails only when it fails both times, with the report of the second run, which names the file, the line, and the status as a single run did.
- The wait is 30 seconds. The retries of lychee itself wait 1 and 2 seconds, for the errors that it asks again after. Thirty seconds is ten times as long, long enough for a site to serve again a page that it answered 404 for once, or for a connection that broke to open again, and short beside the 8 to 12 minutes of `full`. It costs nothing when every link passes, and 30 seconds when one fails. A site that stays down longer is down for the reader as well, and the check reports it.
- `.lycheecache` lives in the root, where lychee runs, from the start of the first run to the end of the script, which removes it when it exits, also on an interrupt. Removing it before the first run keeps a file that a killed run left behind from passing a link. `.gitignore` lists it, so it never becomes a tracked file, and CI saves no cache of the root (ADR-0061), so it is in no saved cache. Two runs of `lint-links-remote` at once in one checkout share it: one can take the passes that the other got shortly before, or ask every site again when the other removed it.
- A check that passes shows only its line (`tools/scripts/task.sh`). So `task.sh` now gives each check a file in `CHECK_NOTE`, and prints what the check wrote there under the line of a check that passed. When the second run passes, the script writes to it the lines of the first report that name a file or a link, so the log of `make check-all` shows which links were asked for twice and passed. When the check fails, its whole output shows both reports.
- `max_retries = 2` stays: it covers the timeouts and broken connections within a run, and the second run covers the rest.
- `lint-links` does not change.

What this refines:

- ADR-0004: "`make check` has a time budget of 60 seconds." It still does, on the machine of a developer and on a pull request; in CI, a push to `main` and the daily run run `make check` without one.
- ADR-0004, in its table: lychee is the tool of `lint-links-remote`, through `tools/scripts/links-remote.sh`, which asks once more for the links that failed. A new target of `make check`, `test-links-remote`, tests that script against a server on 127.0.0.1, so `make check` still uses no network.
- ADR-0004: "`tools/scripts/task.sh`, which prints one line per check and the findings of failed checks only". It also prints the note of a check that passed.
- ADR-0061: "`full` saves the cache that `fast` reads. On `main`, `full` runs every check of `make check` and `make check-all` on every file, so its cache holds what `fast` uses". It holds what the `fast` of the next run uses: the `fast` of the same push starts before `full` saves, and restores the cache of the run before, as its pull request did.
- ADR-0061, on the message of `check.sh` when every check passed and `make check` is over its budget, which names "a busy machine or a cold build cache" as causes: in CI, that message can now come only from a pull request. And the times that its confirmation expects of `make check` on the runs of `main`, 27 to 45 seconds, hold for an ordinary runner; a slow one took 62 to 63.

### Consequences

- Good, because a push to `main` no longer fails on the speed of its runner, and `main` turns red only on a finding.
- Good, because the budget still holds where it guides the work, on the machines of people and agents and on pull requests, and the summary of every run still gives the time.
- Good, because a page that answers an error once no longer fails `full`, while a dead link fails with the report that it had, after the report of the first run.
- Good, because the second run asks the sites only for the links that failed, not for all 482, and the note of the check names the links that passed only the second time, so a site that fails often shows in the logs.
- Bad, because nothing fails when `make check` slows down on `main` alone; a slower check shows on the pull requests after it, and the time of `main` is in its summary, which nobody reads unless they look.
- Bad, because a pull request can still fail on the budget alone, on a slow runner or with new lockfiles, and someone runs `fast` again once `full` has passed, as before.
- Bad, because `lint-links-remote` takes 30 seconds longer when a link fails, in a `make check-all` of a developer as in CI, and a site that is down for longer than the wait still fails the check.
- Bad, because the workflow and the Makefile both hold the number 60.
- Bad, because the retry depends on how lychee 0.24.2 keeps its cache. An update of lychee that wrote errors to the cache, or moved the file, would make the second run fail again at once or leave a file behind. The tests of the script run whenever `mise.toml` changes, since such a change puts every file in scope, and they fail in either case.
- Bad, because `.lycheecache` sits in the root while the check runs, and two runs at once in one checkout share it.
- Bad, because `task.sh` keeps one more file per check, and a check that writes a note makes the output of a passing run longer by those lines.

### Confirmation

- `make check` runs `test-links-remote` (`tools/tests/links_remote_test.sh`) when the script, its test, or `make/docs.mk` is in scope, and always in `fast`, where every file is. The test starts a server on 127.0.0.1 with the pinned Python and checks five cases.
  - A link that passes is asked for once, without a wait or a note.
  - A link that fails once passes, is asked for twice, and is named in the note. A link that passed is not asked for again.
  - A link that fails twice fails the check, with `[404]` and its file in the second report.
  - A `.lycheecache` that an earlier run left behind, in which the link passed, passes nothing.
  - An error of lychee itself fails at once.
- Each case fails without the part of the script that it covers: the second run, `--cache`, the removal before the first run, and the removal at the end.
- `make check-all` runs the self-test. Its case `test-links-remote` checks that the tests fail on a script that asks for each link once. Its case `check (budget)` checks that `make check` without a budget passes, and that its summary ends with the time and holds no `(budget`. Its case `check (note)` checks that a check that passes shows its note and not its output.
- `make check` runs `lint-actions`, `lint-actions-security`, and `lint-actions-policy` on the workflow. Review confirms that the step of `make check` still calls `make` alone, and that `CHECK_BUDGET` comes from an expression of the event.
- No check can run the workflow before a merge. The runs confirm the rest: on a pull request, the summary of `make check` ends with `(budget 60s)`; on a push to `main` and on the daily run, without it. When a link fails once in `full`, the line of `lint-links-remote` says `ok` with a time about 30 seconds longer, and the lines under it name the link.

## Pros and Cons of the Options

### No budget outside a pull request

- Good, because each commit of `main` is measured once, on its pull request, where its author sees the result and can act on it.
- Good, because the step stays a call of `make`, with one expression in its environment.
- Bad, because a change that makes `make check` slow only on `main`, such as a broken cache of `main`, fails nothing.

### A larger budget everywhere in CI

- Good, because one number holds for every event, with no expression.
- Bad, because the budget of a pull request grows with it, and a change that takes `make check` past 60 seconds on the machines of people and agents still passes CI.
- Bad, because no margin covers every runner: the slow runner took `lint-prose-ja` from 40 seconds to 58, which no cache changes.

### `fast` after `full` on `main`

- Good, because `fast` would restore the cache that the `full` of its own run saved, as the second attempt of `316311b` did, in 40 seconds.
- Bad, because `needs` cannot depend on the event, so the workflow would need a second job of `fast` for `main`, and a run of `main` would report its check `check` a minute or two later.
- Bad, because a slow runner can still fail it: on the push of `316311b`, `lint-prose-ja`, which uses no Go cache, took 58 of the 60 seconds.

### Ask once more, after a wait, for the links that failed

- Good, because a dead link fails with the report of lychee, and a link that fails once does not.
- Good, because the cache of lychee keeps only the links that passed, so the second run asks only for the others.
- Bad, because a failing check takes 30 seconds longer, and a cache file sits in the root during the check.

### Check those links only in the files that a change touches, and report the rest from the daily run

- Good, because a push would ask only for the links of its changed files, and a run would send fewer requests.
- Bad, because the daily run still fails on one bad answer, and a failed daily run stops the release of the last commit of `main` (ADR-0061).
- Bad, because a link in a changed file still fails on one bad answer, and `full` would need a scope of its own for one check.

### Accept more status codes

- Good, because it is one line of `lychee.toml`.
- Bad, because a dead page answers 404, so accepting 404 hides what the check exists to find, and a list of the sites that may answer it grows with every site that fails once.

## More Information

- The source of lychee at the tag `lychee-v0.24.2`:
  - `lychee-lib/src/retry.rs` (`RetryExt`, `should_retry_io`)
  - `lychee-lib/src/checker/website.rs` (`retry_request`)
  - `lychee-lib/src/types/status.rs` (`Status::new`, which turns a status that is not accepted into `ErrorKind::RejectedStatusCode`)
  - `lychee-lib/src/types/cache.rs` (`CacheStatus` and how it is read back)
  - `lychee-bin/src/cache.rs` (`Cache::store`, `Cache::load`, `should_ignore`)
  - `lychee-bin/src/main.rs` (`load_cache`, and `ExitCode`, whose `LinkCheckFailure` is 2)
  - `lychee-bin/src/config/mod.rs` (`LYCHEE_CACHE_FILE`)
- The section "Caching" of the `README.md` of lychee, and `lychee --help` of the pinned binary (`--cache`, `--max-retries`, `--retry-wait-time`).
- The runs of GitHub Actions: 47521550726, the push of `316311b`, whose first attempt failed on the budget and whose second passed; 47632698765, the push of `e4f4400`, at 63 seconds; and 47505980869, the push of `9e1e0ee`, whose `full` failed on the 404, after 47505180057, the run of its pull request, which passed.
