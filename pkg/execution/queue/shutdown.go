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
	return goroutineStacks("queue.(*queueProcessor).ProcessItem", limit)
}

// goroutineStacks groups the goroutines whose stack contains match by call
// path (function and file:line per frame), most common first, each prefixed
// with its goroutine count.
//
// It reads the debug=1 profile, which already groups goroutines by stack and
// leaves out argument values and creator goroutine IDs. Those differ for
// every goroutine in the debug=2 dump, so grouping that text would count
// goroutines blocked at the same call separately.
func goroutineStacks(match string, limit int) []string {
	var buf bytes.Buffer
	if err := pprof.Lookup("goroutine").WriteTo(&buf, 1); err != nil {
		return nil
	}
	counts := map[string]int{}
	for _, rec := range strings.Split(buf.String(), "\n\n") {
		if !strings.Contains(rec, match) {
			continue
		}
		// A record is "N @ 0x... 0x..." followed by one
		// "#\t0xPC\tfunc+0xOFF\tfile:line" line per frame. The first record
		// also starts with the "goroutine profile: total N" line.
		lines := strings.Split(rec, "\n")
		if strings.HasPrefix(lines[0], "goroutine profile:") {
			lines = lines[1:]
		}
		if len(lines) == 0 {
			continue
		}
		n, err := strconv.Atoi(strings.Fields(lines[0])[0])
		if err != nil {
			continue
		}
		var frames []string
		for _, line := range lines[1:] {
			f := strings.Fields(strings.TrimPrefix(line, "#"))
			if len(f) < 3 || !strings.HasPrefix(f[0], "0x") {
				continue
			}
			fn := f[1]
			if i := strings.LastIndex(fn, "+0x"); i >= 0 {
				fn = fn[:i]
			}
			frames = append(frames, fn+" "+f[2])
		}
		counts[strings.Join(frames, "\n")] += n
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
