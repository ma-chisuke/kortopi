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
// settings that kortopi reads itself, such as the default root certificate
// file. A test of the command gives it a directory of its own, so that the
// files of this machine change nothing, without setting the environment
// (ADR-0052).
func (d Dialect) WithHome(home string) Dialect {
	d.home = home
	return d
}
