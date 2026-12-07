package queue

import (
	"bytes"
	"runtime/pprof"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/inngest/inngest/pkg/logger"
)

// inProgressWaitReport is how often Run reports jobs that keep it from
// returning after the scanner stops.
var inProgressWaitReport = 2 * time.Minute

// inProgressStackLimit bounds the distinct stacks one report logs.
const inProgressStackLimit = 10

// signalQuit asks the scanner to stop without ever blocking the caller.
//
// Only the Redis partition scanner (executionScan) reads quit. A custom
// QueueScanner such as the FDB pointer scanner never does, and no scanner
// reads it once Run is draining. A blocking send then waits forever, and a
// job that sends from ProcessItem never releases wg, so Run never returns
// and the process hangs in shutdown until the termination grace ends. One
// pending quit is enough to stop a scanner that reads it, so a full buffer
// drops the error.
func (q *queueProcessor) signalQuit(err error) {
	select {
	case q.quit <- err:
	default:
	}
}

// waitInProgress waits for every job in wg. While jobs remain it logs how
// many there are and where their goroutines are blocked, so a shutdown that
// does not finish shows its cause without a goroutine dump.
func (q *queueProcessor) waitInProgress(l logger.Logger) {
	done := make(chan struct{})
	go func() {
		q.wg.Wait()
		close(done)
	}()

	tick := time.NewTicker(inProgressWaitReport)
	defer tick.Stop()
	started := time.Now()
	for {
		select {
		case <-done:
			return
		case <-tick.C:
			l.Warn("queue still waiting for in-progress jobs",
				"in_progress", q.inProgress.Load(),
				"waited", time.Since(started).String(),
				"stacks", inProgressStacks(inProgressStackLimit),
			)
		}
	}
}

// inProgressStacks returns the distinct stacks of goroutines running
// ProcessItem, most common first, each prefixed with its goroutine count.
func inProgressStacks(limit int) []string {
	var buf bytes.Buffer
	if err := pprof.Lookup("goroutine").WriteTo(&buf, 2); err != nil {
		return nil
	}
	counts := map[string]int{}
	for _, g := range strings.Split(buf.String(), "\n\n") {
		if !strings.Contains(g, "queue.(*queueProcessor).ProcessItem") {
			continue
		}
		// Drop the "goroutine N [state, M minutes]:" header so equal stacks
		// group together.
		if i := strings.IndexByte(g, '\n'); i >= 0 {
			g = g[i+1:]
		}
		counts[g]++
	}
	stacks := make([]string, 0, len(counts))
	for s := range counts {
		stacks = append(stacks, s)
	}
	sort.Slice(stacks, func(i, j int) bool { return counts[stacks[i]] > counts[stacks[j]] })
	if len(stacks) > limit {
		stacks = stacks[:limit]
	}
	out := make([]string, len(stacks))
	for i, s := range stacks {
		out[i] = strconv.Itoa(counts[s]) + " goroutines:\n" + s
	}
	return out
}
