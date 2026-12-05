package main

import (
	"bytes"
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// runRelease runs the command and returns its exit status and stderr; it
// prints nothing on stdout without findings.
func runRelease(t *testing.T, args ...string) (int, string) {
	t.Helper()
	var stdout, stderr bytes.Buffer
	noEnv := func(context.Context, ...string) ([]string, error) {
		t.Fatal("the command asked for go env")
		return nil, nil
	}
	code := run(context.Background(), args, &stdout, &stderr, noEnv)
	if stdout.Len() > 0 {
		t.Errorf("release %q printed %q", args, stdout.String())
	}
	return code, stderr.String()
}

func TestRunUsage(t *testing.T) {
	for _, args := range [][]string{
		nil,
		{"publish"},
		{"notices", "-o", "x"},
		{"archive", "-o", "a.tar.gz", "-dir", "a", "-mtime", "soon", "kortopi=kortopi"},
		{"archive", "-o", "a.tar.gz", "-dir", "a", "-mtime", "0", "sub/kortopi=kortopi"},
		{"checksums", "-o", "sums.txt"},
		{"checksums", "-unknown"},
		{"formula", "-repo", "ma-chisuke/kortopi", "-version", "v1.2.3", "-o", "kortopi.rb"},
		{"formula", "-repo", "ma-chisuke/kortopi", "-version", "v1.2.3", "-checksums", "sums.txt", "-o", "kortopi.rb", "extra"},
	} {
		if code, stderr := runRelease(t, args...); code != exitError || stderr == "" {
			t.Errorf("release %q: status %d and stderr %q, want %d and a message", args, code, stderr, exitError)
		}
	}
	if code, stderr := runRelease(t, "archive", "-h"); code != exitOK || !strings.Contains(stderr, "usage:") {
		t.Errorf("release archive -h: status %d and stderr %q, want the usage", code, stderr)
	}
}

func TestRunArchiveAndChecksums(t *testing.T) {
	dir := t.TempDir()
	bin := filepath.Join(dir, "kortopi")
	if err := os.WriteFile(bin, []byte("binary"), 0o600); err != nil {
		t.Fatal(err)
	}
	archive := filepath.Join(dir, "kortopi_v1.2.3_linux_amd64.tar.gz")
	if code, stderr := runRelease(t, "archive", "-o", archive, "-dir", "kortopi_v1.2.3_linux_amd64", "-mtime", "1763604782", "kortopi="+bin); code != exitOK {
		t.Fatalf("release archive: status %d, stderr %q", code, stderr)
	}
	sums := filepath.Join(dir, "sums.txt")
	if code, stderr := runRelease(t, "checksums", "-o", sums, archive); code != exitOK {
		t.Fatalf("release checksums: status %d, stderr %q", code, stderr)
	}
	b, err := os.ReadFile(filepath.Clean(sums))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.HasSuffix(string(b), "  kortopi_v1.2.3_linux_amd64.tar.gz\n") || len(b) != 64+2+len("kortopi_v1.2.3_linux_amd64.tar.gz")+1 {
		t.Errorf("the checksum file is %q", b)
	}
}

// TestRunFormula writes the formula of a checksum file that the command
// checksums wrote, and refuses a pre-release and a checksum file that lacks an
// archive of the formula; the formula itself is the golden file of
// tools/internal/release.
func TestRunFormula(t *testing.T) {
	dir := t.TempDir()
	var archives []string
	for _, platform := range []string{"darwin_amd64", "darwin_arm64", "linux_amd64", "linux_arm64"} {
		archive := filepath.Join(dir, "kortopi_v1.2.3_"+platform+".tar.gz")
		if err := os.WriteFile(archive, []byte(platform), 0o600); err != nil {
			t.Fatal(err)
		}
		archives = append(archives, archive)
	}
	sums := filepath.Join(dir, "sums.txt")
	if code, stderr := runRelease(t, append([]string{"checksums", "-o", sums}, archives...)...); code != exitOK {
		t.Fatalf("release checksums: status %d, stderr %q", code, stderr)
	}
	formula := filepath.Join(dir, "kortopi.rb")
	args := func(version, checksums string) []string {
		return []string{"formula", "-repo", "ma-chisuke/kortopi", "-version", version, "-checksums", checksums, "-o", formula}
	}
	if code, stderr := runRelease(t, args("v1.2.3", sums)...); code != exitOK {
		t.Fatalf("release formula: status %d, stderr %q", code, stderr)
	}
	b, err := os.ReadFile(filepath.Clean(formula))
	if err != nil {
		t.Fatal(err)
	}
	// The SHA-256 of "linux_arm64", the content of its archive.
	want := "      url \"https://github.com/ma-chisuke/kortopi/releases/download/v1.2.3/kortopi_v1.2.3_linux_arm64.tar.gz\"\n" +
		"      sha256 \"3e7bc88399e82c32121d04157cfc7a33801c09a60bd0f8c6478adb1829af3937\"\n"
	if !strings.Contains(string(b), "class Kortopi < Formula\n") || !strings.Contains(string(b), want) {
		t.Errorf("the formula is\n%s\nwant one that holds\n%s", b, want)
	}

	if err := os.Remove(formula); err != nil {
		t.Fatal(err)
	}
	code, stderr := runRelease(t, args("v1.2.3-rc.1", sums)...)
	if code != exitError || stderr != "release formula: version v1.2.3-rc.1 has a pre-release part, and the tap holds releases only\n" {
		t.Errorf("release formula of a pre-release: status %d, stderr %q", code, stderr)
	}
	lacking := filepath.Join(dir, "lacking.txt")
	if code, stderr := runRelease(t, append([]string{"checksums", "-o", lacking}, archives[:3]...)...); code != exitOK {
		t.Fatalf("release checksums: status %d, stderr %q", code, stderr)
	}
	code, stderr = runRelease(t, args("v1.2.3", lacking)...)
	if code != exitError || stderr != "release formula: the checksums list no kortopi_v1.2.3_linux_arm64.tar.gz\n" {
		t.Errorf("release formula of a checksum file without linux_arm64: status %d, stderr %q", code, stderr)
	}
	garbled := filepath.Join(dir, "garbled.txt")
	if err := os.WriteFile(garbled, []byte("not a checksum\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	code, stderr = runRelease(t, args("v1.2.3", garbled)...)
	if code != exitError || !strings.HasPrefix(stderr, "release formula: "+garbled+": line 1 is not a SHA-256") {
		t.Errorf("release formula of a garbled checksum file: status %d, stderr %q", code, stderr)
	}
	if _, err := os.Stat(formula); !os.IsNotExist(err) {
		t.Errorf("a refused formula left %s: %v", formula, err)
	}
}
