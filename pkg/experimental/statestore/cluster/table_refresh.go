package cluster

import (
	"context"
	"sync"
)

// tableRefresh shares one fetch across callers of the same client.
// each caller can leave without cancelling the fetch for the others.
type tableRefresh struct {
	mu     sync.Mutex
	active *tableFetch
}

type tableFetch struct {
	done    chan struct{}
	cancel  context.CancelFunc
	waiters int
	table   *Table
	err     error
}

func (r *tableRefresh) do(ctx context.Context, fetch func(context.Context) (*Table, error)) (*Table, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	r.mu.Lock()
	f := r.active
	if f == nil {
		// each seed has its own timeout.  the first caller's deadline
		// must not end the request for callers with longer deadlines.
		shared, cancel := context.WithCancel(context.WithoutCancel(ctx))
		f = &tableFetch{done: make(chan struct{}), cancel: cancel}
		r.active = f
		go func() {
			defer func() {
				r.mu.Lock()
				if r.active == f {
					r.active = nil
				}
				close(f.done)
				r.mu.Unlock()
				cancel()
			}()
			f.table, f.err = fetch(shared)
		}()
	}
	f.waiters++
	r.mu.Unlock()

	select {
	case <-f.done:
		return f.table, f.err
	case <-ctx.Done():
		r.mu.Lock()
		f.waiters--
		if f.waiters == 0 && r.active == f {
			r.active = nil
			f.cancel()
		}
		r.mu.Unlock()
		return nil, ctx.Err()
	}
}
