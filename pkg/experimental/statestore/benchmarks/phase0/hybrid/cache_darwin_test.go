package main

import (
	"golang.org/x/sys/unix"
	"os"
)

func init() {
	cachePolicy = "darwin_f_nocache_no_readahead"
	uncachedWrite = func(f *os.File) {
		_, err := unix.FcntlInt(f.Fd(), unix.F_NOCACHE, 1)
		check(err)
	}
	uncachedRead = func(f *os.File) {
		uncachedWrite(f)
		_, err := unix.FcntlInt(f.Fd(), unix.F_RDAHEAD, 0)
		check(err)
	}
}
