---
status: accepted
date: 2026-11-29
---

# ADR-0060: Give each host of a list the password of its own line of the password file

## Context and Problem Statement

`PGHOST` may name several hosts, and `PGPORT` one port for all of them or one for each. libpq tries them in turn, and takes the password of each host from the line of the password file that matches that host, its port, the database, and the user.
The driver of kortopi, which reads the password file for kortopi (ADR-0025), looks up the line of the first host alone, and sends that password, or none, to every host.
Issue 81 reports a run whose first host did not answer: the second host got no password, although the password file held its line, and the error said that no password was given, and to give it in the password file.
The reference of plan documented the limitation, and told users to write the line of the first host, or to use `PGPASSWORD`.

The driver also reads the file otherwise than libpq in some cases: it takes every Unix socket for the host name `localhost`, where libpq does so only for its default directory of sockets, and it skips a line whose password holds a colon that no backslash escapes.

The second connection of an apply (ADR-0048) reaches the address that the first one reached, with the configuration of the first, and so with the password of the first host, also when another host of the list connected.

Which password does each host of a list get?

## Decision Drivers

- Each host gets the password that libpq gives it, so that a password file that works for `psql` works for kortopi.
- A password that the settings give, such as `PGPASSWORD`, still goes to every host, as in libpq.
- The error that says that no password was given is true for the host that it names.
- The second connection of an apply authenticates as the first one did.
- The behavior of the driver for every other setting, such as the order of the attempts and `PGTARGETSESSIONATTRS`, stays.

## Considered Options

- Read the password file as libpq does, and give each attempt of the driver the password of its host
- Connect to each host on its own, with a configuration of its own
- Keep the behavior, and document it

## Decision Outcome

Chosen option: "Read the password file as libpq does, and give each attempt of the driver the password of its host", because it gives each host the password of libpq while the driver keeps making the attempts, in its order and with its rules.

The rules are as follows.

- A password that the settings give goes to every host, and the password file is not read: `PGPASSWORD`, or `password` of the service that `PGSERVICE` names, which wins over it.
- Otherwise kortopi reads the password file once for a connection: the file that `passfile` of the service names, or `PGPASSFILE`, or `~/.pgpass`, as the driver chooses it. A file that cannot be read gives no password, as before.
- Each host of the list, with its port, the database, and the user, gets the password of the first line that matches them, as libpq reads the file: a line that starts with `#` is a comment; each of the first four fields matches its value exactly, or anything when it is `*` alone; a backslash makes the character after it part of the field; the password is the rest of the line up to a colon that no backslash escapes, without its backslashes; an empty password is none.
- A host of the list that is empty, and a Unix socket in a directory where the driver looks for the socket of a server when no host is given, `/var/run/postgresql`, `/private/tmp`, or `/tmp`, match the host name `localhost`, as libpq matches its default directory of sockets. A Unix socket in another directory matches that directory, where the driver matched `localhost`.
- The driver makes the attempts, as before. kortopi follows them: the hosts and their fallbacks in order, for a host name each address that its lookup gives, and, with `PGTARGETSESSIONATTRS` `prefer-standby`, the attempt that the driver makes again at the end. Each attempt gets the password of its host before the server asks for it.
- An attempt whose password the server refused, when its host had none, says that no password was given; an attempt of a host that had one does not.
- The second connection of an apply gets the password with which the first connection authenticated.
- The password file is read whatever its permissions are, as the driver read it. libpq ignores a file that the group or others may read; kortopi does not, so that a run that works today keeps working.
- The reading of the service file uses the module of the author of the driver that the driver uses for it, `github.com/jackc/pgservicefile`. It was in the binary already, as a dependency of the driver, and is now also a direct dependency of `internal/postgres`, which ADR-0036 allows.

This refines ADR-0025, whose driver reads the password file: kortopi reads it now, and the driver keeps reading the environment variables and the service file.

### Consequences

- Good, because a list of hosts works with the password file that works for `psql`, whichever host answers.
- Good, because the error of a refused password says that no password was given only for a host that had none.
- Good, because the second connection of an apply authenticates as the first, also when a later host of the list connected.
- Bad, because a Unix socket in a directory other than the defaults now takes the line of that directory, as in libpq, and no longer the line of `localhost`: a run whose password file holds only the line of `localhost` for such a socket gets no password. Its error says that no password was given.
- Bad, because kortopi follows the order of the attempts of the driver, which an update of the driver could change. The tests of the attempts of several hosts catch such a change.
- Bad, because a password file that the group or others may read is still read, where libpq ignores it.

### Confirmation

- Unit tests in `internal/postgres` confirm the reading of the password file (`TestPasswordFromFile`), the host names of sockets (`TestPassfileHost`), the sources of the passwords for lists of hosts and ports, `PGPASSWORD`, a service that names several hosts, and a service that names the password file (`TestHostPasswords`), the password of each attempt in the order of the driver (`TestHostAttempts`), and the lines of a refused password (`TestAttemptCauses`).
- Integration tests against PostgreSQL 15 to 18 in `make check-all`, which set the environment and run one after the other (ADR-0052): `TestPasswordOfEachHost` in `internal/postgres` connects through a list of two hosts and through a list of two ports, with the line of each, with `PGPASSWORD`, through a service, and with no line for the host that answers; `TestPasswordOfEachHostInAnApply` in `cmd/kortopi` applies deletions through a list of hosts, whose second connection authenticates with the password of the host that answered.

## Pros and Cons of the Options

### Read the password file as libpq does, and give each attempt of the driver the password of its host

- Good, because the driver keeps its rules for the attempts, for TLS, and for the kind of server.
- Bad, because kortopi follows how the driver orders its attempts.

### Connect to each host on its own, with a configuration of its own

- Good, because each configuration would hold the password of its host, without following the attempts of the driver.
- Bad, because kortopi would make the rules of a list itself: the end of the attempts on a refused password, the attempt again of a server that is not of the preferred kind, and one error of all the attempts.

### Keep the behavior, and document it

- Good, because nothing changes.
- Bad, because a list of hosts fails on the host that answers, with an error that says that no password was given, although the password file holds its line.

## More Information

- [The password file](https://www.postgresql.org/docs/current/libpq-pgpass.html) and [multiple hosts](https://www.postgresql.org/docs/current/libpq-connect.html#LIBPQ-MULTIPLE-HOSTS) in the documentation of libpq
- The reference for users: [docs/reference/plan.md](../reference/plan.md#connection-settings)
