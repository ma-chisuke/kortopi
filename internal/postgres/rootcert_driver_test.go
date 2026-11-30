package postgres

import (
	"path/filepath"
	"testing"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
)

// driverConfig returns the configuration that the driver builds for the
// connection string conn, as it builds it for a connection.
func driverConfig(t *testing.T, conn string) *pgx.ConnConfig {
	t.Helper()
	cfg, err := pgx.ParseConfig(conn)
	if err != nil {
		t.Fatal(err)
	}
	return cfg
}

// The configuration that the driver built must verify the server of each
// host over TCP as kortopi decided, against the root certificate of the
// settings: one that trusts the authorities of the system, which no setting
// names, verifies nothing, or has no TLS stops the run. The configurations
// are those that the driver builds for other settings than those of kortopi,
// as when a file changed between the two reads. The driver reads the
// environment, so the test hides it, and does not run in parallel.
func TestCheckDriver(t *testing.T) {
	isolateHome(t)
	authority := filepath.Join(t.TempDir(), "ca.crt")
	writeFile(t, authority, authorityPEM(t))
	named := tlsSettings{mode: sslSetting{value: "verify-full", set: true}, root: sslSetting{value: authority, set: true}}
	require := tlsSettings{mode: sslSetting{value: "require", set: true}, root: sslSetting{value: authority, set: true}}
	system := tlsSettings{root: sslSetting{value: rootCertSystem, set: true}}
	prefer := tlsSettings{}
	host := "host=db.example.test dbname=app "
	stops := func(mode, would string) string {
		return `read the connection settings: kortopi and its driver read the settings of TLS differently: for host "db.example.test", kortopi verifies the server with sslmode ` +
			mode + ", and the driver would " + would + ", so kortopi stops: a file of the settings may have changed while kortopi read it, so run it again, " +
			"and if this happens again, kortopi does not read these settings as its driver does"
	}
	const againstSystem = "verify the server against the authorities of the system, which no setting names"
	withPlainFallback := func(cfg *pgx.ConnConfig) *pgx.ConnConfig {
		cfg.Fallbacks = append(cfg.Fallbacks, &pgconn.FallbackConfig{Host: cfg.Host, Port: cfg.Port})
		return cfg
	}
	tests := []struct {
		name string
		s    tlsSettings
		cfg  *pgx.ConnConfig
		want string
	}{
		{"verify-full against the root certificate", named, driverConfig(t, host+"sslmode=verify-full sslrootcert="+authority), ""},
		{"verify-full against the authorities of the system", named, driverConfig(t, host+"sslmode=verify-full sslrootcert=''"), stops("verify-full", againstSystem)},
		{"verify-ca against the authorities of the system", named, driverConfig(t, host+"sslmode=verify-ca sslrootcert=''"), stops("verify-full", againstSystem)},
		{"verify-full without verification", named, driverConfig(t, host+"sslmode=require sslrootcert=''"), stops("verify-full", "connect without verifying the server")},
		{"verify-full without TLS", named, driverConfig(t, host+"sslmode=disable sslrootcert=''"), stops("verify-full", "connect without TLS")},
		{
			"verify-full without TLS on a fallback", named,
			withPlainFallback(driverConfig(t, host+"sslmode=verify-full sslrootcert="+authority)), stops("verify-full", "connect without TLS"),
		},
		{"require with a root certificate, without verification", require, driverConfig(t, host+"sslmode=require sslrootcert=''"), stops("require", "connect without verifying the server")},
		{"require with a root certificate, against it", require, driverConfig(t, host+"sslmode=require sslrootcert="+authority), ""},
		{"system", system, driverConfig(t, host+"sslmode=verify-full sslrootcert=system"), ""},
		{"prefer", prefer, driverConfig(t, host+"sslmode=prefer sslrootcert=''"), ""},
		{"prefer, and a driver that verifies against the system", prefer, driverConfig(t, host+"sslmode=verify-full sslrootcert=''"), stops("prefer", againstSystem)},
		{"over a Unix socket", named, driverConfig(t, "host=/var/run/postgresql dbname=app sslmode=verify-full sslrootcert=''"), ""},
	}
	for _, tt := range tests {
		err := tt.s.checkDriver(tt.cfg)
		if (err == nil) != (tt.want == "") || (err != nil && err.Error() != tt.want) {
			t.Errorf("%s: checkDriver() = %v\nwant %s", tt.name, err, tt.want)
		}
	}
}
