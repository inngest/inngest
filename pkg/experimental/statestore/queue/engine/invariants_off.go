//go:build !invariants

package engine

const invariantsEnabled = false

func assertInvariant(bool, string) {}

func poisonFreeBytes([]byte) {}
