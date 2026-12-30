package cluster

import (
	"context"
	"fmt"
	"os"
	"runtime/debug"

	"github.com/inngest/inngest/pkg/logger"
)

// exitOnPanic stops the process.  tests replace it.
var exitOnPanic = os.Exit

// crashOnPanic stops the process when the goroutine that defers it panics.
// it writes the panic and the stack to the log and to stderr, then exits
// with code 2 without running other deferred calls.  a panic in a manager
// can leave a lock taken or a counter half changed, and a node that keeps
// serving from that state gives wrong answers.  the stop makes each shard of
// the node fail over to a replica with clean state.
func crashOnPanic(l logger.Logger, where string) {
	r := recover()
	if r == nil {
		return
	}
	stack := debug.Stack()
	if l == nil {
		l = logger.StdlibLogger(context.Background())
	}
	l.Error("cluster: PANIC in "+where+".  the node stops now and its shards fail over",
		"panic", fmt.Sprint(r),
		"stack", string(stack),
	)
	fmt.Fprintf(os.Stderr, "\ncluster: PANIC in %s: %v\nthe node stops now and its shards fail over.\n\n%s\n", where, r, stack)
	exitOnPanic(2)
}
