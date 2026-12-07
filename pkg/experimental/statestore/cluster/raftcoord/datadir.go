package raftcoord

import "github.com/inngest/inngest/pkg/experimental/statestore/sys"

// dataDirs creates and syncs DataDir and its parents.  tests replace it to
// record the directory syncs.
var dataDirs = sys.OSDirs
