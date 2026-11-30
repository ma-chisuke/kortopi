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

Do the settings of TLS mean in kortopi what they mean in libpq?

## Decision Drivers

- The variables of libpq keep their meaning (ADR-0021): a setting that a pipeline gives once means the same in kortopi and in the programs of PostgreSQL.
- A setting that asks kortopi to verify the server trusts no more than the user named.
- Settings that kortopi refuses send nothing to the server.
- The error names the file that kortopi looked for, and says what to do.

## Considered Options

- Read sslmode and sslrootcert as libpq does, in the code of kortopi
- Keep what the driver does, and document it
- Change the driver

## Decision Outcome

Chosen option: "Read sslmode and sslrootcert as libpq does, in the code of kortopi", because only then does a setting mean the same in kortopi and in `psql`, and because a missing root certificate file stops the run, as the user who asked for verification expects, instead of widening what it trusts to every authority of the system.

The rules, which follow libpq 16, 17, and 18 (`fe-connect.c` and `fe-secure-openssl.c`), are as follows.

- kortopi reads `sslmode` and `sslrootcert` from the service that `PGSERVICE` names, which wins over the environment, and then from `PGSSLMODE` and `PGSSLROOTCERT`, as libpq and the driver do. An empty `sslrootcert` names no file.
- Without a file that a setting names, the root certificate file is the default one of libpq: `.postgresql/root.crt` in the home directory, which is `HOME`, or, when `HOME` is not set, the home directory that the user database gives; on Windows, `postgresql\root.crt` in the directory that `APPDATA` names.
- With `sslmode` `verify-ca` or `verify-full` and no root certificate file, kortopi stops before it connects. The error names the file that kortopi looked for, and says to name the certificate of the authority in `PGSSLROOTCERT`, to set `PGSSLROOTCERT` to `system` with `verify-full`, or to choose an `sslmode` that does not verify the server.
  The rule holds for a host over TCP. Over a Unix socket, which has no TLS, libpq verifies nothing, and neither does kortopi.
- `sslrootcert=system` trusts the authorities of the system, with `sslmode` `verify-full`, which is its default. With any other `sslmode`, kortopi stops before it connects, also over a Unix socket.
- kortopi gives the driver the root certificate file that it found, so that the driver looks for none of its own. A root certificate file that the driver cannot read stops the run with an error that names the file and says what is wrong with it.
- libpq looks for the root certificate file once the server has accepted its request for TLS. kortopi stops before it sends anything: the run fails as with libpq, and the server sees no connection.
- The read-only connection of the check after the deletions of an apply (ADR-0048) is made from the settings of the first, and verifies the server as the first does.

What else the driver does with these settings stays, and the reference says it:

- With `sslmode` `require` and a root certificate file, the driver verifies the chain of the certificate of the server, as libpq does, and as `verify-ca` does.
- With `prefer` or `allow`, the driver verifies nothing. libpq verifies the chain against a root certificate file that exists, and, when the verification fails, connects without TLS.
- A root certificate file that a setting names, and that does not exist or cannot be read, stops a run with every `sslmode`, for a host over TCP. libpq reads the file only when it starts TLS, and goes on without verification when it does not exist and the `sslmode` is `require`, `prefer`, or `allow`.

### Consequences

- Good, because `PGSSLMODE`, `PGSSLROOTCERT`, and a service mean the same in kortopi and in the programs of PostgreSQL.
- Good, because a missing root certificate file stops a run that asked for verification before it sends anything, with an error that names the file.
- Good, because `system` with an `sslmode` other than `verify-full` is refused, as in libpq, instead of being run as `verify-full`.
- Bad, because a setup that relied on the authorities of the system without saying so, with `verify-ca` or `verify-full` and no root certificate file, now stops. Such a setup sets `PGSSLROOTCERT=system` with `PGSSLMODE=verify-full`, or names the certificate of its authority in `PGSSLROOTCERT`. One with `verify-ca` has to move to `verify-full` to use `system`.
- Bad, because a setup with `PGSSLROOTCERT=system` and an `sslmode` other than `verify-full`, which the driver ran as `verify-full`, now stops. It sets `PGSSLMODE` to `verify-full`, or leaves it unset.
- Bad, because kortopi reads the service file and looks for the default root certificate file itself, besides the driver, and has to read the same service file as the driver, whose rules it follows for that.
- Bad, because libpq 15 does not know `system`, and reads it as the name of a file. kortopi follows libpq 16 and later.

### Confirmation

- The unit tests in `internal/postgres` confirm the rules: `TestTLSSettings` for each row of a table that follows libpq, with the service file, the home directory of the user database, and Windows, on a system that the test gives; `TestConnConfigTLS` for the files that the driver reads, and the errors of a file that it cannot read; `TestRefusedTLSSendsNothing` that refused settings send nothing.
- The integration test `TestTLS` in `internal/postgres` confirms them against a server with TLS whose certificate an authority of the test signs, through a proxy that counts the connections: the authority given, another authority, a certificate for another name, no root certificate, the default file, the second connection of an apply, and, on Linux, `system`.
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
- `psql` with libpq 15, 16, 17, and 18, each in a container, behaved as the rules above say; libpq 15 read `system` as the name of a file.
- The reference for users: [docs/reference/plan.md](../reference/plan.md#connection-settings)
