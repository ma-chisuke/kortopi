//go:build integration

package postgres

// WithSettings returns the dialect whose sessions take settings, by the
// keywords of libpq, such as password, sslmode, connect_timeout, and
// options, as they take the environment variables of libpq, such as
// PGPASSWORD and PGOPTIONS, and in their place: the settings override the
// environment, and the flags of the connection override the settings. An
// empty value counts as unset, as an empty variable does.
//
// Only the integration tests build it. A test of the command gives the
// command through it what a user gives in the environment, and leaves the
// environment of the process alone: the tests that run in parallel share it
// (ADR-0052).
func WithSettings(settings map[string]string) Dialect {
	set := make(map[string]string, len(settings))
	for keyword, value := range settings {
		if value != "" {
			set[keyword] = value
		}
	}
	return Dialect{settings: set}
}

// WithHome returns the dialect whose sessions take home for the home
// directory of the user, in place of HOME, USERPROFILE, and APPDATA, in the
// files that kortopi reads itself: the default root certificate file and
// certificate revocation list, and the default service file and password
// file as kortopi reads them. The driver still takes its own defaults from
// the home directory of the process: the certificate and the key of the
// client, the password file when no password is given, and the service file.
// A test of the command gives it a directory of its own, without setting
// the environment (ADR-0052).
func (d Dialect) WithHome(home string) Dialect {
	d.home = home
	return d
}
