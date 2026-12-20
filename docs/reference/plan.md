# kortopi plan

`kortopi plan` reads the declaration, compares it with the database, and prints the rows that each table would gain, change, and lose.
A plan changes no table of the database.

The files that it reads are described in [Declaration files](declaration.md), and how it decides that two values are equal in [How values are compared](comparison.md).

## Usage

`kortopi help plan` prints this help:

```text
usage: kortopi plan [flags]

Show how the database differs from the declaration: the rows that each
table would gain, change, and lose. A plan changes no table of the
database.

flags:
  --dir <path>      the data directory, which holds the declaration and
                    kortopi.toml (default: the current directory)
  --schema <name>   plan only the tables of this schema; repeat the flag for
                    more schemas
  --format <name>   text (the default), or sql: print the plan as SQL
                    statements that run as they are
  --exit-code       exit with status 2 when the plan is not empty
  --no-pending      fail on a table or a column that the database lacks,
                    instead of showing it as waiting for the schema change
  --lock-timeout <duration>
                    stop when a statement waits longer than this for a lock
                    that another session holds, such as 10s, 500ms, or
                    1m30s (default: the lock_timeout of the session)
  --host <host>     the host of the database server
  --port <port>     the port of the database server
  --user <user>     the user to connect as
  --dbname <name>   the database to connect to

The connection comes from the environment variables of libpq, such as
PGHOST, PGPORT, PGUSER, PGDATABASE, PGPASSWORD, PGSSLMODE, and PGSERVICE,
and from the password file. The flags --host, --port, --user, and --dbname
override them. There is no flag for the password.

exit status:
  0   the plan was made (with --exit-code: there is nothing to apply)
  1   the plan failed
  2   with --exit-code only: the plan is not empty
```

`--schema` narrows the plan to the declared tables of the named schemas.
A named schema that declares no table is an error, so a misspelled name cannot narrow the plan to nothing.
The settings in `kortopi.toml` are still checked against every declared table, also those of the schemas that `--schema` leaves out.
A plan cannot be narrowed to one table: `--table` is a flag of `kortopi export`, and a plan rejects it with a hint to use `--schema`.

`--format sql` prints the plan as SQL statements instead of text ([Print the plan as SQL](#print-the-plan-as-sql)).

`--no-pending` makes every declared table and column that the database lacks an error, for a run in which the schema is applied already ([Tables and columns that wait for a schema change](#tables-and-columns-that-wait-for-a-schema-change)).

`--lock-timeout` limits the waits for a lock that another session holds ([Wait for a lock](#wait-for-a-lock)).

`kortopi plan --help` and `kortopi plan -h` print the same help on standard output.

kortopi takes no argument other than flags: write the data directory as `--dir data`.

## Connect to the database

The connection comes from the environment variables of libpq, the same that `psql` reads, and from the password file (`~/.pgpass`, or the file that `PGPASSFILE` names) and the service file (`PGSERVICE`).
The flags `--host`, `--port`, `--user`, and `--dbname` override the variables.

```sh
export PGHOST=db.example.test PGUSER=planner PGDATABASE=app
kortopi plan --dir data
```

There is no flag for the password, so that it never appears in the arguments of a process.
Give it in `PGPASSWORD`, in the password file, or in the service file.

kortopi needs the name of the database. Unlike `psql`, it does not take the name of the user for it ([ADR-0032](../adr/ADR-0032-require-the-name-of-the-database.md)): without `--dbname`, `PGDATABASE`, or `dbname` in the service, it stops before it connects.

```text
kortopi: the name of the database is missing: give it with --dbname or in PGDATABASE, or as dbname in the service that PGSERVICE names
```

`--host`, `--user`, and `--dbname`, and the variables `PGHOST`, `PGUSER`, and `PGDATABASE`, take a name, not a connection string: a value that holds `://` or `=` is an error.
Such a value could hold a password, and libpq would read it as a name and repeat it in the error of a failed connection.
The error does not repeat the value:

```text
kortopi: invalid value for flag --dbname: it takes only the name of the database, not a connection string: give the other settings in the environment variables of libpq, such as PGHOST and PGPASSWORD
kortopi: the database of the connection looks like a connection string, which may hold a password: give only the name of the database, in PGDATABASE or --dbname, and the other settings in their own environment variables of libpq
```

No error of a flag repeats the value that was typed.

A variable that the driver cannot read is named, and its value is not repeated:

```text
kortopi: read the connection settings: the port is not a number from 1 to 65535: correct PGPORT, or the port of the service that PGSERVICE names
kortopi: read the connection settings: the SSL mode is not one that libpq knows: set PGSSLMODE, or sslmode in the service that PGSERVICE names, to disable, allow, prefer, require, verify-ca, or verify-full
```

A connection that fails stops the plan, with one error: a line that names the database and the user, and an indented line for each attempt to connect, with the cause that the driver gives.

```text
kortopi: cannot connect to database "app" as user "app":
kortopi:   127.0.0.1:5432 (127.0.0.1): failed SASL auth: FATAL: password authentication failed for user "app" (SQLSTATE 28P01)
```

- The driver makes an attempt for each address of each host, and with `sslmode` `prefer`, the default, tries TLS first and then a host without it. When the settings allow an attempt without TLS, a refusal of TLS is left out if a later attempt to the same host failed for another reason, because that attempt gives the cause. With `sslmode` `require`, every refusal of TLS stays. An attempt that repeats an earlier one is left out.
- When the server refuses the password and no password was given, in `PGPASSWORD`, in the password file, or in the service, the line of that attempt ends with `: no password was given: give it in PGPASSWORD, or in the password file, ~/.pgpass or the file that PGPASSFILE names`. The server answers a missing password and a wrong one alike, so without that ending, the password was given and is wrong, or the user cannot log in with it.
- An attempt that the connect timeout ended, whose error ends with `context deadline exceeded`, the deadline of the attempt that passed, says so, with the time, the setting that gave it, and what to check. A timeout of another kind, as of the system when it gives up a TCP connect that gets no answer, says no more than the error of the driver.
  Without a service, the setting is `PGCONNECT_TIMEOUT`. With the service that `PGSERVICE` names, which wins over the environment, it is `connect_timeout` of the service, or either of the two when `PGCONNECT_TIMEOUT` holds the same time.
  An attempt that did not reach the server, a `dial error`, says to check the server, the host and the port, and the network:

  ```text
  kortopi: cannot connect to database "app" as user "planner":
  kortopi:   192.0.2.1:5432 (192.0.2.1): dial error: timeout: context deadline exceeded: the attempt to reach the server did not end within 3s, the time that PGCONNECT_TIMEOUT allows: check that the server runs at this host and port, and that the network lets kortopi reach it, or allow more time with PGCONNECT_TIMEOUT
  ```

  An attempt that reached the server and did not see the session start, as one that ends with `failed to receive message`, says instead:

  ```text
  a connection was made, but the server did not finish the start of the session within 3s, the time that PGCONNECT_TIMEOUT allows: check that this host and port are those of the server, that the server, or a connection pooler in front of it, is not too busy to take a new connection, and that its authentication answers, or allow more time with PGCONNECT_TIMEOUT
  ```

  An attempt gets a time of its own, unless it goes to the address of the attempt just before it, whose time it then shares: so does, with `sslmode` `prefer`, the default, the attempt without TLS that follows the one with TLS to a host of one address. To a host of several addresses, the driver tries each with TLS, and then each without it, each attempt with the whole time.
  When an attempt uses up the time that it shares, as with a server that takes the connection and does not answer, the one that follows fails at once, and its line says so instead:

  ```text
  the attempts to this address share the 3s that PGCONNECT_TIMEOUT allows, and an earlier attempt to this address used them up, so this one had no time left
  ```

### Connection settings

Besides the host, the port, the user, the database, and the password, kortopi takes these variables of libpq, which its driver reads, but for the settings of TLS that kortopi reads itself ([Verify the server](#verify-the-server)):

| Variable | Use |
|---|---|
| `PGPASSFILE` | The password file, `~/.pgpass` by default, with a line for each host, port, database, and user. |
| `PGSERVICE`, `PGSERVICEFILE` | A service of the service file, `~/.pg_service.conf` by default, or `postgresql\.pg_service.conf` in the directory of the application data of the user on Windows, which may hold every setting of the connection ([Verify the server](#verify-the-server)). |
| `PGSSLMODE` | `disable`, `allow`, `prefer` (the default), `require`, `verify-ca`, or `verify-full` ([Verify the server](#verify-the-server)). |
| `PGSSLROOTCERT` | The root certificate file: the certificate of the authority that must have signed the certificate of the server, `~/.postgresql/root.crt` by default, or `postgresql\root.crt` in the directory of the application data of the user on Windows. `system` trusts the authorities of the system instead, with `verify-full` only. `verify-ca` and `verify-full` need a root certificate file, as in libpq. |
| `PGSSLCERT`, `PGSSLKEY` | The certificate and the key of the client. |
| `PGSSLCRL`, `PGSSLCRLDIR` | A certificate revocation list, which kortopi cannot check: with a root certificate file, it stops instead, also on a list that does not exist. |
| `PGSSLMINPROTOCOLVERSION`, `PGSSLMAXPROTOCOLVERSION` | The lowest and the highest version of TLS: `TLSv1`, `TLSv1.1`, `TLSv1.2`, or `TLSv1.3`. The lowest is `TLSv1.2` when it is unset. |
| `PGSSLNEGOTIATION` | `postgres`, the default, or `direct`, in lower case, which goes with `require`, `verify-ca`, or `verify-full` only, as in libpq 17 and later. |
| `PGREQUIRESSL` | A value that starts with `1` stands for `sslmode` `require` when neither `PGSSLMODE` nor the service sets an `sslmode`. |
| `PGCONNECT_TIMEOUT` | The longest time, in seconds, that an attempt to connect may take. Without it, an attempt waits as long as the operating system lets it: an attempt to an address that answered nothing ended after about 150 seconds in a test, on macOS and in a Linux container alike. Set it for a run that no one watches, such as to 10. |
| `PGTARGETSESSIONATTRS` | The kind of server to keep, among the hosts of a list: `read-write` or `primary` for the primary, which a plan and an apply need, `standby` or `prefer-standby` for a standby, which an export can read ([kortopi export](export.md#export-from-a-standby)), and `read-only`, as in libpq. `any`, the default, keeps the first server that accepts the connection. |
| `PGAPPNAME` | The `application_name` of the session, which `pg_stat_activity` shows: `kortopi` by default. |
| `PGOPTIONS` | Settings of the session, written as `-c name=value`, such as `-c statement_timeout=5min`. Behind a connection pooler in transaction mode, only those that the pooler passes on, as below. |
| `PGTZ` | The `TimeZone` of the session, such as `Asia/Tokyo`, as `-c TimeZone=Asia/Tokyo` in `PGOPTIONS` gives it. Behind a connection pooler in transaction mode, only when the pooler passes it on, as below. |

kortopi stops before it connects when `PGHOSTADDR` or `PGREQUIREPEER` is set to a value, or `PGGSSENCMODE` to another value than `disable` and `prefer`: its driver reads none of them, and kortopi would connect to another server than libpq, without the check of the user that the server of a socket runs as, or without the encryption of GSS that libpq requires. Name the host in `PGHOST`, and unset the others. In a service, a keyword of libpq that neither kortopi nor its driver uses, such as `hostaddr`, `requirepeer`, or `gssencmode`, stops kortopi too ([Verify the server](#verify-the-server)). `PGLOADBALANCEHOSTS`, `PGKRBSRVNAME`, `PGGSSLIB`, `PGGSSDELEGATION`, and `PGSSLCOMPRESSION` change nothing. Nor does `PGDATESTYLE`, which the driver does not read: give the `DateStyle` of the session in `PGOPTIONS` instead, as `-c DateStyle=ISO,DMY`.

The password file holds a line `host:port:database:user:password` for each server, as for libpq ([The password file](https://www.postgresql.org/docs/current/libpq-pgpass.html)), and kortopi reads it as libpq does, but where this list says otherwise:

- Each host gets the password of the first line that matches the host, the port, the database, and the user of the connection. `*` alone matches anything. A backslash makes the character after it part of the field, as a colon or a backslash, and is dropped, so `pa\ss` is `pass`. A line that starts with `#` is a comment, but not one that starts with a space.
- The password is the rest of the line up to a colon that no backslash escapes, spaces and tabs included. A line with spaces before the host matches no host.
- No host, and a Unix socket in `/var/run/postgresql`, `/private/tmp`, or `/tmp`, the directories where kortopi looks for the socket of a server when no host is given, match the host `localhost`. A socket in another directory matches that directory. libpq maps only the one default directory that it was built with, so `psql` can take the line of `/tmp` where kortopi takes that of `localhost`.
- A password in `PGPASSWORD`, or in the service, wins over the file, which is then not read.
- Only a regular file gives each host its own line, as libpq reads none but a regular file. A password file that is not one, such as a pipe of `PGPASSFILE=<(...)`, gives the password of the line of the first host to every host, and so does a file that kortopi cannot read when it starts to connect. A service file that is not a regular file stops kortopi ([Verify the server](#verify-the-server)).
- Unlike libpq, which ignores a password file that the group or others may read, with a warning, kortopi reads it.

These rules are new in this version: before, the driver of kortopi read the file in its own way, and a file that worked then can give another password, or none, now. In an existing file, check a space or a tab after a password, which is now part of it; spaces before a host, which now make the line match no host; a backslash before a character other than a colon or a backslash, which is now dropped; and a colon in a password that no backslash escapes, which now ends the password. With a list of hosts, check which line each later host matches, as below.

A setting in `PGOPTIONS` or `PGTZ` does not change a setting that kortopi pins ([How values are compared](comparison.md#the-settings-of-the-session)).
kortopi pins them inside its transaction, after the session has started, so `-c TimeZone=Asia/Tokyo` or `-c search_path=app` changes nothing in a plan.
An apply reads and compares in the pinned settings too, but writes with the settings of the session, those of `PGOPTIONS` and `PGTZ` included ([kortopi apply](apply.md#the-settings-of-the-writes)).

`PGHOST` may name several hosts, separated by commas, and `PGPORT` one port for all of them, or one for each, in the same order.
kortopi tries the hosts in turn, and keeps the first server that accepts the connection and is of the kind that `PGTARGETSESSIONATTRS` names:

```sh
export PGHOST=db1.example.test,db2.example.test PGTARGETSESSIONATTRS=read-write PGCONNECT_TIMEOUT=10
kortopi apply --dir data
```

- A host that answers nothing holds up the hosts after it until `PGCONNECT_TIMEOUT` ends the attempt, or, without it, as long as the operating system lets the attempt wait.
- A server of another kind fails its attempt, and the error of a run that finds none names the reason for each host, such as `ValidateConnect failed: server is not in hot standby mode`.
- Each host of the list, with its port, gets the password of its own line of the password file, as in libpq, also the hosts and the ports of a service. A password in `PGPASSWORD`, or in the service, goes to every host. Before, the line of the first host gave its password to every host: a password file that holds that line alone gives no password to a later host now, and a later host takes whatever line matches it, a line with `*`, an outdated line, or a line of another port, so a wrong password there fails the authentication where the run connected before. Write a line for each host, or one with `*` for the host, with the password of that server.
- When the server refuses the authentication of a host that got no password, the line of that attempt says that no password was given; a host that got a wrong one gets no such ending.

Behind a connection pooler in transaction mode, a start-up parameter of a connection, such as a setting of `PGOPTIONS` or `PGTZ`, reaches the session only when the pooler passes it on.
One pooler set `TimeZone`, `DateStyle`, and `search_path` from them again for each client, and refused `extra_float_digits`, so that the run could not connect. As its settings choose, a pooler can also drop such a parameter without a word.
The settings of a session in general do not hold there, because each transaction may run on another server connection.
What kortopi sets itself is local to each of its transactions, so it holds there: the pinned settings, and the lock timeout of `--lock-timeout`.
A setting of the role, `ALTER ROLE ... SET`, reaches the server connections that the pooler opens after it, for every session of the role.
Outside a transaction, the pooler can hand the server connection to another client at the end of each round trip, and send statements of its own on it, so kortopi sends each of its statements outside a transaction in one round trip ([ADR-0072](../adr/ADR-0072-send-each-statement-outside-a-transaction-in-one-round-trip-and-read-the-severity-that-a-pooler-sends.md)).

The connect timeout bounds the connection to what kortopi reaches, which behind a connection pooler is the pooler.
A connection pooler can accept the start of a session while the server behind it is down, as one did that held the parameters of the server from an earlier server connection.
The run then waits at its first statement, the start of its transaction, for a server connection of the pool, prints the line of a wait after 5 seconds, and stops at the limit of the pooler on that wait, which was 120 seconds by default in a test ([A wait for the database, and an error that did not come from PostgreSQL](#a-wait-for-the-database-and-an-error-that-did-not-come-from-postgresql)).
Right after the server is back, such a pooler can still refuse a run with the failure that it kept.
A pooler that holds no parameters of the server makes the start of the session wait instead, until the connect timeout ends the attempt.

kortopi probes an idle connection after 10 seconds, every 5 seconds, and drops it after 4 probes without an answer, so it notices a host that no longer answers, or a network that is cut, after about 30 seconds of silence, also while it waits for the answer of a commit.
The error of the step then says that the connection to the server was lost ([A wait for the database, and an error that did not come from PostgreSQL](#a-wait-for-the-database-and-an-error-that-did-not-come-from-postgresql)).
The operating system of the host answers the probes, not the server: a server or a connection pooler whose process hangs while its host runs keeps the connection answering, and only a time limit of the job ends such a run.
The probes go only on a connection with no data that waits for the server to acknowledge it: when the cut comes just after kortopi sent a statement or `COMMIT`, before the server acknowledged it, the wait is left to the retransmissions of TCP, which can take many minutes. The second interrupt ends that wait too.
A service file can change this with the settings of libpq for it, which have no environment variables: `keepalives=0` turns the probes off, and `keepalives_idle`, `keepalives_interval`, and `keepalives_count` set the idle time in seconds, the interval in seconds, and the number of probes, where 0, or a negative value, keeps the value of the system, as in libpq.
These probes tell kortopi that the server is gone. What the server keeps of a session whose client is gone is in [Run kortopi from scripts](automation.md#a-run-that-breaks-off).

### A wait for the database, and an error that did not come from PostgreSQL

A step of the opening of a run that has had no answer from the database for 5 seconds prints one line on standard error, once, and the run goes on waiting:

```text
kortopi: still waiting for database "app" to answer the start of the transaction of the plan, after 5s: behind a connection pooler, this is the wait for a server connection of its pool
```

- The steps are the start of the session, from the first connection that reaches the host, and the start of the transaction of a plan, an export, or an apply. The start of the transaction of an apply is its first statement, which also reads the settings of its session ([kortopi apply](apply.md#the-settings-of-the-writes)). An apply has one more step: the start of the transaction in which it waits for another apply ([kortopi apply](apply.md#two-applies-at-once)). The second connection of an apply that deletes has its own ([kortopi apply](apply.md#what-an-apply-needs)).
- Behind a connection pooler in transaction mode, these steps wait for a server connection of the pool while every one is in use, and the pooler does not tell kortopi so: the line says what the wait is there. The line of the start of a session says `this can be the wait`, as that step also waits for the authentication. A server that is slow to answer gets the line too, and so does a run whose pooler accepted the start of its session while the server is down ([Connection settings](#connection-settings)).
- The line is no error: the run goes on, and the line changes neither the exit status nor the last line of standard error. It never comes after the step has its answer or has failed, nor after an interrupt ([Run kortopi from scripts](automation.md#what-a-script-can-rely-on)).

A connection pooler, or anything else between kortopi and the server, can end a run with an error message of its own, as at a limit on the time of a query or on the wait for a server connection.
PostgreSQL names the file, the line, and the routine of its source in each error message that it sends, and such a message names none of them ([ADR-0070](../adr/ADR-0070-tell-an-error-that-did-not-come-from-postgresql-and-say-when-a-run-waits-behind-a-connection-pooler.md)).
kortopi tells it apart so, and gives it this advice in place of the advice of its SQLSTATE, also on the line of an attempt to connect:

```text
kortopi: begin the transaction of the plan: FATAL: query_wait_timeout (SQLSTATE 08P01): the error did not come from PostgreSQL but from something between kortopi and the server, such as a connection pooler: read it as an error of that thing, such as one of its limits on the time of a query or on the wait for a server connection of a pool
```

A message of severity `FATAL` ends the session, as one of PostgreSQL does, so kortopi gives it as it came, with the advice, and says nothing of a lost connection.
Such a message from something between does not say that the session on the server ended: that session may go on with its statement and its locks, and when the transaction was open, a line after the error says so ([kortopi apply](apply.md#a-session-that-may-still-run-on-the-server)).
PostgreSQL sends the severity twice: in the language of the server, and in a field that it never translates, from PostgreSQL 9.6 on, which kortopi reads.
A pooler can send the first alone, as one did with its `FATAL`, and kortopi then reads that one ([ADR-0072](../adr/ADR-0072-send-each-statement-outside-a-transaction-in-one-round-trip-and-read-the-severity-that-a-pooler-sends.md)).
The error of a write gives the message without its severity and its SQLSTATE, as it gives an error of PostgreSQL:

```text
kortopi: update table m.status: query timeout: the error did not come from PostgreSQL but from something between kortopi and the server, such as a connection pooler: read it as an error of that thing, such as one of its limits on the time of a query or on the wait for a server connection of a pool
```

A pooler can also send a message whose severity is `ERROR`, and then close the connection.
The driver of kortopi then loses the message in the answer to a statement in the simple protocol, to a batch, to `COPY`, and to the parse of a statement: it reads on for the end of the answer, and returns the error of that read in its place, such as `unexpected EOF`.
Once a statement in the extended protocol has run, as every query of kortopi that returns rows, with or without parameters, the driver returns the message itself, after the connection has closed.
kortopi keeps the error message that came last before the connection was lost, and gives it in place of the error of the driver; a message that the driver returned on a closed connection is that message too. kortopi then says that the connection was lost after the message, and last, where to look: the advice above when the message did not come from PostgreSQL, once, also for the error of a write, which gives it right after the message otherwise ([ADR-0071](../adr/ADR-0071-say-that-the-connection-was-lost-with-the-error-message-before-and-give-the-start-of-the-transaction-with-the-pid.md)):

```text
kortopi: update table m.status: ERROR: query timeout (SQLSTATE 08P01): the connection to the server was lost after this error message, before the end of the answer: the error did not come from PostgreSQL but from something between kortopi and the server, such as a connection pooler: read it as an error of that thing, such as one of its limits on the time of a query or on the wait for a server connection of a pool
```

A connection that was lost without an error message, as when a pooler closes it without one, or the network is cut, says so after the error of the driver, and where to look for the cause:

```text
kortopi: update table m.status: conn closed: the connection to the server was lost before the answer came, and no error message said why: look for the cause in the server, in the network, and in anything between kortopi and the server, such as a connection pooler
```

- kortopi takes an error message for the one before the loss only when no other message began after it, so that it is part of the answer that was in progress. A message that came with the end of its answer was the error of its statement already, also when a later statement of the step, as a read for the advice of a failed write, found the connection closed: the step gives that error with its advice, and says nothing of the loss. A message longer than 64 KiB is not kept; those of PostgreSQL hold a few hundred bytes.
- A statement that kortopi did not send, as one meant for a connection that had already closed, gets the error of the driver alone, and so do an interrupt and a bound of kortopi, which keep their own errors. Such a statement, as the rollback to the savepoint in which kortopi runs a step, adds no line after the step that lost the connection. A message whose severity is `FATAL` says itself why the session ended: kortopi gives it, with the advice above when it did not come from PostgreSQL, and does not say that the connection was lost. An error of kortopi's own side after which the driver closes the connection, as a write of `kortopi export` to a disk that is full, is given as it is, and says nothing of the connection either.
- No step goes on from an error message after which the connection closed, as from an answer: the read of a sequence that the role may not read, or that finds no row, as for a sequence that another session dropped, and the read right before the commit of an apply that the server refuses, go on only while the connection is open, and say the loss otherwise.
- An error of a write that is no error message of PostgreSQL names the write as a whole, such as `update table m.status`, and not a statement of its batch, since the answers that came do not tell which statement failed.
- An apply before its commit still ends with `kortopi: nothing was changed`. An error message so kept in answer to the commit is the answer of the commit, and a commit whose connection was lost without one has an outcome that is not known ([kortopi apply](apply.md#read-the-output)). A commit that kortopi did not send, because the connection had closed before it, changed nothing.
- A connection that closed while the transaction of the run was open, before PostgreSQL said that the session ended, leaves the session to the server, which may run its statement on, with its locks: a line after the error says so, and gives the statement that ends the session, for a plan, an export, and an apply, and an apply and an export print it before the line of their outcome ([kortopi apply](apply.md#a-session-that-may-still-run-on-the-server)).

### Verify the server

kortopi reads the settings of TLS as libpq 16 and later does, so that they mean the same as for `psql` ([ADR-0062](../adr/ADR-0062-read-sslmode-and-sslrootcert-as-libpq-does.md)): `PGSSLMODE`, `PGSSLROOTCERT`, `PGSSLCRL`, `PGSSLCRLDIR`, `PGSSLMINPROTOCOLVERSION`, `PGSSLMAXPROTOCOLVERSION`, and `PGSSLNEGOTIATION`, and their keywords in the service, which win over them.
When neither `PGSSLMODE` nor the service sets an `sslmode`, a value of `PGREQUIRESSL` that starts with `1` gives `require`. kortopi ignored `PGREQUIRESSL` before: now a server without TLS fails, and with a default root certificate file, the chain of the certificate of the server is verified.
`verify-ca` checks that an authority of the root certificate file signed the certificate of the server, and `verify-full` checks the name of the server too.

With `verify-ca` or `verify-full` and no root certificate file, neither one that `PGSSLROOTCERT` names nor the default one, kortopi stops before it connects, and names the file that it looked for:

```text
kortopi: read the connection settings: sslmode verify-full verifies the certificate of the server against a root certificate, and root certificate file "/home/deployer/.postgresql/root.crt" does not exist, nor does PGSSLROOTCERT name another: name the certificate of the authority that signed the certificate of the server in PGSSLROOTCERT, or set PGSSLROOTCERT to system to trust the authorities of the system, which needs sslmode verify-full, or set PGSSLMODE to a mode that does not verify the server
```

- The default file is in the home directory, `HOME`, or, when `HOME` is not set, the home directory that the user database gives. On Windows, it is in `postgresql` in the directory of the application data of the user, which kortopi takes from `APPDATA`, where libpq asks the system for it.
- Over a Unix socket, which has no TLS, nothing is verified, and no root certificate file is needed. kortopi decides before it tries any host, so a list of hosts that holds a Unix socket and a host over TCP, such as `PGHOST=/var/run/postgresql,db.example.test`, stops, where `psql` connects over the socket.
- A setup that relied on the authorities of the system without naming them, which kortopi trusted then, sets `PGSSLROOTCERT=system` with `PGSSLMODE=verify-full`.

`PGSSLROOTCERT=system` trusts the authorities of the system. It goes with `verify-full` only, which it makes the default when no setting gives an `sslmode`. With any other `sslmode`, kortopi stops before it connects:

```text
kortopi: read the connection settings: PGSSLROOTCERT is system, which trusts the authorities of the system, and libpq allows that only with sslmode verify-full, but PGSSLMODE is "require": set PGSSLMODE to verify-full, or name the certificate of the authority that signed the certificate of the server in PGSSLROOTCERT instead
```

`PGSSLNEGOTIATION` takes `postgres` or `direct`, which libpq 17 and later compare exactly: another value, such as `Direct`, stops kortopi before it connects, where its driver took it for `postgres`. `direct` goes with `require`, `verify-ca`, or `verify-full` only, as in libpq 17 and later: with another `sslmode`, or none, kortopi stops before it connects, where it connected before, with `allow` and `disable` without TLS. With `direct`, kortopi stops the handshake of TLS when the server does not select the protocol `postgresql`, before it sends anything, as libpq 17 and later do. libpq 15 and 16 do not know the setting.

kortopi cannot check the certificate of the server against a certificate revocation list. With a root certificate file and a host over TCP, a list that `PGSSLCRL` or `PGSSLCRLDIR` names, also one that does not exist, or the default `root.crl` next to the default root certificate file when it exists, stops kortopi before it connects. libpq checks the server against a list that it can load, and ignores one that does not exist. This stops a run that never set an `sslmode` too: the default `prefer`, with both `~/.postgresql/root.crt` and `~/.postgresql/root.crl` there. Unset the setting, or move the file away, to connect without that check.

`PGSSLMINPROTOCOLVERSION` and `PGSSLMAXPROTOCOLVERSION` take `TLSv1`, `TLSv1.1`, `TLSv1.2`, or `TLSv1.3`, in any case, and bound the versions of TLS of the connection, as in libpq. The lowest is `TLSv1.2` when no setting gives one, as libpq takes it. kortopi takes an empty `PGSSLMINPROTOCOLVERSION` for an unset one, where libpq sets no lowest, and a service gives no empty one. kortopi ignored them before: now a value that libpq does not know stops the run, and so does a lowest above the highest, as `PGSSLMAXPROTOCOLVERSION=TLSv1.1` alone, and a bound that the server cannot meet fails the handshake.

The service file:

- kortopi reads the service file once for a connection, before its driver, for these settings and for the passwords. A service file that is not a regular file, such as a pipe of `PGSERVICEFILE=<(...)`, stops kortopi before anything reads it, where `psql` connects: give the service in a regular file. On Windows, the file `.pg_service.conf` in the home directory, which the driver reads when there is none in the directory of the application data of the user, and which libpq never reads, stops kortopi too: move it to `%APPDATA%\postgresql\.pg_service.conf`, or name it in `PGSERVICEFILE`. kortopi opens the service file, the password file, and the default root certificate file at their paths as given, as the system does: outside Windows, a symbolic link followed by `..` leads to the parent of the target of the link, and on Windows, which resolves `..` in the text of the path, to the directory of the link.
- kortopi accepts only a plain service file, for which it knows no difference between libpq and its driver. It reads the file line by line, as libpq does, without the white space of the C locale at both ends of a line, and stops before it connects, with an error that names the file and the line, and no value, on:
  - anywhere in the file: a control byte other than tab, line feed, and carriage return, such as a NUL byte, or 0x1A, at which libpq ends the file on Windows; a line that starts with a byte of 0x80 or above; and a line that starts with `[` and is not `[name]` alone, such as `[local] # for the laptop`;
  - a line of 1023 bytes or more, counting its end of line, up to the end of the section of the service, which libpq refuses too;
  - a second section of the service;
  - in the section of the service: a line that starts with `ldap`; a line without `=`; white space before the `=`, as in `host = db.example.test`, which libpq takes for a part of the keyword; a line that sets `service`; a keyword that libpq 18 does not know, which libpq compares exactly, such as `SSLMODE`, `database`, or a setting of the server such as `search_path`; a keyword of libpq that neither kortopi nor its driver uses, such as `hostaddr`, `requirepeer`, or `gssencmode`, which the driver would send to the server as a setting of the session; and a keyword without a value, which libpq takes over the environment.

  ```text
  kortopi: read the connection settings: line 3 of service "deploy" in the service file "/home/deployer/.pg_service.conf" sets a keyword that libpq 18 does not know, which libpq refuses: write a keyword of libpq, which libpq compares exactly, in lower case, or remove the line
  ```

- kortopi also reads the file as its driver does, which keeps the last value of a keyword and trims the white space around it, where libpq keeps the first value and the white space. When the two give a keyword of the service different values, as for a value that ends with a no-break space pasted after a password, kortopi stops, and names the keyword, and no value:

  ```text
  kortopi: read the connection settings: libpq and the driver of kortopi read the value of sslmode in service "deploy" of the service file "/home/deployer/.pg_service.conf" differently: set each keyword once, and write its value right after the =, without white space around it
  ```

- These rules are new: a service file that the driver of kortopi read before, and that is not plain, stops a run now. kortopi knows the keywords of libpq 18, so a keyword that a later libpq adds stops a run until a release of kortopi knows it.

With the other modes:

- `require` with a root certificate file, one that `PGSSLROOTCERT` names or the default one, accepts only a server whose certificate an authority of the file signed, as `verify-ca` does, and as in libpq.
- `prefer` verifies nothing. libpq verifies the server against a root certificate file that exists, and connects without TLS when the verification fails.
- `allow` tries without TLS first, as libpq does, and verifies nothing when it tries again with TLS. libpq then verifies the server against a root certificate file that exists, and a failed verification fails the connection.
- A root certificate file that `PGSSLROOTCERT` names and that does not exist or cannot be read stops kortopi with every `sslmode`, for a host over TCP. So does the default one when it exists and is not PEM or cannot be read, `disable` and `prefer` included. libpq reads the file only to verify the server: it goes on without a named file that does not exist with `require`, `prefer`, and `allow`, and connects with `disable`, or without TLS with `prefer`, when the default file cannot be read.

The second connection of an apply, which reads for the check after the deletions, is made with the same settings, and verifies the server as the first does ([kortopi apply](apply.md#what-an-apply-needs)).
kortopi gives its driver the `sslmode` and the root certificate file that it decided, and then checks, for each host over TCP, that what the driver built uses TLS, with the verification of Go on, or with a check of the certificate of the driver's own, when kortopi verifies the server; with `verify-full`, the verification of Go with the name of the host; and authorities of its own, which it does not compare with those of the file.

Other differences from libpq:

- After the verification of one host of a list fails, kortopi tries the next host, where libpq stops.
- A certificate of the server that names it only in its Common Name is refused with `verify-full`, and a host name with a trailing dot accepted, the other way round from `psql`.
- A root certificate file that holds only an intermediate certificate, or the certificate of the server when an authority signed it, is accepted, where `psql` refuses it; both accept the certificate of a server that signs itself.
- With `sslsni=0` and `verify-full`, kortopi sends the name of the server in the handshake of TLS.
- An empty `PGSSLMODE` is unset for kortopi, where `psql` stops on it.
- An empty `PGSERVICE` is unset for kortopi, which reads no service, where libpq looks for a section with an empty name and stops without one.
- An empty `PGSERVICEFILE` is unset for kortopi, which reads the default service file, where libpq stops, as on a file that does not exist.
- An empty `PGSSLNEGOTIATION` is unset for kortopi, where libpq 17 and later stop on it.
- An empty `PGGSSENCMODE` is unset for kortopi, and an error for libpq.
- An empty `PGSSLMINPROTOCOLVERSION` is unset for kortopi, which takes `TLSv1.2` as the lowest version, where libpq sets no lowest.
- `tcp_user_timeout` in a service goes to the server as a setting of the session, which sets the timeout of the socket of the server, where libpq sets that of its own socket.
- A line before any section, or a line without `=` in another service, which libpq does not read, stops kortopi with the error of the module of its driver, where `psql` connects; so does a line of 64 KiB or more, not counting its end of line, after the section of the service.
- libpq trims the white space of the locale of its process at the ends of a line, which on some systems holds bytes of characters such as U+00A0; kortopi trims that of the C locale alone, so a value that ends with such a byte can differ.
- kortopi does not read the service file of the whole system, `pg_service.conf` in `PGSYSCONFDIR`, which libpq reads when the service file of the user lacks the service, or when the user has no default service file: kortopi then stops. A `PGSERVICEFILE` that does not exist stops libpq too.
- With `HOME` not set, libpq reads the service file in the home directory that the user database gives; kortopi and its driver read none, and stop on a service.
- On Windows, libpq reads the service file in text mode, and counts the end of a line as one byte: a line of 1021 bytes and CR LF is read by libpq, and refused by kortopi.
- The default service file and password file are those of the driver, whose paths are a clean of `HOME/.pg_service.conf` and `HOME/.pgpass`; libpq opens the paths as written, which lead elsewhere outside Windows when `HOME` holds a symbolic link followed by `..`.
- With `PGGSSENCMODE=prefer`, which is also the default of libpq built with GSSAPI, libpq encrypts with GSS when it has a credential cache and the server accepts, where kortopi never encrypts with GSS.
- The authorities of `PGSSLROOTCERT=system` can differ: libpq loads the default certificate paths that it was built with, and Go, on macOS and Windows, asks the verifier of the platform, unless `SSL_CERT_FILE` or `SSL_CERT_DIR` is set.

### Wait for a lock

A plan, an apply, and an export wait while another session holds a lock on a table that they read or write, such as a schema change that runs `ALTER TABLE`, or on rows that an apply updates or deletes.
A schema change that they waited for can change the table that they then read: they stop when it did ([A schema change during a run](#a-schema-change-during-a-run)).
Without a lock timeout, they wait without limit, and without a word.
`--lock-timeout` gives the run one, as a duration such as `10s`, `500ms`, or `1m30s`, from `1ms` to `24h`:

```sh
kortopi apply --dir data --lock-timeout 10s
```

kortopi sets `lock_timeout` to it at the start of each of its transactions, local to the transaction, so it holds for every wait of the run, in a plan, an export, and every phase of an apply, the writes and the commit included, and behind a connection pooler in transaction mode too.
Without the flag, the `lock_timeout` of the session holds, as the server, the database, the role, or `PGOPTIONS` set it.

When the wait reaches the limit, the run stops, nothing is changed, and the error says what happened, and which limit ended it:

```text
kortopi: create the temporary table of table facility.room_types: ERROR: canceling statement due to lock timeout (SQLSTATE 55P03): another session holds a lock on a table or on rows that the plan needs, and the plan waited for it as long as --lock-timeout 10s allows: nothing was changed: run the plan again once that session has released the lock
```

A limit that the session set says `as long as lock_timeout of the session allows`, and adds `or allow the wait more time with --lock-timeout`.
`statement_timeout` of the session ends a statement that runs too long, for whatever reason, a wait for a lock among them. The error then says that the statement was cancelled, by `statement_timeout` or by another session, and names no flag: kortopi has no flag for it.
Give every run at deploy time a lock timeout, where a run that waits holds up the deployment ([Run kortopi from scripts](automation.md#at-deploy-time)).

After a statement of an apply fails, the apply rolls its transaction back, and then reads what tells the cause of the error, such as the table that a foreign key references when the key refused the write ([A schema change during a run](#a-schema-change-during-a-run)).
The lock timeout of the transaction no longer holds then, so these reads take no lock on a table: a lock that another session holds on a table or a partition of it does not hold them up.
A lock on a system catalog can, for 2 seconds at most for each read, the rollback before it included, and an interrupt ends them at once ([kortopi apply](apply.md#a-row-that-refers-to-a-row-that-does-not-exist)).
Most failures get one such read. A deletion that a foreign key of a declared table refuses gets two, of the action of the key and of the referenced table, so such a lock can hold up the apply for 4 seconds then.

### A schema change during a run

A plan, an apply, and an export take their snapshot with the first query of their transaction, and read every table in it. The `SHOW` statements with which an apply begins its transaction take none ([kortopi apply](apply.md#the-settings-of-the-writes)).
They take no lock on a declared table until they read it, after they have read the catalogs.
A schema change that another session commits in between is seen by the read, and not by the snapshot.
A change that gives the table new storage, as the forms of `ALTER TABLE` that rewrite a table, such as `ALTER COLUMN ... TYPE`, and `TRUNCATE` do, makes the table look empty to a transaction whose snapshot predates it: PostgreSQL calls these commands not MVCC-safe.

So right after kortopi first reads the rows of a table, it checks that the table is the one of its snapshot, and stops when another session, after the snapshot:

- rewrote or truncated the table, or a partition of it;
- dropped or renamed the table, or replaced it with another table of the same name;
- attached or detached a partition of it, or created or dropped one.

```text
kortopi: another session rewrote or truncated table geo.postal_codes after the plan began, so what the plan read from the table may not be what it holds: nothing was changed: run the plan again, and make schema changes before a run of kortopi, not during one
```

The run exits with status 1, also with `--exit-code`, because a table that a schema change emptied for the run is no drift: a plan prints no plan, an apply writes nothing, and an export writes no file.
Run it again once the schema change has committed.

kortopi checks the declared tables of the run, and the tables that the deletions reach through foreign keys, which a plan reads to count what the deletions also do ([What the deletions also do](#what-the-deletions-also-do)), each right after its first read.
It checks the declared tables with rows to delete again after it follows the foreign keys, which reads them again.
The check of the values of `on_insert`, which comes before, names a declared table in a statement that reads none of its rows, in a savepoint that it rolls back, which gives back the lock of the statement: the first read of the rows is the one that the check follows.

Once a run has read a table, it holds a lock on it until it ends.
The changes that give the table new storage or a new identity wait for that lock: the forms of `ALTER TABLE` that rewrite a table, `TRUNCATE`, `VACUUM FULL`, `CLUSTER`, `DROP TABLE`, `ALTER TABLE ... RENAME`, and `DETACH PARTITION` without `CONCURRENTLY`. So the check sees every such change.
`ATTACH PARTITION` does not wait for it, and `DETACH PARTITION ... CONCURRENTLY` marks the partition without waiting for it (below).
The statements that ran before an attach did not read the rows of the partition, and the last check does not see an attach that comes after it.
An apply reads the table again in its writes and in its check before the commit, which find the rows of such a partition as rows that the plan did not show ([kortopi apply](apply.md#the-check-before-the-commit)).

`DETACH PARTITION ... CONCURRENTLY` marks the partition pending detach and commits, then waits for the transactions that hold a lock on the partitioned table, then for those that hold one on the partition, and then removes the partition.
It does not wait for a transaction that holds neither lock, whatever its snapshot.
A run holds a lock on the partitions of a declared table from its read of the catalogs on, and on any table that it reads from its first read of it.
So a detach that begins during a run, once the run holds such a lock, waits for the run: the run reads the table as its snapshot shows it, partition included, and the detach finishes once the run has ended.
A detach that begins after the snapshot of a run, before the run holds such a lock, does not wait: it removes the partition, and the check above stops the run with `another session detached or dropped a partition of table ...`, as for a detach without `CONCURRENTLY`.
A detach that is cancelled or interrupted while it waits leaves the partition pending detach until `ALTER TABLE ... DETACH PARTITION ... FINALIZE`: PostgreSQL leaves the partition out of the table, while the catalogs still hold it as a partition.
A run whose snapshot shows a partition of a table that it reads pending detach stops, whichever table it reads it through, a declared table or a table that the deletions reach:

```text
kortopi: partition app.regions_us of table app.regions is pending detach: a DETACH PARTITION ... CONCURRENTLY was cancelled or failed, or has not finished yet, and PostgreSQL leaves the rows of the partition out of table app.regions, while the catalogs still hold it as a partition: nothing was changed: finish the detach with ALTER TABLE "app"."regions" DETACH PARTITION "app"."regions_us" FINALIZE, unless it still runs, and run the plan again
```

Finish the detach with the statement that the error gives, unless the detach still runs, and run again; attach the partition again afterwards if the table should keep its rows.
A partition pending detach that the declaration names itself is a table of its own, which a run reads and writes as any other.

A read that fails is checked too, as a read of a column whose type another session changed, or of a table that it dropped, can fail.
When the table changed, the error gives the error of the read first, and then the change, as what the failure may come from: it starts as the error of the read, and continues so:

```text
, and another session rewrote or truncated table geo.postal_codes after the plan began, so the failure may come from that change
```

An apply also checks a table that a foreign key references when the key refuses a write of the apply, also at the commit for a key deferred to it.
The apply does not read that table itself, but the check of the key reads it in the snapshot, so a table that another session rewrote after the snapshot looks empty to it, and the key refuses a reference to a row that the table holds.
The error then names the change before the error of PostgreSQL, without the advice to declare the referenced row:

```text
kortopi: another session rewrote or truncated table m.country after the apply began, and foreign key "city_country_fkey" of table m.city references table m.country, so the check of the key may not have seen its rows: run the apply again, and make schema changes before a run of kortopi, not during one: insert into table m.city: insert or update on table "city" violates foreign key constraint "city_country_fkey" (detail: Key (country)=(FR) is not present in table "country".) (constraint: city_country_fkey)
kortopi: nothing was changed
```

The apply reads the referenced table after the failed transaction has ended, so the read takes no lock on a table, and ends within 2 seconds, and at an interrupt ([Wait for a lock](#wait-for-a-lock)).
When it cannot read the table, the error of the write keeps its advice, which goes on so:

```text
; or another session rewrote, truncated, or replaced table m.country, which the key references, or changed its partitions, after the apply began, so the check of the key may not have seen its rows, which kortopi could not rule out, as it could not read the table after the failure: if so, run the apply again, and make schema changes before a run of kortopi, not during one
```

A partition of the referenced table pending detach is no change: PostgreSQL leaves it out of the table, and the apply does too ([kortopi apply](apply.md#a-row-that-refers-to-a-row-that-does-not-exist)).

A table that another session dropped after the snapshot and before the run reads the catalogs stops the run as it reads them, as does a table that the deletions reach through foreign keys:

```text
kortopi: another session dropped or replaced table geo.postal_codes while the plan read the catalogs: nothing was changed: run the plan again, and make schema changes before a run of kortopi, not during one
```

`VACUUM FULL`, `CLUSTER`, and `ALTER TABLE ... SET TABLESPACE` give a table new storage too, but keep its rows: the run read what the table holds.
kortopi cannot tell them apart from a rewrite in the catalogs, and stops after them as well.

kortopi does not check what leaves the storage of a table as it is:

- A column of a declared table, declared or not, dropped after the snapshot and before the run reads the catalogs stops the run as it reads them, as a dropped table does, and the error names the column: `another session dropped column "lat" of table geo.postal_codes while the plan read the catalogs`.
- A column that the run reads, a declared column of a plan or an apply, or a column that an export writes, dropped or renamed after the run read the catalogs, while the run waited for the lock of the change at its first read of the table, makes the read fail. The error says that another session changed the column:

  ```text
  kortopi: create the temporary table of table geo.postal_codes: ERROR: column s.lat does not exist (SQLSTATE 42703): another session dropped or renamed a column of table geo.postal_codes after the plan began, which the catalogs that the plan read still show: nothing was changed: run the plan again, and make schema changes before a run of kortopi, not during one
  ```

  When the check after that read finds that another session replaced the table, its error says so in the place of the column, since the new table may lack it. A column that the run does not read, dropped after the run read the catalogs, changes nothing.

- A declared column added after the snapshot is shown as known after the schema is applied, as the snapshot holds the table ([Tables and columns that wait for a schema change](#tables-and-columns-that-wait-for-a-schema-change)), and gives status 2 with `--exit-code`.

Make schema changes before a run of kortopi, not during one.
In a deployment, apply the schema first and the rows second, one after the other ([kortopi apply](apply.md#in-a-deployment)). A scheduled drift check that meets a schema change fails with status 1, and passes on its next run ([Run kortopi from scripts](automation.md#a-scheduled-drift-check)).

## What the session needs

A plan loads the declared rows into temporary tables, so its session must be able to write, and it reads every declared table.
Before it loads a table, kortopi checks in the catalogs, in this order:

1. The server is not a standby, the transaction is not read-only, and the role has `TEMPORARY` on the database. kortopi checks this once, for the first table that it loads.
2. The role has `USAGE` on the schema of the table.
3. The role may read every declared column that the table has, and every column of `on_insert` in `kortopi.toml`, whose type the plan reads to check its value: `SELECT` on the table, or `SELECT` on those columns alone. kortopi checks the columns of `on_insert` before it reads any of their values.
4. Row-level security does not apply to the role on the table: the table has none enabled, or the role has `BYPASSRLS`, or the role owns a table that does not force row-level security.

PostgreSQL itself checks that the role may connect, with `CONNECT` on the database, and grants `CONNECT` and `TEMPORARY` to `PUBLIC` by default.
To show where an apply would move the sequence of an identity or `serial` column that it writes values into, a plan reads the sequence, with `SELECT` on it and `USAGE` on its schema; without them, the line of the sequence says so, and the plan goes on ([Sequences](#sequences)). The line also says when the role may not make the move: a walk with `nextval` needs `USAGE` or `UPDATE` on the sequence, and a `setval` needs `UPDATE`.
A table that waits for a schema change needs none of these, except that a CSV file of such a table is counted in a temporary table, which needs the first.

For a role that does nothing but plan:

```sql
GRANT CONNECT, TEMPORARY ON DATABASE app TO planner;
GRANT USAGE ON SCHEMA facility TO planner;
GRANT SELECT ON facility.room_types, facility.rooms TO planner;
-- or only the declared columns:
GRANT SELECT (code, name, capacity) ON facility.room_types TO planner;
```

The declared columns are enough for a table that has no rows to delete, or whose rows to delete nothing references.
A table that references rows to delete, a declared table among them and a table that references itself, needs `SELECT` on the whole table, as [What the deletions also do](#what-the-deletions-also-do) says.

Each check that fails stops the plan with its own error, which names what is missing and what to grant:

```text
kortopi: cannot create temporary tables in database "app", because the role lacks the TEMPORARY privilege on the database: a plan needs a session that can write, on the primary, with the TEMPORARY privilege on the database
kortopi: a plan needs USAGE on schema "facility" and SELECT on table facility.room_types, and the role "planner" lacks USAGE on the schema: grant the role USAGE on the schema and SELECT on the table, or narrow the plan with --schema to the schemas that the role may use
kortopi: a plan needs SELECT on table facility.room_types, and the role "planner" lacks it: grant the role SELECT on the table
kortopi: a plan needs SELECT on table facility.room_types, and the role "planner" may not read its column "capacity": grant the role SELECT on the table
kortopi: table facility.room_types has row-level security, so the role "planner" sees only the rows that its policies allow, and a plan would take the others for missing rows: plan as a role with BYPASSRLS, or as the owner of the table if the table does not force row-level security
```

The first error says "because the server is a standby" or "because the transaction is read-only" when that is the reason.
A plan cannot run against a read replica, and an apply cannot either; an export can ([kortopi export](export.md#export-from-a-standby)).

Row-level security is an error because a plan would see only the rows that the policies allow.
The rows that they hide would look missing: the plan would show them as rows to insert, and never as rows to update or to delete.
The session also pins `row_security` off, so a query that a policy would filter fails instead of returning fewer rows.

To count what the deletions do to other rows, a plan also reads the tables that reference the rows to delete, and the tables that reference the rows that a cascade deletes, at every depth ([What the deletions also do](#what-the-deletions-also-do)).
Where the role lacks `USAGE` on the schema of such a table or `SELECT` on the table, or where row-level security applies to it, the plan says that it could not count what the deletions do there, and goes on.
`SELECT` on the columns of the foreign key alone is not enough, because the plan reads the identities of the rows, which no privilege on columns covers.

In the database, a plan does the following and nothing else:

- It opens one connection, with `application_name` set to `kortopi` unless `PGAPPNAME` sets another.
- It runs everything in one transaction at the isolation level `REPEATABLE READ`, so all tables are compared against one snapshot, and rolls the transaction back at the end. With `--lock-timeout`, the transaction starts with `SET LOCAL lock_timeout`.
- It pins the settings that change how values are read ([How values are compared](comparison.md#the-settings-of-the-session)).
- For each value of `on_insert` of a table that exists, before it loads any row, it creates a temporary table of that column alone inside a savepoint, inserts the value into it, and rolls the savepoint back ([Values that only an insert sets](#values-that-only-an-insert-sets)).
- For each declared table, it creates a temporary table inside a savepoint, loads the declared rows into it, and compares them with the real table. The temporary tables stay until the plan ends, because the effect of the deletions reads the declared rows of every table.
- When rows are to be deleted, it follows the foreign keys that reference them with queries, and keeps the rows that it reaches, by their identities, in one more temporary table. It deletes no row.
- For a column with a sequence that its rows to insert or to update write values into, it reads the largest value of the column and where the sequence stands. It calls neither `nextval` nor `setval`.
- When it has rows to write, it reads from the catalogs the triggers, the rules, and the event triggers that its run can fire, without a lock ([The triggers that a run can fire](#the-triggers-that-a-run-can-fire)).
- It reads an ordinary table with `ONLY`, so the rows of a table that inherits from it are not counted, and a partitioned table as a whole. A view, a foreign table, or a sequence under a declared name is an error.

PostgreSQL takes the creation of each temporary table for a DDL command, such as `CREATE TABLE AS` of a table `pg_temp.kortopi_1`, so an event trigger on DDL commands, such as one `ON ddl_command_end`, fires for it, in the session of the plan, with its role.
A function of such a trigger that does what the role may not do fails the plan, with the error of PostgreSQL and a hint that names the event triggers that can fire for the command, each with its event:

```text
kortopi: create the temporary table of table billing.payment_methods: ERROR: permission denied for table ddl_log (SQLSTATE 42501) (hint: the event triggers on DDL commands fire for the temporary tables of a run, and these can fire for CREATE TABLE AS: log_ddl (ddl_command_end))
```

The hint names, by name, the event triggers that are enabled for a session whose `session_replication_role` is `origin`, whose event the command raises, and that have no tags or the tag of the command.
The commands are `CREATE TABLE AS`, for the temporary tables of the declared rows, the values of `on_insert`, and the rows that an apply picks to write, `CREATE TABLE`, for the table of the effect of the deletions and for the text of the declared rows whose relative times kortopi checks, and `DROP TABLE`, for that table of text, which raises `sql_drop` too.
The hint says `can fire`: kortopi does not know whether one of them made the command fail, so it names them also where the command failed for another cause.
Where none can fire, or where the read of the event triggers fails, the error of PostgreSQL comes alone.
An apply whose pick fails in the same way reads them after the rollback of its transaction, and gives the same hint, before the advice of the error.

What the function writes is rolled back with the plan, and commits with an apply, which creates its temporary tables in the same way.
Let the role do what the function does, or let the function leave the temporary tables of the session alone.
A plan that writes names such event triggers ([The triggers that a run can fire](#the-triggers-that-a-run-can-fire)).

Press Ctrl-C to stop a plan, or send it SIGTERM.
kortopi asks the server to cancel the statement that runs, rolls the transaction back, closes the connection, and exits with status 1:

```text
kortopi: interrupted: the plan was stopped, and the database is as it was
```

When the server does not confirm within 5 seconds that the session ended, a line follows that says that its statement may still run and hold its locks, and how to find it in `pg_stat_activity` and end it, as for an apply ([kortopi apply](apply.md#interrupt-an-apply)).
A second interrupt ends that wait at once.

### One role for each schema

An application with one schema for each context often has an owner role and a runtime role for each schema, and no role that may use every schema.
Run kortopi then once for each schema, as a role of that schema, with `--schema`:

```sh
PGUSER=facility_owner kortopi plan --dir data --schema facility
PGUSER=notification_owner kortopi plan --dir data --schema notification
```

- `--schema` narrows the run to the declared tables of the schema, so the role needs privileges on that schema alone. The settings in `kortopi.toml` are still checked against every declared table.
- A plan runs as any role of the schema that has what [this section](#what-the-session-needs) lists, such as the runtime role with `SELECT` on the declared tables. An apply runs as a role that may also write the declared tables, usually the owner ([kortopi apply](apply.md#one-apply-for-each-schema)).
- Give the password of each role in `PGPASSWORD` for its run, or in the password file, which holds a line for each user.

Without `--schema`, the run stops at the first table of a schema that the role may not use, and the error names both ways out:

```text
kortopi: a plan needs USAGE on schema "notification" and SELECT on table notification.mail_templates, and the role "facility_owner" lacks USAGE on the schema: grant the role USAGE on the schema and SELECT on the table, or narrow the plan with --schema to the schemas that the role may use
```

## Read the output

A plan of three tables:

```text
catalog.plans (sync, key: code)
  + code=team  name=Team  price=40.00
  ~ code=pro  name: Pro -> "Pro Plan"  price: 20.00 -> 25.00
  - code=legacy
  1 to insert, 1 to update, 1 to delete

facility.room_types (upsert, key: code)
  + code=suite  name="Suite Room"  capacity=4
  ~ code=twin  capacity: 2 -> 3
  1 to insert, 1 to update

facility.rooms (upsert, key: id)
  + id=103  room_type=suite  note=NULL
  1 to insert, 0 to update

Plan: 3 to insert, 2 to update, 1 to delete in 3 tables.
```

| Line | Meaning |
|---|---|
| `catalog.plans (sync, key: code)` | The table, its mode, and the columns of its match key. |
| `+ code=team  name=Team  price=40.00` | A row to insert: its key and the other declared columns. |
| `~ code=pro  name: Pro -> "Pro Plan"` | A row to update: its key, and each column that changes, as `column: stored -> declared`. Columns that do not change are not shown. |
| `- code=legacy` | A row to delete: its key. Only a table in mode `sync` deletes rows. |
| `1 to insert, 1 to update, 1 to delete` | The counts of the table, for the kinds of change that its mode computes. |
| `2 stored rows are not declared, which mode upsert does not delete` | The stored rows that a table of mode `upsert` or `insert` holds and the declaration lacks, none of which the mode deletes ([Stored rows that the declaration lacks](#stored-rows-that-the-declaration-lacks)). |
| `sequence catalog.plans_id_seq of column id: next value 3 -> 4` | The sequence of a column that the rows write values into, and where an apply would move it ([Sequences](#sequences)). |
| `Plan: 3 to insert, 2 to update, 1 to delete in 3 tables.` | The counts of the whole plan, and the number of declared tables in it. |
| `The changes can fire these triggers, and the plan does not show what they do:` | The triggers, the rules, and the event triggers that the run can fire, on the lines that follow ([The triggers that a run can fire](#the-triggers-that-a-run-can-fire)). |

Tables are sorted by schema and then by name.
Within a table, the rows to insert come first, then the rows to update, then the rows to delete, each sorted by the match key.

The count line of a table shows only the kinds of change that its mode computes: `insert` shows inserts, `upsert` inserts and updates, and `sync` all three.
A table in mode `upsert` never prints `0 to delete`, because its mode deletes no row: a line counts the stored rows that the declaration lacks instead ([Stored rows that the declaration lacks](#stored-rows-that-the-declaration-lacks)).

A table without changes is not shown, unless it holds stored rows that the declaration lacks, and the last line counts the tables that are not shown:

```text
2 tables without changes are not shown.
```

When nothing differs, nothing waits for a schema change, no table has mode `insert`, no table holds stored rows that the declaration lacks, and no count of them failed, the plan is one line:

```text
No changes. The database matches the declaration.
```

A declared value matches when the type of its column takes it for equal to the stored value, such as `1000.00` for a stored `1000.0`, and an apply then leaves the stored value ([Values that the type takes for equal](comparison.md#values-that-the-type-takes-for-equal)).
An interval is the exception: it matches only when its months, its days, and its time are equal, so `1 mon` against a stored `30 days` is a change ([Intervals](comparison.md#intervals)).

A table of mode `insert` gets only its missing rows, so a plan compares its declared rows with the stored rows by their keys alone, not by their values.
When the plan has such a table, the empty plan does not say that the database matches, and names those tables instead, up to five of them and then a count of the others:

```text
No changes. There is nothing to apply.
A table of mode insert is compared by its key only, not by its values: notification.mail_templates.
```

### Stored rows that the declaration lacks

A table of mode `upsert` or `insert` deletes no row, so it can hold stored rows that the declaration lacks: a row that an admin screen added, or a row whose declaration a reverted commit took away.
A plan counts them, by the match key, as a table of mode `sync` finds its rows to delete, and shows their number, not the rows.
The mode deletes none of them, so they are no change of the plan.

A table with a block shows the count after its counts.
The tables without a block that hold such rows are listed in one group after the blocks: the first five of them, in the order of the plan, and one line that counts the others and their rows.
One line after `Plan:` sums them up:

```text
geo.regions (upsert, key: code)
  + code=kanto  name=Kanto
  1 to insert, 0 to update
  2 stored rows are not declared, which mode upsert does not delete

geo.currency: 1 stored row is not declared, which mode upsert does not delete

Plan: 1 to insert, 0 to update, 0 to delete in 2 tables.
Not declared: 3 stored rows in 2 tables, which mode upsert does not delete.
```

With more than five tables in the group, its last line counts the others, as in `45 more tables hold 45 stored rows that are not declared.`

When nothing else differs, the plan does not say that the database matches the declaration, and gives these lines after its first:

```text
No changes. There is nothing to apply.
geo.currency: 1 stored row is not declared, which mode upsert does not delete
Not declared: 1 stored row in 1 table, which mode upsert does not delete.
```

- The rows count for no difference: `--exit-code` gives status 0 when they are all that differs ([Exit status and drift](#exit-status-and-drift)). A check that should fail on them can look for the line that starts with `Not declared:`.
- The lines say only what the mode does. The writes of an apply can still delete or change such a row: the cascade of a foreign key from a table whose rows the apply deletes, as the plan shows under that table ([What the deletions also do](#what-the-deletions-also-do)), the action `ON UPDATE` of a foreign key whose referenced key the apply updates, or a trigger.
- To list the rows, or to delete them, give the table mode `sync`: a plan then shows each of them as a row to delete, and an apply deletes them only with `--allow-delete`.
- An apply prints the same lines with its plan.

To count the rows, a plan of a table of mode `upsert` or `insert` now reads the key of every stored row of the table, where it read only the declared keys before, as a plan of mode `sync` reads them to find its rows to delete.
It needs no privilege beyond those of a plan ([What the session needs](#what-the-session-needs)).
On one machine, against a table of 200,000 rows, the count took about 6 percent of the time that the comparison of the table took with a declaration of 199,000 of its rows, and 42 to 46 percent with a declaration of 1,000 of them: the comparison of a small declaration of a large table now takes about 1.7 to 1.8 times as long ([ADR-0046](../adr/ADR-0046-count-the-stored-rows-that-the-declaration-lacks-in-modes-that-delete-no-row.md)).

The count runs in a savepoint of its own.
When PostgreSQL ends it with an error, such as a `statement_timeout` of the role, the plan goes on without it, and the line of the table says so, and why:

```text
geo.big: the stored rows that are not declared are not counted, because PostgreSQL ended the count: ERROR: canceling statement due to statement timeout (SQLSTATE 57014): statement_timeout of the session, or another session, cancelled it: allow the session more time to count them
Not declared: the rows of 1 table are not counted.
```

The exit status is what it would be without the count, and an empty plan with such a table does not say that the database matches the declaration.
An interrupt during the count, or a connection that breaks, stops the plan as before.

### Tables and columns that wait for a schema change

In a pull request that adds a table or a column, the database does not have them yet.
The plan then marks them, and compares everything else as usual:

```text
billing.discounts: known after the schema is applied (2 declared rows)

facility.rooms (upsert, key: id)
  column floor: known after the schema is applied
  no changes

Plan: 0 to insert, 0 to update, 0 to delete in 2 tables.
Known after the schema is applied: 1 table, 1 column.
```

- A table that the database lacks gets one line, with the number of its declared rows. Its values are not checked.
- A column that the table lacks gets a line `column <name>: ...`. Its values are loaded as text and never compared, and the other columns of the table are compared as usual. `no changes` says that the other columns hold no difference.
- A column of the match key that the table lacks is an error: no row can be matched until the schema is applied.
- In a SQL file, a value cast to a type that the schema change adds, such as `'high'::facility.level`, fails to load, because the type does not exist yet. kortopi adds a hint to the error of PostgreSQL:

  ```text
  kortopi: data/seed.sql:2: type "facility.level" does not exist (hint: if the schema change adds the type, apply the schema first, or remove the cast)
  ```

  A cast without the schema of a type that another schema has gets a hint that names that schema instead ([Declaration files](declaration.md#values)).

A name that differs from a name of the database only in white space or case does not wait: it is a mistake, and the plan stops ([Declaration files](declaration.md#a-name-in-another-case)).
So does a name that differs only in its Unicode normalization form, as a file system that stores names in the decomposed form writes a file name, although the two print the same ([Declaration files](declaration.md#a-name-in-another-unicode-form)).
Any other misspelled table or column name, such as `sortorder` for `sort_order`, looks the same as one that waits for a schema change, so read these lines in a review.

#### Where the schema is applied

Where the schema is applied already, such as in a check that applies the schema of a pull request to a scratch database ([Run kortopi from scripts](automation.md#in-a-pull-request)), nothing should wait for a schema change.
`--no-pending` makes every declared table and column that the database lacks an error then:

```text
$ kortopi plan --dir data --no-pending
kortopi: data/billing/discounts.csv: table billing.discounts does not exist in the database, and without --no-pending it would wait for the schema change: correct the name, or apply the schema change that adds the table
kortopi: data/facility/room_types.csv: column "capacty" of table facility.room_types does not exist in the database, and without --no-pending it would wait for the schema change: correct the name, or apply the schema change that adds the column
```

- Each such table and column gets one error, with the file that declares it and the name as the declaration names it: as a CSV file writes it, or as PostgreSQL reads a SQL file, with an unquoted name in lower case. The errors come with the other mistakes that a plan finds before it loads any row ([Errors](#errors)), and the plan exits with status 1 and prints nothing on standard output.
- A name that differs from a name of the database only in white space, case, or Unicode normalization form gets its own error, as without the flag.
- When every declared table and column exists, the output and the exit status are those of a plan without the flag.
- The flag works with `--format sql`, with `--exit-code`, and with `--schema`, which narrows the tables that it checks.
- An apply has no such flag: it always stops on a table or a column that the database lacks, and changes nothing ([kortopi apply](apply.md#a-table-or-a-column-that-the-database-lacks)). `kortopi apply --no-pending` is an error that says so.

### Values that only an insert sets

A table whose settings give columns values in `on_insert` ([Declaration files](declaration.md#kortopitoml)) shows the values in one line when it has rows to insert:

```text
facility.rooms (upsert, key: name)
  on insert: created_at="now"  created_by="kortopi"  note=""  sort_order="0"
  + name=annex  capacity=10
  + name=hall  capacity=80
  ~ name=lobby  capacity: 20 -> 30
  2 to insert, 1 to update

Plan: 2 to insert, 1 to update, 0 to delete in 1 table.
```

- The values print as `kortopi.toml` writes them, always in double quotes, not as PostgreSQL reads them: `now` stays `"now"`, so two plans of the same settings print the same line. An apply gives these values to every row that it inserts.
- The line comes after the lines of the pending columns and before the rows. A table without rows to insert shows no such line.
- kortopi never compares these columns, so they never show as a change, and a row that exists keeps what it holds.
- A column of `on_insert` that the table lacks waits for the schema change, as a declared column does, and its line says where the name comes from: `column floor of on_insert in kortopi.toml: known after the schema is applied`.
- The plan reads every value of a table that exists by the type of its column before it loads any row, also when no row is to insert. The values of a table that waits for the schema change are checked once the table exists. For each value, inside a savepoint of its own that it rolls back, it makes a temporary table of that column alone, which takes its type from the column of the table, and inserts the value into it. So no other column gets a value or a default, and the role needs `SELECT` on these columns, to read their types, as on the declared columns ([What the session needs](#what-the-session-needs)).

### Sequences

When the rows to insert or to update of a table write values into an identity or `serial` column, an apply moves the sequence of the column beyond them, last before its commit, so that the next insert of the application does not take one of them ([kortopi apply](apply.md#sequences)).
The plan shows the move after the counts of the table:

```text
billing.fees (upsert, key: id)
  + id=3  name=express  amount=900
  1 to insert, 0 to update
  sequence billing.fees_id_seq of column id: next value 3 -> 4
```

- `next value 3 -> 4` is the value that the sequence gives next, and the value that it would give next after the move: the first value of the sequence, at its increment, beyond the largest value of the column, or below the smallest for a sequence that counts down.
- The plan counts the stored rows and the declared values that the apply would write. A stored row that the apply updates or deletes counts with its stored value, so an apply, which computes the move again after its writes, can move a sequence less far.
- A sequence that gives values beyond the column already gets no line.
- A sequence that an apply by the role of the plan would leave where it is gets a line that says why, and what to do:

  ```text
  sequence billing.fees_id_seq of column id: next value 3, not moved to 4: the role may not take values from the sequence: grant the role USAGE on sequence billing.fees_id_seq, or take 1 value from it as a role that may, with SELECT pg_catalog.nextval('"billing"."fees_id_seq"'::pg_catalog.regclass) FROM pg_catalog.generate_series(1, 1)
  sequence billing.tax_rates_id_seq of column id: not moved: the role may not read the sequence, so kortopi cannot tell where it stands: grant the role SELECT and UPDATE on sequence billing.tax_rates_id_seq
  sequence billing.codes of column code: next value 1, not moved: the sequence cycles, so it has no next value beyond the values of the column for good, and kortopi leaves it as it is
  sequence billing.ranks of column rank: next value 1, not moved: the sequence gives no value beyond 100, the largest value of the column, because its MAXVALUE is 100: raise its MAXVALUE
  sequence billing.levels of column level: next value 1, not moved: the sequence gives no value beyond 32767, the largest value of the column, because 32767 is the largest value of its type smallint: give the column and its sequence the type bigint
  ```

- The plan reads each sequence with `SELECT` on it and `USAGE` on its schema, and moves none of them. It decides by the move that the position of the sequence calls for whether the role may make it: a walk with `nextval` needs `USAGE` or `UPDATE` on the sequence, and a move of more than 100,000 values, which sets it with `setval`, needs `UPDATE`. A sequence that the role may not read or move does not stop the plan, and the exit status does not change. The advice names the sequence and its schema as identifiers of SQL, quoted where PostgreSQL needs it.
- The lines speak of the role of the plan, not of the role that applies: a role that does nothing but plan needs none of the grants that they advise, and a plan as the role of the apply shows the moves that its apply makes.
- The read of a sequence waits for a lock that another session holds on it 5 seconds at most, or for `--lock-timeout` when it is shorter, in a savepoint of its own that gives `lock_timeout` its value again afterwards. When PostgreSQL ends the read, by that bound or another error, the plan says so and goes on, and an apply tries the move all the same:

  ```text
  sequence billing.fees_id_seq of column id: could not be read: PostgreSQL ended the read: ERROR: canceling statement due to lock timeout (SQLSTATE 55P03): another session held a lock on the sequence for more than 5s, the longest that kortopi waits for a lock on a sequence: an apply reads it again, and moves it if it can
  ```

- A sequence that another session dropped, or renamed and replaced with another under its name, after the plan began, does not stop the plan either: the plan names the sequence by its name, which names another sequence, or none, then. Its line says `could not be read: another session dropped or replaced the sequence after the run began: plan again, which reads the sequence that the column owns then`.

### What the deletions also do

A table whose rows to delete are referenced by other rows gets a block after its counts, apart from its rows, that says what the deletions also do through foreign keys:

```text
m.plan (sync, key: code)
  - code=legacy
  0 to insert, 0 to update, 1 to delete
  Through foreign keys, the deletion of this row also reaches other rows:
    1 row of t.orders (plan_id) references it through orders_plan_id_fkey, ON DELETE CASCADE, so the deletion deletes this row too.
      50000 rows of t.order_line (order_id) reference that row of t.orders through order_line_order_id_fkey, ON DELETE CASCADE, so the deletion deletes these rows too.
        2000 rows of t.line_note (line_id) reference those rows of t.order_line through line_note_line_id_fkey, ON DELETE CASCADE, so the deletion deletes these rows too.

m.plan_feature (sync, key: id)
  - id=2
  - id=3
  0 to insert, 0 to update, 2 to delete

Plan: 0 to insert, 0 to update, 3 to delete in 2 tables.
Through foreign keys, the deletions also delete 52001 rows.
```

Each line of the block names the referencing table, its columns, and the foreign key, counts the rows that reference the rows that go, and says what PostgreSQL does to them, by the action `ON DELETE` of the key:

| Action | The line says |
|---|---|
| `CASCADE` | the deletion deletes these rows too |
| `SET NULL` | the deletion sets the columns of these rows to NULL |
| `SET DEFAULT` | the deletion sets the columns of these rows to their defaults |
| `NO ACTION`, `RESTRICT` | the deletion fails while these rows reference them |

- The rows that a cascade deletes are followed in turn, at every depth, through a table that references itself and through cycles. Each step of this walk, one foreign key at one level, counts the rows that reference rows that the level before deleted in the table that its key references or in a partition of it, whichever step deleted them. It stands two spaces further in than the first step of the level before that deleted such rows, as the walk tells, also when the key is on a partition or references one, and so names another table than that step. `that row of` and `those rows of` name the table that the key references, by the number of such rows.
- A foreign key that the walk follows again at a deeper level, through a table that references itself or through a cycle of foreign keys, adds no line there: its rows count on the line above where the key first came, which gives the number of its levels. What references the rows of all those levels counts on the lines under that line, one for each key. Such a line, and a line under it, say that the rows reference rows of the table that the deletion deletes, since different levels delete them. A chain of 300 rows, each after another row of the same table, takes two lines:

  ```text
  app.plans (sync, key: code)
    - code=legacy
    0 to insert, 0 to update, 1 to delete
    Through foreign keys, the deletion of this row also reaches other rows:
      1 row of app.steps (plan_code) references it through steps_plan_code_fkey, ON DELETE CASCADE, so the deletion deletes this row too.
        299 rows of app.steps (after_id) reference rows of app.steps that the deletion deletes, through steps_after_id_fkey, ON DELETE CASCADE, at 299 levels, so the deletion deletes these rows too.
  ```

- A table that the deletions reach through several foreign keys gets a line for each key, and a key that comes under two lines gets a line under each.
- A line stands five places in at most: a line further in stands at the fifth. Its place is otherwise the level at which it starts, but under a line that sums up levels, which puts it at fewer places. A line says the level at which it starts whenever its place does not show it: `at level 6` for a line of one step, or `at 3 levels from level 8` for a line of several.
- `SET NULL` and `SET DEFAULT` name the columns that they set, also the columns of a column list of PostgreSQL 15 and later. A changed row is not followed further.
- Every foreign key counts: from any table, declared or not, in any schema, from the table itself, to one of its partitions, or to a partitioned table above it. A count joins on the columns of the foreign key, with its own operators and collations, not on the match key. Where a column of the key and the column that it references have different collations, the count compares them by the collation by which the action of PostgreSQL finds the rows: that of the referenced column where it is nondeterministic, and that of the referencing column otherwise. A declared table holds the rows of a referencing table that are its rows: the table itself, a partition of it, or a partitioned table above it, so a foreign key defined on a partitioned table and a declared partition, or the reverse, count the declared rows as declared.
- A foreign key `NOT ENFORCED`, which PostgreSQL 18 allows, does nothing at a deletion: PostgreSQL neither runs its action nor checks it, so the block leaves it out.
- A row that the plan deletes itself is not counted, and neither is a row that the plan points at another row before the deletions, because an apply inserts and updates before it deletes. Above, the rows of `m.plan_feature` reference the row `legacy` with `ON DELETE CASCADE`, but the plan deletes them itself, so they count once, as rows to delete.
- Each row is counted once: a row that a cascade deletes is neither changed nor in the way, and a row that two foreign keys reach counts under the first of them, at the lowest level. A row that the deletions of two tables reach counts for the table that comes first.
- A foreign key is left out when it adds no row to the count: when nothing references through it, when the plan deletes the referencing rows itself or points them elsewhere, and when an earlier line counted all the rows that reference through it. So a foreign key through which rows reference the rows that go can be missing from the block.
- When the rows of a table cannot be counted, the line says why instead of a count, and the walk goes no further there:

  ```text
  Rows of b.facts (kind) may reference it through facts_kind_fkey, ON DELETE SET NULL, but the role may not use schema b, so what the deletion does to them is not known.
  ```

  The reasons are that the role may not use the schema of the table, may not read the table as a whole, may not read the referenced columns, that row-level security applies to the table, and that the triggers of the foreign key are disabled, so that PostgreSQL would neither run its action nor check it.

- When `SET NULL` or `SET DEFAULT` changes a column that another foreign key references, the line says that what the action `ON UPDATE` of that key does is not known. A stored generated column that reads a column that the action sets changes with it, so a key that references the generated column counts too.

After the line `Plan:`, one line for each fact sums up all tables: the rows that the deletions also delete and change, the rows that make them fail, and the foreign keys whose effect is not known, each key once. The rows of the lines of the blocks add up to these numbers:

```text
Plan: 1 to insert, 0 to update, 4 to delete in 3 tables.
Through foreign keys, the deletions also delete 126 rows and change 8 rows.
Through foreign keys ON DELETE NO ACTION or RESTRICT, 15 rows make the deletions fail.
What the deletions do through 6 foreign keys is not known.
```

A plan follows foreign keys, and cannot follow a trigger, a rule, or a constraint trigger deferred to the commit that deletes, changes, or inserts rows of other tables: it names the ones that its run can fire ([The triggers that a run can fire](#the-triggers-that-a-run-can-fire)).
When `allow_unplanned_changes` in `kortopi.toml` names tables whose rows the writes of an apply may change beyond what the plan shows ([Declaration files](declaration.md#tables-that-may-change-beyond-the-plan)), up to three lines after those of the foreign keys say so:

```text
Plan: 0 to insert, 0 to update, 1 to delete in 1 table.
The writes may also delete, update, or insert rows of shop.category_labels and shop.totals beyond what the plan shows, which allow_unplanned_changes in kortopi.toml allows.
The database has no table shop.archive, which allow_unplanned_changes in kortopi.toml names.
A partition is checked with the partitioned table at the top of its tree, so allow_unplanned_changes in kortopi.toml does not cover partition audit.log_1 of audit.log: name audit.log instead.
```

- The first line names the tables that an apply lets change beyond the plan, and reports after its commit, with or without `--allow-delete` ([kortopi apply](apply.md#tables-that-may-change-beyond-the-plan)).
- The second names the tables of the setting that the database does not have, which is no mistake: a schema change may add them.
- The third names the partitions that the setting names without the partitioned table at the top of their trees, with which an apply counts their rows, so that the setting does not cover them.
- Each line names five tables at most, and counts the others, as in `and 3 more tables`.
- A plan without a row to insert, to update, or to delete prints none of them, and they change no exit status.
- For a table of the setting, the block and the lines of the foreign keys say what the foreign keys alone would do. A trigger can delete first the rows that they count, also rows that they count as making the deletion fail, and the apply then commits.

A declared row that the deletions would delete, or whose declared column they would set, is a mistake, not a line of the block: the plan fails, and names the row and the file that declares it ([kortopi apply](apply.md#declared-rows-in-the-way)).
A table of mode `insert` compares a stored row by its key alone, so there a stored row is a mistake only when the deletions would set a column of its key; a change of another column is a line of the block.
[kortopi apply](apply.md#the-guards-on-deletions) uses these counts for its limit on deletions, and an update of a referenced column shows no count.

### The triggers that a run can fire

A plan cannot follow a trigger, a rule, or an event trigger: their functions are code.
An apply stops on the rows that they delete or update beyond the plan, and answers for nothing else that they do ([kortopi apply](apply.md#what-an-apply-guarantees)).
A plan that writes names the ones that its run can fire, after the lines that sum up the plan, what the deletions also do, and the tables of `allow_unplanned_changes`, and before the line of the stored rows that the declaration lacks ([Stored rows that the declaration lacks](#stored-rows-that-the-declaration-lacks)):

```text
Plan: 1 to insert, 1 to update, 1 to delete in 1 table.
Through foreign keys, the deletion also deletes 2 rows and changes 1 row.
The changes can fire these triggers and rules, and the plan does not show what they do:
  catalog.plans: plans_audit (INSERT, UPDATE, DELETE), plans_touch (UPDATE)
  billing.invoices, through a foreign key: invoices_stamp (UPDATE), rule invoices_redirect (UPDATE)
  billing.subscriptions, through a foreign key: subscriptions_log (DELETE)
The run can fire these event triggers, and the plan does not show what they do: ddl_audit (ddl_command_end), greet (login).
```

- The first line says `these triggers`, `these rules`, or `these triggers and rules`, after what the lines under it hold.
- A line follows for each table whose triggers or rules the run can fire. The tables that the plan writes come first, in the order of the plan, each followed by its partitions that carry triggers of their own, by schema and then by name. The tables that only a foreign key reaches come next, by schema and then by name, with `, through a foreign key`. A table that the plan writes and that a foreign key reaches too has one line, among the first, with the kinds of both.
- A line names the triggers of its table in the order of their names, which is the order in which PostgreSQL fires those of one kind, and after them its rules, each with the word `rule`. After each name come the kinds of write of the run that can fire it, in the order `INSERT`, `UPDATE`, `DELETE`.
- The last line names the event triggers in the order of their names, each with its event. The plan as SQL leaves it out ([Read the script](#read-the-script)).
- No list is cut. A name prints as the name of a schema or a table does, in double quotes when it holds a character that the layout uses ([Values and names](#values-and-names)).
- A plan without a name to print prints none of these lines, but for the line that says where the names stop, which it prints also alone (at the end of this section). A plan without a row to insert, update, or delete prints none of them, and does not read the names. The lines change no exit status, and none of them begins with `Plan:` or `Not declared:`.

The plan names, for the writes of the declared tables:

- The triggers of each kind of write that the plan has rows of: `INSERT`, `UPDATE`, or `DELETE`. An apply sends no statement of a kind without rows, so no trigger of that kind fires.
- A trigger `UPDATE OF` certain columns when the update sets one of them. An apply sets every compared column, also one whose value stays the same, so a trigger of such a column is named ([kortopi apply](apply.md#known-limits)). The plan as SQL sets only the columns that differ, and names the triggers of those ([Read the script](#read-the-script)). A stored generated column changes with the columns that it reads, so a trigger `UPDATE OF` the generated column counts too.
- A trigger with a condition `WHEN`, which can fire, and a constraint trigger that the team created.
- For a declared partitioned table, the row triggers of its partitions, at every depth, since the plan does not know which partition gets a row. A statement trigger of a partition is not named: PostgreSQL fires the statement triggers of the table that the statement names, and not those of its partitions. A trigger that partitions have from a partitioned table is named once, with the highest table that has it among the table of the statement and its partitions.
- Where an update changes a column of the partition key of a partitioned table, PostgreSQL can move the row to another partition, with a deletion and an insertion. The row triggers of `DELETE` and of `INSERT` of the partitions are named then, with those kinds. A partition key that is an expression counts as changed by every update.

For the actions of foreign keys:

- For each foreign key that the walk of the deletions meets ([What the deletions also do](#what-the-deletions-also-do)), at every level, and whose action writes, the triggers of its referencing table: of `DELETE` for `ON DELETE CASCADE`, and of `UPDATE` for `SET NULL` and `SET DEFAULT`, with `UPDATE OF` held to the columns that the action sets.
- PostgreSQL runs such an action as a statement on the referencing table for each row that the deletion deletes, also where no row references it. So the statement triggers of the table are named for every such key, and its row triggers only where the walk counts rows that the action changes.
- Where `SET NULL` or `SET DEFAULT` can move a row to another partition, the row triggers of `DELETE` and of `INSERT` of the partitions, as for an update of the plan.
- For each foreign key, of another table or of the table itself, that references a column whose value an update of the plan changes, with the action `ON UPDATE CASCADE`, `SET NULL`, or `SET DEFAULT`, the triggers of `UPDATE` of its referencing table, row triggers and statement triggers, since a plan does not count the rows of such an action, with `UPDATE OF` held to the columns of the key. Where a column of the key is in a partition key of the referencing table, or the partition key is an expression, the row triggers of `DELETE` and of `INSERT` of its partitions are named too.
- The names stop at the referencing table of an action `ON UPDATE`: a plan does not follow the actions `ON UPDATE`, so the triggers behind a key that references the columns that such an action changes, or a stored generated column that reads one, are not named. Where such a key exists, whatever its own action, the line that says where the names stop is printed, as for a step of `SET NULL` or `SET DEFAULT` whose columns another key references ([What the deletions also do](#what-the-deletions-also-do)).
- The rules of a referencing table, for the kind of write of the action. A rule of a declared table that a write of its mode would fire stops the plan instead ([Declaration files](declaration.md#a-table-with-a-rule)). A declared table that a foreign key reaches can have a rule for a kind of write that its mode never makes: that rule is named.

Event triggers are named when their event is one that a run raises:

- `ddl_command_start` and `ddl_command_end`, when the trigger has no tags, or one of `CREATE TABLE`, `CREATE TABLE AS`, and `DROP TABLE`, the commands that a run sends for its temporary tables ([What the session needs](#what-the-session-needs)).
- `sql_drop`, when the trigger has no tags, or the tag `DROP TABLE`.
- `login`, which PostgreSQL 17 and later have, and which fires for each connection of the run.

The line says that the run can fire them: a run drops a temporary table only for a declared table with a column of a date or time type, and the line does not tell such a run from another.
A trigger on login has fired by the time a plan names it, in a transaction of its own that the rollback of the plan does not undo, and for the second connection of an apply that deletes, it fires once more.
A plan without a row to write names no event trigger, although the triggers on DDL commands fired for its temporary tables: its run ends with a rollback, also as an apply, so what they wrote is rolled back with it.

The plan does not name:

- A trigger, a rule, or an event trigger that is disabled, or that fires only in a session whose `session_replication_role` is `replica` (`ENABLE REPLICA`). The names are those of a session of `origin`, which an apply requires ([kortopi apply](apply.md#session_replication_role)). One enabled with `ENABLE ALWAYS` is named.
- The triggers of PostgreSQL that enforce foreign keys, a trigger of `TRUNCATE`, and a trigger of a kind of write that the run does not make.
- An event trigger of another event, such as `table_rewrite`, or whose tags name other commands. Where the setting `event_triggers` of the session is `off`, which PostgreSQL 17 and later have, no event trigger fires, and none is named.
- Anything for a foreign key whose triggers of the action are disabled, or that is not enforced (`NOT ENFORCED`, which PostgreSQL 18 and later have): PostgreSQL runs no action of it.
- What a named trigger or rule fires in turn, and what fires behind an action `ON UPDATE`: the actions of the foreign keys that reference the columns that it changes.

The names are more than what fires in these cases:

- The row triggers of every partition of a declared partitioned table, where the rows go to some.
- The event triggers on `sql_drop`, and those on DDL commands whose only tag is `DROP TABLE`, where a run drops no table.
- The row triggers of a move between partitions, where no row moves.
- The row triggers of a table that an action `ON UPDATE` or a step that is not known reaches, where no row references the values that change.
- The triggers of the deletions, in the plan of an apply without `--allow-delete`, which leaves the deletions out, and in the header of the plan as SQL, which holds them as comments.

Where a step of the walk has an effect that is not known, as when the role may not read the referencing table, PostgreSQL runs the action all the same: the row triggers and the statement triggers of the table of the step are named, for the kind of the action, and nothing behind it. One more line says that the names stop there, also where it has no name before it, and the plan as SQL has it too:

```text
The changes can fire these triggers, and the plan does not show what they do:
  billing.invoices, through a foreign key: invoices_log (DELETE), invoices_stamp (DELETE)
Where the plan cannot tell what a foreign key reaches, the names of the triggers and the rules stop there.
```

The same line is printed where the names stop behind an action `ON UPDATE`, as the list of the actions of foreign keys above says.

The plan reads the names after the walk of the deletions, in its snapshot, from catalogs that every role may read, and takes no lock for them.
A trigger that another session creates after the read is not named, as a foreign key that it adds is not walked.

The plan does not show what a trigger, a rule, or an event trigger does.
Read their code before an apply: `\d catalog.plans` in psql lists the triggers and the rules of a table, `\dy` lists the event triggers, and `\sf` shows the function that a trigger runs.
The plan of an apply names the same ones, before its writes, also without `--allow-delete`, where the triggers of the deletions that it leaves out are named with the rest ([kortopi apply](apply.md#read-the-output)).

### Values and names

A value prints as PostgreSQL prints it, and NULL prints as `NULL`.
A value prints in double quotes, with the escapes of Go, when it is empty, when it reads `NULL`, or when it holds a space, `=`, a double or a single quote, or a character that does not print:

| In a plan | The value |
|---|---|
| `value=NULL` | NULL |
| `value=""` | the empty string |
| `value="NULL"` | the text `NULL` |
| `value=null` | the text `null` |
| `value="two words"` | a value with a space |
| `value="a=b"` | a value with `=` |
| `value="say \"hi\""` | a value with double quotes |
| `value="tab\there"` | a value with a tab |
| `value="東京\u3000タワー"` | a value with an ideographic space, which does not print as a space |
| `value=back\slash` | a backslash, which needs no quotes |
| `value="カ\u3099ス"` | a value that is not in Unicode normalization form NFC, whose character that combines with the one before it prints as an escape |
| `value="\u212b"` | the sign `U+212B`, which NFC replaces with `U+00C5`, `Å`, and which prints as an escape |

A value that is not in NFC can print in a terminal as the value in NFC does, although the two differ, and a plan would show `name: ガス -> ガス` for a value that a file holds decomposed, as some editors and file systems write it.
So such a value prints in double quotes, with each character that NFC would replace as an escape: a character that combines with the one before it, such as the voiced sound mark U+3099 or a combining accent, and a character that is not in NFC by itself, such as `U+212B` or a compatibility ideograph: `name: ガス -> "カ\u3099ス"`.
A value in NFC prints as before.

The name of a schema, a table, or a column prints in quotes in the same way when it holds a character that the layout uses, such as a space, a dot, a comma, or a colon:

```text
"my schema"."Rooms.v2" (upsert, key: Code, 部屋)
  column "new, column": known after the schema is applied
```

A name that is not in NFC prints as such a value does, in double quotes with its escapes, so that it shows apart from the name in NFC: `shop."カ\u3099ス" (upsert, key: id)`.
A name in NFC prints as before.

The output is plain text with no color, the same in a terminal, in a CI log, and in a file.

## Print the plan as SQL

`kortopi plan --format sql` prints the plan as a script of SQL: the statements that an apply would run, with the values written out, so that they run without kortopi.
A team that changes its database only through versioned migrations reviews the script and pastes it into a migration.
The plan is made as for the text, in the same session, and needs nothing more.

The plan of three tables in [Read the output](#read-the-output), as SQL:

```sql
-- Written by kortopi from the data directory data, against the database app.
-- It is the difference at the moment of the plan: 3 to insert, 2 to update, 1 to delete in 3 tables.
-- Run the statements in one transaction.

-- These settings make the values below mean what they meant to the plan. SET LOCAL keeps them until the end of the transaction.
SET LOCAL client_encoding = 'UTF8';
SET LOCAL lc_monetary = 'C';
SET LOCAL xmloption = content;
SET LOCAL array_nulls = on;
SET LOCAL timezone_abbreviations = 'Default';

-- catalog.plans: 1 to insert, 1 to update
INSERT INTO "catalog"."plans" ("code", "name", "price") VALUES
  ('team', 'Team', '40.00');
UPDATE ONLY "catalog"."plans" SET "name" = 'Pro Plan', "price" = '25.00' WHERE "code" OPERATOR("pg_catalog".=) 'pro'::"pg_catalog"."text";

-- facility.room_types: 1 to insert, 1 to update
INSERT INTO "facility"."room_types" ("code", "name", "capacity") VALUES
  ('suite', 'Suite Room', '4');
UPDATE ONLY "facility"."room_types" SET "capacity" = '3' WHERE "code" OPERATOR("pg_catalog".=) 'twin'::"pg_catalog"."text";

-- facility.rooms: 1 to insert
INSERT INTO "facility"."rooms" ("id", "room_type", "note") VALUES
  ('103', 'suite', NULL);

-- The deletions, in the reverse order of the foreign keys. An apply makes them only with --allow-delete,
-- so they are comments here: remove the "-- " before every line of a statement to run it.

-- catalog.plans: 1 to delete
-- DELETE FROM ONLY "catalog"."plans" AS s USING (VALUES
--   ('legacy'::"pg_catalog"."text")
-- ) AS d ("code") WHERE s."code" OPERATOR("pg_catalog".=) d."code";
```

### Read the script

- The header says where the script comes from: the data directory, and the database by its name alone, never a host, a user, or a password. It is the difference at the moment of the plan, and its counts are those of the plan, with the lines that sum up what the deletions also do through foreign keys, the lines of `allow_unplanned_changes` ([What the deletions also do](#what-the-deletions-also-do)), and the stored rows that the declaration lacks. When the setting covers a table, one more line says `The script does not check or report what its writes change beyond the plan; an apply reports it, and counts its deletions against --max-delete.` The lines that name the triggers and the rules that the statements can fire come next, before the line of the stored rows that the declaration lacks, with the triggers `UPDATE OF` of the columns that the updates of the script set, and the line that says where the names stop ([The triggers that a run can fire](#the-triggers-that-a-run-can-fire)). They name the triggers of the deletions too, and of what the deletions do through foreign keys, although the script holds the deletions as comments: those fire once a person runs the statements of the deletions. After a line of names comes `The names are those of a session whose session_replication_role is origin.` The header names no event trigger: the statements of the script are no DDL commands, so they raise none of the events of DDL, and a trigger on login fires when the session that runs the script connects, whatever it runs. After the header come the tables and the columns that wait for a schema change, one comment line each, and after them, as comments, the group of the tables that hold stored rows that the declaration lacks, with five tables at most and a line that counts the others ([Stored rows that the declaration lacks](#stored-rows-that-the-declaration-lacks)).
- After a comment, five `SET LOCAL` statements pin, until the end of the transaction, the settings that change how a literal of the script reads ([Values in the script](#values-in-the-script)). When the script holds values of `on_insert`, the comment says that the settings make the values mean what they meant to the plan "but those of on_insert", which the session reads in its own settings.
- When an apply would defer foreign keys of a cycle, a `SET CONSTRAINTS ... DEFERRED` follows ([kortopi apply](apply.md#foreign-keys-and-cycles)). It names each key in the schema of the table that defines it, also the partitioned table whose key a declared partition holds, so the role that runs the script needs `USAGE` on that schema, which the plan does not check. When another table of the schema has a constraint of the same name that is not deferrable, the plan fails with the error of an apply ([kortopi apply](apply.md#a-constraint-of-the-same-name)).
- A cycle that an apply would refuse gets a comment instead, which names its tables and each of its keys once, and says that when the rows of the tables need each other in turn, some statements fail on these keys whatever the order.
- The tables follow in the order of an apply, from referenced tables to referencing ones, each under a comment line with its counts. A table gets one `INSERT` for its rows to insert, each row on a line of its own, and one `UPDATE` for each row to update, which sets only the columns that differ.
- The deletions come next, in the reverse order, as comments: one `DELETE` for each table, which lists the keys of its rows one on each line ([Deletions](#deletions)).
- Last come the sequences, under comment lines that say what their statements do ([Sequences](#sequences)). Each sequence gets its line of the plan as a comment, and under it the statement that an apply runs: when the script runs, it reads the largest value of the column, after the inserts and updates of the script, and the sequence, and moves the sequence beyond the column with `nextval`, or with `setval` for a move of more than 100,000 values. A sequence beyond the column already, as after the application took values when the script runs later than the plan, stays where it is.
- The script does what an apply by the role of the plan would do, and, run as that role, never fails on a sequence. The statement runs only for a sequence that the plan shows moving, which the role of the plan may read and move. For a role that may take values from the sequence and may not set it, the statement has no `setval`: it leaves a sequence that needs more than 100,000 values where it is, and its row says so in the column `how`: `left: it needs setval, which the role of the plan may not run`. Under every other line that calls for a move, or of a sequence that the plan could not read, the statement is a comment, for a role that may run it, and the line above it gives the reason, as the plan does. A sequence that cycles, or whose limit comes first, gets its comment line and no statement.
- Every name is in double quotes, because a name that is plain on one version of PostgreSQL can be a keyword on another. An ordinary table has `ONLY`, as in an apply, and a partitioned table does not.
- A table that waits for a schema change has no statement, and a column that waits for one is left out of the statements of its table.
- The `INSERT` of a table with values of `on_insert` names their columns after the declared ones and gives every row the values, under two comment lines:

  ```sql
  -- facility.rooms: 2 to insert, 1 to update
  -- on insert: created_at="now"  created_by="kortopi"  note=""  sort_order="0"
  -- The database reads the values of on_insert when the script runs, in the settings of its session: a value such as now is the time of the transaction that runs the script.
  INSERT INTO "facility"."rooms" ("name", "capacity", "created_at", "created_by", "note", "sort_order") VALUES
    ('annex', '10', 'now', 'kortopi', '', '0'),
    ('hall', '80', 'now', 'kortopi', '', '0');
  ```

A plan with nothing to do gives one line:

```sql
-- No changes: the database matches the declaration, so there is nothing to do.
```

When the plan has a table of mode `insert`, or a table that holds stored rows that the declaration lacks, it gives the lines of the empty plan as comments instead:

```sql
-- No changes: there is nothing to do.
-- A table of mode insert is compared by its key only, not by its values: notification.mail_templates.
-- geo.currency: 1 stored row is not declared, which mode upsert does not delete
-- Not declared: 1 stored row in 1 table, which mode upsert does not delete.
```

A plan in which only tables and columns wait for a schema change gives the header and this line:

```sql
-- There is no statement to run until the schema is applied.
```

The script has no `BEGIN` and no `COMMIT`: whoever runs it decides the transaction.
It goes to standard output only when it is whole, so a failed plan prints nothing there.
`--exit-code` gives the same status as for the text.

### Run the script

Run the script in one transaction, against the database that the plan read, soon after the plan:

```sh
kortopi plan --dir data --format sql > rows.sql
psql --single-transaction -v ON_ERROR_STOP=1 -f rows.sql
```

`--single-transaction` runs the file in one transaction, and `ON_ERROR_STOP=1` stops at the first error, so that the transaction is rolled back.
The statements run with the settings of the session that runs them, but `client_encoding`, `lc_monetary`, `xmloption`, `array_nulls`, and `timezone_abbreviations`, which the script pins, so the defaults and the triggers that they fire see those settings. The writes of an apply see the settings of their own session in the same way, but keep only `client_encoding` pinned ([kortopi apply](apply.md#the-settings-of-the-writes)): a trigger that prints a `money` value, or reads an `xml` fragment, the text of an array, or an abbreviation of a time zone, sees `lc_monetary` `C`, `xmloption` `content`, `array_nulls` `on`, and `timezone_abbreviations` `Default` under the script, and the values of the session under an apply. On PostgreSQL 18, an abbreviation of the zone of `TimeZone` comes before the set, and the script does not pin `TimeZone`.
The settings that the script pins hold until the end of the transaction, so the SQL that runs after the script in the same transaction, such as the rest of a migration, reads its own values in them too.
A tool of versioned migrations usually runs each file in a transaction of its own; check that yours does.
The `SET LOCAL` statements need the transaction: outside one, they only warn.
`SET LOCAL client_encoding` applies to the statements that the client sends after it as messages of their own, as `psql` does. A client that sends the whole script as one message has had it read in its own encoding already, so it must connect with `client_encoding` set to UTF8, as database drivers usually do.

After the script, `kortopi plan --exit-code` shows the deletions that stayed comments, and the values that a trigger or a rule made other than the declaration says.
It also counts again the stored rows that the declaration lacks, which give no status of their own ([Stored rows that the declaration lacks](#stored-rows-that-the-declaration-lacks)).
It does not show a move of a sequence that stayed a comment: a plan or an apply shows a sequence only when it has values to write into its column, and the script wrote them already.
Plan the script as the role that runs it, so that it moves every sequence that this role may move, and run a statement that still stays a comment after the script, without its comment marks, as a role that may make the move: an insert that takes a value from a sequence left behind the values of its column can fail on a duplicate key of a unique column.

### Deletions

The deletions are comments: every line of their statements starts with the comment mark `--`.
An apply deletes these rows only with `--allow-delete` ([kortopi apply](apply.md#the-guards-on-deletions)), so the script deletes them only when you remove the marks.
The block of what the deletions of a table also do ([What the deletions also do](#what-the-deletions-also-do)) stands before the deletions of the table, as comments.
Read it before you remove the marks: nothing in the script applies `--max-delete`, or counts the rows again.

### Values in the script

Every value is a string literal, which PostgreSQL reads by the type of the column that receives it, and NULL is `NULL`.
A literal reads the same in any session:

- Its text is the value as PostgreSQL prints it in the settings of a plan ([How values are compared](comparison.md#the-settings-of-the-session)), in a form that other settings read the same: a date as `YYYY-MM-DD`, a `timestamptz` with its offset, an interval with a sign on each field that needs one, a `bytea` in hex, and a floating-point number with the shortest text that reads back as the same value.
- A text without a backslash or a control character is a standard string, `'...'`, which reads the same whatever `standard_conforming_strings` is.
- Any other text is an escape string, `E'...'`, with its control characters as escapes, so a literal is always one line.

| Value | In the script |
|---|---|
| NULL | `NULL` |
| the empty string | `''` |
| the text `NULL` | `'NULL'` |
| `it's` | `'it''s'` |
| a backslash, `a\b` | `E'a\\b'` |
| two lines and a tab | `E'two\nlines\tand a tab'` |
| a `bytea`, `\x6869` | `E'\\x6869'` |

A key that finds a row is cast to the type of its column, with the schema of the type, and compared with the operator that the plan matches rows with, also with its schema, so the row is found as the plan matched it whatever the search path:

```sql
"code" OPERATOR("pg_catalog".=) 'pro'::"pg_catalog"."text"
```

A value of `on_insert` is the text that `kortopi.toml` writes, not a value as a plan prints it ([Values that only an insert sets](#values-that-only-an-insert-sets)).
PostgreSQL reads it when the script runs, in the settings of the session that runs it: `now` is the time of that transaction, not of the plan, and a value whose meaning depends on the settings, such as a timestamp without an offset, can read otherwise than in an apply, which reads it in the settings that a plan pins.
On PostgreSQL 18, an abbreviation of a time zone in such a value reads first as an abbreviation of the zone of the `TimeZone` of that session: with `on_insert = { at = "2026-01-01 00:00:00 CST" }`, a script that runs in `Asia/Shanghai` stores `2025-12-31 16:00:00` UTC, China Standard Time, where an apply stores `2026-01-01 06:00:00` UTC, the Central Standard Time of America.
Write such a value so that it reads the same in any session: a timestamp with its offset, not an abbreviation, and a date as `YYYY-MM-DD`.

Five settings change how a literal reads, and no literal can carry them:

- `client_encoding`, for text that is not ASCII;
- `lc_monetary`, for `money`;
- `xmloption`, for an `xml` value that is a fragment rather than a whole document;
- `array_nulls`, for an array with a NULL element: when it is off, `{a,NULL}` reads as an array of `a` and the text `NULL`;
- `timezone_abbreviations`, for a date or a time before the Christian era: PostgreSQL looks a word up among the abbreviations of time zones before its own words, and a set of abbreviations that the server holds can name `BC`. None of the sets that PostgreSQL ships does.

The script pins them with `SET LOCAL`, as the plan read the values.
Every other setting that changes how a value reads, such as `DateStyle`, `IntervalStyle`, `TimeZone`, `standard_conforming_strings`, `backslash_quote`, `lc_numeric`, `lc_time`, and `default_text_search_config`, leaves the literals of the script as they are, and the script leaves it alone.
The tests of kortopi run on servers with only the locales C and en_US, which write `money` the same way, so they show only that pinning `lc_monetary` does no harm there.

`search_path` changes one kind of value: a value of a type that names an object of the database, such as `regclass`, `regtype`, `regproc`, or `regconfig`, also inside an array, a domain, or a composite type.
A plan reads with the search path set to `pg_catalog`, so it prints an object of `pg_catalog` without its schema, and the session that runs the script reads the name in its own search path.
The script does not pin the path, because the defaults and the triggers of its statements run in it, as those of an apply do.
With a schema `s` that holds `s.text`, `s.pg_class`, `s.english`, and `s.now()`, a script that writes `'text'`, `'pg_class'`, `'english'`, and `'now'` into columns of `regtype`, `regclass`, `regconfig`, and `regproc` stores `s.text`, `s.pg_class`, `s.english`, and `s.now` under `PGOPTIONS='-c search_path=s,pg_catalog'`, where an apply stores the objects of `pg_catalog`, and the next plan shows the difference.
Run a script that holds such values in a search path that names no schema before `pg_catalog`, such as the default `"$user", public`.

A value that is not valid UTF-8, which a database in the encoding `SQL_ASCII` can hold, cannot be written in a UTF-8 script, and is an error:

```text
kortopi: write the plan as SQL: table s.t: column "v" holds a value that is not valid UTF-8, which the encoding of the database allows: the SQL that kortopi writes is UTF-8, so correct the value in the database
```

### What the script does not do

The script makes the changes of an apply, in its order, but it does not do what an apply does around its statements:

- It takes no lock, so it does not wait for an apply that runs at the same time.
- It does not hold the number of rows that each statement writes to the plan, and it does not compare the declared tables again before the commit, as an apply does ([kortopi apply](apply.md#the-counts-of-the-writes)): the transaction is yours, and kortopi has no step between the statements and its commit. Against a database whose rows differ from the plan, an update or a deletion that finds no row changes nothing, without an error, and an insert can fail on a key. A trigger, or a rule created after the plan, that changes what a statement does, such as a trigger that rewrites a declared value, goes unnoticed until the next plan: a rule that exists when the plan runs stops the plan ([Declaration files](declaration.md#a-table-with-a-rule)).
- It does not apply `--max-delete`, it does not follow the foreign keys of the deletions again after the inserts and updates, and it does not check what the deletions did, nor what its writes change beyond the plan, nor report it in the tables of `allow_unplanned_changes`.
- An update sets only the columns that differ, so it needs `UPDATE` on those columns alone, and fires `UPDATE OF` triggers for those columns alone.
- It does not check the `session_replication_role` of the session that runs it, as an apply does. The names of its header hold for a session of `origin`: a session of `replica` fires only the triggers and the rules enabled with `ENABLE REPLICA` or `ENABLE ALWAYS`, and runs no action of a foreign key.
- It updates one row in each statement, where an apply updates the rows of a table in one statement. PostgreSQL checks a foreign key that is not deferred, and a unique constraint that is `DEFERRABLE` even while it is not deferred, at the end of each statement. So a change that holds only once every row of a table has changed works in an apply and fails in the script: two rows that swap the values of such a unique constraint, or a value that other rows of the same table reference, such as the code of a parent category, changed together with those references. Run in one transaction, the script then fails and changes nothing. Run an apply instead, or make the constraint `DEFERRABLE` and defer it in the transaction of the script, with `SET CONSTRAINTS ... DEFERRED` before the updates. A unique constraint that is not deferrable is checked row by row, so two rows cannot swap its values in an apply either.
- The order and the deferrals count the deletions, as for an apply with `--allow-delete`, so the script stays in order when you uncomment them.
- A cycle of foreign keys that an apply refuses is no error. Its tables stand in the order of their names, under a comment that says which foreign keys may make statements fail, and to declare one of them `DEFERRABLE`. When only the deletions make an apply refuse the cycle, the comment says that an apply with `--allow-delete` refuses it and one without it does not.

A declaration whose references hold IDs that differ between environments, such as the UUID of a referenced row, gives a script that runs only where those IDs are the same ([ADR-0020](../adr/ADR-0020-runnable-sql-instead-of-generated-migrations.md)).

## Errors

The plan goes to standard output, and errors go to standard error as `kortopi: <message>`, one line for each error, except a failed connection, which gives a line for each attempt too ([Connect to the database](#connect-to-the-database)).
A failed plan prints nothing on standard output, unless the write of the plan itself fails, which can leave a part of the plan there.

A plan whose standard output cannot be written, as on a device that is full, or into a pipe whose reader has gone, as in `kortopi plan | head` once `head` has exited, ends with status 1, also with `--exit-code`, and with the error of the write:

```text
kortopi: write the plan: write /dev/stdout: broken pipe
```

The words after `write /dev/stdout:` are those of the system: `broken pipe` on Linux and macOS, and others on Windows.
The plan is one write: a plan that the pipe takes whole before its reader exits ends as before, and a plan that the reader leaves before the pipe has taken all of it fails.
So it is for a plan written after the reader has exited, and for a plan larger than the pipe holds whose reader exits before it has read it all, as `head` does after its first lines.

kortopi checks in this order:

1. It reads `kortopi.toml` and the files of the declaration, and narrows the plan with `--schema`. A mistake here is reported before kortopi connects to a database, and the first mistake stops the plan.
2. It connects, reads the catalogs, and checks the match key, the declared columns, and the mode of every table, that no partition is declared together with a partitioned table above it, that no declared name differs from a name of the database only in white space, case, or Unicode normalization form, and that no table has a rule that would rewrite the statements of an apply ([Declaration files](declaration.md#a-table-with-a-rule)). With `--no-pending`, it also checks that the database has every declared table and column. It checks the columns of `on_insert` too, and lets PostgreSQL read their values. Every mistake of every table is reported together. A unique key that exists but cannot match rows, because its index uses another collation than its column or another operator class than the default class of the type of the column, is partial, holds an expression, or is not valid, or because it is `DEFERRABLE`, and a primary key whose index is not valid, are named in the error with the reason ([Declaration files](declaration.md#a-key-that-cannot-match-rows)). A table that holds a foreign table as a partition can have no key, and the error says so in place of its keys, whatever keys it has.
3. It loads and compares the tables one at a time. The first error stops the plan: a missing privilege, row-level security, a value that its column rejects, a key that two rows hold, NULL in a key or in a NOT NULL column, a word for the current time in a date or time column, a table that another session changed after the plan began ([A schema change during a run](#a-schema-change-during-a-run)), or another error of the database.
4. It checks that the rows to insert of each table get a value for every column that is `NOT NULL` and has no default. A column that neither the declaration nor `on_insert` names is a mistake, and the mistakes of all tables are reported together, before an error of step 3 if one stopped the plan.
5. When rows are to be deleted, it follows the foreign keys that reference them. A declared row that the deletions would delete, or whose declared column they would set to NULL or to its default, is a mistake, reported with those of step 4 ([kortopi apply](apply.md#declared-rows-in-the-way)).
6. With `--format sql`, it reads the foreign keys and writes the script. An error here starts with `write the plan as SQL:`.

[Declaration files](declaration.md#common-mistakes) lists the common mistakes and their messages.

A crash of kortopi, on a bug of its own, ends the plan with status 1: its error starts with `kortopi: internal error:`, the stack of the crash follows it, for the report of the bug, and the last line is `kortopi: the plan was stopped, and the database is as it was`.
A crash that kortopi cannot report prints the report of the runtime of Go alone, and ends the plan with 134 on Linux and macOS, and with 2 on Windows, before kortopi starts, and on a system that refuses what kortopi sets up for such a crash ([Run kortopi from scripts](automation.md#a-crash-of-kortopi)).

## Exit status and drift

| Status | Meaning |
|---|---|
| 0 | The plan was made. With `--exit-code`, there is also nothing to apply: the database matches the declaration, but for the values of the tables of mode `insert`, which a plan does not compare, and for the stored rows that tables of mode `upsert` and `insert` hold beyond the declaration, which a plan counts and their modes do not delete. |
| 1 | The plan failed: a wrong flag, a mistake in the declaration, a table or a column that the database lacks with `--no-pending`, a table that another session changed during the plan, a database error, a standard output that could not be written, an interrupt, or a crash that kortopi reports. |
| 2 | Only with `--exit-code`: the plan is not empty. |

A crash that kortopi cannot report gives a status of the runtime of Go instead: 134 on Linux and macOS, and 2 on Windows and on a system that refuses what kortopi sets up for such a crash, as the start of the runtime gives on every platform ([Run kortopi from scripts](automation.md#a-crash-of-kortopi)).

Without `--exit-code`, a plan that shows changes exits with 0, so a pull request that changes master data does not fail on its own plan.

With `--exit-code`, a plan detects drift: any row to insert, update, or delete, and any table or column that waits for a schema change, gives status 2.
With `--no-pending` too, such a table or column gives status 1 instead.
The status is the same with `--format sql`.
The stored rows that a table of mode `upsert` or `insert` holds and the declaration lacks are no drift for the status: their mode deletes none of them, so they are no change of the plan, and the plan counts them on its lines instead ([Stored rows that the declaration lacks](#stored-rows-that-the-declaration-lacks)).
The status is the same when the plan could not count them.
A scheduled job that compares the database with the declaration of its main branch prints the plan to its log, tells the three outcomes apart, and can look for the line that sums up those rows too:

```sh
status=0
kortopi plan --dir data --exit-code > plan.txt || status=$?
cat plan.txt
case "$status" in
  0) echo "there is nothing to apply" ;;
  2)
    if grep -q '^Plan: ' plan.txt; then
      echo "the database has drifted from the declaration"
    else
      echo "the check failed"
    fi
    ;;
  *) echo "the check failed" ;;
esac
if grep -q '^Not declared:' plan.txt; then
  echo "tables of mode upsert or insert hold stored rows that the declaration lacks"
fi
```

The job reads status 2 as a drift only with the summary line of the plan, which starts with `Plan:`: a plan as text that is not empty always prints it, and a crash that ends a plan with 2, on Windows, in the start of the runtime, or on a system that refuses what kortopi sets up for a crash, never does.
The `|| status=$?` keeps a shell with `set -e` from stopping on status 2, and a `grep` that finds no line does not stop it either, because it is the condition of an `if`.
A plan that fails prints its error on standard error, which the job prints to its log as it comes.

A plan as SQL prints no line `Plan:`. Its script starts with the line `-- Written by kortopi` when the plan is not empty, and with `-- No changes` when it is empty ([Print the plan as SQL](#print-the-plan-as-sql)), so the job looks for that first line instead:

```sh
status=0
kortopi plan --dir data --exit-code --format sql > plan.sql || status=$?
cat plan.sql
case "$status" in
  0) echo "there is nothing to apply" ;;
  2)
    if grep -q '^-- Written by kortopi' plan.sql; then
      echo "the database has drifted from the declaration"
    else
      echo "the check failed"
    fi
    ;;
  *) echo "the check failed" ;;
esac
```

The reasons for this behavior are in [ADR-0016](../adr/ADR-0016-plan-by-reading-the-target-database.md), [ADR-0020](../adr/ADR-0020-runnable-sql-instead-of-generated-migrations.md), [ADR-0021](../adr/ADR-0021-cli-with-subcommands.md), [ADR-0024](../adr/ADR-0024-plan-in-one-rolled-back-transaction-and-print-what-differs.md), [ADR-0029](../adr/ADR-0029-print-the-plan-as-sql-in-the-order-of-an-apply.md), [ADR-0031](../adr/ADR-0031-stop-on-rows-declared-twice-and-near-names-and-claim-only-what-was-compared.md), [ADR-0034](../adr/ADR-0034-let-a-plan-stop-on-every-name-that-the-database-lacks.md), [ADR-0038](../adr/ADR-0038-stop-on-a-rule-of-a-table-that-an-apply-would-write-through.md), and [ADR-0039](../adr/ADR-0039-plan-and-guard-the-whole-effect-of-deletions.md). The later decisions about it are in [ADR-0046](../adr/ADR-0046-count-the-stored-rows-that-the-declaration-lacks-in-modes-that-delete-no-row.md), [ADR-0050](../adr/ADR-0050-sum-up-the-levels-that-repeat-a-foreign-key-in-one-line-of-the-plan.md), [ADR-0051](../adr/ADR-0051-let-the-settings-name-the-tables-that-the-deletions-of-an-apply-may-change-beyond-its-plan.md), [ADR-0057](../adr/ADR-0057-pin-in-the-plan-as-sql-every-setting-that-no-literal-can-carry.md), and [ADR-0068](../adr/ADR-0068-report-a-crash-with-status-1-and-its-outcome-and-end-the-others-with-sigabrt-and-no-core-file.md).
