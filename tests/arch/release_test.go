package arch

import (
	"os"
	"strings"
	"testing"
)

// The release workflow compares the tag with VERSION and takes the notes from CHANGELOG.md,
// after the tag is public.
func TestReleaseIsDescribed(t *testing.T) {
	version, err := os.ReadFile("../../VERSION")
	if err != nil {
		t.Fatal(err)
	}
	changes, err := os.ReadFile("../../CHANGELOG.md")
	if err != nil {
		t.Fatal(err)
	}
	heading := "\n## [" + strings.TrimSpace(string(version)) + "] - "
	if !strings.Contains(string(changes), heading) {
		t.Errorf("CHANGELOG.md has no heading %q for VERSION", strings.TrimSpace(heading))
	}
}
