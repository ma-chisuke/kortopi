//go:build integration

package pgtest

// serverImages are the PostgreSQL servers of the integration tests: the
// official image of each major version that kortopi supports (ADR-0019),
// pinned by tag and digest. Renovate updates the tags and the digests
// (renovate.json). A new major version is added, and a retired one removed,
// by hand.
var serverImages = []string{
	"postgres:15.20@sha256:868b5ee219026c0f34c99d696d4494ccb3705cf1a18bed1e0b9de64d9c011ccd",
	"postgres:16.16@sha256:8c56a5f8982cf54400049fdfa1887ac6c3894f9a3c2e1c96646a69a7b9751084",
	"postgres:17.12@sha256:00bac32e99d4924150fa2a55aa5ae7ef0cea493b04f9484af55219ca20152a57",
	"postgres:18.7@sha256:64c8b0d31e4ab6ea665e8426ea406a94bf52de3c05b3a4a8bf713704eefa9328",
}
