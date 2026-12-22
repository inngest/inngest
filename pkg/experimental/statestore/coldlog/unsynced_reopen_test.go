package coldlog

import (
	"context"
	"errors"
	"fmt"
	"syscall"
	"testing"

	"github.com/inngest/inngest/pkg/experimental/statestore/sim"
)

func mustAppend(t *testing.T, st *Store, walSeq uint64) PayloadRef {
	t.Helper()
	ref, err := st.Append(1, walSeq, 0, nil, []byte(fmt.Sprintf("payload-%d", walSeq)))
	if err != nil {
		t.Fatalf("Append %d: %v", walSeq, err)
	}
	return ref
}

func requireRecord(t *testing.T, st *Store, ref PayloadRef, walSeq uint64) {
	t.Helper()
	got, err := st.ReadPayload(context.Background(), 1, ref)
	if err != nil {
		t.Fatalf("record %d: %v", walSeq, err)
	}
	if want := fmt.Sprintf("payload-%d", walSeq); string(got) != want {
		t.Fatalf("record %d = %q, want %q", walSeq, got, want)
	}
}

// the store reopens with a WAL floor of 0 after a failed fsync.  every record it
// can read must then survive a power loss, and so must the records after it.
func TestReopenAfterFailedFsyncSurvivesPowerLoss(t *testing.T) {
	syncAll := func(st *Store) error { return st.SyncAll() }
	seal := func(st *Store) error {
		_, _, err := st.Seal(1)
		return err
	}
	for _, tc := range []struct {
		name string
		// synced is false when no fsync of the segment succeeds before the fault.
		synced bool
		failOn int
		op     func(*Store) error
	}{
		{
			name:   "sync data",
			synced: true,
			failOn: 1,
			op:     syncAll,
		},
		{
			name:   "sync data of a new segment",
			failOn: 1,
			op:     syncAll,
		},
		{
			name:   "sync directory",
			failOn: 2,
			op:     syncAll,
		},
		{
			name:   "seal data",
			synced: true,
			failOn: 1,
			op:     seal,
		},
		{
			name:   "seal directory",
			failOn: 2,
			op:     seal,
		},
		{
			name:   "seal footer",
			synced: true,
			failOn: 2,
			op:     seal,
		},
	} {
		for i := 0; i < 4; i++ {
			kill, appendAfter := i&1 != 0, i&2 != 0
			t.Run(fmt.Sprintf("%s/kill=%v/append=%v", tc.name, kill, appendAfter), func(t *testing.T) {
				disk := newAlignedSimFS(9401)
				fs := &syncHookFS{FileStore: disk}
				st := openTestStore(t, fs, nil, 0, nil)
				refs := map[uint64]PayloadRef{1: mustAppend(t, st, 1)}
				if tc.synced {
					if err := st.SyncAll(); err != nil {
						t.Fatalf("SyncAll: %v", err)
					}
				}
				refs[2] = mustAppend(t, st, 2)

				calls := 0
				fs.hook = func() error {
					calls++
					if calls == tc.failOn {
						disk.InjectSyncError(syscall.ENOSPC, 1)
					}
					return nil
				}
				if err := tc.op(st); !errors.Is(err, ErrColdHalted) {
					t.Fatalf("failed fsync returned %v, want ErrColdHalted", err)
				}
				fs.hook = nil
				if kill {
					disk.Kill()
				}
				_ = st.Close()

				st = openTestStore(t, fs, nil, 0, nil)
				if floor := st.WALReclaimFloor(); floor != 0 {
					t.Fatalf("WALReclaimFloor = %d after open, want 0", floor)
				}
				if appendAfter {
					refs[3] = mustAppend(t, st, 3)
					if err := st.SyncAll(); err != nil {
						t.Fatalf("SyncAll after open: %v", err)
					}
				}
				disk.Crash(sim.PowerLossDropAll)
				_ = st.Close()

				st = openTestStore(t, fs, nil, 0, nil)
				defer st.Close()
				for seq := uint64(1); seq <= uint64(len(refs)); seq++ {
					requireRecord(t, st, refs[seq], seq)
				}
			})
		}
	}
}

// the disk is still full when the store opens again.  Open must fail and keep
// the records, so that a later Open can save them.
func TestOpenFailsWhileRecordsCannotBeSynced(t *testing.T) {
	disk := newAlignedSimFS(9402)
	st := openTestStore(t, disk, nil, 0, nil)
	ref := mustAppend(t, st, 1)
	disk.InjectSyncError(syscall.ENOSPC, 1)
	if err := st.SyncAll(); !errors.Is(err, ErrColdHalted) {
		t.Fatalf("SyncAll = %v, want ErrColdHalted", err)
	}
	_ = st.Close()

	disk.InjectPermanentSyncError(syscall.ENOSPC)
	for i := 0; i < 3; i++ {
		if _, err := Open(Config{FS: disk, IOPoolSyncMode: true}); !errors.Is(err, syscall.ENOSPC) {
			t.Fatalf("Open %d on a full disk = %v, want ENOSPC", i, err)
		}
	}
	disk.ClearFaults()

	st = openTestStore(t, disk, nil, 0, nil)
	disk.Crash(sim.PowerLossDropAll)
	_ = st.Close()
	st = openTestStore(t, disk, nil, 0, nil)
	defer st.Close()
	requireRecord(t, st, ref, 1)
}

// Open writes over records that are already on disk.  a power loss at that time
// must not damage them.
func TestPowerLossDuringOpenKeepsSyncedRecords(t *testing.T) {
	for _, mode := range []sim.PowerLossMode{
		sim.PowerLossDropAll,
		sim.PowerLossReorderSubset,
		sim.PowerLossTornPage,
	} {
		for seed := uint64(1); seed <= 200; seed++ {
			disk := newAlignedSimFS(seed)
			fs := &syncHookFS{FileStore: disk}
			st := openTestStore(t, fs, nil, 0, nil)
			var refs []PayloadRef
			for seq := uint64(1); seq <= 3; seq++ {
				refs = append(refs, mustAppend(t, st, seq))
				if err := st.SyncAll(); err != nil {
					t.Fatalf("SyncAll: %v", err)
				}
			}
			mustAppend(t, st, 4)
			if err := st.FlushAll(); err != nil {
				t.Fatalf("FlushAll: %v", err)
			}
			_ = st.Close()

			fs.hook = func() error {
				fs.hook = nil
				disk.Crash(mode)
				return syscall.EIO
			}
			if _, err := Open(Config{FS: fs, IOPoolSyncMode: true, RecoveryWorkers: 1}); err == nil {
				t.Fatal("Open succeeded across a power loss")
			}
			st = openTestStore(t, fs, nil, 0, nil)
			for i, ref := range refs {
				requireRecord(t, st, ref, uint64(i+1))
			}
			_ = st.Close()
		}
	}
}

// another sync can receive the only error for a file that the seal then syncs.
// a footer would make the next Open trust records that are not on disk.
func TestSealWritesNoFooterWhenStoreHaltsDuringFsync(t *testing.T) {
	fs := &syncHookFS{FileStore: newAlignedSimFS(9403)}
	st := openTestStore(t, fs, nil, 0, nil)
	defer st.Close()
	ref := mustAppend(t, st, 42)
	fs.hook = func() error {
		_ = st.latchHalt(syscall.EIO)
		return nil
	}
	if _, _, err := st.Seal(1); !errors.Is(err, ErrColdHalted) {
		t.Fatalf("Seal = %v, want ErrColdHalted", err)
	}
	if info, _ := st.SegmentInfo(ref.SegmentID); info.Sealed {
		t.Fatal("segment is sealed after a failed fsync")
	}
	if got := st.WALReclaimFloor(); got != 42 {
		t.Fatalf("WALReclaimFloor = %d, want 42", got)
	}
}
