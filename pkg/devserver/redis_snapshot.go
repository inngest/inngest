package devserver

import (
	"context"
	_ "embed"
	"fmt"
	"strconv"
	"sync"
	"time"

	"github.com/inngest/inngest/pkg/cqrs"
	"github.com/inngest/inngest/pkg/logger"
	"github.com/redis/rueidis"
)

// readAllKeys returns the type, TTL, and values of every key in a Redis
// server.  a script runs without other commands in between, so the keys agree
// with each other while the server is in use.
//
//go:embed redis_snapshot.lua
var readAllKeys string

// redisSnapshots saves the in-memory Redis servers to the database, so the
// queue and the state of runs outlive a restart.
type redisSnapshots struct {
	store    cqrs.QueueSnapshotManager
	interval time.Duration
	log      logger.Logger

	// servers are the in-memory Redis servers by their name in the snapshot.
	servers map[string]*inMemoryRedis

	stop chan struct{}
	done sync.WaitGroup
}

func newRedisSnapshots(store cqrs.QueueSnapshotManager, interval time.Duration, servers map[string]*inMemoryRedis, log logger.Logger) *redisSnapshots {
	return &redisSnapshots{
		store:    store,
		interval: interval,
		log:      log,
		servers:  servers,
		stop:     make(chan struct{}),
	}
}

// restore fills the servers with the latest snapshot.  it must run before
// anything else uses the servers.
func (s *redisSnapshots) restore(ctx context.Context) error {
	snapshot, err := s.store.GetLatestQueueSnapshot(ctx)
	if err != nil {
		return fmt.Errorf("error getting latest queue snapshot: %w", err)
	}
	if snapshot == nil {
		return nil
	}

	keys := 0
	for name, server := range s.servers {
		for _, key := range snapshot.Servers[name] {
			if err := restoreKey(server, key); err != nil {
				// part of a snapshot is worse than none:  a queue without the
				// state of its runs fails every item.
				for _, server := range s.servers {
					server.FlushAll()
				}
				return fmt.Errorf("error restoring key %q: %w", key.Key, err)
			}
			keys++
		}
	}
	s.log.Info("restored Redis snapshot", "keys", keys)
	return nil
}

// start saves a snapshot every interval until close.
func (s *redisSnapshots) start(ctx context.Context) {
	s.done.Go(func() {
		ticker := time.NewTicker(s.interval)
		defer ticker.Stop()
		for {
			select {
			case <-s.stop:
				return
			case <-ticker.C:
				if err := s.save(ctx); err != nil {
					s.log.Error("error saving Redis snapshot", "error", err)
				}
			}
		}
	})
}

// close saves the last snapshot.  call it after everything that uses the
// servers stops, and before the servers close.
func (s *redisSnapshots) close(ctx context.Context) error {
	close(s.stop)
	s.done.Wait()
	return s.save(ctx)
}

func (s *redisSnapshots) save(ctx context.Context) error {
	snapshot := cqrs.QueueSnapshot{
		Servers: make(map[string][]cqrs.SnapshotKey, len(s.servers)),
	}
	keys := 0
	for name, server := range s.servers {
		saved, err := readKeys(ctx, server)
		if err != nil {
			return fmt.Errorf("error reading %s redis: %w", name, err)
		}
		snapshot.Servers[name] = saved
		keys += len(saved)
	}

	id, err := s.store.InsertQueueSnapshot(ctx, cqrs.InsertQueueSnapshotParams{
		Snapshot: snapshot,
	})
	if err != nil {
		return fmt.Errorf("error inserting queue snapshot: %w", err)
	}
	s.log.Debug("saved Redis snapshot", "keys", keys, "snapshot_id", id.String())
	return nil
}

func readKeys(ctx context.Context, server *inMemoryRedis) ([]cqrs.SnapshotKey, error) {
	client, err := server.client()
	if err != nil {
		return nil, fmt.Errorf("error creating redis client: %w", err)
	}
	defer client.Close()

	now := time.Now()
	entries, err := client.Do(ctx, client.B().Eval().Script(readAllKeys).Numkeys(0).Build()).ToArray()
	if err != nil {
		return nil, fmt.Errorf("error reading keys: %w", err)
	}

	keys := make([]cqrs.SnapshotKey, 0, len(entries))
	for _, entry := range entries {
		key, err := parseKey(entry, now)
		if err != nil {
			return nil, err
		}
		keys = append(keys, key)
	}
	return keys, nil
}

// parseKey reads the {key, type, ttl, values} that the script returns for a
// key.
func parseKey(entry rueidis.RedisMessage, now time.Time) (cqrs.SnapshotKey, error) {
	fields, err := entry.ToArray()
	if err != nil {
		return cqrs.SnapshotKey{}, fmt.Errorf("error parsing key: %w", err)
	}
	if len(fields) != 4 {
		return cqrs.SnapshotKey{}, fmt.Errorf("error parsing key: got %d fields, want 4", len(fields))
	}

	name, err := fields[0].AsBytes()
	if err != nil {
		return cqrs.SnapshotKey{}, fmt.Errorf("error parsing key name: %w", err)
	}
	key := cqrs.SnapshotKey{Key: name}
	if key.Type, err = fields[1].ToString(); err != nil {
		return cqrs.SnapshotKey{}, fmt.Errorf("error parsing type of key %q: %w", name, err)
	}
	ttl, err := fields[2].AsInt64()
	if err != nil {
		return cqrs.SnapshotKey{}, fmt.Errorf("error parsing TTL of key %q: %w", name, err)
	}
	// PTTL is negative for a key that does not expire.
	if ttl >= 0 {
		key.ExpiresAt = now.Add(time.Duration(ttl) * time.Millisecond)
	}
	values, err := fields[3].ToArray()
	if err != nil {
		return cqrs.SnapshotKey{}, fmt.Errorf("error parsing values of key %q: %w", name, err)
	}
	key.Values = make([][]byte, len(values))
	for i, value := range values {
		if key.Values[i], err = value.AsBytes(); err != nil {
			return cqrs.SnapshotKey{}, fmt.Errorf("error parsing value of key %q: %w", name, err)
		}
	}
	return key, nil
}

func restoreKey(server *inMemoryRedis, key cqrs.SnapshotKey) error {
	var ttl time.Duration
	if !key.ExpiresAt.IsZero() {
		// the key expired while the server was down.
		if ttl = time.Until(key.ExpiresAt); ttl <= 0 {
			return nil
		}
	}

	name := string(key.Key)
	values := make([]string, len(key.Values))
	for i, value := range key.Values {
		values[i] = string(value)
	}

	var err error
	switch key.Type {
	case "string":
		if len(values) != 1 {
			return fmt.Errorf("string has %d values", len(values))
		}
		err = server.Set(name, values[0])
	case "list":
		_, err = server.Push(name, values...)
	case "set":
		_, err = server.SetAdd(name, values...)
	case "hash":
		if len(values)%2 != 0 {
			return fmt.Errorf("hash has a field without a value")
		}
		server.HSet(name, values...)
	case "zset":
		if len(values)%2 != 0 {
			return fmt.Errorf("sorted set has a member without a score")
		}
		for i := 0; i < len(values); i += 2 {
			score, err := strconv.ParseFloat(values[i+1], 64)
			if err != nil {
				return fmt.Errorf("invalid score: %w", err)
			}
			if _, err := server.ZAdd(name, score, values[i]); err != nil {
				return err
			}
		}
	default:
		return fmt.Errorf("unsupported type %q", key.Type)
	}
	if err != nil {
		return err
	}
	if ttl > 0 {
		server.SetTTL(name, ttl)
	}
	return nil
}
