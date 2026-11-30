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

- Each host gets the password that libpq gives it, so that a password file that works for `psql` works for kortopi, but for the differences that the consequences list.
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
- Otherwise the driver reads the password file, as before, and takes the password of the first host from it. kortopi then reads the file a second time, once for a connection, when it is a regular file: the file that `passfile` of the service names, or `PGPASSFILE`, or the default of the driver, `~/.pgpass`, or `pgpass.conf` in the directory `postgresql` of `APPDATA` on Windows. A file that cannot be read gives no password, as before.
- A password file that is not a regular file, such as a pipe that `PGPASSFILE=<(...)` of a shell gives, is left to the driver alone: another read would find it empty, or wait for a writer. Every host then gets the one password that the driver took from it, as before. libpq reads none but a regular file. The same holds for a service file that is not a regular file, which kortopi does not open either, and whenever kortopi cannot stat or read the password file or the service file, as one that is gone since the driver read it.
- kortopi finds the service file as the driver does: the file that `PGSERVICEFILE` names, or `~/.pg_service.conf`, or, on Windows, `.pg_service.conf` in the directory `postgresql` of `APPDATA`, and `~/.pg_service.conf` when `APPDATA` is not set, or when that file does not exist and this one does.
- Each host of the list, with its port, the database, and the user, gets the password of the first line that matches them, as libpq reads the file: a line that starts with `#` is a comment; each of the first four fields matches its value exactly, or anything when it is `*` alone; a backslash makes the character after it part of the field; the password is the rest of the line up to a colon that no backslash escapes, without its backslashes, and with its spaces; an empty password is none.
- A host of the list that is empty, and a Unix socket in one of the directories where the driver looks for the socket of a server when no host is given, `/var/run/postgresql`, `/private/tmp`, and `/tmp`, match the host name `localhost`. libpq does so for the one default directory that it was built with, so `psql` of a build whose default is another directory takes the line of `/tmp`, say, where kortopi takes that of `localhost`. A Unix socket in another directory matches that directory, where the driver matched `localhost`.
- kortopi takes the password of each host of the list from the file once, as the connection starts, and keeps those alone, not the file.
- The driver makes the attempts, as before. kortopi follows them: the hosts and their fallbacks in order, for a host name each address that its lookup gives, which kortopi records by the name looked up, and, with `PGTARGETSESSIONATTRS` `prefer-standby`, the attempt that the driver makes again at the end. Each dial with the context of the connect is the next attempt with its address, and the attempt gets the password of its host before the server asks for it. A dial that kortopi cannot place among the attempts gets no password. A cancel request, which the driver dials with a context of its own, also while the next attempt dials, is no attempt.
- An attempt whose password the server refused, when it sent none, says that no password was given; an attempt that sent one does not.
- The second connection of an apply gets the password with which the first connection authenticated.
- The password file is read whatever its permissions are, as the driver read it. libpq ignores a file that the group or others may read, with a warning; kortopi does not, so that a run that works today keeps working.
- The reading of the service file uses the module of the author of the driver that the driver uses for it, `github.com/jackc/pgservicefile`. It was in the binary already, as a dependency of the driver, and is now also a direct dependency of `internal/postgres`, which ADR-0036 allows.

This refines ADR-0025, whose driver reads the password file: kortopi reads it now, and the driver keeps reading the environment variables and the service file.

### Consequences

- Good, because a list of hosts works with the password file that works for `psql`, whichever host answers.
- Good, because the error of a refused password says that no password was given only for a host that had none.
- Good, because the second connection of an apply authenticates as the first, also when a later host of the list connected.
- Good, because a line longer than 64 KiB is read, where the driver could not read the file.
- Bad, because the change is breaking: setups that connected before can fail now, with a list of hosts and with one host alike. The items below say how.
- Bad, because, with a list of hosts, a run that followed the old reference, and wrote the line of the first host alone, now gets no password when a later host answers, and its error says that no password was given. Such a file needs a line for each host, or a line with `*` for the host.
- Bad, because, with a list of hosts, a later host now takes whatever line matches it, which can be a line with `*`, an outdated line, or a line of another port of that host, where it got the password of the first host. Where that password is wrong, the error says that the password authentication failed, not that no password was given, where the run connected before. `psql` fails alike, as in a list of `127.0.0.1` and `localhost` with `PGTARGETSESSIONATTRS=prefer-standby` and an outdated line of `localhost`.
- Bad, because the file is read as libpq reads it, not as the driver did, so a file that relied on the driver changes, also for one host: a space or a tab after the password is part of it, where the driver trimmed it; a line with spaces before the host matches no host, where the driver matched it; a backslash before any character is dropped, so `pa\ss` is `pass`, where the driver kept it; a password with a colon that no backslash escapes ends there and the line is used, where the driver skipped the line; and `#` after a space starts no comment.
- Bad, because a Unix socket in a directory other than the defaults now takes the line of that directory, as in libpq, and no longer the line of `localhost`: a run whose password file holds only the line of `localhost` for such a socket gets no password. Its error says that no password was given.
- Bad, because kortopi maps three directories of sockets to `localhost`, where a build of libpq maps one, so the two can take different lines for a socket in `/tmp`, `/private/tmp`, or `/var/run/postgresql`.
- Bad, because kortopi follows the order of the attempts of the driver, which an update of the driver could change. A test drives the driver against servers that record what each attempt sent, so such a change fails it. Whatever the order, a dial gets the password of a host that has the address that it dials, or none: no password goes to a server of an address that its host does not have.
- Bad, because a password file that is not a regular file still gives the password of the first host to every host.
- Bad, because a password file that the group or others may read is still read, where libpq ignores it.

### Confirmation

- Unit tests in `internal/postgres` confirm the reading of the password file (`TestPasswordFromFile`), the host names of sockets (`TestPassfileHost`), the default files of the driver on Windows and elsewhere (`TestDefaultFiles`), the sources of the passwords for lists of hosts and ports, `PGPASSWORD`, a service that names several hosts, a service that names the password file, the service file of the home directory, and a password file that is gone, that cannot be read, or that is a directory (`TestHostPasswords`), a password file and a service file that are pipes (`TestHostPasswordsOfAPipe`), and the lines of a refused password (`TestAttemptCauses`).
- `TestHostAttemptsThroughTheDriver` drives the driver against fake servers that ask for the password in clear text and record what each connection sent: hosts of several addresses with `sslmode` `prefer` and `allow`, a failed lookup, an address as a host, which the driver looks up too, two hosts of one address, a socket, one host twice with two ports, the attempt again of `prefer-standby`, and a cancel request of the watcher of kortopi and of the close of the driver while the next attempt dials. Two cases call the functions of the configuration directly, without the driver: a dial that kortopi cannot place, which gets no password and shifts no attempt, and one password for every host, for which kortopi wraps no function of the driver.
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
