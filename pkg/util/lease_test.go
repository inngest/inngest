package util

import (
	"context"
	"errors"
	"sync"
	"testing"
	"time"

	"github.com/oklog/ulid/v2"
	"github.com/stretchr/testify/require"
)

func TestLeaseStopsRenewingBeforeRevoking(t *testing.T) {
	interval := time.Millisecond

	var (
		mu                   sync.Mutex
		held                 = ulid.Make()
		revoking             bool
		renewedWhileRevoking bool
		revoked              ulid.ULID
	)

	err := Lease(
		context.Background(),
		"test",
		func(ctx context.Context) (ulid.ULID, error) {
			return held, nil
		},
		func(ctx context.Context, leaseID ulid.ULID) (ulid.ULID, error) {
			mu.Lock()
			defer mu.Unlock()
			if revoking {
				renewedWhileRevoking = true
			}
			if leaseID != held {
				return ulid.ULID{}, errors.New("lease mismatch")
			}
			held = ulid.Make()
			return held, nil
		},
		func(ctx context.Context, leaseID ulid.ULID) error {
			mu.Lock()
			revoking = true
			mu.Unlock()
			// A revoke is a network call, and renewals must not run while it's in flight.
			time.Sleep(20 * interval)
			mu.Lock()
			defer mu.Unlock()
			revoked = leaseID
			return nil
		},
		func(ctx context.Context) error {
			// Run long enough for the lease to be renewed.
			time.Sleep(20 * interval)
			return nil
		},
		interval,
	)
	require.NoError(t, err)

	mu.Lock()
	defer mu.Unlock()
	require.False(t, renewedWhileRevoking, "lease renewed while it was being revoked")
	require.Equal(t, held, revoked, "revoked a lease that is no longer held")
}

func TestLeaseRevokesTheHeldLeaseWhenRenewalFails(t *testing.T) {
	held := ulid.Make()

	var revoked ulid.ULID
	err := Lease(
		context.Background(),
		"test",
		func(ctx context.Context) (ulid.ULID, error) {
			return held, nil
		},
		func(ctx context.Context, leaseID ulid.ULID) (ulid.ULID, error) {
			// A failed renewal returns an ID that was never stored.
			return ulid.Make(), errors.New("unable to renew lease")
		},
		func(ctx context.Context, leaseID ulid.ULID) error {
			revoked = leaseID
			return nil
		},
		func(ctx context.Context) error {
			<-ctx.Done()
			return ctx.Err()
		},
		time.Millisecond,
	)
	require.ErrorIs(t, err, context.Canceled)
	require.Equal(t, held, revoked)
}
