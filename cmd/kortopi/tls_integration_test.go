//go:build integration

package main

import (
	"maps"
	"path/filepath"
	"strings"
	"testing"

	"github.com/ma-chisuke/kortopi/internal/postgres/pgtest"
)

// The command over TLS, against a server of its own of each version, whose
// certificate an authority of the test signs for the host that the tests
// reach: the settings of TLS reach a plan, and both connections of an apply
// with deletions, the second of which reads for the check after the
// deletions (ADR-0048); each verifies the server against the authority that
// sslrootcert names, and settings that libpq refuses stop the command
// before it connects (ADR-0062).
func TestCommandOverTLS(t *testing.T) {
	authority := pgtest.NewAuthority(t, "kortopi test authority")
	other := pgtest.NewAuthority(t, "another authority")
	for _, base := range eachServer(t) {
		t.Run(base.Name, func(t *testing.T) {
			t.Parallel()
			cert, key := authority.Issue(t, base.Host())
			db := base.StartTLS(t, cert, key).Database(t)
			db.Exec(t, e2eSchema)
			dir := writeFiles(t, e2eFiles)
			// withTLS returns the e2e of the database whose command connects with
			// the settings of TLS of ssl. sslcertmode disable keeps the driver from
			// reading a client certificate of this machine.
			withTLS := func(ssl map[string]string) *e2e {
				e := connect(t, db)
				e.settings["sslcertmode"] = "disable"
				maps.Copy(e.settings, ssl)
				return e
			}
			verifyFull := map[string]string{"sslmode": "verify-full", "sslrootcert": authority.File}

			code, stdout, stderr := withTLS(verifyFull).plan(t, "--dir", dir)
			checkRun(t, code, stdout, stderr, exitOK, e2ePlan)
			code, stdout, stderr = withTLS(map[string]string{"sslmode": "verify-ca", "sslrootcert": other.File}).plan(t, "--dir", dir)
			checkRun(t, code, stdout, stderr, exitError, "", "x509: certificate signed by unknown authority")
			code, stdout, stderr = withTLS(map[string]string{"sslmode": "require", "sslrootcert": "system"}).plan(t, "--dir", dir)
			checkRun(t, code, stdout, stderr, exitError, "",
				"kortopi: read the connection settings: PGSSLROOTCERT is system, which trusts the authorities of the system, "+
					`and libpq allows that only with sslmode verify-full, but PGSSLMODE is "require": `+
					"set PGSSLMODE to verify-full, or name the certificate of the authority that signed the certificate of the server in PGSSLROOTCERT instead\n")

			// sslnegotiation direct, which servers of 17 and later take.
			if base.Major >= 17 {
				code, stdout, stderr = withTLS(map[string]string{"sslnegotiation": "direct", "sslmode": "verify-full", "sslrootcert": authority.File}).plan(t, "--dir", dir)
				checkRun(t, code, stdout, stderr, exitOK, e2ePlan)
			}

			e := withTLS(verifyFull)
			code, stdout, stderr = runTest(t, append([]string{"apply", "--dir", dir, "--allow-delete"}, e.conn...), e.dialects(t))
			if code != exitOK || !strings.HasSuffix(stdout, "\nApplied: 3 inserted, 2 updated, 1 deleted.\n") {
				t.Errorf("apply over TLS: exit status %d\nstdout:\n%s\nstderr:\n%s", code, stdout, stderr)
			}
		})
	}
}

// sslmode verify-full without a root certificate file stops the command
// before it connects, and the error names the file that libpq looks for, in
// the home directory. The command reads the settings from the environment,
// as the binary does: the test sets it, so it does not run in parallel.
func TestCommandWithoutARootCertificate(t *testing.T) {
	db := pgtest.Servers()[0].Database(t)
	db.Exec(t, e2eSchema)
	e := connectFromEnvironment(t, db)
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	t.Setenv("APPDATA", home)
	t.Setenv("PGSSLMODE", "verify-full")
	code, stdout, stderr := e.plan(t, "--dir", writeFiles(t, e2eFiles))
	checkRun(t, code, stdout, stderr, exitError, "",
		"kortopi: read the connection settings: sslmode verify-full verifies the certificate of the server against a root certificate, "+
			`and root certificate file "`+filepath.Join(home, ".postgresql", "root.crt")+`" does not exist, nor does PGSSLROOTCERT name another: `+
			"name the certificate of the authority that signed the certificate of the server in PGSSLROOTCERT, "+
			"or set PGSSLROOTCERT to system to trust the authorities of the system, which needs sslmode verify-full, "+
			"or set PGSSLMODE to a mode that does not verify the server\n")
}
