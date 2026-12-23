package telemetry

import (
	"os"
	"strings"
	"testing"
)

// The exporters read these variables themselves, and they win over the
// configuration under test: a developer's own could send the data of a test to a
// real collector.
func TestMain(m *testing.M) {
	for _, variable := range os.Environ() {
		name, _, _ := strings.Cut(variable, "=")
		if strings.HasPrefix(name, "OTEL_") || strings.HasPrefix(name, "PYROSCOPE_") {
			_ = os.Unsetenv(name)
		}
	}
	os.Exit(m.Run())
}
