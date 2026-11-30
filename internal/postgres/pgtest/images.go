//go:build integration

package pgtest

// serverImages are the PostgreSQL servers of the integration tests: the
// official image of each major version that kortopi supports (ADR-0019),
// pinned by tag and digest. Renovate updates the tags and the digests
// (renovate.json). A new major version is added, and a retired one removed,
// by hand.
var serverImages = []string{
	"postgres:15.20@sha256:868b5ee219026c0f34c99d696d4494ccb3705cf1a18bed1e0b9de64d9c011ccd",
	"postgres:16.16@sha256:ce81150802644ddfac1db4da9e63be6f2a3818aa6ee98a7a28838aeea65dc37a",
	"postgres:17.12@sha256:97fb53376be3e4fb1a8a61421daa69dcc3bf2fa39bda3259f5245f9a455af1a9",
	"postgres:18.7@sha256:64c8b0d31e4ab6ea665e8426ea406a94bf52de3c05b3a4a8bf713704eefa9328",
}
