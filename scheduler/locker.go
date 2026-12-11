package scheduler

import (
	"context"
	"errors"

	"github.com/go-co-op/gocron/v2"
)

// ErrLocked means another instance already holds the job's lock.
var ErrLocked = errors.New("job lock is held")

// Locker registers and acquires distributed locks by job name. Lock returns ErrLocked
// for contention and a store error otherwise. The scheduler bounds the whole Lock call,
// including pool checkout, by WithLockTimeout. After a successful acquisition, it calls
// Unlock once with a context shutdown does not cancel, bounded by 5 seconds.
type Locker interface {
	Lock(ctx context.Context, key string) (gocron.Lock, error)
	RegisterLock(jobName string, lockID int64) error
}
