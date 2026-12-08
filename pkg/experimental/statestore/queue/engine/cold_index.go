package engine

import (
	"context"
	"errors"
	"strings"

	"github.com/inngest/inngest/pkg/experimental/statestore/queue"
	coldqueue "github.com/inngest/inngest/pkg/experimental/statestore/queue/engine/cold"
)

// Common sentinel errors returned by ColdIndex implementations.
var (
	ErrColdIndexClosed           = errors.New("statestore/queue: cold index closed")
	ErrColdIndexCorrupt          = errors.New("statestore/queue: corrupt cold index record")
	ErrColdIndexInvalidArg       = errors.New("statestore/queue: invalid cold index argument")
	ErrColdIndexInstallNotActive = errors.New("statestore/queue: cold index snapshot install is not active")
)

// EpochRange represents an inclusive range [From, To] of aborted spill epochs.
// Entries written during an aborted epoch (for example, spilled before a crash
// without being committed into a 0x13 checkpoint) are invisible to reads and
// reclaimed lazily on subsequent deletes or compactions.
type EpochRange struct {
	From uint64
	To   uint64
}

// IsEpochAborted reports whether epoch falls within any inclusive range in aborted.
func IsEpochAborted(epoch uint64, aborted []EpochRange) bool {
	for _, r := range aborted {
		if epoch >= r.From && epoch <= r.To {
			return true
		}
	}
	return false
}

// IsValidColdIdxEpoch reports whether epoch is visible under the explicit
// upper bound maxValid and aborted epoch ranges.
//
// Callers always pass an explicit maxValid (e.g., currentSpillEpoch at runtime
// or committedEpoch on recovery): maxValid == 0 means no valid epochs exist yet.
func IsValidColdIdxEpoch(epoch, maxValid uint64, aborted []EpochRange) bool {
	return epoch > 0 && epoch <= maxValid && !IsEpochAborted(epoch, aborted)
}

// ColdIndexEntry describes one spilled queue item indexed in ColdIndex.
//
// GetItem returns the full entry including ItemID. ItemsByGroup scans the
// compact group index and leaves ItemID nil.
type ColdIndexEntry struct {
	ItemIDHash  queue.ItemKey
	GroupID     [16]byte
	PointerHash coldqueue.PointerHash
	AtMS        int64
	EnqueueLSN  uint64
	MutLSN      uint64
	ColdLoc     coldqueue.ColdLocHint
	IsWheel     bool
	SpillEpoch  uint64
	ItemID      []byte
	deleted     bool // MVCC-epoch delete marker (coldIdxFlagDeleted); never returned to callers
}

// ColdIndexDeleteKey identifies the item and group index records to purge for
// an item when deleting entries up to a maximum spill epoch. When MaxMutLSN > 0,
// only records whose MutLSN <= MaxMutLSN are deleted so a deferred stale-copy
// delete never clobbers a newer mutated copy re-spilled in the same or earlier
// epoch.
type ColdIndexDeleteKey struct {
	ItemIDHash queue.ItemKey
	GroupID    [16]byte
	MaxMutLSN  uint64
}

// ColdIndexSnapshotFile describes one file exported by ColdIndex as part of a
// 2-family catchup snapshot (SnapshotFamilyAux).
type ColdIndexSnapshotFile struct {
	Name string
	Size int64
}

// ColdIndexScrubCursor tracks resumable scan progress across bounded ScrubStep
// calls over the item ('i') and group ('g') index prefixes.
type ColdIndexScrubCursor struct {
	Phase   uint8  // 0 = 'i' prefix, 1 = 'g' prefix, 2 = done
	NextKey []byte // inclusive seek key for next logical key group
}

// ColdIndexScrubStats reports work performed by one bounded ScrubStep call.
type ColdIndexScrubStats struct {
	Scanned int
	Deleted int
	Done    bool
}

// ColdIndex is a durable secondary index for cold-spilled queue items, keyed
// append-only by (ItemIDHash, ^SpillEpoch) and (GroupID, ItemIDHash, ^SpillEpoch)
// so re-spills in newer epochs never overwrite committed older epochs and crash
// recovery rolls back uncommitted epochs solely via (maxValidEpoch, aborted).
type ColdIndex interface {
	// PutBatch writes item ('i') and group ('g') records tagged with spillEpoch
	// and updates MaxWrittenEpoch in one atomic un-synced batch.
	// spillEpoch must be > 0.
	PutBatch(spillEpoch uint64, entries []ColdIndexEntry) error

	// MarkDeleted writes MVCC-epoch delete markers tagged with retireEpoch for
	// each key in keys and updates MaxWrittenEpoch. Markers flush durably with
	// the next Flush BEFORE WriteCheckpoint(0x13) so crashes after checkpoint
	// never resurrect retired entries, while crashes before checkpoint ignore
	// retireEpoch via abortedEpochs. retireEpoch must be > 0.
	MarkDeleted(retireEpoch uint64, keys []ColdIndexDeleteKey) error

	// DeleteKeys removes 'i' and 'g' records for each key whose
	// spillEpoch <= maxSpillEpoch so deferred deletes never touch entries
	// written in newer epochs.
	DeleteKeys(maxSpillEpoch uint64, keys []ColdIndexDeleteKey) error

	// ScrubStep performs one bounded, cursor-resumable scrub pass over 'i' and
	// 'g' records with SpillEpoch <= maxEpoch, deleting aborted-epoch entries,
	// dead live entries (masked by committed delete markers or where isDead
	// returns true), and committed delete markers in the same atomic batch as
	// the older versions they mask.
	ScrubStep(
		ctx context.Context,
		cursor *ColdIndexScrubCursor,
		maxKeys int,
		maxEpoch uint64,
		aborted []EpochRange,
		isDead func(ColdIndexEntry) bool,
	) (ColdIndexScrubStats, error)

	// GetItem returns the newest valid entry for itemKey with
	// IsValidColdIdxEpoch(entry.SpillEpoch, maxValidEpoch, aborted).
	// Callers always pass an explicit maxValidEpoch (0 means no valid epochs).
	GetItem(itemKey queue.ItemKey, maxValidEpoch uint64, aborted []EpochRange) (ColdIndexEntry, bool, error)

	// ItemsByGroup returns the newest valid entry per ItemIDHash in groupID,
	// deduplicated by ItemIDHash and ordered by ItemIDHash ascending.
	// Compact group records omit ItemID (returned entries have ItemID == nil).
	// Callers always pass an explicit maxValidEpoch (0 means no valid epochs).
	ItemsByGroup(groupID [16]byte, maxValidEpoch uint64, aborted []EpochRange) ([]ColdIndexEntry, error)

	// Flush persists all buffered writes to durable storage, respecting ctx
	// cancellation and surfacing background storage errors.
	Flush(ctx context.Context) error

	// MaxWrittenEpoch returns the highest spillEpoch passed to PutBatch and
	// observed by this index (persisted across reopens).
	MaxWrittenEpoch() uint64

	// RecordCommittedEpoch records the latest checkpoint-committed spill epoch
	// in index metadata (made durable by the subsequent Flush).
	RecordCommittedEpoch(committedEpoch uint64) error

	// BackgroundError returns the most recent asynchronous storage error (e.g.
	// Pebble flush/compaction error), or nil if none is active.
	BackgroundError() error

	// PinSnapshotWithHandle flushes and pins an immutable point-in-time snapshot
	// of the index for catchup transfer (SnapshotFamilyAux). Multiple pins may
	// overlap; each pin stays readable until its returned unpin callback runs.
	PinSnapshotWithHandle() (pinID uint64, files []ColdIndexSnapshotFile, unpin func(), err error)

	// ReadSnapshotChunkForPin reads up to len(buf) bytes from file name at byte
	// offset off inside the active snapshot pinID.
	ReadSnapshotChunkForPin(pinID uint64, name string, off int64, buf []byte) (int, error)

	// WipeForInstall closes/clears local index state and prepares a staging
	// area for receiving snapshot files via WriteSnapshotChunk/FinalizeSnapshotFile.
	WipeForInstall() error

	// WriteSnapshotChunk writes data at byte offset off of snapshot file name
	// in the active install staging area. Safe to call concurrently across
	// distinct files from multiple goroutines.
	WriteSnapshotChunk(name string, off int64, data []byte) error

	// FinalizeSnapshotFile fsyncs and finalizes snapshot file name in the active
	// install staging area, creating an empty file if name received no
	// WriteSnapshotChunk calls (e.g. 0-byte Pebble markers and log files).
	FinalizeSnapshotFile(name string) error

	// CommitSnapshotInstall atomically swaps the staged snapshot into place and
	// reopens the index from the installed files.
	CommitSnapshotInstall() error

	// AbortSnapshotInstall discards any staged snapshot install state.
	AbortSnapshotInstall() error

	// Close releases all index resources and cleans up any active pins or
	// staging directories. Safe to call multiple times.
	Close() error
}

func validColdIndexSnapshotFilename(name string) bool {
	if name == "" || name == "." || name == ".." {
		return false
	}
	return !strings.ContainsAny(name, "/\\")
}

type coldIdxItemDeleteMarker struct {
	ItemIDHash queue.ItemKey
	GroupID    [16]byte
	MaxMutLSN  uint64
}

type coldIdxGroupDeleteMarker struct {
	GroupID    [16]byte
	ItemIDHash queue.ItemKey
	MaxMutLSN  uint64
}

type coldIdxGroupItemKey struct {
	GroupID    [16]byte
	ItemIDHash queue.ItemKey
}

// mergeColdIdxDeleteMaxMutLSN combines two MaxMutLSN bounds for the same
// delete marker key: 0 (delete-all) absorbs any finite bound; otherwise the
// larger bound wins so a later smaller entry in the same MarkDeleted batch
// never narrows an earlier delete marker.
func mergeColdIdxDeleteMaxMutLSN(existing, incoming uint64) uint64 {
	if existing == 0 || incoming == 0 {
		return 0
	}
	if incoming > existing {
		return incoming
	}
	return existing
}

// mergeDeleteKeysForMark deduplicates keys separately for item ('i') markers
// keyed by ItemIDHash and group ('g') markers keyed by (GroupID, ItemIDHash)
// so writing all markers at the same retireEpoch never lets a later entry in
// the batch overwrite a broader MaxMutLSN bound with a narrower one.
func mergeDeleteKeysForMark(keys []ColdIndexDeleteKey) ([]coldIdxItemDeleteMarker, []coldIdxGroupDeleteMarker) {
	if len(keys) == 0 {
		return nil, nil
	}
	if len(keys) == 1 {
		k := keys[0]
		return []coldIdxItemDeleteMarker{{
			ItemIDHash: k.ItemIDHash,
			GroupID:    k.GroupID,
			MaxMutLSN:  k.MaxMutLSN,
		}}, []coldIdxGroupDeleteMarker{{
			GroupID:    k.GroupID,
			ItemIDHash: k.ItemIDHash,
			MaxMutLSN:  k.MaxMutLSN,
		}}
	}

	itemMarkers := make([]coldIdxItemDeleteMarker, 0, len(keys))
	itemIdx := make(map[queue.ItemKey]int, len(keys))
	groupMarkers := make([]coldIdxGroupDeleteMarker, 0, len(keys))
	groupIdx := make(map[coldIdxGroupItemKey]int, len(keys))

	for i := range keys {
		k := &keys[i]
		if idx, ok := itemIdx[k.ItemIDHash]; ok {
			itemMarkers[idx].MaxMutLSN = mergeColdIdxDeleteMaxMutLSN(itemMarkers[idx].MaxMutLSN, k.MaxMutLSN)
		} else {
			itemIdx[k.ItemIDHash] = len(itemMarkers)
			itemMarkers = append(itemMarkers, coldIdxItemDeleteMarker{
				ItemIDHash: k.ItemIDHash,
				GroupID:    k.GroupID,
				MaxMutLSN:  k.MaxMutLSN,
			})
		}

		gk := coldIdxGroupItemKey{GroupID: k.GroupID, ItemIDHash: k.ItemIDHash}
		if idx, ok := groupIdx[gk]; ok {
			groupMarkers[idx].MaxMutLSN = mergeColdIdxDeleteMaxMutLSN(groupMarkers[idx].MaxMutLSN, k.MaxMutLSN)
		} else {
			groupIdx[gk] = len(groupMarkers)
			groupMarkers = append(groupMarkers, coldIdxGroupDeleteMarker{
				GroupID:    k.GroupID,
				ItemIDHash: k.ItemIDHash,
				MaxMutLSN:  k.MaxMutLSN,
			})
		}
	}
	return itemMarkers, groupMarkers
}
