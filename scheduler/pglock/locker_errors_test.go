package pglock

import (
	"context"
	"errors"
	"testing"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/legrch/netgex/scheduler"
)

// A lock another session holds is reported as such, and the connection goes back to
// the pool: nothing is wrong with it.
func TestHeldLockReleasesTheConnection(t *testing.T) {
	conn := &fakeConn{query: func(context.Context, string, int64) pgx.Row { return fakeRow{result: false} }}

	lock, err := newFakeLocker(t, conn).Lock(context.Background(), "job-a")

	require.ErrorIs(t, err, scheduler.ErrLocked)
	assert.Nil(t, lock)
	assert.Equal(t, 1, conn.released)
	assert.Zero(t, conn.discarded)
}

func TestUnlockReleasesTheConnection(t *testing.T) {
	conn := &fakeConn{query: func(context.Context, string, int64) pgx.Row { return fakeRow{result: true} }}
	lock, err := newFakeLocker(t, conn).Lock(context.Background(), "job-a")
	require.NoError(t, err)

	require.NoError(t, lock.Unlock(context.Background()))

	assert.Equal(t, 1, conn.released)
	assert.Zero(t, conn.discarded)
}

// A session that says it did not hold the lock is not one to hand out again.
func TestUnlockOfALockTheSessionLostDiscardsIt(t *testing.T) {
	conn := &fakeConn{query: func(_ context.Context, sql string, _ int64) pgx.Row {
		return fakeRow{result: sql == tryLockSQL}
	}}
	lock, err := newFakeLocker(t, conn).Lock(context.Background(), "job-a")
	require.NoError(t, err)

	require.ErrorContains(t, lock.Unlock(context.Background()), "session did not hold the advisory lock")

	assertDiscarded(t, conn)
}

// undiscardable is a connection that fails to close.
type undiscardable struct {
	*fakeConn
	err error
}

func (c undiscardable) Discard(context.Context) error { return c.err }

// When dropping the session fails too, both failures are reported: the lock may
// still be held.
func TestFailedDiscardIsReportedWithItsCause(t *testing.T) {
	queryErr, discardErr := errors.New("query failed"), errors.New("close failed")
	for _, tc := range []struct {
		name string
		fail string // the query that fails
	}{
		{"lock", tryLockSQL},
		{"unlock", unlockSQL},
	} {
		t.Run(tc.name, func(t *testing.T) {
			conn := &fakeConn{query: func(_ context.Context, sql string, _ int64) pgx.Row {
				if sql == tc.fail {
					return fakeRow{err: queryErr}
				}
				return fakeRow{result: true}
			}}
			lock, err := newFakeLocker(t, undiscardable{conn, discardErr}).Lock(context.Background(), "job-a")
			if tc.fail == unlockSQL {
				require.NoError(t, err)
				err = lock.Unlock(context.Background())
			}

			require.ErrorIs(t, err, queryErr)
			require.ErrorIs(t, err, discardErr)
			require.ErrorContains(t, err, "discard advisory lock connection")
			assert.Zero(t, conn.released)
		})
	}
}

func TestLockWithoutAConnection(t *testing.T) {
	pool, err := pgxpool.New(context.Background(), "postgres://test@127.0.0.1:1/test?sslmode=disable")
	require.NoError(t, err)
	pool.Close()
	l := New(pool)
	require.NoError(t, l.RegisterLock("job-a", testLockID))

	lock, err := l.Lock(context.Background(), "job-a")

	require.ErrorContains(t, err, "acquire connection for advisory lock")
	require.NotErrorIs(t, err, scheduler.ErrLocked)
	assert.Nil(t, lock)
}
