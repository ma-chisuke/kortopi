package release

import (
	"bytes"
	"flag"
	"maps"
	"os"
	"strings"
	"testing"
)

var update = flag.Bool("update", false, "rewrite the golden files in testdata")

// fixtureChecksums returns the checksums of the release v1.2.3 in
// testdata/kortopi_v1.2.3_checksums.txt, a checksum file as the release
// build writes it.
func fixtureChecksums(t *testing.T) map[string]string {
	t.Helper()
	b, err := os.ReadFile("testdata/kortopi_v1.2.3_checksums.txt")
	if err != nil {
		t.Fatal(err)
	}
	sums, err := ReadChecksums(bytes.NewReader(b))
	if err != nil {
		t.Fatal(err)
	}
	return sums
}

// TestWriteFormula compares the formula of the fixed checksum file with the
// expected formula in testdata/formula.golden, which -update writes.
func TestWriteFormula(t *testing.T) {
	var got bytes.Buffer
	if err := WriteFormula(&got, "ma-chisuke/kortopi", "v1.2.3", fixtureChecksums(t)); err != nil {
		t.Fatal(err)
	}
	// The golden file is opened inside testdata only.
	testdata, err := os.OpenRoot("testdata")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = testdata.Close() }()
	if *update {
		if err := testdata.WriteFile("formula.golden", got.Bytes(), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	want, err := testdata.ReadFile("formula.golden")
	if err != nil {
		t.Fatalf("%v (run the test with -update to write it)", err)
	}
	if got.String() != string(want) {
		t.Errorf("WriteFormula() =\n%s\nwant (testdata/formula.golden)\n%s", got.String(), want)
	}
}

// TestWriteFormulaRefuses checks that a version with a pre-release part, a
// version that is no version, a repository that is no repository, and
// checksums that lack an archive of the formula give an error and no formula.
func TestWriteFormulaRefuses(t *testing.T) {
	sums := fixtureChecksums(t)
	without := func(name string) map[string]string {
		s := maps.Clone(sums)
		delete(s, name)
		return s
	}
	for _, tc := range []struct {
		name, repo, version string
		sums                map[string]string
		want                string
	}{
		{name: "a pre-release", version: "v1.2.3-rc.1", want: "version v1.2.3-rc.1 has a pre-release part, and the tap holds releases only"},
		{name: "a pre-release of several parts", version: "v1.2.3-beta.2.x-y", want: "has a pre-release part"},
		{name: "no leading v", version: "1.2.3", want: `version "1.2.3" is not a version such as v1.2.3`},
		{name: "two numbers", version: "v1.2", want: "is not a version"},
		{name: "build metadata", version: "v1.2.3+linux", want: "is not a version"},
		{name: "a leading zero", version: "v01.2.3", want: "is not a version"},
		{name: "a quote", version: `v1.2.3"`, want: "is not a version"},
		{name: "an empty pre-release", version: "v1.2.3-", want: "is not a version"},
		{name: "a repository without an owner", repo: "kortopi", want: `repository "kortopi" is not a repository of GitHub`},
		{name: "a repository with a quote", repo: `ma-chisuke/kortopi"`, want: "is not a repository of GitHub"},
		{name: "no archive of macOS on arm64", sums: without("kortopi_v1.2.3_darwin_arm64.tar.gz"), want: "the checksums list no kortopi_v1.2.3_darwin_arm64.tar.gz"},
		{name: "no archive of macOS on amd64", sums: without("kortopi_v1.2.3_darwin_amd64.tar.gz"), want: "the checksums list no kortopi_v1.2.3_darwin_amd64.tar.gz"},
		{name: "no archive of Linux on arm64", sums: without("kortopi_v1.2.3_linux_arm64.tar.gz"), want: "the checksums list no kortopi_v1.2.3_linux_arm64.tar.gz"},
		{name: "no archive of Linux on amd64", sums: without("kortopi_v1.2.3_linux_amd64.tar.gz"), want: "the checksums list no kortopi_v1.2.3_linux_amd64.tar.gz"},
		{name: "the checksums of another version", version: "v1.2.4", want: "the checksums list no kortopi_v1.2.4_darwin_arm64.tar.gz"},
		{name: "no checksums", sums: map[string]string{}, want: "the checksums list no"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			repo, version, s := tc.repo, tc.version, tc.sums
			if repo == "" {
				repo = "ma-chisuke/kortopi"
			}
			if version == "" {
				version = "v1.2.3"
			}
			if s == nil {
				s = sums
			}
			var out bytes.Buffer
			err := WriteFormula(&out, repo, version, s)
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Errorf("WriteFormula(%q, %q) = %v, want an error with %q", repo, version, err, tc.want)
			}
			if out.Len() > 0 {
				t.Errorf("WriteFormula(%q, %q) wrote %q, want nothing", repo, version, out.String())
			}
		})
	}
}

func TestReadChecksums(t *testing.T) {
	sums := fixtureChecksums(t)
	if len(sums) != 6 {
		t.Errorf("ReadChecksums read %d files, want 6: %v", len(sums), sums)
	}
	if got, want := sums["kortopi_v1.2.3_linux_arm64.tar.gz"], "606b8b996921afd2560af3db5ef819004877902ed9584d404dc872f38896fa1f"; got != want {
		t.Errorf("the checksum of kortopi_v1.2.3_linux_arm64.tar.gz is %q, want %q", got, want)
	}

	sum := strings.Repeat("ab", 32)
	for _, tc := range []struct {
		name, file, want string
	}{
		{name: "uppercase", file: strings.ToUpper(sum) + "  a.tar.gz\n", want: "line 1 is not a SHA-256"},
		{name: "one space", file: sum + " a.tar.gz\n", want: "line 1 is not"},
		{name: "binary mode", file: sum + " *a.tar.gz\n", want: "line 1 is not"},
		{name: "a short sum", file: sum[1:] + "  a.tar.gz\n", want: "line 1 is not"},
		{name: "a directory", file: sum + "  dist/a.tar.gz\n", want: "line 1 is not"},
		{name: "an empty line", file: sum + "  a.tar.gz\n\n" + sum + "  b.tar.gz\n", want: "line 2 is not"},
		{name: "a name twice", file: sum + "  a.tar.gz\n" + sum + "  b.tar.gz\n" + sum + "  a.tar.gz\n", want: "line 3 lists a.tar.gz a second time"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, err := ReadChecksums(strings.NewReader(tc.file))
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Errorf("ReadChecksums(%q) = %v, %v; want an error with %q", tc.file, got, err, tc.want)
			}
		})
	}
}
