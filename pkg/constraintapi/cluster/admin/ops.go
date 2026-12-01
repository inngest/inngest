package admin

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"io"
	"slices"
	"strings"
	"time"

	"github.com/inngest/inngest/pkg/constraintapi/cluster"
)

// pollInterval is the wait between two tries of a request and between two
// status reads.
const pollInterval = 500 * time.Millisecond

// statusTimeout limits the status reads before and after a drain.
const statusTimeout = 10 * time.Second

// drainClientGrace is added to DrainRequest.Timeout for the client RPC context
// in DrainChanges so the server's DrainReply.Error is not masked by client
// context.DeadlineExceeded.
const drainClientGrace = 5 * time.Second

// retry calls f until it returns an error that does not wrap
// cluster.ErrUnavailable or ctx ends.  a cluster with no Raft leader answers
// with that error, and it gets one again within an election.
func retry(ctx context.Context, f func() error) error {
	for {
		err := f()
		if !errors.Is(err, cluster.ErrUnavailable) {
			return err
		}
		select {
		case <-ctx.Done():
			return err
		case <-time.After(pollInterval):
		}
	}
}

// RowChange is one shard row before and after a change.
type RowChange struct {
	Shard  int
	Before cluster.ShardRow
	After  cluster.ShardRow
}

// ChangedRows returns the rows whose primary, replicas or in-sync set
// differ between two tables.
func ChangedRows(before, after *cluster.Table) []RowChange {
	var out []RowChange
	for i, b := range before.Shards {
		if i >= len(after.Shards) {
			break
		}
		a := after.Shards[i]
		if a.Primary != b.Primary || !slices.Equal(a.Replicas, b.Replicas) || !slices.Equal(a.InSync, b.InSync) {
			out = append(out, RowChange{
				Shard:  i,
				Before: b,
				After:  a,
			})
		}
	}
	return out
}

// DrainResult is a drain and the shard rows it changed.
type DrainResult struct {
	Node string
	// Error is the error text of the drain.  it is empty when the drain
	// moved every primary seat and left every in-sync set.
	Error   string `json:",omitempty"`
	Changed []RowChange
}

// Err returns the error of the drain, or nil.
func (r DrainResult) Err() error {
	if r.Error == "" {
		return nil
	}
	return errors.New(r.Error)
}

// DrainChanges drains the node with this name as Drain does and returns the
// shard rows that changed between the cluster status before and after it.
// the error is set only when a status read fails.  the error of the drain
// is in the result.
func (c *Client) DrainChanges(ctx context.Context, node string, timeout time.Duration) (DrainResult, error) {
	if timeout <= 0 {
		timeout = DefaultDrainTimeout
	}
	beforeCtx, cancelBefore := context.WithTimeout(ctx, statusTimeout)
	before, err := c.Status(beforeCtx)
	cancelBefore()
	if err != nil {
		return DrainResult{}, err
	}
	clientTimeout := timeout + drainClientGrace
	if clientTimeout < timeout {
		clientTimeout = timeout
	}
	drainCtx, cancelDrain := context.WithTimeout(ctx, clientTimeout)
	drainErr := c.Drain(drainCtx, node, timeout)
	cancelDrain()
	afterCtx, cancelAfter := context.WithTimeout(ctx, statusTimeout)
	after, err := c.Status(afterCtx)
	cancelAfter()
	if err != nil {
		return DrainResult{}, errors.Join(drainErr, err)
	}
	out := DrainResult{
		Node:    node,
		Changed: ChangedRows(before.Table, after.Table),
	}
	if drainErr != nil {
		out.Error = drainErr.Error()
	}
	return out, nil
}

// ReplaceBlocker returns why the table refuses to give the seats of old to
// by, or "" when it accepts.  the checks are the ones of the table.  a
// replace that the table has done already is accepted again.
func ReplaceBlocker(tbl *cluster.Table, old, by string) string {
	if done, ok := tbl.Removed[old]; ok {
		if done == by {
			return ""
		}
		return fmt.Sprintf("%s was replaced by %s", old, done)
	}
	if _, ok := tbl.Nodes[by]; !ok {
		return fmt.Sprintf("%s is not registered", by)
	}
	_, known := tbl.Nodes[old]
	var inSync []string
	for i, row := range tbl.Shards {
		if !slices.Contains(row.Replicas, old) {
			continue
		}
		known = true
		if slices.Contains(row.InSync, old) {
			inSync = append(inSync, fmt.Sprint(i))
		}
		if slices.Contains(row.Replicas, by) {
			return fmt.Sprintf("%s is a replica of shard %d already", by, i)
		}
	}
	if !known {
		return fmt.Sprintf("%s is not in the table", old)
	}
	if len(inSync) > 0 {
		return fmt.Sprintf("%s is in the in-sync set of shards %s, drain it first", old, strings.Join(inSync, ","))
	}
	return ""
}

// ReplaceProgress returns one line about the node by after a replace, and
// whether it is in every in-sync set of its shards and has a Raft vote when
// the table asks for one.
func ReplaceProgress(st ClusterStatus, by string) (string, bool) {
	seats, inSync := 0, 0
	for _, row := range st.Table.Shards {
		if slices.Contains(row.Replicas, by) {
			seats++
			if slices.Contains(row.InSync, by) {
				inSync++
			}
		}
	}
	_, members := raftView(st)
	voter := false
	for _, m := range members {
		if m.ID == by {
			voter = m.Voter
		}
	}
	wantVoter := st.Table.Nodes[by].Voter
	line := fmt.Sprintf("%s is in sync in %d of %d shards, Raft voter %s", by, inSync, seats, yesNo(voter))
	return line, seats > 0 && inSync == seats && (!wantVoter || voter)
}

// ReplaceWait gives the seats of old to by and waits until by is in every
// in-sync set of its shards and has a Raft vote when the table asks for
// one.  it refuses at once when ReplaceBlocker does.  it writes a line to
// progress at the replace and at every change of ReplaceProgress.
func (c *Client) ReplaceWait(ctx context.Context, old, by string, progress io.Writer) error {
	st, err := c.Status(ctx)
	if err != nil {
		return err
	}
	if why := ReplaceBlocker(st.Table, old, by); why != "" {
		return errors.New(why)
	}
	if err := retry(ctx, func() error { return c.Replace(ctx, old, by) }); err != nil {
		return err
	}
	fmt.Fprintf(progress, "the table gave the seats of %s to %s\n", old, by)
	last := ""
	for {
		if st, err := c.Status(ctx); err == nil {
			line, done := ReplaceProgress(st, by)
			if line != last {
				fmt.Fprintln(progress, line)
				last = line
			}
			if done {
				return nil
			}
		}
		select {
		case <-ctx.Done():
			return fmt.Errorf("%s did not finish the replace: %w", by, ctx.Err())
		case <-time.After(pollInterval):
		}
	}
}

// InitWait sends Init as Init does until the cluster has a Raft leader that
// answers.  then it returns the table of a seed once that table has the
// shards.  a seed that is not the Raft leader can apply Init after the
// leader answered.
func (c *Client) InitWait(ctx context.Context, shards, rf int, nodes []string) (*cluster.Table, error) {
	if err := retry(ctx, func() error { return c.Init(ctx, shards, rf, nodes) }); err != nil {
		return nil, err
	}
	for {
		tbl, err := c.table(ctx)
		if err == nil && len(tbl.Shards) > 0 {
			return tbl, nil
		}
		select {
		case <-ctx.Done():
			return tbl, cmp.Or(err, ctx.Err())
		case <-time.After(pollInterval):
		}
	}
}
