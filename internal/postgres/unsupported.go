package postgres

import "fmt"

// Some settings of libpq are honored neither by the driver nor by kortopi.
// kortopi stops on them before it sends anything, so that a setting means
// what it means in libpq, or the run stops (ADR-0062).

// unsupportedVariables are the variables of libpq that the driver does not
// read and kortopi does not honor, each with the values that leave kortopi
// doing what libpq does, and the error of another value.
var unsupportedVariables = []struct {
	name    string
	accepts func(value string) bool
	refusal string
}{
	{
		"PGHOSTADDR", func(v string) bool { return v == "" },
		"PGHOSTADDR names the address of the server, to which libpq connects, and which the driver of kortopi does not read, " +
			"so that kortopi would connect to the host of PGHOST, or to the local socket, instead: name the host in PGHOST, and unset PGHOSTADDR",
	},
	{
		"PGREQUIREPEER", func(v string) bool { return v == "" },
		"PGREQUIREPEER names the user of the operating system that the server must run as, which libpq checks on a Unix socket before it sends anything, " +
			"and kortopi does not: unset PGREQUIREPEER",
	},
	{
		"PGGSSENCMODE", func(v string) bool { return v == "" || v == "disable" || v == "prefer" },
		"PGGSSENCMODE is neither disable nor prefer, the values with which libpq can connect without the encryption of GSS, and kortopi never encrypts with GSS: " +
			"set PGGSSENCMODE to disable or prefer, or unset it",
	},
}

// unsupportedKeywords are the keywords of libpqKeywords that kortopi does not
// support in a service: neither kortopi nor its driver uses them, and the
// server takes none of them for a setting of its own, so that the driver
// would send them to the server as settings of the session.
var unsupportedKeywords = []string{
	"hostaddr", "fallback_application_name", "sslcompression", "requirepeer", "gssencmode", "gsslib", "gssdelegation",
	"load_balance_hosts", "scram_client_key", "scram_server_key", "oauth_issuer", "oauth_client_id", "oauth_client_secret",
	"oauth_scope", "sslkeylogfile",
}

// checkUnsupported returns the error of a variable of libpq on p that
// kortopi does not honor (unsupportedVariables).
func checkUnsupported(p platform) error {
	for _, v := range unsupportedVariables {
		if !v.accepts(p.getenv(v.name)) {
			return fmt.Errorf("read the connection settings: %s", v.refusal)
		}
	}
	return nil
}
