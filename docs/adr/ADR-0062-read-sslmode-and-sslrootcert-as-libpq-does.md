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

The rules follow the source of libpq 16, 17, and 18: `connectOptions2`, `conninfo_add_defaults`, and `parseServiceFile` of `fe-connect.c`, and `initialize_SSL`, which starts TLS.

What kortopi reads:

- kortopi reads `sslmode`, `sslrootcert`, `sslcrl`, `sslcrldir`, `ssl_min_protocol_version`, `ssl_max_protocol_version`, and `sslnegotiation` from the service that `PGSERVICE` names, which wins over the environment, and then from `PGSSLMODE`, `PGSSLROOTCERT`, `PGSSLCRL`, `PGSSLCRLDIR`, `PGSSLMINPROTOCOLVERSION`, `PGSSLMAXPROTOCOLVERSION`, and `PGSSLNEGOTIATION`, as libpq does. When neither `PGSSLMODE` nor the service sets an `sslmode`, a value of `PGREQUIRESSL` that starts with `1` gives `require`. A variable that is set but empty is unset for kortopi, where libpq takes the empty value (the other differences below).
- Without a file that a setting names, the root certificate file is the default one of libpq: `.postgresql/root.crt` in the home directory, which is `HOME`, or, when `HOME` is not set, the home directory that the user database gives, as the Go runtime reads it. On Windows, it is `postgresql\root.crt` in the directory of the application data of the user: libpq asks the system for that directory, and kortopi reads `APPDATA`, which names it unless the environment of the process changed it. The default certificate revocation list is `root.crl` in the same directory.
- kortopi reads the service file once for a connection, before the driver does, for these settings and for the passwords of ADR-0060, and finds it as the driver does, but for the file that only the driver reads on Windows, below.
- kortopi looks for the files that it reads or checks itself, the service file, the password file, the default root certificate file, and the default revocation list, at their paths as given, as the system opens them, as libpq and the driver do. Outside Windows, a symbolic link followed by `..` leads to the parent of the target of the link, and not to the directory of the link, which a clean of the path would name; Windows resolves `..` in the text of the path, as a clean does, and kortopi reads the clean path there.
- A service file that is not a regular file, such as a pipe that `PGSERVICEFILE=<(...)` of a shell gives, stops the run before anything reads it. The driver would read it again, and find it empty or wait for a writer, so kortopi could not know with which settings the driver connects. This changes a point of ADR-0060: its sentences that a service file that is not a regular file is left to the driver alone, among its rules and in its confirmation of `TestHostPasswordsOfAPipe`, no longer hold. A setup that connected so, as `psql` connects, now stops, and gives the service in a regular file. A regular file that something changes between the read of kortopi and that of the driver can still give the driver other settings; kortopi does not guard against that.
- kortopi reads the service file line by line, without the white space of the C locale at both ends of a line. It skips an empty line and one that starts with `#`, takes a line that is `[name]` alone for the start of a section, and in the section of the service splits each line at its first `=` and takes the first value of a keyword, as libpq does. It accepts only a plain file, for which kortopi knows no difference between libpq and the module with which the driver reads the file, and stops before anything is sent, with an error that names the file and the line, and no value:
  - anywhere in the file: a control byte other than tab, line feed, and carriage return, such as a NUL byte, at which libpq ends the line and the module does not, or 0x1A, at which libpq ends the file on Windows, where it opens the file in text mode; a line that starts with a byte of 0x80 or above, which libpq in some locales, or the module, takes for white space when it belongs to a character such as U+00A0 or U+3000, so that a section can start for one of them alone; and a line that starts with `[` and is not `[name]` alone, which libpq takes for a section and the module for a setting, or which the two take for sections of different names;
  - up to the end of the section of the service, where libpq stops reading: a line of 1023 bytes or more, counting its end of line, which libpq refuses;
  - a second section of the service, which libpq does not read and the module reads in place of the first;
  - in the section of the service: a line that starts with `ldap`, which libpq built with LDAP takes for the address of a lookup of the settings, which kortopi cannot do; a line without `=`; white space before the `=`, as in `host = db.example.test`, which libpq takes for a part of the keyword and the module drops; a line that sets `service`; a keyword that libpq 18 does not know, compared exactly, as libpq compares it, which libpq refuses, and which the driver sends to the server or takes for a setting of its own, as `database`; and a keyword without a value, which libpq takes over the environment: libpq refuses an empty `sslmode`, where kortopi would have taken a default.

  kortopi carries the keywords of libpq 18, which hold those of libpq 15 to 17. kortopi also parses the file with the module, and stops with its error where only the module stops. On a plain file, the two readings can differ only in the value of a keyword: one that is set twice, of which the module keeps the last value, or one with white space after the `=`, or with white space of Unicode at its end, such as U+00A0, which the module trims and the C locale does not hold. kortopi stops then too, and names the keywords, and no value. The settings of TLS and the passwords of ADR-0060 come from the reading of kortopi. The tests name the cases: a NUL byte, 0x1A, a vertical tab, 0x7F, a byte 0xA0 or the white space U+3000 before `[`, a line that starts with `[` and does not end with `]`, `[deploy]]`, white space before `[`, a second section, a line of LDAP, a keyword in capitals, white space around `=`, `host = db.example.test`, a setting of the server, `database`, `servicefile`, an empty value, a keyword set twice with another value, white space after `=`, white space of Unicode at the end of a value, a line before any section, and a line without `=` in another service.

What kortopi refuses, before it sends anything:

- With `sslmode` `verify-ca` or `verify-full` and no root certificate file, kortopi stops. The error names the file that kortopi looked for, and says to name the certificate of the authority in `PGSSLROOTCERT`, to set `PGSSLROOTCERT` to `system` with `verify-full`, or to choose an `sslmode` that does not verify the server.
  The rule holds when a host of the list is reached over TCP. Over a Unix socket, which has no TLS, libpq verifies nothing, and neither does kortopi. kortopi decides before it tries any host, so it refuses a list that holds a Unix socket and a host over TCP, such as `PGHOST=/var/run/postgresql,db.example.test`, where libpq connects over the socket when it can.
- `sslrootcert=system` trusts the authorities of the system, with `sslmode` `verify-full`, which is its default. With any other `sslmode`, kortopi stops, also over a Unix socket, as libpq does.
- An `sslnegotiation` other than `postgres` and `direct`, compared exactly, as libpq 17 and 18 compare it, stops the run; the driver takes any other value, such as `Direct`, for `postgres`. `sslnegotiation=direct` with an `sslmode` other than `require`, `verify-ca`, or `verify-full`, also with none, stops the run, also over a Unix socket, as libpq 17 and 18 refuse it. With `direct`, kortopi also stops a handshake of TLS in which the server did not select the protocol `postgresql`, before anything is sent, as libpq 17 and 18 do; the driver offers the protocol and does not check what the server selected. libpq 15 and 16 do not know the setting: they ignore `PGSSLNEGOTIATION`, and stop on `sslnegotiation` in a service as on a keyword that they do not know.
- A certificate revocation list that `sslcrl` or `sslcrldir` names stops the run when a root certificate file verifies a host over TCP, also a list that does not exist, and so does the default one when it exists: kortopi cannot check one. libpq checks the certificate of the server against a list that it can load, and ignores one that does not exist. With `sslrootcert=system`, libpq reads no list, and kortopi does not stop.
- A version of TLS that libpq does not know, compared in any case, as libpq compares it, stops the run, and so does a lowest version above the highest, where the lowest is TLSv1.2 when its setting is unset, as libpq takes it then. A service gives no empty lowest version, and kortopi takes an empty variable for an unset one, where libpq sets no lowest (the other differences below).
- On Windows, the driver reads `.pg_service.conf` in the home directory when there is none in the application data of the user, a file that libpq never reads. When the driver would read that file, kortopi stops, names it, and says to move it to the place where libpq looks for it, or to name it in `PGSERVICEFILE`.
- libpq looks for the root certificate file once TLS starts: after the server has accepted its request for TLS, or at once with `sslnegotiation=direct`. kortopi stops before it sends anything, and so before it tries any host: the run fails as with libpq, but where libpq reaches a Unix socket of the list first.

Settings of libpq that neither kortopi nor its driver honors stop the run before anything is sent, so that a setting means what it means in libpq, or the run stops:

- `PGHOSTADDR` or `PGREQUIREPEER` set to a value, and `PGGSSENCMODE` with another value than `disable` and `prefer`. The driver reads none of them: kortopi would connect to the host of `PGHOST`, or to the local socket, instead of the address; without the check of the user that the server of a Unix socket runs as; or without the encryption of GSS that libpq requires. `disable` and `prefer` pass: kortopi never encrypts with GSS, which both allow, as libpq connects with `prefer` when it cannot encrypt with GSS.
- In a service, a keyword of libpq that neither kortopi nor its driver uses, and that the server takes for no setting of its own: `hostaddr`, `fallback_application_name`, `sslcompression`, `requirepeer`, `gssencmode`, `gsslib`, `gssdelegation`, `load_balance_hosts`, `scram_client_key`, `scram_server_key`, `oauth_issuer`, `oauth_client_id`, `oauth_client_secret`, `oauth_scope`, and `sslkeylogfile`. The driver would send it to the server as a setting of the session. The error names the keyword. `gssencmode` stops in a service also with `disable` or `prefer`, since the driver would send it.

What kortopi gives the driver, and checks:

- kortopi gives the driver the root certificate file and the `sslmode` that it decided, so that the driver takes neither from its own reading of the service file nor from defaults of its own, and the lowest and the highest version of TLS, which it sets in the configuration of TLS of each host. With `sslnegotiation=direct`, it gives each configuration of TLS the check of the protocol above. It takes `sslcrl`, `sslcrldir`, `ssl_min_protocol_version`, and `ssl_max_protocol_version`, which the driver would send to the server, out of the settings of the session.
- Once the driver has built its configuration, kortopi checks each host over TCP. When kortopi verifies the server, with `verify-ca`, `verify-full`, or `require` with a root certificate file, the configuration must use TLS, and either leave the verification of Go on or set a check of the certificate of its own, as the driver does for `verify-ca`; kortopi does not check what that check of the driver does. With `verify-full`, the verification of Go must be on, with the name of the host for the name of the server. A configuration that verifies the server must hold authorities of its own, unless `sslrootcert` is `system`: with none, Go would take those of the system. The check does not compare these authorities with those of the root certificate file. kortopi gives the driver its `sslmode` and its root certificate file, so the check holds; a later difference in what it checks, as after a change of the driver, stops the run. It does not check that the check of the protocol of a direct handshake is in place.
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
- A root certificate file that holds only an intermediate certificate, or the certificate of the server itself when an authority signed it, is accepted by kortopi, and refused by `psql`; both accept the certificate of a server that signs itself.
- With `sslsni=0` and `verify-full`, kortopi sends the name of the server in the handshake of TLS, which libpq does not.
- An empty `PGSSLMODE` is unset for kortopi, and an error for `psql`.
- An empty `PGSERVICE` is unset for kortopi, which reads no service, where libpq looks for a section with an empty name and stops without one.
- An empty `PGSERVICEFILE` is unset for kortopi, which reads the default service file, where libpq stops, as on a file that does not exist.
- An empty `PGSSLNEGOTIATION` is unset for kortopi, and an error for libpq 17 and 18.
- An empty `PGGSSENCMODE` is unset for kortopi, and an error for libpq.
- An empty `PGSSLMINPROTOCOLVERSION` is unset for kortopi, which takes TLSv1.2 as the lowest version, where libpq sets no lowest.
- `tcp_user_timeout` in a service goes to the server as a setting of the session, which sets the timeout of the socket of the server, where libpq sets that of its own socket.
- The driver does not read `PGLOADBALANCEHOSTS`, `PGKRBSRVNAME`, `PGGSSLIB`, `PGGSSDELEGATION`, or `PGSSLCOMPRESSION`, and neither does kortopi: they change nothing.
- A line before any section, or a line without `=` in another service, which libpq does not read, stops kortopi with the error of the module, where `psql` connects; so does a line of 64 KiB or more, not counting its end of line, after the section of the service, which is longer than the module reads.
- libpq trims the white space of the locale of its process at the ends of a line, which on some systems holds bytes of characters such as U+00A0; kortopi trims that of the C locale alone, so a value that ends with such a byte, as of a password, can differ.
- kortopi does not read the service file of the whole system, `pg_service.conf` in `PGSYSCONFDIR`, which libpq reads when the service file of the user lacks the service, or when the user has no default service file: kortopi then stops, as on a service that is not found. A `PGSERVICEFILE` that does not exist stops libpq too.
- With `HOME` not set, libpq reads the service file in the home directory that the user database gives; kortopi and the driver read none, and stop on a service.
- With `HOME` not set, the home directory of the default root certificate file comes from the user database as the Go runtime reads it, which can differ from what libpq reads, as when the runtime reads the file of the users alone.
- On Windows, kortopi reads `APPDATA` for the directory of the application data of the user, where libpq asks the system.
- On Windows, libpq reads the service file in text mode, and counts the end of a line as one byte: a line of 1021 bytes and CR LF is read by libpq, and refused by kortopi.
- The default service file and password file are those of the driver, whose paths are a clean of `HOME/.pg_service.conf` and `HOME/.pgpass`; libpq opens the paths as written, which lead elsewhere outside Windows when `HOME` holds a symbolic link followed by `..`.
- With `PGGSSENCMODE=prefer`, which is also the default of libpq built with GSSAPI, libpq encrypts with GSS when it has a credential cache and the server accepts, where kortopi never encrypts with GSS.
- The authorities of `sslrootcert=system` can differ: libpq loads the default certificate paths that it was built with, and Go, on macOS and Windows, asks the verifier of the platform, unless `SSL_CERT_FILE` or `SSL_CERT_DIR` is set.

### Consequences

- Good, because `PGSSLMODE`, `PGSSLROOTCERT`, and a service mean the same in kortopi and in the programs of PostgreSQL.
- Good, because a missing root certificate file stops a run that asked for verification before it sends anything, with an error that names the file.
- Good, because `system` with an `sslmode` other than `verify-full` is refused, as in libpq, instead of being run as `verify-full`.
- Good, because the versions of TLS and `PGREQUIRESSL` take effect, and a revocation list, which kortopi cannot check, stops the run instead of being dropped.
- Good, because kortopi stops on a service file that libpq and the driver read differently in the ways that kortopi knows, and on any difference between its reading of the service and that of the driver; the list of the other differences names the rest.
- Good, because a service with a keyword of libpq that neither kortopi nor its driver uses stops before anything is sent. Such a service never connected to a server of PostgreSQL reached directly, which refuses the setting after the authentication; only something between kortopi and the server that drops the settings of the startup message could have let it through.

- Bad, because a setup that relied on the authorities of the system without saying so, with `verify-ca` or `verify-full` and no root certificate file, now stops. Such a setup sets `PGSSLROOTCERT=system` with `PGSSLMODE=verify-full`, or names the certificate of its authority in `PGSSLROOTCERT`. One with `verify-ca` has to move to `verify-full` to use `system`.
- Bad, because a setup with `PGSSLROOTCERT=system` and an `sslmode` other than `verify-full`, which the driver ran as `verify-full`, now stops. It sets that `sslmode` to `verify-full` where it is set, in `PGSSLMODE` or in the service, or removes it.
- Bad, because a service file that is not a regular file now stops the run.
- Bad, because a service file that is not plain now stops the run, where the driver read it before: a control byte other than tab, line feed, and carriage return; a line that starts with a byte of 0x80 or above; a line that starts with `[` and is not `[name]` alone; a second section of the service; and, in the section of the service, a line that starts with `ldap`, a keyword that libpq does not know, such as a setting of the server like `search_path`, or `database`, which the driver took for `dbname`, white space before the `=`, as `host = db.example.test`, which the driver trimmed, and a keyword without a value. So does a keyword that is set twice with another value, or with white space after the `=`, or with white space of Unicode at the end of its value, such as a no-break space pasted after a password, which libpq reads without a word.
- Bad, because a line of 1023 bytes or more, counting its end of line, before the end of the section of the service, and a line that sets `service` in the section, now stop the run, as they stop libpq; the driver read them before.
- Bad, because kortopi carries the keywords of libpq 18: a keyword that a later libpq adds stops the run, when it is in a service, until a release of kortopi knows it. A keyword that libpq 18 knows and an older libpq does not, such as `sslnegotiation` for libpq 15 and 16, passes, where the older `psql` stops.
- Bad, because on Windows, a service file in the home directory, which the driver read when there was none in the application data of the user, now stops the run.
- Bad, because an `sslnegotiation` other than `postgres` and `direct`, such as `Direct`, which the driver took for `postgres`, now stops the run.
- Bad, because `PGREQUIRESSL=1`, which kortopi ignored, now takes effect: a server without TLS fails, and with a default root certificate file, the chain of the certificate of the server is verified.
- Bad, because the versions of TLS, which kortopi ignored, now take effect: a value that libpq does not know stops the run, so does a lowest version above the highest, also a highest below TLSv1.2 without a lowest, and a bound that the server cannot meet fails the handshake.
- Bad, because `sslnegotiation=direct` with `disable`, `allow`, or `prefer`, or with no `sslmode`, now stops: the driver had connected, with `prefer` over TLS without verification, and with `allow` and `disable` without TLS.
- Bad, because a revocation list now stops a run with a root certificate file, also one that never set an `sslmode`: the default `prefer`, with both `~/.postgresql/root.crt` and `~/.postgresql/root.crl` there. A `PGSSLCRL` that names a file that does not exist stops it too, where libpq ignores the file without a word. Such a setup unsets the setting, or moves the default file away, and connects without that check.
- Bad, because with `HOME` not set, kortopi now reads `root.crt` in the home directory of the user database: `require` then verifies the server against it, and such a file that is not PEM or cannot be read stops every `sslmode`.
- Bad, because `PGHOSTADDR` or `PGREQUIREPEER` set to a value, or `PGGSSENCMODE=require`, which kortopi ignored, now stops the run. With `PGHOSTADDR`, kortopi connected to `PGHOST` or to the local socket instead of the address, and with `PGGSSENCMODE=require`, without the encryption of GSS. `PGREQUIREPEER` stops the run whatever the hosts are: on a Unix socket, libpq checks the user that the server runs as, which kortopi cannot; over TCP, libpq checks nothing and connects, and kortopi stops all the same, with one rule for the variable. Such a setup names the host in `PGHOST`, or unsets the variable.
- Bad, because a list of hosts with a Unix socket and a host over TCP, with `verify-ca` or `verify-full` and no root certificate file, stops, where `psql` connects over the socket.

- Bad, because kortopi reads the service file and looks for the default root certificate file itself, besides the driver, and has to read the same service file as the driver, whose rules it follows for that.
- Bad, because libpq 15 does not know `system`, and reads it as the name of a file. kortopi follows libpq 16 and later.

### Confirmation

- In `internal/postgres`, `TestTLSSettings` confirms the decision for each row of a table that follows libpq, on a system that the test gives: the defaults on Windows and without `HOME`, the service file of the home directory on Windows, the service file and the cases of its rules named above, a pipe, `PGREQUIRESSL`, revocation lists, versions of TLS, and the values of `sslnegotiation`. It does not go through the driver.
- `TestReadConnection` confirms, through the path that a connection takes, that kortopi gives the driver the `sslmode` of `PGREQUIRESSL`, sets the versions of TLS, and refuses a revocation list, the default one included, `sslnegotiation=direct` with `prefer`, `sslnegotiation=Direct`, versions of TLS that libpq refuses, each rule of a plain service file, a service that the two read differently, and a configuration of the driver that verifies against the authorities of the system. Each of these steps and rules fails a row when it is taken out, but for the check of a service that the reading of kortopi does not find, which the driver reports first. The service file of the home directory on Windows and the limit of a line of the module are confirmed in `TestTLSSettings` alone.
- `TestReadConnection` also confirms that `PGHOSTADDR`, `PGREQUIREPEER`, and `PGGSSENCMODE=require` stop the run, and that `disable` and `prefer` pass; `TestTLSSettings` and `TestReadConnection` that a keyword of a service that kortopi does not support stops it.
- `TestReadConnectionThroughALink` confirms, with a real symbolic link, that kortopi reads the service file and the password file, and finds the default root certificate file, where the system opens them; it confirms the side of Windows, which reads the clean path, only where it runs on Windows, which CI does not. `TestDirectNegotiationProtocol` confirms, against local listeners of TLS, that with `sslnegotiation=direct` kortopi sends nothing to a server that selects no protocol, and its startup message to one that selects `postgresql`.
- `TestConnConfigTLS` confirms the files that the driver reads and the errors of a file that it cannot read, `TestCheckDriver` the check of what the driver built, also of a configuration that verifies another name, `TestApplyToDriver` the versions of TLS, `TestRefusedTLSSendsNothing` that refused settings send nothing, and `TestHostPasswordsOfAPipe` a service file that is a pipe.
- The integration test `TestTLS` in `internal/postgres` confirms the rules against a server with TLS of each version whose certificate an authority of the test signs, through a proxy that counts the connections: the authority given, another authority, a certificate for another name, no root certificate, the default file, a service that repeats a keyword, a service file that is not a regular file, the second connection of an apply, also at a server that another authority signed, `sslnegotiation=direct` with `verify-full` and with `require`, which connects and runs a query on 17 and 18 and fails in the handshake on 15 and 16, whose servers do not know it, and, on Linux, `system`.
- `TestCommandOverTLS` and `TestCommandWithoutARootCertificate` in `cmd/kortopi` confirm them for the command, `TestCommandOverTLS` also a plan with `sslnegotiation=direct` on 17 and 18.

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
  - the rows of `verify-ca`, `verify-full`, `require`, `prefer`, `allow`, `disable`, `system`, the service file, the default file, `HOME` not set, and the files that do not exist or cannot be read, with libpq 15.20, 16.16, and 17.12, from the images of PostgreSQL whose `psql` runs the libpq of their own version, and with libpq 18.7, from the images that load libpq 18.7 whatever the version of their server. libpq 16, 17, and 18 behaved alike; libpq 15 read `system` as the name of a file.
  - the rows of a service that repeats its section or a keyword, `PGREQUIRESSL`, the versions of TLS, and a list of hosts with a Unix socket, with libpq 16.16 and 18.7.
  - the line rules of a service file, `sslnegotiation=direct`, and a highest version of TLS alone, with libpq 16.16, 17.12, and 18.7. libpq 16 ignored `PGSSLNEGOTIATION`.
  - the rules of a plain service file and the variables that are set but empty, with libpq 16.16, 17.12, and 18.7, each built with LDAP: a keyword in capitals, `database`, and `servicefile` were syntax errors; after a line of LDAP whose lookup failed, libpq read on, and connected without TLS on the `sslmode=disable` after it; an empty `sslmode` and `sslnegotiation=Direct` were refused; a NUL byte ended the line; `[deploy]]` started the section of the service; a byte 0xA0 and U+3000 before `[deploy]` were no white space in the locale of the images; an empty `PGSERVICE`, `PGSERVICEFILE`, and, from libpq 17, `PGSSLNEGOTIATION` stopped `psql`; with `HOME` not set, and with `PGSYSCONFDIR`, `psql` read the service file of the user database and of the system. libpq 16 took `sslnegotiation` in a service for a keyword that it does not know.
  - a service file with 0x1A after a comment, as `#\x1a` and CR LF, then `sslmode=disable`, and `sslnegotiation=direct` against a listener of TLS that selects no protocol, with libpq 16.16, 17.12, and 18.7: on Linux, libpq read the `sslmode` after 0x1A; libpq 17 and 18 closed the direct connection to a listener that selected no protocol before they sent anything, and sent their startup message to one that selected `postgresql`; libpq 16 does not know `sslnegotiation`.
  - `PGHOSTADDR`, `PGREQUIREPEER`, and `PGGSSENCMODE`, with libpq 16.16, 17.12, and 18.7: with `PGHOSTADDR=127.0.0.1`, `PGSSLMODE=require`, and no `PGHOST`, `psql` connected to the address over TLS, and without them over the socket; with `PGREQUIREPEER=nobody`, it stopped on the socket of a server that runs as `postgres`; with `PGGSSENCMODE=require` and no credentials of GSS, it stopped, and it connected with `prefer` and `disable`.
  - the revocation lists, the defaults on Windows, the text mode of Windows, the authorities of the system on macOS and Windows, the white space of the locales of other systems, and the other differences from libpq are taken from the source of libpq and from a review of this change, and were not run here.
- The reference for users: [docs/reference/plan.md](../reference/plan.md#verify-the-server)
