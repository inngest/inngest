//go:build !invariants

package queuev2

const invariantsEnabled = false

func assertInvariant(bool, string) {}

func poisonFreeBytes([]byte) {}
