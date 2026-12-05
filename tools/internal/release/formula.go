package release

import (
	"bufio"
	_ "embed" // the template of the formula
	"fmt"
	"io"
	"regexp"
	"text/template"
)

// The Homebrew formula of a release (ADR-0067). The tap
// ma-chisuke/homebrew-kortopi holds it as Formula/kortopi.rb, and `make
// release-formula` writes it from the checksum file of a published release
// that it has verified. The formula installs the archives of the release.

// releaseVersion matches a version that the tap takes: a semantic version
// with a leading v and without a pre-release part.
var releaseVersion = regexp.MustCompile(`^v(0|[1-9][0-9]*)\.(0|[1-9][0-9]*)\.(0|[1-9][0-9]*)$`)

// preRelease matches a version with a pre-release part, such as v1.2.3-rc.1.
var preRelease = regexp.MustCompile(`^v(0|[1-9][0-9]*)\.(0|[1-9][0-9]*)\.(0|[1-9][0-9]*)-[0-9A-Za-z-]+(\.[0-9A-Za-z-]+)*$`)

// gitHubRepository matches a repository on GitHub, as owner/name.
var gitHubRepository = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9-]*/[A-Za-z0-9_.-]+$`)

// checksumLine matches a line of a checksum file, as WriteChecksums and
// sha256sum write it: a SHA-256 in lowercase hexadecimal, two spaces, and the
// name of a file.
var checksumLine = regexp.MustCompile(`^([0-9a-f]{64})  ([^\s/]+)$`)

// formulaBlock is a platform: its name in the names of the archives, and the
// block of the formula that holds what is particular to it.
type formulaBlock struct {
	Name, Block string
}

// The platforms of the formula, in its order: a block for each operating
// system, which holds a block for each processor. Windows keeps the archives
// of the release.
var (
	formulaSystems = []formulaBlock{{Name: "darwin", Block: "on_macos"}, {Name: "linux", Block: "on_linux"}}
	formulaCPUs    = []formulaBlock{{Name: "arm64", Block: "on_arm"}, {Name: "amd64", Block: "on_intel"}}
)

// formulaDesc describes kortopi in the formula. Homebrew asks for no leading
// article, no name of the formula, and fewer than 80 characters.
const formulaDesc = "Manage the rows of PostgreSQL master tables declaratively"

// formulaSource is the template of the formula, in a file of its own because
// Ruby is indented with spaces and Go with tabs. The values that it holds are
// checked before: none of them can end a string of Ruby. The formula states
// no version: Homebrew reads it from the URLs, and `brew audit --strict`
// finds a version that repeats them redundant. Its test reads it from there
// too.
//
//go:embed formula.rb.tmpl
var formulaSource string

var formulaTemplate = template.Must(template.New("formula").Parse(formulaSource))

// formulaSystem is the block of an operating system in the formula, and
// formulaArchive the block of a processor in it.
type (
	formulaSystem struct {
		Block    string
		Archives []formulaArchive
	}
	formulaArchive struct {
		Block, URL, SHA256 string
	}
)

// ReadChecksums reads a checksum file in the format of sha256sum and returns
// the SHA-256 of each file that it lists, by name.
func ReadChecksums(r io.Reader) (map[string]string, error) {
	sums := map[string]string{}
	scanner := bufio.NewScanner(r)
	for n := 1; scanner.Scan(); n++ {
		m := checksumLine.FindStringSubmatch(scanner.Text())
		if m == nil {
			return nil, fmt.Errorf("line %d is not a SHA-256 in lowercase hexadecimal, two spaces, and the name of a file: %q", n, scanner.Text())
		}
		if _, ok := sums[m[2]]; ok {
			return nil, fmt.Errorf("line %d lists %s a second time", n, m[2])
		}
		sums[m[2]] = m[1]
	}
	if err := scanner.Err(); err != nil {
		return nil, err
	}
	return sums, nil
}

// WriteFormula writes the Homebrew formula of the release version of the
// repository repo, owner/name on GitHub, with the checksums of its archives,
// as ReadChecksums returns them. It refuses a version with a pre-release
// part, because the tap holds releases only, and checksums that lack an
// archive of the formula.
func WriteFormula(w io.Writer, repo, version string, sums map[string]string) error {
	if !releaseVersion.MatchString(version) {
		if preRelease.MatchString(version) {
			return fmt.Errorf("version %s has a pre-release part, and the tap holds releases only", version)
		}
		return fmt.Errorf("version %q is not a version such as v1.2.3", version)
	}
	if !gitHubRepository.MatchString(repo) {
		return fmt.Errorf("repository %q is not a repository of GitHub such as owner/name", repo)
	}
	data := struct {
		Repo, Version, Desc string
		Systems             []formulaSystem
	}{Repo: repo, Version: version, Desc: formulaDesc}
	for _, s := range formulaSystems {
		system := formulaSystem{Block: s.Block}
		for _, cpu := range formulaCPUs {
			name := fmt.Sprintf("kortopi_%s_%s_%s.tar.gz", version, s.Name, cpu.Name)
			sum, ok := sums[name]
			if !ok {
				return fmt.Errorf("the checksums list no %s", name)
			}
			system.Archives = append(system.Archives, formulaArchive{
				Block:  cpu.Block,
				URL:    "https://github.com/" + repo + "/releases/download/" + version + "/" + name,
				SHA256: sum,
			})
		}
		data.Systems = append(data.Systems, system)
	}
	return formulaTemplate.Execute(w, data)
}
