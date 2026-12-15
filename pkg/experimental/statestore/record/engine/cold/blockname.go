package cold

// IsBlockFileName reports whether name is a cold block file name that the
// store opens at startup and deletes on a wipe.
func IsBlockFileName(name string) bool {
	_, ok := parseBlockFileName(name)
	return ok
}
