package coldqueue

import (
	"encoding/binary"
	"fmt"
	"hash/crc32"
	"math"
	"strings"
)

const (
	// PageSize is the O_DIRECT alignment unit (4 KiB).
	PageSize = 4096
	// BlockPages is the total number of 4 KiB pages per 4 MiB block.
	BlockPages = 1024
	// BlockSize is the physical size of a full 4 MiB cold queue block.
	BlockSize = PageSize * BlockPages // 4 MiB
	// DataPagesPerBlock is the number of data pages (Pages 1..1022).
	DataPagesPerBlock = 1022
	// SealFooterPageIdx is Page 1023, written once at block seal.
	SealFooterPageIdx = 1023

	// PageFrameSize is the 32-byte per-page header on Pages 1..1022 of 0x10/0x12 blocks.
	PageFrameSize = 32
	// PagePayloadCapacity is the usable byte capacity per 4 KiB data page.
	PagePayloadCapacity = PageSize - PageFrameSize // 4064

	// SharedSlotPages is the number of 4 KiB pages per Tier-1 64 KiB slot.
	SharedSlotPages = 16
	// SharedSlotSize is the byte size of one Tier-1 shared slab slot (64 KiB).
	SharedSlotSize = SharedSlotPages * PageSize // 65536
	// SharedSlotsPerBlock is the number of 64 KiB slots in Pages 1..992 of a 0x11 block.
	SharedSlotsPerBlock = 62
	// SlotHeaderSize is the self-describing header size at the start of each 64 KiB slot.
	SlotHeaderSize = 104
	// SharedSlotPayloadCap is the usable item payload capacity per 64 KiB slot.
	SharedSlotPayloadCap = SharedSlotSize - SlotHeaderSize // 65432

	// MaxDedicatedRecordBytes is the maximum encoded size of one ColdItem record.
	MaxDedicatedRecordBytes = DataPagesPerBlock * PagePayloadCapacity

	// ItemRecordHeaderSize is the fixed binary header size of a packed ColdItem record.
	// [TotalLen:4][ItemIDHash:8][PointerHash:8][GroupID:16][AtMS:8][EnqueueLSN:8]
	// [LastMutLSN:8][Flags:2][Attempt:4][ScavengeCount:4][ProvisionalExpiries:4]
	// [ItemIDLen:2][ConstraintLen:2][PayloadLen:4] = 82 bytes.
	ItemRecordHeaderSize = 82
	// ItemRecordTrailerSize is the trailing 4-byte Castagnoli CRC32C.
	ItemRecordTrailerSize = 4
	// ItemRecordOverhead is Header + Trailer bytes per packed ColdItem.
	ItemRecordOverhead = ItemRecordHeaderSize + ItemRecordTrailerSize

	// BlockHeaderMagic is "INGQ" (0x494E4751) in big-endian / little-endian uint32.
	BlockHeaderMagic   uint32 = 0x494E4751
	BlockFormatVersion uint8  = 1

	// PageFrameMagic is "QPG1".
	PageFrameMagic uint32 = 0x51504731
	// SealFooterMagic is "QSF1".
	SealFooterMagic uint32 = 0x51534631
	// SlotHeaderMagic is "QSL1".
	SlotHeaderMagic uint32 = 0x51534C31
	// SlotDirMagic is "QSD1".
	SlotDirMagic uint32 = 0x51534431
	// CheckpointMagic is "QCK1" (v1, without LiveBlockCuts).
	CheckpointMagic uint32 = 0x51434B31
	// CheckpointMagicV2 is "QCK2" (v2, includes exact per-block LiveBlockCuts).
	CheckpointMagicV2 uint32 = 0x51434B32
	// CheckpointCommitMagic is "QCC1" written to Page 1023 of 0x13 blocks on commit.
	CheckpointCommitMagic uint32 = 0x51434331
	// InstallMarkerMagic is "CQIN".
	InstallMarkerMagic uint32 = 0x4351494E

	// BlockTypeFree marks a recycled block in Page 0 with a bumped BlockEpoch.
	BlockTypeFree BlockType = 0x00

	// BlockFlagParked marks a 0x11 shared block segregated for parked pointers.
	BlockFlagParked uint8 = 1 << 0

	// SlotOwnerFIFO / SlotOwnerWheel identify the owner of a 0x11 shared slot.
	SlotOwnerFIFO  uint8 = 1
	SlotOwnerWheel uint8 = 2

	// NoFirstRecOff indicates a continuation page containing no record start.
	NoFirstRecOff uint16 = 0xFFFF
	// NoPrevBlockID indicates no predecessor block.
	NoPrevBlockID uint32 = 0xFFFFFFFF

	// Block file and directory metadata filenames.
	blockFilePrefix   = "qblk-"
	blockFileSuffix   = ".dat"
	InstallMarkerFile = "coldqueue.install.inprogress"
	DirLockFile       = "coldqueue.lock"

	// Wheel levels.
	WheelLevelL0 uint8 = 0 // <= 60s overflow, 1s buckets
	WheelLevelL1 uint8 = 1 // 1m..60m, 60s buckets
	WheelLevelL2 uint8 = 2 // 1h..24h, 3600s buckets
	WheelLevelL3 uint8 = 3 // 1d..366d, 86400s buckets
)

var crc32cTable = crc32.MakeTable(crc32.Castagnoli)

func checksumCRC32C(b []byte) uint32 {
	return crc32.Checksum(b, crc32cTable)
}

func blockFileName(id uint32) string {
	return fmt.Sprintf("%s%06d%s", blockFilePrefix, id, blockFileSuffix)
}

func parseBlockFileName(name string) (uint32, bool) {
	if !strings.HasPrefix(name, blockFilePrefix) || !strings.HasSuffix(name, blockFileSuffix) {
		return 0, false
	}
	mid := name[len(blockFilePrefix) : len(name)-len(blockFileSuffix)]
	if len(mid) < 6 {
		return 0, false
	}
	var id uint64
	for i := 0; i < len(mid); i++ {
		c := mid[i]
		if c < '0' || c > '9' {
			return 0, false
		}
		id = id*10 + uint64(c-'0')
		if id > math.MaxUint32 {
			return 0, false
		}
	}
	if id == 0 {
		return 0, false
	}
	return uint32(id), true
}

// BlockHeader is the strictly write-once Page-0 header written at block allocation.
type BlockHeader struct {
	Magic         uint32
	Version       uint8
	BlockType     BlockType
	LaneID        LaneID
	Flags         uint8
	VShardID      VShardID
	WheelLevel    uint8
	BlockID       uint32
	BlockEpoch    uint64
	PointerHash   PointerHash
	SeqNum        uint64
	BucketTimeSec int64
	PrevBlockID   uint32
	HeaderCRC32C  uint32
}

const blockHeaderEncodedSize = 56

func encodeBlockHeaderPage(hdr BlockHeader) [PageSize]byte {
	var page [PageSize]byte
	hdr.Magic = BlockHeaderMagic
	hdr.Version = BlockFormatVersion
	binary.LittleEndian.PutUint32(page[0:4], hdr.Magic)
	page[4] = hdr.Version
	page[5] = uint8(hdr.BlockType)
	page[6] = uint8(hdr.LaneID)
	page[7] = hdr.Flags
	binary.LittleEndian.PutUint16(page[8:10], uint16(hdr.VShardID))
	page[10] = hdr.WheelLevel
	page[11] = 0
	binary.LittleEndian.PutUint32(page[12:16], hdr.BlockID)
	binary.LittleEndian.PutUint64(page[16:24], hdr.BlockEpoch)
	binary.LittleEndian.PutUint64(page[24:32], uint64(hdr.PointerHash))
	binary.LittleEndian.PutUint64(page[32:40], hdr.SeqNum)
	binary.LittleEndian.PutUint64(page[40:48], uint64(hdr.BucketTimeSec))
	binary.LittleEndian.PutUint32(page[48:52], hdr.PrevBlockID)
	crc := checksumCRC32C(page[0:52])
	binary.LittleEndian.PutUint32(page[52:56], crc)
	return page
}

func decodeBlockHeaderPage(page []byte) (BlockHeader, error) {
	if len(page) < blockHeaderEncodedSize {
		return BlockHeader{}, fmt.Errorf("%w: short block header page (%d bytes)", ErrCorruptData, len(page))
	}
	magic := binary.LittleEndian.Uint32(page[0:4])
	ver := page[4]
	if magic != BlockHeaderMagic || ver != BlockFormatVersion {
		return BlockHeader{}, fmt.Errorf("%w: bad block header magic=0x%x ver=%d", ErrCorruptData, magic, ver)
	}
	wantCRC := binary.LittleEndian.Uint32(page[52:56])
	gotCRC := checksumCRC32C(page[0:52])
	if wantCRC != gotCRC {
		return BlockHeader{}, fmt.Errorf("%w: block header CRC mismatch (got 0x%x, want 0x%x)", ErrCorruptData, gotCRC, wantCRC)
	}
	return BlockHeader{
		Magic:         magic,
		Version:       ver,
		BlockType:     BlockType(page[5]),
		LaneID:        LaneID(page[6]),
		Flags:         page[7],
		VShardID:      VShardID(binary.LittleEndian.Uint16(page[8:10])),
		WheelLevel:    page[10],
		BlockID:       binary.LittleEndian.Uint32(page[12:16]),
		BlockEpoch:    binary.LittleEndian.Uint64(page[16:24]),
		PointerHash:   PointerHash(binary.LittleEndian.Uint64(page[24:32])),
		SeqNum:        binary.LittleEndian.Uint64(page[32:40]),
		BucketTimeSec: int64(binary.LittleEndian.Uint64(page[40:48])),
		PrevBlockID:   binary.LittleEndian.Uint32(page[48:52]),
		HeaderCRC32C:  wantCRC,
	}, nil
}

func isAllZero(b []byte) bool {
	for _, v := range b {
		if v != 0 {
			return false
		}
	}
	return true
}

// PageFrame is the 32-byte header at the start of Pages 1..1022 in 0x10/0x12 blocks.
type PageFrame struct {
	PageMagic   uint32
	BlockEpoch  uint64
	PageIdx     uint16
	FirstRecOff uint16
	ValidBytes  uint16
	ItemCount   uint16
	MaxAtMS     int64
	PageCRC32C  uint32
}

func encodePageFrame(page []byte, f PageFrame) {
	f.PageMagic = PageFrameMagic
	binary.LittleEndian.PutUint32(page[0:4], f.PageMagic)
	binary.LittleEndian.PutUint64(page[4:12], f.BlockEpoch)
	binary.LittleEndian.PutUint16(page[12:14], f.PageIdx)
	binary.LittleEndian.PutUint16(page[14:16], f.FirstRecOff)
	binary.LittleEndian.PutUint16(page[16:18], f.ValidBytes)
	binary.LittleEndian.PutUint16(page[18:20], f.ItemCount)
	binary.LittleEndian.PutUint64(page[20:28], uint64(f.MaxAtMS))
	// Compute CRC32C over header bytes [0:28] + payload bytes [32 : 32+ValidBytes].
	h := crc32.New(crc32cTable)
	_, _ = h.Write(page[0:28])
	_, _ = h.Write(page[PageFrameSize : PageFrameSize+int(f.ValidBytes)])
	binary.LittleEndian.PutUint32(page[28:32], h.Sum32())
}

func decodePageFrame(page []byte, expectedEpoch uint64, expectedPageIdx uint16) (PageFrame, error) {
	if len(page) < PageSize {
		return PageFrame{}, fmt.Errorf("%w: short data page (%d bytes)", ErrCorruptData, len(page))
	}
	magic := binary.LittleEndian.Uint32(page[0:4])
	if magic != PageFrameMagic {
		return PageFrame{}, fmt.Errorf("%w: bad page frame magic 0x%x", ErrCorruptData, magic)
	}
	f := PageFrame{
		PageMagic:   magic,
		BlockEpoch:  binary.LittleEndian.Uint64(page[4:12]),
		PageIdx:     binary.LittleEndian.Uint16(page[12:14]),
		FirstRecOff: binary.LittleEndian.Uint16(page[14:16]),
		ValidBytes:  binary.LittleEndian.Uint16(page[16:18]),
		ItemCount:   binary.LittleEndian.Uint16(page[18:20]),
		MaxAtMS:     int64(binary.LittleEndian.Uint64(page[20:28])),
		PageCRC32C:  binary.LittleEndian.Uint32(page[28:32]),
	}
	if f.BlockEpoch != expectedEpoch {
		return PageFrame{}, fmt.Errorf("%w: page %d epoch mismatch (got %d, want %d)", ErrCorruptData, expectedPageIdx, f.BlockEpoch, expectedEpoch)
	}
	if f.PageIdx != expectedPageIdx {
		return PageFrame{}, fmt.Errorf("%w: page index mismatch (got %d, want %d)", ErrCorruptData, f.PageIdx, expectedPageIdx)
	}
	if f.ValidBytes > PagePayloadCapacity {
		return PageFrame{}, fmt.Errorf("%w: page %d invalid ValidBytes %d", ErrCorruptData, expectedPageIdx, f.ValidBytes)
	}
	h := crc32.New(crc32cTable)
	_, _ = h.Write(page[0:28])
	_, _ = h.Write(page[PageFrameSize : PageFrameSize+int(f.ValidBytes)])
	if got := h.Sum32(); got != f.PageCRC32C {
		return PageFrame{}, fmt.Errorf("%w: page %d CRC mismatch (got 0x%x, want 0x%x)", ErrCorruptData, expectedPageIdx, got, f.PageCRC32C)
	}
	return f, nil
}

// effectiveItemLSN returns the latest WAL LSN associated with item so cold
// watermarks and persisted LSN tracking reflect requeue/unclaim mutations.
func effectiveItemLSN(item ColdItem) uint64 {
	if item.LastMutLSN > item.EnqueueLSN {
		return item.LastMutLSN
	}
	return item.EnqueueLSN
}

// scanColdItemKeys iterates packed ColdItem records in src without allocating
// payload slices, passing each item's (ItemIDHash, EnqueueLSN, effectiveMutLSN)
// to fn.
func scanColdItemKeys(src []byte, fn func(itemIDHash, enqLSN, mutLSN uint64)) {
	off := 0
	for off+ItemRecordOverhead <= len(src) {
		totalLen := int(binary.LittleEndian.Uint32(src[off : off+4]))
		if totalLen < ItemRecordOverhead || off+totalLen > len(src) {
			break
		}
		itemIDHash := binary.LittleEndian.Uint64(src[off+4 : off+12])
		enqLSN := binary.LittleEndian.Uint64(src[off+44 : off+52])
		mutLSN := binary.LittleEndian.Uint64(src[off+52 : off+60])
		if mutLSN < enqLSN {
			mutLSN = enqLSN
		}
		fn(itemIDHash, enqLSN, mutLSN)
		off += totalLen
	}
}

// encodedColdItemSize returns the exact packed byte size for item or ErrItemTooLarge.
func encodedColdItemSize(item ColdItem) (int, error) {
	if len(item.ItemID) > math.MaxUint16 || len(item.ConstraintKeys) > math.MaxUint16 {
		return 0, ErrItemTooLarge
	}
	total := int64(ItemRecordOverhead) + int64(len(item.ItemID)) + int64(len(item.ConstraintKeys)) + int64(len(item.Payload))
	if total > MaxDedicatedRecordBytes || total > math.MaxUint32 {
		return 0, ErrItemTooLarge
	}
	return int(total), nil
}

// encodeColdItem appends a packed ColdItem record into dst and returns the grown slice.
func encodeColdItem(dst []byte, item ColdItem) ([]byte, error) {
	totalLen, err := encodedColdItemSize(item)
	if err != nil {
		return nil, err
	}
	start := len(dst)
	if cap(dst)-start < totalLen {
		next := make([]byte, start+totalLen)
		copy(next, dst)
		dst = next
	} else {
		dst = dst[:start+totalLen]
	}
	rec := dst[start : start+totalLen]
	binary.LittleEndian.PutUint32(rec[0:4], uint32(totalLen))
	binary.LittleEndian.PutUint64(rec[4:12], item.ItemIDHash)
	binary.LittleEndian.PutUint64(rec[12:20], uint64(item.PointerHash))
	copy(rec[20:36], item.GroupID[:])
	binary.LittleEndian.PutUint64(rec[36:44], uint64(item.AtMS))
	binary.LittleEndian.PutUint64(rec[44:52], item.EnqueueLSN)
	binary.LittleEndian.PutUint64(rec[52:60], item.LastMutLSN)
	binary.LittleEndian.PutUint16(rec[60:62], item.Flags)
	binary.LittleEndian.PutUint32(rec[62:66], item.Attempt)
	binary.LittleEndian.PutUint32(rec[66:70], item.ScavengeCount)
	binary.LittleEndian.PutUint32(rec[70:74], item.ProvisionalExpiries)
	binary.LittleEndian.PutUint16(rec[74:76], uint16(len(item.ItemID)))
	binary.LittleEndian.PutUint16(rec[76:78], uint16(len(item.ConstraintKeys)))
	binary.LittleEndian.PutUint32(rec[78:82], uint32(len(item.Payload)))

	off := ItemRecordHeaderSize
	copy(rec[off:off+len(item.ItemID)], item.ItemID)
	off += len(item.ItemID)
	copy(rec[off:off+len(item.ConstraintKeys)], item.ConstraintKeys)
	off += len(item.ConstraintKeys)
	copy(rec[off:off+len(item.Payload)], item.Payload)
	off += len(item.Payload)

	crc := checksumCRC32C(rec[:off])
	binary.LittleEndian.PutUint32(rec[off:off+4], crc)
	return dst, nil
}

// decodeColdItem decodes one packed ColdItem from src[0:] and returns (item, consumedBytes, err).
// Returned byte slices are independent copies so callers do not alias scratch buffers.
func decodeColdItem(src []byte) (ColdItem, int, error) {
	if len(src) < ItemRecordOverhead {
		return ColdItem{}, 0, fmt.Errorf("%w: truncated item header (%d bytes)", ErrCorruptData, len(src))
	}
	totalLen := int(binary.LittleEndian.Uint32(src[0:4]))
	if totalLen < ItemRecordOverhead || totalLen > len(src) {
		return ColdItem{}, 0, fmt.Errorf("%w: invalid item TotalLen=%d (avail=%d)", ErrCorruptData, totalLen, len(src))
	}
	wantCRC := binary.LittleEndian.Uint32(src[totalLen-4 : totalLen])
	gotCRC := checksumCRC32C(src[:totalLen-4])
	if wantCRC != gotCRC {
		return ColdItem{}, 0, fmt.Errorf("%w: item CRC mismatch (got 0x%x, want 0x%x)", ErrCorruptData, gotCRC, wantCRC)
	}
	idLen := int(binary.LittleEndian.Uint16(src[74:76]))
	cLen := int(binary.LittleEndian.Uint16(src[76:78]))
	pLen := int(binary.LittleEndian.Uint32(src[78:82]))
	if ItemRecordOverhead+idLen+cLen+pLen != totalLen {
		return ColdItem{}, 0, fmt.Errorf("%w: item field lengths mismatch TotalLen", ErrCorruptData)
	}
	var item ColdItem
	item.ItemIDHash = binary.LittleEndian.Uint64(src[4:12])
	item.PointerHash = PointerHash(binary.LittleEndian.Uint64(src[12:20]))
	copy(item.GroupID[:], src[20:36])
	item.AtMS = int64(binary.LittleEndian.Uint64(src[36:44]))
	item.EnqueueLSN = binary.LittleEndian.Uint64(src[44:52])
	item.LastMutLSN = binary.LittleEndian.Uint64(src[52:60])
	item.Flags = binary.LittleEndian.Uint16(src[60:62])
	item.Attempt = binary.LittleEndian.Uint32(src[62:66])
	item.ScavengeCount = binary.LittleEndian.Uint32(src[66:70])
	item.ProvisionalExpiries = binary.LittleEndian.Uint32(src[70:74])

	off := ItemRecordHeaderSize
	if idLen > 0 {
		item.ItemID = make([]byte, idLen)
		copy(item.ItemID, src[off:off+idLen])
		off += idLen
	}
	if cLen > 0 {
		item.ConstraintKeys = make([]byte, cLen)
		copy(item.ConstraintKeys, src[off:off+cLen])
		off += cLen
	}
	if pLen > 0 {
		item.Payload = make([]byte, pLen)
		copy(item.Payload, src[off:off+pLen])
	}
	return item, totalLen, nil
}

// decodeColdItemStream decodes all packed ColdItems from a contiguous payload stream.
func decodeColdItemStream(stream []byte) ([]ColdItem, error) {
	var items []ColdItem
	off := 0
	for off < len(stream) {
		item, n, err := decodeColdItem(stream[off:])
		if err != nil {
			return nil, err
		}
		items = append(items, item)
		off += n
	}
	return items, nil
}

// QueueFIFOSealFooter is written once to Page 1023 when a 0x10 or 0x12 block seals.
type QueueFIFOSealFooter struct {
	Magic           uint32
	BlockEpoch      uint64
	MinAtMS         int64
	MaxAtMS         int64
	MinGroupTS      int64
	MaxGroupTS      int64
	MinEnqueueLSN   uint64
	MaxEnqueueLSN   uint64
	TotalItemCount  uint32
	TotalValidBytes uint32
	UsedPages       uint16
	PageFirstRecOff [DataPagesPerBlock]uint16
	FooterCRC32C    uint32
}

const sealFooterBodyLen = 72 + DataPagesPerBlock*2 // 2116 bytes

func encodeSealFooterPage(f QueueFIFOSealFooter) [PageSize]byte {
	var page [PageSize]byte
	f.Magic = SealFooterMagic
	binary.LittleEndian.PutUint32(page[0:4], f.Magic)
	binary.LittleEndian.PutUint64(page[4:12], f.BlockEpoch)
	binary.LittleEndian.PutUint64(page[12:20], uint64(f.MinAtMS))
	binary.LittleEndian.PutUint64(page[20:28], uint64(f.MaxAtMS))
	binary.LittleEndian.PutUint64(page[28:36], uint64(f.MinGroupTS))
	binary.LittleEndian.PutUint64(page[36:44], uint64(f.MaxGroupTS))
	binary.LittleEndian.PutUint64(page[44:52], f.MinEnqueueLSN)
	binary.LittleEndian.PutUint64(page[52:60], f.MaxEnqueueLSN)
	binary.LittleEndian.PutUint32(page[60:64], f.TotalItemCount)
	binary.LittleEndian.PutUint32(page[64:68], f.TotalValidBytes)
	binary.LittleEndian.PutUint16(page[68:70], f.UsedPages)
	binary.LittleEndian.PutUint16(page[70:72], 0)
	off := 72
	for i := 0; i < DataPagesPerBlock; i++ {
		binary.LittleEndian.PutUint16(page[off:off+2], f.PageFirstRecOff[i])
		off += 2
	}
	crc := checksumCRC32C(page[:sealFooterBodyLen])
	binary.LittleEndian.PutUint32(page[sealFooterBodyLen:sealFooterBodyLen+4], crc)
	return page
}

func decodeSealFooterPage(page []byte, expectedEpoch uint64) (QueueFIFOSealFooter, error) {
	if len(page) < PageSize {
		return QueueFIFOSealFooter{}, fmt.Errorf("%w: short seal footer page", ErrCorruptData)
	}
	magic := binary.LittleEndian.Uint32(page[0:4])
	if magic != SealFooterMagic {
		return QueueFIFOSealFooter{}, fmt.Errorf("%w: bad seal footer magic 0x%x", ErrCorruptData, magic)
	}
	wantCRC := binary.LittleEndian.Uint32(page[sealFooterBodyLen : sealFooterBodyLen+4])
	gotCRC := checksumCRC32C(page[:sealFooterBodyLen])
	if wantCRC != gotCRC {
		return QueueFIFOSealFooter{}, fmt.Errorf("%w: seal footer CRC mismatch", ErrCorruptData)
	}
	f := QueueFIFOSealFooter{
		Magic:           magic,
		BlockEpoch:      binary.LittleEndian.Uint64(page[4:12]),
		MinAtMS:         int64(binary.LittleEndian.Uint64(page[12:20])),
		MaxAtMS:         int64(binary.LittleEndian.Uint64(page[20:28])),
		MinGroupTS:      int64(binary.LittleEndian.Uint64(page[28:36])),
		MaxGroupTS:      int64(binary.LittleEndian.Uint64(page[36:44])),
		MinEnqueueLSN:   binary.LittleEndian.Uint64(page[44:52]),
		MaxEnqueueLSN:   binary.LittleEndian.Uint64(page[52:60]),
		TotalItemCount:  binary.LittleEndian.Uint32(page[60:64]),
		TotalValidBytes: binary.LittleEndian.Uint32(page[64:68]),
		UsedPages:       binary.LittleEndian.Uint16(page[68:70]),
		FooterCRC32C:    wantCRC,
	}
	if f.BlockEpoch != expectedEpoch {
		return QueueFIFOSealFooter{}, fmt.Errorf("%w: seal footer epoch mismatch", ErrCorruptData)
	}
	if f.UsedPages > DataPagesPerBlock {
		return QueueFIFOSealFooter{}, fmt.Errorf("%w: seal footer UsedPages=%d out of range", ErrCorruptData, f.UsedPages)
	}
	off := 72
	for i := 0; i < DataPagesPerBlock; i++ {
		f.PageFirstRecOff[i] = binary.LittleEndian.Uint16(page[off : off+2])
		off += 2
	}
	return f, nil
}

// SharedSlotHeader is the 104-byte self-describing header at the start of each
// 64 KiB slot in a 0x11 QueueFIFOSharedSlab block.
type SharedSlotHeader struct {
	SlotMagic     uint32
	OwnerKind     uint8 // SlotOwnerFIFO or SlotOwnerWheel
	LaneOrLevel   uint8 // LaneID for FIFO, WheelLevel for Wheel
	VShard        VShardID
	BlockEpoch    uint64
	PointerHash   PointerHash
	BucketTimeSec int64
	SeqNum        uint64
	MinAtMS       int64
	MaxAtMS       int64
	MinGroupTS    int64
	MaxGroupTS    int64
	MinEnqueueLSN uint64
	MaxEnqueueLSN uint64
	ItemCount     uint32
	ValidBytes    uint32
	SlotIdx       uint16
	Flags         uint16
	SlotCRC32C    uint32
}

func encodeSharedSlot(slotBuf []byte, hdr SharedSlotHeader) {
	hdr.SlotMagic = SlotHeaderMagic
	binary.LittleEndian.PutUint32(slotBuf[0:4], hdr.SlotMagic)
	slotBuf[4] = hdr.OwnerKind
	slotBuf[5] = hdr.LaneOrLevel
	binary.LittleEndian.PutUint16(slotBuf[6:8], uint16(hdr.VShard))
	binary.LittleEndian.PutUint64(slotBuf[8:16], hdr.BlockEpoch)
	binary.LittleEndian.PutUint64(slotBuf[16:24], uint64(hdr.PointerHash))
	binary.LittleEndian.PutUint64(slotBuf[24:32], uint64(hdr.BucketTimeSec))
	binary.LittleEndian.PutUint64(slotBuf[32:40], hdr.SeqNum)
	binary.LittleEndian.PutUint64(slotBuf[40:48], uint64(hdr.MinAtMS))
	binary.LittleEndian.PutUint64(slotBuf[48:56], uint64(hdr.MaxAtMS))
	binary.LittleEndian.PutUint64(slotBuf[56:64], uint64(hdr.MinGroupTS))
	binary.LittleEndian.PutUint64(slotBuf[64:72], uint64(hdr.MaxGroupTS))
	binary.LittleEndian.PutUint64(slotBuf[72:80], hdr.MinEnqueueLSN)
	binary.LittleEndian.PutUint64(slotBuf[80:88], hdr.MaxEnqueueLSN)
	binary.LittleEndian.PutUint32(slotBuf[88:92], hdr.ItemCount)
	binary.LittleEndian.PutUint32(slotBuf[92:96], hdr.ValidBytes)
	binary.LittleEndian.PutUint16(slotBuf[96:98], hdr.SlotIdx)
	binary.LittleEndian.PutUint16(slotBuf[98:100], hdr.Flags)

	h := crc32.New(crc32cTable)
	_, _ = h.Write(slotBuf[0:100])
	_, _ = h.Write(slotBuf[SlotHeaderSize : SlotHeaderSize+int(hdr.ValidBytes)])
	binary.LittleEndian.PutUint32(slotBuf[100:104], h.Sum32())
}

func decodeSharedSlotHeader(slotBuf []byte, expectedEpoch uint64, expectedSlotIdx uint16) (SharedSlotHeader, error) {
	if len(slotBuf) < SharedSlotSize {
		return SharedSlotHeader{}, fmt.Errorf("%w: short shared slot (%d bytes)", ErrCorruptData, len(slotBuf))
	}
	magic := binary.LittleEndian.Uint32(slotBuf[0:4])
	if magic != SlotHeaderMagic {
		return SharedSlotHeader{}, fmt.Errorf("%w: bad slot magic 0x%x", ErrCorruptData, magic)
	}
	hdr := SharedSlotHeader{
		SlotMagic:     magic,
		OwnerKind:     slotBuf[4],
		LaneOrLevel:   slotBuf[5],
		VShard:        VShardID(binary.LittleEndian.Uint16(slotBuf[6:8])),
		BlockEpoch:    binary.LittleEndian.Uint64(slotBuf[8:16]),
		PointerHash:   PointerHash(binary.LittleEndian.Uint64(slotBuf[16:24])),
		BucketTimeSec: int64(binary.LittleEndian.Uint64(slotBuf[24:32])),
		SeqNum:        binary.LittleEndian.Uint64(slotBuf[32:40]),
		MinAtMS:       int64(binary.LittleEndian.Uint64(slotBuf[40:48])),
		MaxAtMS:       int64(binary.LittleEndian.Uint64(slotBuf[48:56])),
		MinGroupTS:    int64(binary.LittleEndian.Uint64(slotBuf[56:64])),
		MaxGroupTS:    int64(binary.LittleEndian.Uint64(slotBuf[64:72])),
		MinEnqueueLSN: binary.LittleEndian.Uint64(slotBuf[72:80]),
		MaxEnqueueLSN: binary.LittleEndian.Uint64(slotBuf[80:88]),
		ItemCount:     binary.LittleEndian.Uint32(slotBuf[88:92]),
		ValidBytes:    binary.LittleEndian.Uint32(slotBuf[92:96]),
		SlotIdx:       binary.LittleEndian.Uint16(slotBuf[96:98]),
		Flags:         binary.LittleEndian.Uint16(slotBuf[98:100]),
		SlotCRC32C:    binary.LittleEndian.Uint32(slotBuf[100:104]),
	}
	if hdr.BlockEpoch != expectedEpoch {
		return SharedSlotHeader{}, fmt.Errorf("%w: slot %d epoch mismatch", ErrCorruptData, expectedSlotIdx)
	}
	if hdr.SlotIdx != expectedSlotIdx {
		return SharedSlotHeader{}, fmt.Errorf("%w: slot index mismatch (got %d, want %d)", ErrCorruptData, hdr.SlotIdx, expectedSlotIdx)
	}
	if hdr.ValidBytes > SharedSlotPayloadCap {
		return SharedSlotHeader{}, fmt.Errorf("%w: slot %d ValidBytes=%d out of range", ErrCorruptData, expectedSlotIdx, hdr.ValidBytes)
	}
	h := crc32.New(crc32cTable)
	_, _ = h.Write(slotBuf[0:100])
	_, _ = h.Write(slotBuf[SlotHeaderSize : SlotHeaderSize+int(hdr.ValidBytes)])
	if got := h.Sum32(); got != hdr.SlotCRC32C {
		return SharedSlotHeader{}, fmt.Errorf("%w: slot %d CRC mismatch (got 0x%x, want 0x%x)", ErrCorruptData, expectedSlotIdx, got, hdr.SlotCRC32C)
	}
	return hdr, nil
}

// SlotDirEntry is a compact 64-byte summary entry stored in Page 1023 of a sealed
// 0x11 QueueFIFOSharedSlab block (62 × 64 = 3968 bytes + 20 bytes header/CRC = 3988 bytes <= 4096).
type SlotDirEntry struct {
	OwnerKind     uint8
	LaneOrLevel   uint8
	VShard        VShardID
	ItemCount     uint16
	ValidBytes    uint16
	OwnerKey      uint64 // PointerHash when FIFO, uint64(BucketTimeSec) when Wheel
	SeqNum        uint64
	MinAtMS       int64
	MaxAtMS       int64
	MinGroupTS    int64 // 48-bit ULID timestamp
	MaxGroupTS    int64 // 48-bit ULID timestamp
	MaxEnqueueLSN uint64
	LSNSpan       uint32 // MaxEnqueueLSN - MinEnqueueLSN, or 0xFFFFFFFF if span overflows uint32
}

const (
	slotDirHeaderSize = 16
	slotDirEntrySize  = 64
	slotDirBodySize   = slotDirHeaderSize + SharedSlotsPerBlock*slotDirEntrySize // 3984
	slotDirLSNSpanMax = math.MaxUint32
)

func putUint48LE(b []byte, v uint64) {
	b[0] = byte(v)
	b[1] = byte(v >> 8)
	b[2] = byte(v >> 16)
	b[3] = byte(v >> 24)
	b[4] = byte(v >> 32)
	b[5] = byte(v >> 40)
}

func getUint48LE(b []byte) uint64 {
	return uint64(b[0]) |
		uint64(b[1])<<8 |
		uint64(b[2])<<16 |
		uint64(b[3])<<24 |
		uint64(b[4])<<32 |
		uint64(b[5])<<40
}

func encodeSlotDirPage(blockEpoch uint64, flags uint16, entries []SlotDirEntry) [PageSize]byte {
	var page [PageSize]byte
	n := len(entries)
	if n > SharedSlotsPerBlock {
		n = SharedSlotsPerBlock
	}
	binary.LittleEndian.PutUint32(page[0:4], SlotDirMagic)
	binary.LittleEndian.PutUint64(page[4:12], blockEpoch)
	binary.LittleEndian.PutUint16(page[12:14], uint16(n))
	binary.LittleEndian.PutUint16(page[14:16], flags)

	off := slotDirHeaderSize
	for i := 0; i < n; i++ {
		e := entries[i]
		p := page[off : off+slotDirEntrySize]
		p[0] = e.OwnerKind
		p[1] = e.LaneOrLevel
		binary.LittleEndian.PutUint16(p[2:4], uint16(e.VShard))
		binary.LittleEndian.PutUint16(p[4:6], e.ItemCount)
		binary.LittleEndian.PutUint16(p[6:8], e.ValidBytes)
		binary.LittleEndian.PutUint64(p[8:16], e.OwnerKey)
		binary.LittleEndian.PutUint64(p[16:24], e.SeqNum)
		binary.LittleEndian.PutUint64(p[24:32], uint64(e.MinAtMS))
		binary.LittleEndian.PutUint64(p[32:40], uint64(e.MaxAtMS))
		putUint48LE(p[40:46], uint64(e.MinGroupTS))
		putUint48LE(p[46:52], uint64(e.MaxGroupTS))
		binary.LittleEndian.PutUint64(p[52:60], e.MaxEnqueueLSN)
		binary.LittleEndian.PutUint32(p[60:64], e.LSNSpan)
		off += slotDirEntrySize
	}
	crc := checksumCRC32C(page[:slotDirBodySize])
	binary.LittleEndian.PutUint32(page[slotDirBodySize:slotDirBodySize+4], crc)
	return page
}

func decodeSlotDirPage(page []byte, expectedEpoch uint64) (uint16, []SlotDirEntry, error) {
	if len(page) < PageSize {
		return 0, nil, fmt.Errorf("%w: short slot dir page", ErrCorruptData)
	}
	magic := binary.LittleEndian.Uint32(page[0:4])
	if magic != SlotDirMagic {
		return 0, nil, fmt.Errorf("%w: bad slot dir magic 0x%x", ErrCorruptData, magic)
	}
	wantCRC := binary.LittleEndian.Uint32(page[slotDirBodySize : slotDirBodySize+4])
	gotCRC := checksumCRC32C(page[:slotDirBodySize])
	if wantCRC != gotCRC {
		return 0, nil, fmt.Errorf("%w: slot dir CRC mismatch", ErrCorruptData)
	}
	epoch := binary.LittleEndian.Uint64(page[4:12])
	if epoch != expectedEpoch {
		return 0, nil, fmt.Errorf("%w: slot dir epoch mismatch", ErrCorruptData)
	}
	count := int(binary.LittleEndian.Uint16(page[12:14]))
	flags := binary.LittleEndian.Uint16(page[14:16])
	if count > SharedSlotsPerBlock {
		return 0, nil, fmt.Errorf("%w: slot dir count=%d out of range", ErrCorruptData, count)
	}
	entries := make([]SlotDirEntry, count)
	off := slotDirHeaderSize
	for i := 0; i < count; i++ {
		p := page[off : off+slotDirEntrySize]
		entries[i] = SlotDirEntry{
			OwnerKind:     p[0],
			LaneOrLevel:   p[1],
			VShard:        VShardID(binary.LittleEndian.Uint16(p[2:4])),
			ItemCount:     binary.LittleEndian.Uint16(p[4:6]),
			ValidBytes:    binary.LittleEndian.Uint16(p[6:8]),
			OwnerKey:      binary.LittleEndian.Uint64(p[8:16]),
			SeqNum:        binary.LittleEndian.Uint64(p[16:24]),
			MinAtMS:       int64(binary.LittleEndian.Uint64(p[24:32])),
			MaxAtMS:       int64(binary.LittleEndian.Uint64(p[32:40])),
			MinGroupTS:    int64(getUint48LE(p[40:46])),
			MaxGroupTS:    int64(getUint48LE(p[46:52])),
			MaxEnqueueLSN: binary.LittleEndian.Uint64(p[52:60]),
			LSNSpan:       binary.LittleEndian.Uint32(p[60:64]),
		}
		off += slotDirEntrySize
	}
	return flags, entries, nil
}

// Checkpoint binary framing for single- or multi-block chained 0x13 QueueCheckpointMeta blocks.
const (
	ckptHeaderSize      = 48
	ckptHeaderSizeV2    = 52
	popOffsetEncSize    = 46
	fastFwdEncSize      = 24
	retiredSlotEncSize  = 16
	liveBlockCutEncSize = 16
	ckptChunkCapacity   = DataPagesPerBlock * PageSize // usable payload bytes per 0x13 chunk block
	ckptMaxChunks       = 256                          // up to ~1 GiB per checkpoint
)

func encodeCheckpointStream(seqNum uint64, ckpt CheckpointData) ([]byte, uint32, uint32, error) {
	useV2 := ckpt.HasBlockCuts || len(ckpt.LiveBlockCuts) > 0
	hdrSize := ckptHeaderSize
	magic := CheckpointMagic
	cutBytes := int64(0)
	if useV2 {
		hdrSize = ckptHeaderSizeV2
		magic = CheckpointMagicV2
		cutBytes = int64(len(ckpt.LiveBlockCuts)) * liveBlockCutEncSize
	}
	bodyLen := int64(hdrSize) +
		int64(len(ckpt.PopOffsets))*popOffsetEncSize +
		int64(len(ckpt.WheelFastForwards))*fastFwdEncSize +
		int64(len(ckpt.RetiredSlots))*retiredSlotEncSize +
		cutBytes +
		int64(len(ckpt.Payload)) + 4
	maxBytes := int64(ckptMaxChunks) * int64(ckptChunkCapacity)
	if bodyLen > maxBytes || bodyLen > math.MaxUint32 {
		return nil, 0, 0, ErrItemTooLarge
	}
	buf := make([]byte, int(bodyLen))

	binary.LittleEndian.PutUint32(buf[0:4], magic)
	binary.LittleEndian.PutUint64(buf[4:12], seqNum)
	binary.LittleEndian.PutUint64(buf[12:20], ckpt.CheckpointLSN)
	binary.LittleEndian.PutUint64(buf[20:28], ckpt.PersistedCommitLSN)
	binary.LittleEndian.PutUint32(buf[28:32], uint32(len(ckpt.PopOffsets)))
	binary.LittleEndian.PutUint32(buf[32:36], uint32(len(ckpt.WheelFastForwards)))
	binary.LittleEndian.PutUint32(buf[36:40], uint32(len(ckpt.Payload)))
	binary.LittleEndian.PutUint32(buf[40:44], uint32(bodyLen))
	binary.LittleEndian.PutUint32(buf[44:48], uint32(len(ckpt.RetiredSlots)))
	if useV2 {
		binary.LittleEndian.PutUint32(buf[48:52], uint32(len(ckpt.LiveBlockCuts)))
	}

	off := hdrSize
	for _, po := range ckpt.PopOffsets {
		binary.LittleEndian.PutUint16(buf[off:off+2], uint16(po.VShard))
		binary.LittleEndian.PutUint64(buf[off+2:off+10], uint64(po.PointerHash))
		buf[off+10] = uint8(po.Lane)
		buf[off+11] = 0
		binary.LittleEndian.PutUint32(buf[off+12:off+16], po.BlockID)
		binary.LittleEndian.PutUint64(buf[off+16:off+24], po.BlockEpoch)
		binary.LittleEndian.PutUint64(buf[off+24:off+32], po.SeqNum)
		binary.LittleEndian.PutUint16(buf[off+32:off+34], po.SlotIdx)
		binary.LittleEndian.PutUint32(buf[off+34:off+38], po.ConsumedIdx)
		binary.LittleEndian.PutUint64(buf[off+38:off+46], po.ConsumedLSN)
		off += popOffsetEncSize
	}
	for _, ff := range ckpt.WheelFastForwards {
		binary.LittleEndian.PutUint32(buf[off:off+4], ff.BlockID)
		binary.LittleEndian.PutUint64(buf[off+4:off+12], ff.BlockEpoch)
		binary.LittleEndian.PutUint16(buf[off+12:off+14], uint16(ff.VShard))
		buf[off+14] = ff.WheelLevel
		buf[off+15] = 0
		binary.LittleEndian.PutUint64(buf[off+16:off+24], uint64(ff.BucketTimeSec))
		off += fastFwdEncSize
	}
	for _, rs := range ckpt.RetiredSlots {
		binary.LittleEndian.PutUint32(buf[off:off+4], rs.BlockID)
		binary.LittleEndian.PutUint64(buf[off+4:off+12], rs.BlockEpoch)
		binary.LittleEndian.PutUint16(buf[off+12:off+14], rs.SlotIdx)
		binary.LittleEndian.PutUint16(buf[off+14:off+16], 0)
		off += retiredSlotEncSize
	}
	if useV2 {
		for _, lc := range ckpt.LiveBlockCuts {
			binary.LittleEndian.PutUint32(buf[off:off+4], lc.BlockID)
			binary.LittleEndian.PutUint64(buf[off+4:off+12], lc.BlockEpoch)
			binary.LittleEndian.PutUint16(buf[off+12:off+14], lc.ValidLimit)
			binary.LittleEndian.PutUint16(buf[off+14:off+16], 0)
			off += liveBlockCutEncSize
		}
	}
	copy(buf[off:off+len(ckpt.Payload)], ckpt.Payload)
	off += len(ckpt.Payload)

	crc := checksumCRC32C(buf[:off])
	binary.LittleEndian.PutUint32(buf[off:off+4], crc)
	return buf, uint32(bodyLen), crc, nil
}

func decodeCheckpointStream(buf []byte, expectedSeq uint64, expectedCRC uint32) (CheckpointData, error) {
	if len(buf) < ckptHeaderSize+4 {
		return CheckpointData{}, fmt.Errorf("%w: short checkpoint payload", ErrCorruptData)
	}
	magic := binary.LittleEndian.Uint32(buf[0:4])
	var hdrSize int
	var hasBlockCuts bool
	switch magic {
	case CheckpointMagic:
		hdrSize = ckptHeaderSize
	case CheckpointMagicV2:
		hdrSize = ckptHeaderSizeV2
		hasBlockCuts = true
		if len(buf) < ckptHeaderSizeV2+4 {
			return CheckpointData{}, fmt.Errorf("%w: short v2 checkpoint payload", ErrCorruptData)
		}
	default:
		return CheckpointData{}, fmt.Errorf("%w: bad checkpoint magic 0x%x", ErrCorruptData, magic)
	}
	seq := binary.LittleEndian.Uint64(buf[4:12])
	if seq != expectedSeq {
		return CheckpointData{}, fmt.Errorf("%w: checkpoint seq mismatch (got %d, want %d)", ErrCorruptData, seq, expectedSeq)
	}
	ckptLSN := binary.LittleEndian.Uint64(buf[12:20])
	commitLSN := binary.LittleEndian.Uint64(buf[20:28])
	popCount := int(binary.LittleEndian.Uint32(buf[28:32]))
	ffCount := int(binary.LittleEndian.Uint32(buf[32:36]))
	payloadLen := int(binary.LittleEndian.Uint32(buf[36:40]))
	totalBytes := int(binary.LittleEndian.Uint32(buf[40:44]))
	retiredCount := int(binary.LittleEndian.Uint32(buf[44:48]))
	cutCount := 0
	if hasBlockCuts {
		cutCount = int(binary.LittleEndian.Uint32(buf[48:52]))
	}

	expectedTotal := int64(hdrSize) +
		int64(popCount)*popOffsetEncSize +
		int64(ffCount)*fastFwdEncSize +
		int64(retiredCount)*retiredSlotEncSize +
		int64(cutCount)*liveBlockCutEncSize +
		int64(payloadLen) + 4
	if expectedTotal != int64(totalBytes) || totalBytes > len(buf) || totalBytes < hdrSize+4 {
		return CheckpointData{}, fmt.Errorf("%w: invalid checkpoint lengths", ErrCorruptData)
	}
	wantCRC := binary.LittleEndian.Uint32(buf[totalBytes-4 : totalBytes])
	gotCRC := checksumCRC32C(buf[:totalBytes-4])
	if wantCRC != gotCRC || (expectedCRC != 0 && gotCRC != expectedCRC) {
		return CheckpointData{}, fmt.Errorf("%w: checkpoint CRC mismatch", ErrCorruptData)
	}

	off := hdrSize
	var popOffsets []PopOffsetEntry
	if popCount > 0 {
		popOffsets = make([]PopOffsetEntry, popCount)
		for i := 0; i < popCount; i++ {
			popOffsets[i] = PopOffsetEntry{
				VShard:      VShardID(binary.LittleEndian.Uint16(buf[off : off+2])),
				PointerHash: PointerHash(binary.LittleEndian.Uint64(buf[off+2 : off+10])),
				Lane:        LaneID(buf[off+10]),
				BlockID:     binary.LittleEndian.Uint32(buf[off+12 : off+16]),
				BlockEpoch:  binary.LittleEndian.Uint64(buf[off+16 : off+24]),
				SeqNum:      binary.LittleEndian.Uint64(buf[off+24 : off+32]),
				SlotIdx:     binary.LittleEndian.Uint16(buf[off+32 : off+34]),
				ConsumedIdx: binary.LittleEndian.Uint32(buf[off+34 : off+38]),
				ConsumedLSN: binary.LittleEndian.Uint64(buf[off+38 : off+46]),
			}
			off += popOffsetEncSize
		}
	}
	var fastForwards []WheelFastForwardEntry
	if ffCount > 0 {
		fastForwards = make([]WheelFastForwardEntry, ffCount)
		for i := 0; i < ffCount; i++ {
			fastForwards[i] = WheelFastForwardEntry{
				BlockID:       binary.LittleEndian.Uint32(buf[off : off+4]),
				BlockEpoch:    binary.LittleEndian.Uint64(buf[off+4 : off+12]),
				VShard:        VShardID(binary.LittleEndian.Uint16(buf[off+12 : off+14])),
				WheelLevel:    buf[off+14],
				BucketTimeSec: int64(binary.LittleEndian.Uint64(buf[off+16 : off+24])),
			}
			off += fastFwdEncSize
		}
	}
	var retiredSlots []RetiredSlotEntry
	if retiredCount > 0 {
		retiredSlots = make([]RetiredSlotEntry, retiredCount)
		for i := 0; i < retiredCount; i++ {
			retiredSlots[i] = RetiredSlotEntry{
				BlockID:    binary.LittleEndian.Uint32(buf[off : off+4]),
				BlockEpoch: binary.LittleEndian.Uint64(buf[off+4 : off+12]),
				SlotIdx:    binary.LittleEndian.Uint16(buf[off+12 : off+14]),
			}
			off += retiredSlotEncSize
		}
	}
	var liveBlockCuts []LiveBlockCut
	if cutCount > 0 {
		liveBlockCuts = make([]LiveBlockCut, cutCount)
		for i := 0; i < cutCount; i++ {
			liveBlockCuts[i] = LiveBlockCut{
				BlockID:    binary.LittleEndian.Uint32(buf[off : off+4]),
				BlockEpoch: binary.LittleEndian.Uint64(buf[off+4 : off+12]),
				ValidLimit: binary.LittleEndian.Uint16(buf[off+12 : off+14]),
			}
			off += liveBlockCutEncSize
		}
	}
	var payload []byte
	if payloadLen > 0 {
		payload = make([]byte, payloadLen)
		copy(payload, buf[off:off+payloadLen])
	}
	return CheckpointData{
		CheckpointLSN:      ckptLSN,
		PersistedCommitLSN: commitLSN,
		PopOffsets:         popOffsets,
		WheelFastForwards:  fastForwards,
		RetiredSlots:       retiredSlots,
		LiveBlockCuts:      liveBlockCuts,
		HasBlockCuts:       hasBlockCuts,
		Payload:            payload,
	}, nil
}

// checkpointCommitFooter is written to Page 1023 of the final 0x13 chunk block
// after all chunk data pages 0..TotalChunks-1 are Fdatasynced.
type checkpointCommitFooter struct {
	Magic        uint32
	BlockEpoch   uint64
	TotalBytes   uint32
	PayloadCRC   uint32
	ChunkIdx     uint16
	TotalChunks  uint16
	FooterCRC32C uint32
}

func encodeCheckpointCommitPage(blockEpoch uint64, totalBytes, payloadCRC uint32, chunkIdx, totalChunks uint16) [PageSize]byte {
	var page [PageSize]byte
	binary.LittleEndian.PutUint32(page[0:4], CheckpointCommitMagic)
	binary.LittleEndian.PutUint64(page[4:12], blockEpoch)
	binary.LittleEndian.PutUint32(page[12:16], totalBytes)
	binary.LittleEndian.PutUint32(page[16:20], payloadCRC)
	binary.LittleEndian.PutUint16(page[20:22], chunkIdx)
	binary.LittleEndian.PutUint16(page[22:24], totalChunks)
	crc := checksumCRC32C(page[0:24])
	binary.LittleEndian.PutUint32(page[24:28], crc)
	return page
}

func decodeCheckpointCommitPage(page []byte, expectedEpoch uint64) (checkpointCommitFooter, error) {
	if len(page) < PageSize {
		return checkpointCommitFooter{}, fmt.Errorf("%w: short checkpoint commit page", ErrCorruptData)
	}
	magic := binary.LittleEndian.Uint32(page[0:4])
	if magic != CheckpointCommitMagic {
		return checkpointCommitFooter{}, fmt.Errorf("%w: bad checkpoint commit magic 0x%x", ErrCorruptData, magic)
	}
	wantCRC := binary.LittleEndian.Uint32(page[24:28])
	gotCRC := checksumCRC32C(page[0:24])
	if wantCRC != gotCRC {
		return checkpointCommitFooter{}, fmt.Errorf("%w: checkpoint commit CRC mismatch", ErrCorruptData)
	}
	f := checkpointCommitFooter{
		Magic:        magic,
		BlockEpoch:   binary.LittleEndian.Uint64(page[4:12]),
		TotalBytes:   binary.LittleEndian.Uint32(page[12:16]),
		PayloadCRC:   binary.LittleEndian.Uint32(page[16:20]),
		ChunkIdx:     binary.LittleEndian.Uint16(page[20:22]),
		TotalChunks:  binary.LittleEndian.Uint16(page[22:24]),
		FooterCRC32C: wantCRC,
	}
	if f.BlockEpoch != expectedEpoch {
		return checkpointCommitFooter{}, fmt.Errorf("%w: checkpoint commit epoch mismatch", ErrCorruptData)
	}
	if f.TotalChunks == 0 || f.TotalChunks > ckptMaxChunks {
		return checkpointCommitFooter{}, fmt.Errorf("%w: checkpoint commit TotalChunks=%d out of range", ErrCorruptData, f.TotalChunks)
	}
	if f.ChunkIdx != f.TotalChunks-1 {
		return checkpointCommitFooter{}, fmt.Errorf("%w: checkpoint commit ChunkIdx=%d != TotalChunks-1 (%d)", ErrCorruptData, f.ChunkIdx, f.TotalChunks-1)
	}
	if f.TotalBytes < ckptHeaderSize+4 {
		return checkpointCommitFooter{}, fmt.Errorf("%w: checkpoint commit TotalBytes=%d too small", ErrCorruptData, f.TotalBytes)
	}
	wantChunks := (uint64(f.TotalBytes) + uint64(ckptChunkCapacity) - 1) / uint64(ckptChunkCapacity)
	if uint64(f.TotalChunks) != wantChunks {
		return checkpointCommitFooter{}, fmt.Errorf("%w: checkpoint commit TotalChunks=%d mismatches TotalBytes=%d (want %d)", ErrCorruptData, f.TotalChunks, f.TotalBytes, wantChunks)
	}
	return f, nil
}

func encodeInstallMarkerPage() [PageSize]byte {
	var page [PageSize]byte
	binary.LittleEndian.PutUint32(page[0:4], InstallMarkerMagic)
	crc := checksumCRC32C(page[0:4])
	binary.LittleEndian.PutUint32(page[4:8], crc)
	return page
}

func cloneCheckpointData(in CheckpointData) CheckpointData {
	out := CheckpointData{
		CheckpointLSN:      in.CheckpointLSN,
		PersistedCommitLSN: in.PersistedCommitLSN,
		HasBlockCuts:       in.HasBlockCuts,
	}
	if len(in.PopOffsets) > 0 {
		out.PopOffsets = make([]PopOffsetEntry, len(in.PopOffsets))
		copy(out.PopOffsets, in.PopOffsets)
	}
	if len(in.WheelFastForwards) > 0 {
		out.WheelFastForwards = make([]WheelFastForwardEntry, len(in.WheelFastForwards))
		copy(out.WheelFastForwards, in.WheelFastForwards)
	}
	if len(in.RetiredSlots) > 0 {
		out.RetiredSlots = make([]RetiredSlotEntry, len(in.RetiredSlots))
		copy(out.RetiredSlots, in.RetiredSlots)
	}
	if len(in.LiveBlockCuts) > 0 {
		out.LiveBlockCuts = make([]LiveBlockCut, len(in.LiveBlockCuts))
		copy(out.LiveBlockCuts, in.LiveBlockCuts)
	}
	if len(in.Payload) > 0 {
		out.Payload = make([]byte, len(in.Payload))
		copy(out.Payload, in.Payload)
	}
	return out
}
