// Package storeerr defines errors shared by the record, queue, and KV APIs.
package storeerr

import "errors"

// ErrNilClusterClient reports a backend call without a cluster client.
var ErrNilClusterClient = errors.New("ssqueue: nil cluster client")

var (
	ErrNotFound      = errors.New("statestore: not found")
	ErrLimitExceeded = errors.New("statestore: limit exceeded")
	ErrInvalidArg    = errors.New("statestore: invalid argument")
)
