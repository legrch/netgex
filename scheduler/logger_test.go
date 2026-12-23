package scheduler

import (
	"log/slog"
	"testing"

	"github.com/stretchr/testify/assert"
)

// What gocron reports keeps its level in the application's log and says where it
// comes from.
func TestGocronLogsKeepTheirLevel(t *testing.T) {
	logs := &logBuffer{}
	adapter := newSlogAdapter(slog.New(slog.NewTextHandler(logs, &slog.HandlerOptions{Level: slog.LevelDebug})))

	adapter.Debug("one", "job", "a")
	adapter.Info("two")
	adapter.Warn("three")
	adapter.Error("four")

	for _, want := range []string{
		"level=DEBUG msg=one component=gocron job=a",
		"level=INFO msg=two component=gocron",
		"level=WARN msg=three component=gocron",
		"level=ERROR msg=four component=gocron",
	} {
		assert.Contains(t, logs.String(), want)
	}
}
