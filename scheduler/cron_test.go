package scheduler

import (
	"context"
	"testing"
	"time"

	"github.com/go-co-op/gocron/v2"
	"github.com/jonboulle/clockwork"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/legrch/netgex/internal/testkit"
)

func TestCronScheduleLocation(t *testing.T) {
	const offsetHour = 2
	const fakeClockYear = 2026
	const fakeClockDay = 11
	now := time.Date(fakeClockYear, time.December, fakeClockDay, 0, 0, 0, 0, time.UTC)
	override := time.FixedZone("test zone", int((offsetHour*time.Hour)/time.Second))
	for _, tc := range []struct {
		name string
		loc  *time.Location
		want time.Time
	}{
		{"default UTC", nil, now.Add(3 * time.Hour)},
		{"override", override, now.Add(time.Hour).In(override)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			clock := clockwork.NewFakeClockAt(now)
			opts := []Option{WithClock(clock)}
			if tc.loc != nil {
				opts = append(opts, WithLocation(tc.loc))
			}
			s := testScheduler(t, testkit.QuietLogger(), opts...)
			schedule := Cron("0 3 * * *")
			validate := schedule.validate
			schedule.validate = func(loc *time.Location, validatedAt time.Time) error {
				require.Equal(t, clock.Now(), validatedAt)
				return validate(loc, validatedAt)
			}
			ran := make(chan struct{}, 1)
			require.NoError(t, s.AddJob(Job{Name: "cron", Schedule: schedule, Fn: func(context.Context) (any, error) {
				ran <- struct{}{}
				return nil, nil
			}}))
			require.NoError(t, s.start(context.Background()))

			next, err := s.inner.Jobs()[0].NextRun()
			require.NoError(t, err)
			assert.True(t, tc.want.Equal(next), "next run is %v, want %v", next, tc.want)
			assert.Same(t, tc.want.Location(), next.Location())
			clock.Advance(tc.want.Sub(now))
			testkit.Receive(t, ran)
		})
	}
}

// A date no month has parses but never comes; it is refused rather than left to never run.
func TestAddJobRejectsACronThatNeverFires(t *testing.T) {
	s := testScheduler(t, testkit.QuietLogger())
	err := s.AddJob(Job{Name: "never", Schedule: Cron("0 0 30 2 *"), Fn: noOp})
	require.ErrorIs(t, err, gocron.ErrCronJobInvalid)
}
