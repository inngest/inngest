//go:build !linux

package sys

func (o *osFile) Fdatasync() error {
	return o.f.Sync()
}

// Preallocate is a no-op on platforms without Linux FALLOC_FL_KEEP_SIZE.
func (o *osFile) Preallocate(int64) error {
	return nil
}

// AdviseDontNeed is a no-op on platforms without Linux posix_fadvise.
func (o *osFile) AdviseDontNeed(int64, int64) error {
	return nil
}
