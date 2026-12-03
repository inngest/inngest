package sys

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"log/slog"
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

// QuarantineFile moves name to quarantine/<name>-<lsn>-<unix seconds>, syncs
// both directories and logs one line at level with attrs.  it keeps entries
// from newest to oldest and deletes each entry that does not fit below
// QuarantineMaxBytes.  a file that alone is above the cap is deleted instead
// and logged at error level.
func QuarantineFile(fs FileStore, name string, lsn uint64, now time.Time, level slog.Level, attrs ...any) error {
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
		slog.Error("statestore: local data ahead of the WAL is above the quarantine cap and is deleted", attrs...)
		return errors.Join(fs.Remove(name), fs.SyncDir())
	}
	entry := fmt.Sprintf("%s-%d-%d", name, lsn, now.Unix())
	if err := fs.Rename(name, QuarantineDir+"/"+entry); err != nil {
		return err
	}
	if err := errors.Join(q.SyncDir(), fs.SyncDir()); err != nil {
		return err
	}
	slog.Log(context.Background(), level, "statestore: local data ahead of the WAL is moved to quarantine", append(attrs, "entry", entry)...)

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
				return err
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
