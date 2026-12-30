//go:build !linux

package dnscache

import "syscall"

// TCP_USER_TIMEOUT is Linux-only.
func setTCPUserTimeout(string, string, syscall.RawConn) error { return nil }
