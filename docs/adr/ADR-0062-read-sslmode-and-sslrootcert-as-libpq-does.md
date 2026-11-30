---
status: accepted
date: 2026-12-01
---

# ADR-0062: Read sslmode and sslrootcert as libpq does, and verify no server without a root certificate

## Context and Problem Statement

ADR-0021 takes the connection from the environment variables of libpq, so that the settings that a team keeps for `psql` and `pg_dump` serve kortopi too.
The driver (ADR-0025) reads `PGSSLMODE` and `PGSSLROOTCERT`, and the same keywords of a service, but at two points they meant something else in kortopi than in libpq:

- With `sslmode` `verify-ca` or `verify-full`, and no root certificate file, neither one that `PGSSLROOTCERT` names nor the default `~/.postgresql/root.crt`, the driver verified the server against the authorities of the system, and connected when one of them had signed its certificate.
  libpq refuses: `root certificate file ".../root.crt" does not exist`, and says to provide the file, to use `sslrootcert=system`, or to change `sslmode`.
- With `sslrootcert=system`, the driver turned every `sslmode` into `verify-full`, `disable` included.
  libpq, from version 16, allows `system` only with `verify-full`, which becomes the default when no setting gives an `sslmode`, and refuses every other `sslmode`: `weak sslmode "require" may not be used with sslrootcert=system (use "verify-full")`.

The reference described the first point as a difference from libpq.
No decision record held it: it came from the driver.

A pipeline sets `PGSSLMODE=verify-full` once, for the programs of PostgreSQL and for kortopi.
When the root certificate file is missing, as on a new runner or in a container without the home directory, the programs of PostgreSQL stop, and kortopi went on and trusted every authority of the system.
With `verify-full`, it accepted a server whose name any of those authorities had certified.
With `verify-ca`, which checks the chain of the certificate and not the name, it would accept any server whose certificate one of them had signed.

Other settings that make libpq check the server more strictly did nothing in kortopi: the driver does not read `PGSSLCRL`, `PGSSLCRLDIR`, `PGSSLMINPROTOCOLVERSION`, `PGSSLMAXPROTOCOLVERSION`, or `PGREQUIRESSL`, and sends the same keywords of a service to the server as settings of the session, which the server refuses.
And the module with which the driver reads the service file keeps the last of two sections of one service, and the last of two values of one keyword, where libpq keeps the first.

Do the settings of TLS mean in kortopi what they mean in libpq?

## Decision Drivers

- The variables of libpq keep their meaning (ADR-0021): a setting that a pipeline gives once means the same in kortopi and in the programs of PostgreSQL.
- A setting that asks kortopi to verify the server trusts no more than the user named, and a setting that asks for a stricter check is not dropped without a word.
- Settings that kortopi refuses send nothing to the server.
- The error names the file that kortopi looked for, and says what to do.

## Considered Options

- Read sslmode and sslrootcert as libpq does, in the code of kortopi
- Keep what the driver does, and document it
- Change the driver

## Decision Outcome

Chosen option: "Read sslmode and sslrootcert as libpq does, in the code of kortopi", because only then does a setting mean the same in kortopi and in `psql`, and because a missing root certificate file stops the run, as the user who asked for verification expects, instead of widening what it trusts to every authority of the system.

The rules follow libpq 16, 17, and 18 (`fe-connect.c` and `fe-secure-openssl.c`).

What kortopi reads:

- kortopi reads `sslmode`, `sslrootcert`, `sslcrl`, `sslcrldir`, `ssl_min_protocol_version`, and `ssl_max_protocol_version` from the service that `PGSERVICE` names, which wins over the environment, and then from `PGSSLMODE`, `PGSSLROOTCERT`, `PGSSLCRL`, `PGSSLCRLDIR`, `PGSSLMINPROTOCOLVERSION`, and `PGSSLMAXPROTOCOLVERSION`, as libpq does. Without `sslmode`, `PGREQUIRESSL=1` gives `require`. An empty `sslrootcert` names no file.
- Without a file that a setting names, the root certificate file is the default one of libpq: `.postgresql/root.crt` in the home directory, which is `HOME`, or, when `HOME` is not set, the home directory that the user database gives, as the Go runtime reads it; on Windows, `postgresql\root.crt` in the directory that `APPDATA` names. The default certificate revocation list is `root.crl` in the same directory.
- kortopi reads the service file once for a connection, before the driver does, for these settings and for the passwords of ADR-0060, and finds it as the driver does.
- A service file that is not a regular file, such as a pipe that `PGSERVICEFILE=<(...)` of a shell gives, stops the run before anything reads it. The driver would read it again, and find it empty or wait for a writer, so kortopi could not know with which settings the driver connects. This changes a point of ADR-0060, which left such a file to the driver alone: a setup that connected so, as `psql` connects, now stops, and gives the service in a regular file.
- A service file that holds the section of the service more than once, or whose section of the service sets a keyword more than once, stops the run, whatever the keyword, before anything is sent. libpq takes the first section and the first value, and the driver the last of each: `sslmode=verify-full` and then `sslmode=disable` would be a connection without TLS in kortopi, and a refusal in libpq. The error names the file, the service, and the keyword, and no value. This also keeps the passwords of ADR-0060, as `password` and `passfile` of a service, from differing between the two.

What kortopi refuses, before it sends anything:

- With `sslmode` `verify-ca` or `verify-full` and no root certificate file, kortopi stops. The error names the file that kortopi looked for, and says to name the certificate of the authority in `PGSSLROOTCERT`, to set `PGSSLROOTCERT` to `system` with `verify-full`, or to choose an `sslmode` that does not verify the server.
  The rule holds when a host of the list is reached over TCP. Over a Unix socket, which has no TLS, libpq verifies nothing, and neither does kortopi. kortopi decides before it tries any host, so it refuses a list that holds a Unix socket and a host over TCP, such as `PGHOST=/var/run/postgresql,db.example.test`, where libpq connects over the socket when it can.
- `sslrootcert=system` trusts the authorities of the system, with `sslmode` `verify-full`, which is its default. With any other `sslmode`, kortopi stops, also over a Unix socket, as libpq does.
- A certificate revocation list that `sslcrl` or `sslcrldir` names, or the default one when it exists, stops the run when a root certificate file verifies a host over TCP: libpq checks the certificate of the server against the list, and kortopi cannot. With `sslrootcert=system`, libpq reads no list, and kortopi does not stop.
- A version of TLS that libpq does not know, or a minimum above the maximum, stops the run, as in libpq.
- libpq looks for the root certificate file once the server has accepted its request for TLS. kortopi stops before it sends anything, and so before it tries any host: the run fails as with libpq, but where libpq reaches a Unix socket of the list first.

What kortopi gives the driver, and checks:

- kortopi gives the driver the root certificate file that it found, so that the driver looks for none of its own, the `require` of `PGREQUIRESSL`, and the versions of TLS, which it sets in the configuration of TLS of each host. It takes the keywords that the driver would send to the server out of the settings of the session.
- Once the driver has built its configuration, kortopi checks each host over TCP: when kortopi verifies the server, with `verify-ca`, `verify-full`, or `require` with a root certificate file, the configuration must use TLS, verify the server, and hold the authorities of the root certificate file. A configuration that verifies against the authorities of the system, which no setting names, stops the run too. kortopi and the driver read the settings alike, so this holds; the check makes a later difference, as after a change of the driver or of a file between the two reads, stop the run instead of trusting the system, or nothing.
- A root certificate file that the driver cannot read stops the run with an error that names the file and says what is wrong with it.
- The read-only connection of the check after the deletions of an apply (ADR-0048) is made from the settings of the first, and verifies the server as the first does.

What else the driver does with these settings stays, and the reference says it:

- With `sslmode` `require` and a root certificate file, the driver verifies the chain of the certificate of the server, as libpq does, and as `verify-ca` does.
- With `prefer`, the driver verifies nothing. libpq verifies the chain against a root certificate file that exists, and, when the verification fails, connects without TLS.
- With `allow`, the driver and libpq try without TLS first. When they try again with TLS, the driver verifies nothing, where libpq verifies the chain against a root certificate file that exists, and a failed verification fails the connection.
- A root certificate file that a setting names, and that does not exist or cannot be read, stops a run with every `sslmode`, for a host over TCP. So does the default file when it exists and is not PEM or cannot be read, `disable` and `prefer` included. libpq reads the file only when it starts TLS: it goes on without verification when a named file does not exist and the `sslmode` is `require`, `prefer`, or `allow`, and connects with `disable`, or without TLS with `prefer`, when the default file cannot be read.

Other differences from libpq, which this record does not change:

- After the verification of one host of a list fails, kortopi tries the next host, where libpq stops.
- A certificate of the server that names it only in its Common Name is refused by kortopi with `verify-full`, and accepted by `psql`.
- A host name with a trailing dot is accepted by kortopi, and refused by `psql`.
- A root certificate file that holds only an intermediate certificate, or the certificate of the server itself, is accepted by kortopi, and refused by `psql`.
- With `sslsni=0` and `verify-full`, kortopi sends the name of the server in the handshake of TLS, which libpq does not.
- An empty `PGSSLMODE` is unset for kortopi, and an error for `psql`.
- kortopi does not read the service file of the whole system that libpq reads after the one of the user.
- With `HOME` not set, the home directory comes from the user database as the Go runtime reads it, which can differ from what libpq reads, as when the runtime reads the file of the users alone.

### Consequences

- Good, because `PGSSLMODE`, `PGSSLROOTCERT`, and a service mean the same in kortopi and in the programs of PostgreSQL.
- Good, because a missing root certificate file stops a run that asked for verification before it sends anything, with an error that names the file.
- Good, because `system` with an `sslmode` other than `verify-full` is refused, as in libpq, instead of being run as `verify-full`.
- Good, because the versions of TLS and `PGREQUIRESSL` take effect, and a revocation list, which kortopi cannot check, stops the run instead of being dropped.
- Good, because a difference between kortopi and its driver stops the run instead of trusting the authorities of the system.
- Bad, because a setup that relied on the authorities of the system without saying so, with `verify-ca` or `verify-full` and no root certificate file, now stops. Such a setup sets `PGSSLROOTCERT=system` with `PGSSLMODE=verify-full`, or names the certificate of its authority in `PGSSLROOTCERT`. One with `verify-ca` has to move to `verify-full` to use `system`.
- Bad, because a setup with `PGSSLROOTCERT=system` and an `sslmode` other than `verify-full`, which the driver ran as `verify-full`, now stops. It sets `PGSSLMODE` to `verify-full`, or leaves it unset.
- Bad, because a service file that is not a regular file, which connected before, and a service that repeats its section or a keyword, which libpq reads without a word, now stop the run.
- Bad, because a revocation list now stops a run with a root certificate file: such a setup unsets the setting, or moves the default file away, and connects without that check.
- Bad, because with `HOME` not set, kortopi now reads `root.crt` in the home directory of the user database: `require` then verifies the server against it, and such a file that is not PEM or cannot be read stops every `sslmode`.
- Bad, because a list of hosts with a Unix socket and a host over TCP, with `verify-ca` or `verify-full` and no root certificate file, stops, where `psql` connects over the socket.
- Bad, because kortopi reads the service file and looks for the default root certificate file itself, besides the driver, and has to read the same service file as the driver, whose rules it follows for that.
- Bad, because libpq 15 does not know `system`, and reads it as the name of a file. kortopi follows libpq 16 and later.

### Confirmation

- The unit tests in `internal/postgres` confirm the rules: `TestTLSSettings` for each row of a table that follows libpq, with the service file, its repeats, a pipe, `PGREQUIRESSL`, revocation lists, versions of TLS, the home directory of the user database, and Windows, on a system that the test gives; `TestConnConfigTLS` for the files that the driver reads, and the errors of a file that it cannot read; `TestCheckDriver` for a configuration of the driver that does not verify as kortopi decided; `TestApplyToDriver` for the versions of TLS; `TestRefusedTLSSendsNothing` that refused settings send nothing; `TestHostPasswordsOfAPipe` for a service file that is a pipe.
- The integration test `TestTLS` in `internal/postgres` confirms them against a server with TLS of each version whose certificate an authority of the test signs, through a proxy that counts the connections: the authority given, another authority, a certificate for another name, no root certificate, the default file, a service that repeats a keyword, a service file that is not a regular file, the second connection of an apply, also at a server that another authority signed, and, on Linux, `system`.
- `TestCommandOverTLS` and `TestCommandWithoutARootCertificate` in `cmd/kortopi` confirm them for the command.

## Pros and Cons of the Options

### Read sslmode and sslrootcert as libpq does, in the code of kortopi

- Good, because the settings mean what they mean in libpq, whatever the driver does with them.
- Good, because kortopi keeps the driver as it is.
- Bad, because kortopi reads part of the settings a second time, and follows the driver in which service file it reads.

### Keep what the driver does, and document it

- Good, because nothing changes for existing setups.
- Bad, because one setting means two things, and a missing root certificate file widens what kortopi trusts to every authority of the system, without a word.

### Change the driver

- Good, because the settings would be read once.
- Bad, because kortopi would carry a changed copy of the driver, or wait for a change that the driver may not make: its behavior serves other programs, and it lists its differences from libpq.

## More Information

- [SSL support of libpq](https://www.postgresql.org/docs/current/libpq-ssl.html), and the parameters [`sslmode` and `sslrootcert`](https://www.postgresql.org/docs/current/libpq-connect.html#LIBPQ-CONNECT-SSLMODE)
- The rules above were run with `psql` in containers, against a server with TLS and an authority of the test:
  - the rows of `verify-ca`, `verify-full`, `require`, `prefer`, `allow`, `disable`, `system`, the service file, the default file, `HOME` not set, and the files that do not exist or cannot be read, with libpq 15.20, 16.16, and 17.12, whose `psql` the Alpine images of PostgreSQL build with the libpq of their version, and with libpq 18.7, which the Debian images of every version load, whatever the version of their server. libpq 16, 17, and 18 behaved alike; libpq 15 read `system` as the name of a file.
  - the rows of a service that repeats its section or a keyword, `PGREQUIRESSL`, the versions of TLS, and a list of hosts with a Unix socket, with libpq 16.16 and 18.7.
  - the revocation lists, the defaults on Windows, and the other differences from libpq are taken from the source of libpq and from a review of this change, and were not run here.
- The reference for users: [docs/reference/plan.md](../reference/plan.md#verify-the-server)
