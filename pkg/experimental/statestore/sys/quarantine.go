package sys

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"
)

// QuarantineDir is the directory next to the files of a store that keeps
// local data that was ahead of the WAL.  no store loads a file from it.
const QuarantineDir = "quarantine"

// QuarantineMaxBytes is the byte cap for the quarantine directory of one
// store.  the oldest entries are deleted first to stay below it.
const QuarantineMaxBytes int64 = 1 << 30

func defaultLogger(l *slog.Logger) *slog.Logger {
	if l != nil {
		return l
	}
	return slog.Default()
}

// QuarantineFile moves name to quarantine/<name>-<lsn>-<unix seconds>, syncs
// both directories and logs one line at level with attrs.  it keeps entries
// from newest to oldest and deletes each entry that does not fit below
// QuarantineMaxBytes.  a file that alone is above the cap is deleted instead
// and logged at error level.
func QuarantineFile(fs FileStore, name string, lsn uint64, now time.Time, level slog.Level, attrs ...any) error {
	return QuarantineFileWithLogger(fs, name, lsn, now, slog.Default(), level, attrs...)
}

// QuarantineFileWithLogger is like QuarantineFile but logs through logr
// (defaulting to slog.Default() when nil).
func QuarantineFileWithLogger(fs FileStore, name string, lsn uint64, now time.Time, logr *slog.Logger, level slog.Level, attrs ...any) error {
	logr = defaultLogger(logr)
	q, prefix := fs, QuarantineDir+"/"
	if o, ok := fs.(*OSFileStore); ok {
		var err error
		if q, err = NewOSFileStore(filepath.Join(o.dir, QuarantineDir)); err != nil {
			return err
		}
		prefix = ""
	}
	size := fileSize(fs, name)
	attrs = append(attrs, "bytes", size)
	if size > QuarantineMaxBytes {
		logr.Error("statestore: local data ahead of the WAL is above the quarantine cap and is deleted", attrs...)
		return errors.Join(fs.Remove(name), fs.SyncDir())
	}
	entry := fmt.Sprintf("%s-%d-%d", name, lsn, now.Unix())
	if err := fs.Rename(name, QuarantineDir+"/"+entry); err != nil {
		return err
	}
	if err := errors.Join(q.SyncDir(), fs.SyncDir()); err != nil {
		return err
	}
	logr.Log(context.Background(), level, "statestore: local data ahead of the WAL is moved to quarantine", append(attrs, "entry", entry)...)

	names, err := q.List()
	if err != nil {
		return err
	}
	unix := func(n string) int64 {
		v, _ := strconv.ParseInt(n[strings.LastIndex(n, "-")+1:], 10, 64)
		return v
	}
	slices.SortFunc(names, func(a, b string) int { return cmp.Compare(unix(b), unix(a)) })
	var total int64
	for _, n := range names {
		if !strings.HasPrefix(n, prefix) {
			continue
		}
		sz := fileSize(q, n)
		if total+sz > QuarantineMaxBytes {
			if err := q.Remove(n); err != nil {
				logr.Warn("statestore: failed to prune quarantine entry", append(attrs, "entry", n, "err", err)...)
			}
			continue
		}
		total += sz
	}
	return q.SyncDir()
}

func fileSize(fs FileStore, name string) int64 {
	f, err := fs.Open(name)
	if err != nil {
		return 0
	}
	defer func() { _ = f.Close() }()
	sz, _ := f.Size()
	return sz
}

// QuarantineFiles moves a group of files into a unique entry
// quarantine/<baseName>-<lsn>-<unix seconds> (with -1, -2 collision suffixes
// if needed), syncs the affected directories, and logs one line at level with
// attrs. It keeps entries from newest to oldest and deletes each entry that
// pushes the total above QuarantineMaxBytes. If the group alone exceeds
// QuarantineMaxBytes, the files are deleted instead and logged at error level.
func QuarantineFiles(fs FileStore, names []string, baseName string, lsn uint64, now time.Time, level slog.Level, attrs ...any) error {
	return QuarantineFilesWithLogger(fs, names, baseName, lsn, now, slog.Default(), level, attrs...)
}

// QuarantineFilesWithLogger is like QuarantineFiles but logs through logr
// (defaulting to slog.Default() when nil).
func QuarantineFilesWithLogger(fs FileStore, names []string, baseName string, lsn uint64, now time.Time, logr *slog.Logger, level slog.Level, attrs ...any) error {
	if len(names) == 0 {
		return nil
	}
	logr = defaultLogger(logr)
	var totalSize int64
	for _, name := range names {
		totalSize += fileSize(fs, name)
	}
	logAttrs := make([]any, 0, len(attrs)+4)
	logAttrs = append(logAttrs, attrs...)
	logAttrs = append(logAttrs, "bytes", totalSize)
	if totalSize > QuarantineMaxBytes {
		logr.Error("statestore: local data ahead of the WAL is above the quarantine cap and is deleted", logAttrs...)
		errs := make([]error, 0, len(names)+1)
		for _, name := range names {
			errs = append(errs, fs.Remove(name))
		}
		errs = append(errs, fs.SyncDir())
		return errors.Join(errs...)
	}

	baseEntry := fmt.Sprintf("%s-%d-%d", baseName, lsn, now.Unix())

	if o, ok := fs.(*OSFileStore); ok {
		quarRoot := filepath.Join(o.dir, QuarantineDir)
		if err := os.MkdirAll(quarRoot, 0o755); err != nil {
			return err
		}
		entry := baseEntry
		entryDir := filepath.Join(quarRoot, entry)
		for suffix := 1; ; suffix++ {
			err := os.Mkdir(entryDir, 0o755)
			if err == nil {
				break
			}
			if !errors.Is(err, os.ErrExist) {
				return err
			}
			entry = fmt.Sprintf("%s-%d", baseEntry, suffix)
			entryDir = filepath.Join(quarRoot, entry)
		}
		for _, name := range names {
			if err := o.Rename(name, filepath.Join(QuarantineDir, entry, name)); err != nil {
				return err
			}
		}
		if err := errors.Join(syncOSDir(entryDir), syncOSDir(quarRoot), o.SyncDir()); err != nil {
			return err
		}
		logr.Log(context.Background(), level, "statestore: local data ahead of the WAL is moved to quarantine", append(logAttrs, "entry", entry)...)

		dirEntries, err := os.ReadDir(quarRoot)
		if err != nil {
			return err
		}
		entryNames := make([]string, 0, len(dirEntries))
		for _, de := range dirEntries {
			entryNames = append(entryNames, de.Name())
		}
		slices.SortFunc(entryNames, CompareQuarantineEntriesNewestFirst)
		var total int64
		for _, name := range entryNames {
			full := filepath.Join(quarRoot, name)
			sz := osEntrySize(full)
			if total+sz > QuarantineMaxBytes {
				if err := os.RemoveAll(full); err != nil {
					logr.Warn("statestore: failed to prune quarantine entry", append(logAttrs, "entry", name, "err", err)...)
				}
				continue
			}
			total += sz
		}
		return syncOSDir(quarRoot)
	}

	prefix := QuarantineDir + "/"
	existing, err := fs.List()
	if err != nil {
		return err
	}
	existingEntries := make(map[string]struct{})
	for _, n := range existing {
		rest, ok := strings.CutPrefix(n, prefix)
		if !ok {
			continue
		}
		ent := rest
		if slash := strings.IndexByte(rest, '/'); slash >= 0 {
			ent = rest[:slash]
		}
		existingEntries[ent] = struct{}{}
	}
	entry := baseEntry
	for suffix := 1; ; suffix++ {
		if _, exists := existingEntries[entry]; !exists {
			break
		}
		entry = fmt.Sprintf("%s-%d", baseEntry, suffix)
	}
	for _, name := range names {
		if err := fs.Rename(name, prefix+entry+"/"+name); err != nil {
			return err
		}
	}
	if err := fs.SyncDir(); err != nil {
		return err
	}
	logr.Log(context.Background(), level, "statestore: local data ahead of the WAL is moved to quarantine", append(logAttrs, "entry", entry)...)

	allNames, err := fs.List()
	if err != nil {
		return err
	}
	type quarEntry struct {
		name  string
		files []string
		size  int64
	}
	byEntry := make(map[string]*quarEntry)
	for _, n := range allNames {
		rest, ok := strings.CutPrefix(n, prefix)
		if !ok {
			continue
		}
		entName := rest
		if slash := strings.IndexByte(rest, '/'); slash >= 0 {
			entName = rest[:slash]
		}
		qe := byEntry[entName]
		if qe == nil {
			qe = &quarEntry{name: entName}
			byEntry[entName] = qe
		}
		qe.files = append(qe.files, n)
		qe.size += fileSize(fs, n)
	}
	entries := make([]*quarEntry, 0, len(byEntry))
	for _, qe := range byEntry {
		entries = append(entries, qe)
	}
	slices.SortFunc(entries, func(a, b *quarEntry) int {
		return CompareQuarantineEntriesNewestFirst(a.name, b.name)
	})
	var total int64
	for _, qe := range entries {
		if total+qe.size > QuarantineMaxBytes {
			for _, f := range qe.files {
				if err := fs.Remove(f); err != nil {
					logr.Warn("statestore: failed to prune quarantine entry", append(logAttrs, "entry", qe.name, "file", f, "err", err)...)
				}
			}
			continue
		}
		total += qe.size
	}
	return fs.SyncDir()
}

func syncOSDir(dir string) error {
	d, err := os.Open(dir)
	if err != nil {
		return err
	}
	syncErr := d.Sync()
	closeErr := d.Close()
	return errors.Join(syncErr, closeErr)
}

func osEntrySize(path string) int64 {
	info, err := os.Lstat(path)
	if err != nil {
		return 0
	}
	if !info.IsDir() {
		return info.Size()
	}
	entries, err := os.ReadDir(path)
	if err != nil {
		return 0
	}
	var total int64
	for _, e := range entries {
		total += osEntrySize(filepath.Join(path, e.Name()))
	}
	return total
}

// CompareQuarantineEntriesNewestFirst orders quarantine entry names formatted
// as "<base>-<lsn>-<unix>" or "<base>-<lsn>-<unix>-<suffix>" from newest to
// oldest (highest timestamp first, then highest collision suffix first).
func CompareQuarantineEntriesNewestFirst(a, b string) int {
	aTS, aSuffix := quarantineEntryTimestamp(a)
	bTS, bSuffix := quarantineEntryTimestamp(b)
	if c := cmp.Compare(bTS, aTS); c != 0 {
		return c
	}
	if c := cmp.Compare(bSuffix, aSuffix); c != 0 {
		return c
	}
	return cmp.Compare(b, a)
}

// quarantineEntryTimestamp extracts (unixTimestamp, collisionSuffix) from a
// quarantine entry name formatted as "<base>-<lsn>-<unix>" or
// "<base>-<lsn>-<unix>-<suffix>".
func quarantineEntryTimestamp(name string) (int64, int64) {
	parts := strings.Split(name, "-")
	var rev []int64
	for i := len(parts) - 1; i >= 0; i-- {
		if parts[i] == "" {
			break
		}
		v, err := strconv.ParseInt(parts[i], 10, 64)
		if err != nil || v < 0 {
			break
		}
		if i > 0 && parts[i-1] == "" {
			v = -v
			i--
		}
		rev = append(rev, v)
	}
	if len(rev) == 0 {
		return 0, 0
	}
	slices.Reverse(rev)
	if len(rev) <= 2 {
		return rev[len(rev)-1], 0
	}
	last := rev[len(rev)-1]
	prev := rev[len(rev)-2]
	if last >= 1_000_000_000 && prev < 1_000_000_000 {
		return last, 0
	}
	return prev, last
}
