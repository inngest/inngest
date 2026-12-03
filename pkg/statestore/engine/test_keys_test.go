package engine

import (
	"context"
	"crypto/sha256"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"

	"github.com/cespare/xxhash/v2"
	"github.com/google/uuid"
	"github.com/inngest/inngest/pkg/consts"
	"github.com/inngest/inngest/pkg/execution/state"
	statev2 "github.com/inngest/inngest/pkg/execution/state/v2"
	"github.com/inngest/inngest/pkg/statestore"
	"github.com/oklog/ulid/v2"
)

var testDeferLimits = statestore.SubRecordLimits{
	MaxCount:    consts.MaxDefersPerRun,
	MaxAggBytes: consts.MaxDeferInputAggregateSize,
}

const (
	auxDomainIdemExplicit  byte = 0x01
	auxDomainIdemImplicit  byte = 0x02
	auxDomainClaimExplicit byte = 0x03
	auxDomainClaimImplicit byte = 0x04

	auxDigestTagMask      byte = 0xFC
	testDigestTagExplicit byte = 0x00
	testDigestTagImplicit byte = 0x01
	testDigestStackBuf    = 1 + 16 + 256
)

func digestExplicitKey(domain byte, accountID uuid.UUID, key string) [16]byte {
	needed := 1 + 16 + len(key)
	var sum [32]byte
	if needed <= testDigestStackBuf {
		var buf [testDigestStackBuf]byte
		buf[0] = domain
		copy(buf[1:17], accountID[:])
		copy(buf[17:needed], key)
		sum = sha256.Sum256(buf[:needed])
	} else {
		buf := make([]byte, needed)
		buf[0] = domain
		copy(buf[1:17], accountID[:])
		copy(buf[17:], key)
		sum = sha256.Sum256(buf)
	}
	var out [16]byte
	copy(out[:], sum[:16])
	out[0] = (out[0] & auxDigestTagMask) | testDigestTagExplicit
	return out
}

func digestImplicitKey(domain byte, accountID, fnID uuid.UUID, runID ulid.ULID) [16]byte {
	var buf [1 + 16 + 16 + 16]byte
	buf[0] = domain
	copy(buf[1:17], accountID[:])
	copy(buf[17:33], fnID[:])
	copy(buf[33:49], runID[:])
	h1 := xxhash.Sum64(buf[:])
	buf[0] = domain ^ 0x80
	h2 := xxhash.Sum64(buf[:])
	var out [16]byte
	binary.LittleEndian.PutUint64(out[0:8], h1)
	binary.LittleEndian.PutUint64(out[8:16], h2)
	out[0] = (out[0] & auxDigestTagMask) | testDigestTagImplicit
	return out
}

func testExplicitIdemKey(accountID uuid.UUID, key string) idemKey {
	return idemKey(digestExplicitKey(auxDomainIdemExplicit, accountID, key))
}

func testImplicitIdemKey(accountID, fnID uuid.UUID, runID ulid.ULID) idemKey {
	return idemKey(digestImplicitKey(auxDomainIdemImplicit, accountID, fnID, runID))
}

func testIdemKeyForRun(accountID, fnID uuid.UUID, runID ulid.ULID, key string) idemKey {
	if key != "" {
		return testExplicitIdemKey(accountID, key)
	}
	return testImplicitIdemKey(accountID, fnID, runID)
}

func testClaimKeyForMetadata(md statev2.Metadata) claimKey {
	if md.Config.Idempotency != "" {
		return claimKey(digestExplicitKey(auxDomainClaimExplicit, md.ID.Tenant.AccountID, md.Config.Idempotency))
	}
	return claimKey(digestImplicitKey(auxDomainClaimImplicit, md.ID.Tenant.AccountID, md.ID.FunctionID, md.ID.RunID))
}

func explicitIdemKey(accountID uuid.UUID, key string) idemKey {
	return testExplicitIdemKey(accountID, key)
}

func implicitIdemKey(accountID, fnID uuid.UUID, runID ulid.ULID) idemKey {
	return testImplicitIdemKey(accountID, fnID, runID)
}

func explicitClaimKey(accountID uuid.UUID, key string) claimKey {
	return claimKey(digestExplicitKey(auxDomainClaimExplicit, accountID, key))
}

func implicitClaimKey(accountID, fnID uuid.UUID, runID ulid.ULID) claimKey {
	return claimKey(digestImplicitKey(auxDomainClaimImplicit, accountID, fnID, runID))
}

func claimKeyForMetadata(md statev2.Metadata) claimKey {
	return testClaimKeyForMetadata(md)
}

func (s *idemStore) lockStripe(accountID uuid.UUID, key string) (*idemStripe, idemKey) {
	ik := explicitIdemKey(accountID, key)
	return s.lockStripeKey(ik), ik
}

func (s *idemStore) lockEmptyStripe(accountID, fnID uuid.UUID, runID ulid.ULID) (*idemStripe, idemKey) {
	ik := implicitIdemKey(accountID, fnID, runID)
	return s.lockStripeKey(ik), ik
}

func (s *idemStore) lockStripeForRun(accountID, fnID uuid.UUID, runID ulid.ULID, key string) (*idemStripe, idemKey) {
	ik := testIdemKeyForRun(accountID, fnID, runID, key)
	return s.lockStripeKey(ik), ik
}

func (s *idemStore) tombstoneLocked(st *idemStripe, accountID uuid.UUID, key string, runID ulid.ULID, nowMS int64) bool {
	if key == "" {
		return false
	}
	return s.tombstoneKeyLocked(st, explicitIdemKey(accountID, key), runID, nowMS)
}

func (s *idemStore) tombstoneEmptyLocked(st *idemStripe, accountID, fnID uuid.UUID, runID ulid.ULID, nowMS int64) bool {
	return s.tombstoneKeyLocked(st, implicitIdemKey(accountID, fnID, runID), runID, nowMS)
}

func (s *idemStore) lookup(accountID uuid.UUID, key string, nowMS int64) *statev2.IdempotencyEntry {
	if key == "" {
		return nil
	}
	runID, isTomb, found := s.lookupKey(explicitIdemKey(accountID, key), nowMS)
	if !found {
		return nil
	}
	return &statev2.IdempotencyEntry{RunID: runID, IsTombstone: isTomb}
}

func (s *idemStore) seedClaim(accountID uuid.UUID, key string, runID ulid.ULID, nowMS int64) {
	if key == "" {
		return
	}
	s.seedClaimKey(explicitIdemKey(accountID, key), runID, nowMS)
}

func (s *claimStore) tryClaim(md statev2.Metadata, nowMS int64) (statev2.FinalizationClaim, error) {
	ck := claimKeyForMetadata(md)
	lease, err := s.tryClaimKey(ck, nowMS)
	if err != nil {
		return statev2.FinalizationClaim{}, err
	}
	if !lease.Acquired {
		return statev2.NewFinalizationClaim(false, nil), nil
	}
	tok := lease.Token
	return statev2.NewFinalizationClaim(true, func(_ context.Context) error {
		return s.releaseKey(ck, tok)
	}), nil
}

func (s *claimStore) claim(md statev2.Metadata, nowMS int64) statev2.FinalizationClaim {
	c, err := s.tryClaim(md, nowMS)
	if err != nil {
		return statev2.NewFinalizationClaim(false, nil)
	}
	return c
}

func testRecordKeys(id statev2.ID, key string) statestore.RecordKeys {
	if key != "" {
		return statestore.RecordKeys{
			LocalKeys: []statestore.Key128{statestore.Key128(testExplicitIdemKey(id.Tenant.AccountID, key))},
			GlobalKey: &statestore.GlobalKeyRef{
				Namespace: id.Tenant.AccountID.String(),
				Key:       key,
			},
		}
	}
	return statestore.RecordKeys{
		LocalKeys: []statestore.Key128{statestore.Key128(testImplicitIdemKey(id.Tenant.AccountID, id.FunctionID, id.RunID))},
	}
}

func testKeysForCreate(cs statev2.CreateState) statestore.RecordKeys {
	return testRecordKeys(cs.Metadata.ID, cs.Metadata.Config.Idempotency)
}

func testKeysForMigrate(ms statev2.MigrateState) statestore.RecordKeys {
	return testRecordKeys(ms.Metadata.ID, ms.Metadata.Config.Idempotency)
}

func testCreate(ctx context.Context, eng *Engine, cs statev2.CreateState) (statev2.State, error) {
	return eng.Create(ctx, cs, testKeysForCreate(cs))
}

func testMigrate(ctx context.Context, eng *Engine, ms statev2.MigrateState) error {
	return eng.Migrate(ctx, ms, testKeysForMigrate(ms))
}

func testLookupIdem(ctx context.Context, eng *Engine, id statev2.ID, key string) (*statev2.IdempotencyEntry, error) {
	if key == "" {
		return nil, nil
	}
	res, err := eng.LookupLocalKey(ctx, statestore.Key128(testExplicitIdemKey(id.Tenant.AccountID, key)))
	if err != nil {
		return nil, err
	}
	switch res.Status {
	case statestore.TTLKeyExists:
		return &statev2.IdempotencyEntry{RunID: res.Value, IsTombstone: false}, nil
	case statestore.TTLKeyTombstone:
		return &statev2.IdempotencyEntry{RunID: res.Value, IsTombstone: true}, nil
	default:
		return nil, nil
	}
}

func testAcquireClaim(ctx context.Context, eng *Engine, md statev2.Metadata) (statev2.FinalizationClaim, uint64, error) {
	ck := statestore.Key128(testClaimKeyForMetadata(md))
	lease, err := eng.AcquireLease(ctx, ck)
	if err != nil {
		return statev2.FinalizationClaim{}, 0, err
	}
	if !lease.Acquired {
		return statev2.NewFinalizationClaim(false, nil), 0, nil
	}
	tok := lease.Token
	return statev2.NewFinalizationClaim(true, func(relCtx context.Context) error {
		return eng.ReleaseLease(relCtx, ck, tok)
	}), tok, nil
}

func testClaim(ctx context.Context, eng *Engine, md statev2.Metadata) (statev2.FinalizationClaim, error) {
	c, _, err := testAcquireClaim(ctx, eng, md)
	return c, err
}

func testReleaseClaim(ctx context.Context, eng *Engine, md statev2.Metadata, token uint64) error {
	return eng.ReleaseLease(ctx, statestore.Key128(testClaimKeyForMetadata(md)), token)
}

func testConsumePause(ctx context.Context, eng *Engine, p state.Pause, opts state.ConsumePauseOpts) (state.ConsumePauseResult, error) {
	if p.DataKey == "" {
		return state.ConsumePauseResult{DidConsume: true}, nil
	}
	id := statev2.IDFromPause(p)
	var raw []byte
	if b, ok := opts.Data.([]byte); ok && json.Valid(b) {
		raw = b
	} else {
		var err error
		raw, err = json.Marshal(opts.Data)
		if err != nil {
			return state.ConsumePauseResult{}, fmt.Errorf("engine test: marshal pause data: %w", err)
		}
	}
	hasPending, err := eng.SaveStep(ctx, id, p.DataKey, raw, 0)
	switch {
	case err == nil:
		return state.ConsumePauseResult{DidConsume: true, HasPendingSteps: hasPending}, nil
	case errors.Is(err, statestore.ErrIdempotentItem):
		return state.ConsumePauseResult{DidConsume: true, HasPendingSteps: hasPending}, nil
	case errors.Is(err, statestore.ErrDuplicateItem):
		return state.ConsumePauseResult{DidConsume: false, HasPendingSteps: false}, nil
	default:
		return state.ConsumePauseResult{}, err
	}
}
