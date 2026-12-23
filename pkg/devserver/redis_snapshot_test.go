package devserver

import (
	"context"
	"testing"
	"time"

	"github.com/inngest/inngest/pkg/cqrs"
	cqrsmanager "github.com/inngest/inngest/pkg/cqrs/manager"
	dbsqlite "github.com/inngest/inngest/pkg/db/sqlite"
	"github.com/inngest/inngest/pkg/logger"
	"github.com/redis/rueidis"
	"github.com/stretchr/testify/require"
	"go.uber.org/fx"
)

func newSnapshotStore(t *testing.T) cqrs.Manager {
	t.Helper()
	db, err := dbsqlite.Open(t.Context(), dbsqlite.Options{ForTest: true})
	require.NoError(t, err)
	t.Cleanup(func() { _ = db.Close() })
	return cqrsmanager.New(dbsqlite.New(db))
}

// runRedis starts the Redis clients of a server, calls use, and stops them.
func runRedis(t *testing.T, store cqrs.Manager, opts StartOpts, use func(*redisClients)) {
	t.Helper()
	var clients *redisClients
	app := fx.New(
		fx.NopLogger,
		fx.Supply(opts),
		fx.Provide(
			func() context.Context { return t.Context() },
			func() logger.Logger { return logger.VoidLogger() },
			func() cqrs.Manager { return store },
			newRedisClients,
		),
		fx.Populate(&clients),
	)
	require.NoError(t, app.Err())
	require.NoError(t, app.Start(t.Context()))
	use(clients)
	require.NoError(t, app.Stop(t.Context()))
}

func do(t *testing.T, client rueidis.Client, args ...string) rueidis.RedisResult {
	t.Helper()
	return client.Do(t.Context(), client.B().Arbitrary(args...).Build())
}

func TestRedisSnapshotRestoresEveryType(t *testing.T) {
	var (
		store  = newSnapshotStore(t)
		opts   = StartOpts{RedisSnapshotInterval: time.Hour}
		binary = "\xff\x00\xfe"
		// the queue scores items by time in milliseconds.
		score = "1797955836123"
	)

	runRedis(t, store, opts, func(c *redisClients) {
		for _, args := range [][]string{
			{"SET", "string", binary},
			{"SET", "empty", ""},
			{"SET", "expiring", "value", "PX", "60000"},
			{"SET", "expired", "value", "PX", "1"},
			{"RPUSH", "list", "b", "a", "b"},
			{"SADD", "set", "a", "b"},
			{"HSET", "hash", "field", binary, "other", "value"},
			{"ZADD", "zset", score, "later", "0.5", "sooner"},
		} {
			require.NoError(t, do(t, c.unsharded, args...).Error())
		}
		// the servers have separate keys, which may share a name.
		require.NoError(t, do(t, c.sharded, "SET", "string", "sharded").Error())
		require.NoError(t, do(t, c.connect, "SET", "string", "connect").Error())
	})

	// the second run checks a snapshot of keys that were restored.
	for range 2 {
		runRedis(t, store, opts, func(c *redisClients) {
			str := func(client rueidis.Client, args ...string) string {
				value, err := do(t, client, args...).ToString()
				require.NoError(t, err)
				return value
			}
			require.Equal(t, binary, str(c.unsharded, "GET", "string"))
			require.Equal(t, "", str(c.unsharded, "GET", "empty"))
			require.Equal(t, "sharded", str(c.sharded, "GET", "string"))
			require.Equal(t, "connect", str(c.connect, "GET", "string"))

			list, err := do(t, c.unsharded, "LRANGE", "list", "0", "-1").AsStrSlice()
			require.NoError(t, err)
			require.Equal(t, []string{"b", "a", "b"}, list)

			set, err := do(t, c.unsharded, "SMEMBERS", "set").AsStrSlice()
			require.NoError(t, err)
			require.ElementsMatch(t, []string{"a", "b"}, set)

			hash, err := do(t, c.unsharded, "HGETALL", "hash").AsStrMap()
			require.NoError(t, err)
			require.Equal(t, map[string]string{"field": binary, "other": "value"}, hash)

			zset, err := do(t, c.unsharded, "ZRANGE", "zset", "0", "-1", "WITHSCORES").AsZScores()
			require.NoError(t, err)
			require.Equal(t, []rueidis.ZScore{
				{Member: "sooner", Score: 0.5},
				{Member: "later", Score: 1797955836123},
			}, zset)

			ttl, err := do(t, c.unsharded, "PTTL", "expiring").AsInt64()
			require.NoError(t, err)
			require.Greater(t, ttl, int64(0))
			require.LessOrEqual(t, ttl, int64(60000))

			ttl, err = do(t, c.unsharded, "PTTL", "string").AsInt64()
			require.NoError(t, err)
			require.Equal(t, int64(-1), ttl)

			exists, err := do(t, c.unsharded, "EXISTS", "expired").AsInt64()
			require.NoError(t, err)
			require.Zero(t, exists)
		})
	}
}

func TestRedisSnapshotSavesEveryInterval(t *testing.T) {
	store := newSnapshotStore(t)
	opts := StartOpts{RedisSnapshotInterval: 10 * time.Millisecond}

	runRedis(t, store, opts, func(c *redisClients) {
		require.NoError(t, do(t, c.unsharded, "SET", "key", "value").Error())
		// the server is still running, as when it crashes.
		require.Eventually(t, func() bool {
			snapshot, err := store.GetLatestQueueSnapshot(t.Context())
			return err == nil && snapshot != nil && len(snapshot.Servers["unsharded"]) == 1
		}, 5*time.Second, 10*time.Millisecond)
	})
}

func TestRedisSnapshotIsOffWithoutInterval(t *testing.T) {
	store := newSnapshotStore(t)

	runRedis(t, store, StartOpts{}, func(c *redisClients) {
		require.NoError(t, do(t, c.unsharded, "SET", "key", "value").Error())
	})

	snapshot, err := store.GetLatestQueueSnapshot(t.Context())
	require.NoError(t, err)
	require.Nil(t, snapshot)
}

// TestRedisSnapshotStartsEmptyAfterFailedRestore checks that a snapshot which
// can't be restored neither stops the server nor leaves some of its keys.
func TestRedisSnapshotStartsEmptyAfterFailedRestore(t *testing.T) {
	store := newSnapshotStore(t)
	_, err := store.InsertQueueSnapshot(t.Context(), cqrs.InsertQueueSnapshotParams{
		Snapshot: cqrs.QueueSnapshot{
			Servers: map[string][]cqrs.SnapshotKey{
				"unsharded": {
					{Key: []byte("good"), Type: "string", Values: [][]byte{[]byte("value")}},
					{Key: []byte("bad"), Type: "stream"},
				},
			},
		},
	})
	require.NoError(t, err)

	runRedis(t, store, StartOpts{RedisSnapshotInterval: time.Hour}, func(c *redisClients) {
		size, err := do(t, c.unsharded, "DBSIZE").AsInt64()
		require.NoError(t, err)
		require.Zero(t, size)
	})
}
