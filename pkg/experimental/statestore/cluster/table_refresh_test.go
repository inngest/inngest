package cluster

import (
	"context"
	"errors"
	"runtime"
	"sync/atomic"
	"testing"
	"testing/synctest"

	"github.com/stretchr/testify/require"
)

func TestTableRefreshSharesFetch(t *testing.T) {
	for _, name := range []string{"client", "remote coordinator"} {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				tr := NewMemTransport(nil)
				seeds := []string{"seed"}
				client, err := NewClient(ClientConfig{Transport: tr, Seeds: seeds})
				require.NoError(t, err)
				refresh := client.RefreshTable
				if name == "remote coordinator" {
					rc, err := NewRemoteCoordinator(RemoteCoordinatorConfig{Transport: tr, Seeds: seeds})
					require.NoError(t, err)
					defer rc.Close()
					refresh = rc.RefreshTable
				}

				var calls atomic.Int32
				release := make(chan struct{})
				tr.Register("seed", func(ctx context.Context, _ uint8, _ []byte) (uint8, []byte, error) {
					calls.Add(1)
					select {
					case <-ctx.Done():
						return 0, nil, ctx.Err()
					case <-release:
						payload, err := EncodeGetTableResp(&Table{Version: 2}, "", nil)
						return MsgGetTableResp, payload, err
					}
				})

				first, cancel := context.WithCancel(t.Context())
				defer cancel()
				firstErr := make(chan error, 1)
				go func() {
					_, err := refresh(first)
					firstErr <- err
				}()
				synctest.Wait()

				const callers = 1000
				results := make(chan error, callers)
				for range callers {
					go func() {
						tbl, err := refresh(t.Context())
						if err == nil && (tbl == nil || tbl.Version != 2) {
							err = errors.New("missing table version 2")
						}
						results <- err
					}()
				}
				synctest.Wait()
				cancel()
				require.ErrorIs(t, <-firstErr, context.Canceled)
				close(release)
				for range callers {
					require.NoError(t, <-results)
				}
				if name == "client" {
					tbl, err := client.refreshAfter(t.Context(), 1)
					require.NoError(t, err)
					require.Equal(t, uint64(2), tbl.Version)
				}
				require.Equal(t, int32(1), calls.Load())
			})
		})
	}
}

func TestTableRefreshRetriesAfterCancellationAndFailure(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		tr := NewMemTransport(nil)
		client, err := NewClient(ClientConfig{Transport: tr, Seeds: []string{"seed"}})
		require.NoError(t, err)
		stopped := make(chan struct{})
		var calls atomic.Int32
		tr.Register("seed", func(ctx context.Context, _ uint8, _ []byte) (uint8, []byte, error) {
			switch calls.Add(1) {
			case 1:
				<-ctx.Done()
				close(stopped)
				return 0, nil, ctx.Err()
			case 2:
				return 0, nil, ErrPeerUnavailable
			default:
				payload, err := EncodeGetTableResp(&Table{Version: 3}, "", nil)
				return MsgGetTableResp, payload, err
			}
		})
		ctx, cancel := context.WithCancel(t.Context())
		done := make(chan error, 1)
		go func() {
			_, err := client.RefreshTable(ctx)
			done <- err
		}()
		synctest.Wait()
		cancel()
		require.ErrorIs(t, <-done, context.Canceled)
		synctest.Wait()
		select {
		case <-stopped:
		default:
			t.Fatal("last caller left the seed request running")
		}
		_, err = client.RefreshTable(t.Context())
		require.ErrorIs(t, err, ErrPeerUnavailable)
		tbl, err := client.RefreshTable(t.Context())
		require.NoError(t, err)
		require.Equal(t, uint64(3), tbl.Version)
	})
}

func TestRemoteWatchRenewsAfterIdleReply(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		coord := NewMemCoordinator(nil)
		defer coord.Close()
		node := &Node{coord: coord, clock: coord.clock}
		tr := NewMemTransport(coord.clock)
		var calls int
		tr.Register("seed", func(ctx context.Context, id uint8, payload []byte) (uint8, []byte, error) {
			calls++
			if calls == 2 {
				_, err := coord.Propose(ctx, Command{
					Type: CmdInit, RF: 1, NumRunShards: 1,
					Nodes: []NodeRow{{ID: "n1", Addr: "seed", BootID: "b1", Voter: true}},
				})
				require.NoError(t, err)
			}
			return node.handleCoordinatorRPC(ctx, id, payload)
		})
		rc, err := NewRemoteCoordinator(RemoteCoordinatorConfig{Transport: tr, Seeds: []string{"seed"}})
		require.NoError(t, err)
		defer rc.Close()
		ctx, cancel := context.WithTimeout(t.Context(), 3*defaultRemoteWatchTimeout)
		defer cancel()
		tbl, err := rc.Watch(ctx, 0)
		require.NoError(t, err)
		require.Equal(t, 2, calls)
		require.Equal(t, coord.Table().Version, tbl.Version)
		require.Same(t, tbl, rc.Table())
	})
}

func TestTableRefreshCleansUpOnGoexit(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var r tableRefresh
		started := make(chan struct{})
		release := make(chan struct{})

		type res struct {
			tbl *Table
			err error
		}
		out := make(chan res, 2)
		for range 2 {
			go func() {
				tbl, err := r.do(t.Context(), func(ctx context.Context) (*Table, error) {
					close(started)
					<-release
					runtime.Goexit()
					return nil, nil
				})
				out <- res{tbl: tbl, err: err}
			}()
		}

		<-started
		synctest.Wait()
		close(release)

		for range 2 {
			got := <-out
			require.NoError(t, got.err)
			require.Nil(t, got.tbl)
		}

		// Subsequent fetch must start cleanly rather than sticking on the dead active fetch.
		want := &Table{Version: 7}
		tbl, err := r.do(t.Context(), func(ctx context.Context) (*Table, error) {
			return want, nil
		})
		require.NoError(t, err)
		require.Same(t, want, tbl)
	})
}
