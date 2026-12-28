package arch

import (
	"os/exec"
	"strings"
	"testing"
)

const module = "github.com/legrch/netgex/"

// A program that only needs a worker does not get the libraries of the scheduler with it.
func TestWorkerIsLight(t *testing.T) {
	for _, name := range dependencies(t, "worker") {
		if !strings.HasPrefix(name, module) {
			t.Errorf("package worker reaches %s: it may use the standard library and this module only", name)
		}
	}

	// The scheduler has them, so the check above can see them
	scheduler := strings.Join(dependencies(t, "scheduler"), "\n")
	for _, heavy := range []string{"github.com/go-co-op/gocron/v2", "github.com/jonboulle/clockwork", "github.com/prometheus/"} {
		if !strings.Contains(scheduler, heavy) {
			t.Errorf("package scheduler does not reach %s: the check of package worker proves nothing", heavy)
		}
	}
}

// dependencies returns a package and all that it reaches outside the standard library.
func dependencies(t *testing.T, name string) []string {
	t.Helper()
	cmd := exec.Command("go", "list", "-deps", "-f", "{{if not .Standard}}{{.ImportPath}}{{end}}", module+name)
	var problems strings.Builder
	cmd.Stderr = &problems
	out, err := cmd.Output()
	if err != nil {
		t.Fatalf("go list: %v\n%s", err, problems.String())
	}
	names := strings.Fields(string(out))
	if len(names) == 0 {
		t.Fatalf("go list says nothing of %s", name)
	}
	return names
}
