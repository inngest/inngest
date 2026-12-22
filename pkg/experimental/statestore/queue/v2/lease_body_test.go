package queuev2

import (
	"bytes"
	"context"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/inngest/inngest/pkg/experimental/statestore/queue"
)

// a job can be in memory on one replica and in cold storage on another.  the
// record that ends its lease must carry the body after an attempt reset, or
// the replica with the cold copy writes the job again without its payload.
func TestAttemptResetKeepsBodyOnEveryReplica(t *testing.T) {
	ctx := context.Background()
	itemKey := queue.HashItemID([]byte("stale-000"))
	ends := map[string]func(f *staleClaimFixture, it ClaimedItem) error{
		"unclaim": func(f *staleClaimFixture, it ClaimedItem) error {
			return f.rep.part.UnclaimAndPark(ctx, queue.UnclaimAndParkReq{
				Pointer: f.ptr,
				Items: []queue.AckLeaseReq{{
					ItemIDHash: itemKey,
					LeaseToken: it.Token.Token,
				}},
			})
		},
		"unclaim at a new time": func(f *staleClaimFixture, it ClaimedItem) error {
			return f.rep.part.UnclaimAndPark(ctx, queue.UnclaimAndParkReq{
				Pointer:     f.ptr,
				RequeueAtMS: f.clk.NowMS(),
				Items: []queue.AckLeaseReq{{
					ItemIDHash: itemKey,
					LeaseToken: it.Token.Token,
				}},
			})
		},
		"requeue": func(f *staleClaimFixture, it ClaimedItem) error {
			return f.rep.part.Requeue(ctx, RequeueReq{
				ItemKey: itemKey,
				Token:   it.Token,
				NewAtMS: it.AtMS,
			})
		},
		"requeue with the same attempt": func(f *staleClaimFixture, it ClaimedItem) error {
			attempt := it.Attempt
			return f.rep.part.Requeue(ctx, RequeueReq{
				ItemKey: itemKey,
				Token:   it.Token,
				NewAtMS: it.AtMS,
				Attempt: &attempt,
			})
		},
		"scavenge": func(f *staleClaimFixture, _ ClaimedItem) error {
			f.clk.Advance(2 * time.Hour)
			_, err := f.rep.part.Scavenge(ctx, queue.ScavengeReq{MaxItems: 8})
			return err
		},
	}
	tier := map[bool]string{
		false: "memory",
		true:  "cold",
	}
	for name, end := range ends {
		for _, primaryCold := range []bool{false, true} {
			for _, followerCold := range []bool{false, true} {
				for _, during := range []bool{false, true} {
					when := "reset before"
					if during {
						when = "reset during"
					}
					t.Run(name+"/primary "+tier[primaryCold]+"/follower "+tier[followerCold]+"/"+when, func(t *testing.T) {
						f := newStaleClaimFixture(t, 0, 1, false)
						fol := newTestReplica(t, 98, f.clk, 1, 1, RoleFollower, nil)
						applied := 0
						sync := func() {
							for ; applied < len(f.gate.envs); applied++ {
								require.NoError(t, fol.part.ApplyEnvelope(ctx, f.gate.envs[applied]))
							}
						}
						// the first delivery ends with attempt 1, so the reset changes it.
						first := f.claim(t, ctx, 1, false).Items[0]
						require.NoError(t, f.rep.part.Requeue(ctx, RequeueReq{
							ItemKey: itemKey,
							Token:   first.Token,
							NewAtMS: first.AtMS,
						}))
						sync()
						if primaryCold {
							require.Positive(t, f.rep.part.TryReclaimBytes(1<<20))
						}
						if followerCold {
							require.Positive(t, fol.part.TryReclaimBytes(1<<20))
						}

						it := f.claim(t, ctx, 1, false).Items[0]
						require.EqualValues(t, 1, it.Attempt)
						reset := func() {
							require.NoError(t, f.rep.part.MutateItemByID(ctx, queue.MutateItemByIDReq{
								ItemIDHash:   itemKey,
								ResetAttempt: true,
							}))
						}
						if during {
							f.lock.before = reset
						} else {
							reset()
						}
						require.NoError(t, end(f, it))
						sync()

						f.clk.Advance(time.Minute)
						fol.part.SetRole(RolePrimary)
						var attempts []uint32
						for _, part := range []*Partition{f.rep.part, fol.part} {
							resp, err := part.ClaimBatch(ctx, ClaimBatchReq{
								Pointer:  f.ptr,
								MaxItems: 1,
							})
							require.NoError(t, err)
							require.Len(t, resp.Items, 1)
							require.Equal(t, "stale-000", string(resp.Items[0].ItemID))
							require.Equal(t, bytes.Repeat([]byte("a"), 256), resp.Items[0].Payload)
							attempts = append(attempts, resp.Items[0].Attempt)
						}
						require.Equal(t, attempts[0], attempts[1])
						if name == "unclaim" || name == "unclaim at a new time" {
							require.Zero(t, attempts[0])
						}
					})
				}
			}
		}
	}
}
