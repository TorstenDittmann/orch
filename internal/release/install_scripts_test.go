package release

import (
	"os"
	"regexp"
	"strings"
	"testing"

	releasekeys "github.com/TorstenDittmann/orch/packaging/release"
)

// The install scripts carry the release signing key themselves, so a pinned
// copy of a script pins the key. They must list exactly the keys of
// packaging/release/allowed_signers.
func TestInstallScriptsCarryTheReleaseSigningKeys(t *testing.T) {
	var want []string
	for _, line := range strings.Split(string(releasekeys.AllowedSigners), "\n") {
		if strings.HasPrefix(line, Identity+" ") {
			want = append(want, strings.TrimSpace(line))
		}
	}
	if len(want) == 0 {
		t.Fatal("allowed_signers lists no release key")
	}
	for script, pattern := range map[string]*regexp.Regexp{
		"../../install.sh":  regexp.MustCompile(`(?m)^release_signers='([^']*)'$`),
		"../../install.ps1": regexp.MustCompile(`(?m)^\s*\$releaseSigners = '([^']*)'$`),
	} {
		contents, err := os.ReadFile(script)
		if err != nil {
			t.Fatal(err)
		}
		match := pattern.FindSubmatch(contents)
		if match == nil {
			t.Fatalf("%s carries no release signing key", script)
		}
		if got := strings.TrimSpace(string(match[1])); got != strings.Join(want, "\n") {
			t.Fatalf("%s carries %q, want the keys of allowed_signers %q", script, got, want)
		}
		keys, err := ParseAllowedSigners(match[1])
		if err != nil || len(keys) != len(want) {
			t.Fatalf("%s key = %v, %v", script, keys, err)
		}
	}
}
