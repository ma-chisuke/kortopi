package postgres

import (
	"crypto/tls"
	"maps"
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

// The configuration that the driver built must match what kortopi decided
// for each host over TCP: with verify-ca and verify-full, TLS that verifies
// the chain of the certificate of the server against authorities of its
// own, and with verify-full the name of the host too. One that trusts the
// authorities of the system, which no setting names, verifies nothing, or
// has no TLS stops the run. The configurations are those that the driver
// builds for other settings than those of kortopi. The driver reads the
// environment, so the test hides it, and does not run in parallel. No row
// gives the driver sslrootcert system, which would make Go read the
// authorities of the system for the rest of the process, before TestTLS.
func TestCheckDriver(t *testing.T) {
	isolateHome(t)
	authority := filepath.Join(t.TempDir(), "ca.crt")
	writeFile(t, authority, authorityPEM(t))
	full := tlsSettings{mode: sslSetting{value: "verify-full", set: true}, root: sslSetting{value: authority, set: true}}
	ca := tlsSettings{mode: sslSetting{value: "verify-ca", set: true}, root: sslSetting{value: authority, set: true}}
	require := tlsSettings{mode: sslSetting{value: "require", set: true}, root: sslSetting{value: authority, set: true}}
	system := tlsSettings{root: sslSetting{value: rootCertSystem, set: true}}
	prefer := tlsSettings{}
	host := "host=db.example.test dbname=app "
	stops := func(mode, verb, would string) string {
		return `read the connection settings: kortopi and its driver read the settings of TLS differently: for host "db.example.test", with sslmode ` +
			mode + ", kortopi " + verb + " the server, and the driver would " + would + ", so kortopi stops: kortopi does not read these settings as its driver does"
	}
	const againstSystem = "verify the server against the authorities of the system, which no setting names"
	withPlainFallback := func(cfg *pgx.ConnConfig) *pgx.ConnConfig {
		cfg.Fallbacks = append(cfg.Fallbacks, &pgconn.FallbackConfig{Host: cfg.Host, Port: cfg.Port})
		return cfg
	}
	// withName gives the configuration of TLS of cfg another server name,
	// which it verifies in place of the name of the host.
	withName := func(cfg *pgx.ConnConfig, name string) *pgx.ConnConfig {
		cfg.TLSConfig.ServerName = name
		return cfg
	}
	tests := []struct {
		name string
		s    tlsSettings
		cfg  *pgx.ConnConfig
		want string
	}{
		{"verify-full against the root certificate", full, driverConfig(t, host+"sslmode=verify-full sslrootcert="+authority), ""},
		{
			"verify-full, and a driver that verifies another name", full,
			withName(driverConfig(t, host+"sslmode=verify-full sslrootcert="+authority), "other.example.test"), stops("verify-full", "verifies", "verify the server without checking its name"),
		},
		{"verify-full against the authorities of the system", full, driverConfig(t, host+"sslmode=verify-full sslrootcert=''"), stops("verify-full", "verifies", againstSystem)},
		{"verify-full, and a driver that verifies the chain alone", full, driverConfig(t, host+"sslmode=verify-ca sslrootcert="+authority), stops("verify-full", "verifies", "verify the server without checking its name")},
		{"verify-full, and a driver of require with the file", full, driverConfig(t, host+"sslmode=require sslrootcert="+authority), stops("verify-full", "verifies", "verify the server without checking its name")},
		{"verify-full without verification", full, driverConfig(t, host+"sslmode=require sslrootcert=''"), stops("verify-full", "verifies", "connect without verifying the server")},
		{"verify-full without TLS", full, driverConfig(t, host+"sslmode=disable sslrootcert=''"), stops("verify-full", "verifies", "connect without TLS")},
		{
			"verify-full without TLS on a fallback", full,
			withPlainFallback(driverConfig(t, host+"sslmode=verify-full sslrootcert="+authority)), stops("verify-full", "verifies", "connect without TLS"),
		},
		{"verify-ca against the root certificate", ca, driverConfig(t, host+"sslmode=verify-ca sslrootcert="+authority), ""},
		{"verify-ca against the authorities of the system", ca, driverConfig(t, host+"sslmode=verify-ca sslrootcert=''"), stops("verify-ca", "verifies", againstSystem)},
		{"require with a root certificate, without verification", require, driverConfig(t, host+"sslmode=require sslrootcert=''"), stops("require", "verifies", "connect without verifying the server")},
		{"require with a root certificate, against it", require, driverConfig(t, host+"sslmode=require sslrootcert="+authority), ""},
		{"system, which has no authorities of its own to hold", system, driverConfig(t, host+"sslmode=verify-full sslrootcert=''"), ""},
		{"prefer", prefer, driverConfig(t, host+"sslmode=prefer sslrootcert=''"), ""},
		{"prefer, and a driver that verifies against the system", prefer, driverConfig(t, host+"sslmode=verify-full sslrootcert=''"), stops("prefer", "does not verify", againstSystem)},
		{"over a Unix socket", full, driverConfig(t, "host=/var/run/postgresql dbname=app sslmode=verify-full sslrootcert=''"), ""},
	}
	for _, tt := range tests {
		err := tt.s.checkDriver(tt.cfg)
		if (err == nil) != (tt.want == "") || (err != nil && err.Error() != tt.want) {
			t.Errorf("%s: checkDriver() = %v\nwant %s", tt.name, err, tt.want)
		}
	}
}

// The versions of TLS reach every host that the driver tries with TLS, and
// leave the settings of the session, which the server would refuse.
func TestApplyToDriver(t *testing.T) {
	t.Parallel()
	cfg := &pgx.ConnConfig{}
	cfg.Host, cfg.Port, cfg.TLSConfig = "db.example.test", 5432, &tls.Config{ServerName: "db.example.test"}
	cfg.Fallbacks = []*pgconn.FallbackConfig{{Host: "db.example.test", Port: 5432}}
	cfg.RuntimeParams = map[string]string{"ssl_min_protocol_version": "TLSv1.3", "sslcrl": "/x", "application_name": "kortopi"}
	s := tlsSettings{minVersion: sslSetting{value: "tlsv1.3", set: true}, maxVersion: sslSetting{value: "TLSv1.3", set: true}}
	s.applyToDriver(cfg, nil)
	if cfg.TLSConfig.MinVersion != tls.VersionTLS13 || cfg.TLSConfig.MaxVersion != tls.VersionTLS13 || cfg.Fallbacks[0].TLSConfig != nil {
		t.Errorf("versions %x to %x, fallback %v", cfg.TLSConfig.MinVersion, cfg.TLSConfig.MaxVersion, cfg.Fallbacks[0].TLSConfig)
	}
	if want := map[string]string{"application_name": "kortopi"}; !maps.Equal(cfg.RuntimeParams, want) {
		t.Errorf("settings of the session %v, want %v", cfg.RuntimeParams, want)
	}
}
