package engine

import (
	"errors"
	"fmt"
	"sync"

	"github.com/inngest/inngest/pkg/experimental/statestore/sim"
	"github.com/inngest/inngest/pkg/experimental/statestore/sys"
)

// errFaultCrash is what a store call returns at and after a crash point.  the
// process is dead from that call on, so no later write reaches the disk.
var errFaultCrash = errors.New("oracle: process crashed at an injected crash point")

// faultPlan injects I/O errors and crash points into the WAL, cold and aux
// stores of one process.  the stores share one plan, because a crash stops
// all of them.
type faultPlan struct {
	mu sync.Mutex
	// failOp is "aux-write", "cold-write", "fsync" or "rename".  the next
	// failLeft calls of that kind fail with sim.ErrInjectedIO.
	failOp   string
	failLeft int
	// crashIn counts the mutating calls left before the crash point.  0 means
	// no crash point.
	crashIn int
	crashed bool
	// onIO runs before each mutating call, outside the plan lock.
	onIO func(store, op string)
	hits []string
}

func (p *faultPlan) check(store, op string) error {
	p.mu.Lock()
	onIO := p.onIO
	p.mu.Unlock()
	if onIO != nil {
		onIO(store, op)
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.crashed {
		return errFaultCrash
	}
	if p.crashIn > 0 {
		p.crashIn--
		if p.crashIn == 0 {
			p.crashed = true
			p.hits = append(p.hits, fmt.Sprintf("crash at %s %s", store, op))
			return errFaultCrash
		}
	}
	if p.failLeft > 0 && faultMatches(p.failOp, store, op) {
		p.failLeft--
		p.hits = append(p.hits, fmt.Sprintf("%s error at %s %s", p.failOp, store, op))
		return sim.ErrInjectedIO
	}
	return nil
}

func faultMatches(kind, store, op string) bool {
	switch kind {
	case "aux-write":
		return store == "aux" && op == "write"
	case "cold-write":
		return store == "cold" && op == "write"
	case "fsync":
		return op == "fsync" || op == "syncdir"
	case "rename":
		return op == "rename"
	}
	return false
}

// arm sets one fault for the next operation.  crashIn 0 means no crash point.
func (p *faultPlan) arm(failOp string, failLeft, crashIn int) {
	p.mu.Lock()
	p.failOp = failOp
	p.failLeft = failLeft
	p.crashIn = crashIn
	p.hits = nil
	p.mu.Unlock()
}

// disarm clears the faults and returns what hit and whether the process
// crashed.
func (p *faultPlan) disarm() (hits []string, crashed bool) {
	p.mu.Lock()
	defer p.mu.Unlock()
	hits, crashed = p.hits, p.crashed
	p.failOp = ""
	p.failLeft = 0
	p.crashIn = 0
	p.hits = nil
	p.onIO = nil
	return hits, crashed
}

// reset gives a restarted process a plan without a crash.
func (p *faultPlan) reset() {
	p.disarm()
	p.mu.Lock()
	p.crashed = false
	p.mu.Unlock()
}

// faultFS wraps a sim.SimFS for one store of a process.  the other sim calls,
// such as Crash, go to the SimFS itself.
type faultFS struct {
	*sim.SimFS
	store string
	plan  *faultPlan
}

var _ sys.FileStore = (*faultFS)(nil)

func newFaultFS(fs *sim.SimFS, store string, plan *faultPlan) *faultFS {
	return &faultFS{
		SimFS: fs,
		store: store,
		plan:  plan,
	}
}

func (f *faultFS) Open(name string) (sys.File, error) {
	h, err := f.SimFS.Open(name)
	if err != nil {
		return nil, err
	}
	return &faultFile{
		File: h,
		fs:   f,
	}, nil
}

func (f *faultFS) Remove(name string) error {
	if err := f.plan.check(f.store, "remove"); err != nil {
		return err
	}
	return f.SimFS.Remove(name)
}

func (f *faultFS) Rename(oldName, newName string) error {
	if err := f.plan.check(f.store, "rename"); err != nil {
		return err
	}
	return f.SimFS.Rename(oldName, newName)
}

func (f *faultFS) SyncDir() error {
	if err := f.plan.check(f.store, "syncdir"); err != nil {
		return err
	}
	return f.SimFS.SyncDir()
}

type faultFile struct {
	sys.File
	fs *faultFS
}

func (f *faultFile) Pwrite(p []byte, off int64) (int, error) {
	if err := f.fs.plan.check(f.fs.store, "write"); err != nil {
		return 0, err
	}
	return f.File.Pwrite(p, off)
}

func (f *faultFile) Fdatasync() error {
	if err := f.fs.plan.check(f.fs.store, "fsync"); err != nil {
		return err
	}
	return f.File.Fdatasync()
}

func (f *faultFile) Truncate(size int64) error {
	if err := f.fs.plan.check(f.fs.store, "truncate"); err != nil {
		return err
	}
	return f.File.Truncate(size)
}
