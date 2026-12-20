package main

import (
	"golang.org/x/sys/unix"
	"os"
)

func init() {
	cachePolicy = "linux_fadv_dontneed_random"
	uncachedRead = func(f *os.File) {
		check(unix.Fadvise(int(f.Fd()), 0, 0, unix.FADV_DONTNEED))
		check(unix.Fadvise(int(f.Fd()), 0, 0, unix.FADV_RANDOM))
	}
}
