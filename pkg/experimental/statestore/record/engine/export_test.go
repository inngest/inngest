package engine

// ReadColdBlockChunkForTest exposes readColdBlockChunk strictly to external
// engine_test tests while keeping the unpinned read path unexported in
// production builds.
func (e *Engine) ReadColdBlockChunkForTest(filename string, off int64, buf []byte) (int, error) {
	return e.readColdBlockChunk(filename, off, buf)
}
