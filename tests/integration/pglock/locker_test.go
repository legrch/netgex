package pglock_test

import (
	"context"
	"os"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/legrch/netgex/scheduler"
	"github.com/legrch/netgex/scheduler/pglock"
)

func TestPostgresLock(t *testing.T) {
	url := postgresURL(t)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	poolA := connect(t, ctx, url)
	poolB := connect(t, ctx, url)
	a, b := pglock.New(poolA), pglock.New(poolB)
	lockID := time.Now().UnixNano()
	require.NoError(t, a.RegisterLock("job", lockID))
	require.NoError(t, b.RegisterLock("job", lockID))

	acquireCtx, cancelAcquire := context.WithCancel(ctx)
	defer cancelAcquire()
	first, err := a.Lock(acquireCtx, "job")
	require.NoError(t, err)
	t.Cleanup(func() {
		if first != nil {
			assert.NoError(t, first.Unlock(context.Background()))
		}
	})
	require.EqualValues(t, 1, poolA.Stat().AcquiredConns())
	contender, err := b.Lock(ctx, "job")
	if contender != nil {
		t.Cleanup(func() { assert.NoError(t, contender.Unlock(context.Background())) })
	}
	require.ErrorIs(t, err, scheduler.ErrLocked)
	require.Zero(t, poolB.Stat().AcquiredConns())

	cancelAcquire()
	err = first.Unlock(acquireCtx)
	first = nil
	require.NoError(t, err)
	require.Zero(t, poolA.Stat().AcquiredConns())
	second, err := b.Lock(ctx, "job")
	require.NoError(t, err)
	require.NoError(t, second.Unlock(ctx))
}

func postgresURL(t *testing.T) string {
	t.Helper()
	url := os.Getenv("NETGEX_TEST_DATABASE_URL")
	if url == "" {
		t.Skip("set NETGEX_TEST_DATABASE_URL to run the PostgreSQL advisory lock test")
	}
	return url
}

func connect(t *testing.T, ctx context.Context, url string) *pgxpool.Pool {
	t.Helper()
	pool, err := pgxpool.New(ctx, url)
	require.NoError(t, err)
	t.Cleanup(pool.Close)
	require.NoError(t, pool.Ping(ctx))
	return pool
}
