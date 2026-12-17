package cluster

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/inngest/inngest/pkg/experimental/statestore/cluster/tcp"
	"github.com/inngest/inngest/pkg/experimental/statestore/sim"
	"github.com/inngest/inngest/pkg/experimental/statestore/sys"
)

func TestCatchupStartTCPDeadline(t *testing.T) {
	const readTimeout = 100 * time.Millisecond
	server := tcp.New(tcp.Config{})
	defer server.Close()
	addr, err := server.Listen("127.0.0.1:0", func(ctx context.Context, _ uint8, _ []byte) (uint8, []byte, error) {
		// a snapshot flush can take longer than the default TCP read timeout.
		select {
		case <-time.After(2 * readTimeout):
			return MsgCatchupStartResp, nil, nil
		case <-ctx.Done():
			return 0, nil, ctx.Err()
		}
	})
	if err != nil {
		t.Fatal(err)
	}
	client := tcp.New(tcp.Config{ReadTimeout: readTimeout})
	defer client.Close()

	ctx, cancel := withClockTimeout(t.Context(), sys.NewRealClock(), 3*time.Second)
	defer cancel()
	id, _, release, err := callBulkPooled(ctx, client, addr, MsgCatchupStartReq, nil)
	release()
	if err != nil || id != MsgCatchupStartResp {
		t.Fatalf("slow catchup start returned id %d, err %v", id, err)
	}

	_, _, release, err = callBulkPooled(t.Context(), client, addr, MsgCatchupStartReq, nil)
	release()
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("call without a deadline returned %v, want TCP read timeout", err)
	}
}

func TestClockTimeoutPreservesEarlierDeadline(t *testing.T) {
	parent, cancelParent := context.WithTimeout(t.Context(), time.Minute)
	defer cancelParent()
	ctx, cancel := withClockTimeout(parent, sys.NewRealClock(), 2*time.Minute)
	defer cancel()
	want, _ := parent.Deadline()
	if got, ok := ctx.Deadline(); !ok || !got.Equal(want) {
		t.Fatalf("deadline %v, want parent deadline %v", got, want)
	}
}

func TestClockTimeoutUsesSimulationTimer(t *testing.T) {
	clock := sim.NewSimClock(time.Unix(1, 0))
	ctx, cancel := withClockTimeout(t.Context(), clock, time.Minute)
	defer cancel()
	if _, ok := ctx.Deadline(); ok {
		t.Fatal("simulated time cannot supply a wall clock deadline")
	}
	clock.Advance(time.Minute)
	if !errors.Is(context.Cause(ctx), context.DeadlineExceeded) {
		t.Fatalf("timeout cause %v, want deadline exceeded", context.Cause(ctx))
	}
}
