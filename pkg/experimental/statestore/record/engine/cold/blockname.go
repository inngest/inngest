package cold

// IsBlockFileName reports whether name is a coldlog segment file name
// (seg-%06d.dat) that the cold store opens at startup and deletes on a wipe.
func IsBlockFileName(name string) bool {
	_, ok := parseSegmentFileName(name)
	return ok
}
