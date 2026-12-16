package kv

import (
	"context"

	"github.com/inngest/inngest/pkg/domain"
)

const (
	// DefaultRangeLimit is the default page size when RangeReq.Limit is 0.
	DefaultRangeLimit = 100

	// MaxRangeLimit caps the number of entries returned by a single Range call.
	MaxRangeLimit = 1000
)

// RangeReq describes an ordered range scan over keys within a single directory.
type RangeReq struct {
	Tenant    domain.Tenant
	Namespace string
	Directory string
	Prefix    string
	Start     string
	End       string
	After     string
	Limit     int
	KeysOnly  bool
	Reverse   bool
}

// Validate checks that Namespace and Directory are valid (with Directory
// non-empty), that Limit is non-negative, and that Prefix, Start, End, and
// After are each valid range bounds.
func (r RangeReq) Validate() error {
	if err := ValidateDirectory(r.Namespace, r.Directory); err != nil {
		return err
	}
	if r.Limit < 0 {
		return ErrInvalidRange
	}
	if !ValidateRangeBound(r.Prefix) ||
		!ValidateRangeBound(r.Start) ||
		!ValidateRangeBound(r.End) ||
		!ValidateRangeBound(r.After) {
		return ErrInvalidRange
	}
	return nil
}

// RangeResp is the result of a Range call.
type RangeResp struct {
	Entries    []Entry
	NextCursor string
	HasMore    bool
}

// RangeStore supports ordered range scans over keys within a directory.
type RangeStore interface {
	Range(context.Context, RangeReq) (RangeResp, error)
}
