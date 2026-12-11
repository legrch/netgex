package scheduler

import (
	"errors"
	"strings"
	"time"

	"github.com/go-co-op/gocron/v2"
	"github.com/robfig/cron/v3"
)

// cronSchedule uses the supplied Location directly, including fixed zones
// whose names cannot be loaded by the default gocron parser.
type cronSchedule struct {
	cron.Schedule
}

func (c *cronSchedule) IsValid(expr string, loc *time.Location, now time.Time) error {
	expr = strings.Join(strings.Fields(expr), " ")
	explicitZone := strings.HasPrefix(expr, "TZ=") || strings.HasPrefix(expr, "CRON_TZ=")
	if explicitZone && !strings.Contains(expr, " ") {
		return gocron.ErrCronJobParse
	}
	parsed, err := cron.ParseStandard(expr)
	if err != nil {
		return errors.Join(gocron.ErrCronJobParse, err)
	}
	if spec, ok := parsed.(*cron.SpecSchedule); ok && !explicitZone {
		spec.Location = loc
	}
	if parsed.Next(now.In(loc)).IsZero() {
		return gocron.ErrCronJobInvalid
	}
	c.Schedule = parsed
	return nil
}
