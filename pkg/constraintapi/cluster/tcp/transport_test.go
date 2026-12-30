package tcp

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	cryptorand "crypto/rand"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/binary"
	"encoding/json"
	"encoding/pem"
	"fmt"
	"math/big"
	"math/rand"
	"net"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/inngest/inngest/pkg/constraintapi"
	"github.com/inngest/inngest/pkg/constraintapi/cluster"
	"github.com/inngest/inngest/pkg/constraintapi/memory"
	"github.com/inngest/inngest/pkg/enums"
	"github.com/oklog/ulid/v2"
	"github.com/stretchr/testify/require"
)

// listen starts a listener on a free loopback port and returns its address
// and the streams it accepts.
func listen(t testing.TB) (*Listener, <-chan cluster.Stream) {
	t.Helper()
	accepted := make(chan cluster.Stream, 16)
	ln, err := New().Listen("127.0.0.1:0", func(s cluster.Stream) { accepted <- s })
	require.NoError(t, err)
	t.Cleanup(func() { _ = ln.Close() })
	return ln.(*Listener), accepted
}

// connect returns both ends of one new stream.
func connect(t testing.TB) (client, server cluster.Stream) {
	t.Helper()
	ln, accepted := listen(t)
	client, err := New().Dial(context.Background(), ln.Addr().String())
	require.NoError(t, err)
	server = soon(t, accepted)
	t.Cleanup(func() {
		_ = client.Close()
		_ = server.Close()
	})
	return client, server
}

func soon[T any](t testing.TB, ch <-chan T) T {
	t.Helper()
	select {
	case v := <-ch:
		return v
	case <-time.After(10 * time.Second):
		t.Fatal("got no value")
	}
	panic("unreachable")
}

type recvResult struct {
	m   cluster.Message
	err error
}

func recvAsync(s cluster.Stream) <-chan recvResult {
	out := make(chan recvResult, 1)
	go func() {
		m, err := s.Recv()
		out <- recvResult{
			m:   m,
			err: err,
		}
	}()
	return out
}

func TestStreamOrderUnderConcurrentSenders(t *testing.T) {
	client, server := connect(t)

	// every sender counts up in the high bits of its own LSNs.  the receiver
	// must see each sender's messages whole and in order.
	const senders, each = 8, 2000
	var wg sync.WaitGroup
	for id := range senders {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for i := range each {
				m := cluster.Message(cluster.Ack{LSN: uint64(id)<<32 | uint64(i)})
				if i%100 == 0 {
					m = cluster.Hello{
						Node:    fmt.Sprintf("sender %d", id),
						Term:    uint64(id),
						LastLSN: uint64(i),
					}
				}
				if err := client.Send(m); err != nil {
					t.Error(err)
					return
				}
			}
		}()
	}
	next := make([]uint64, senders)
	for range senders * each {
		m, err := server.Recv()
		require.NoError(t, err)
		var id, i uint64
		switch m := m.(type) {
		case cluster.Ack:
			id, i = m.LSN>>32, m.LSN&(1<<32-1)
		case cluster.Hello:
			id, i = m.Term, m.LastLSN
			require.Equal(t, fmt.Sprintf("sender %d", id), m.Node)
		default:
			t.Fatalf("got %T", m)
		}
		require.Equal(t, next[id], i)
		next[id]++
	}
	wg.Wait()

	// the other direction works on the same stream.
	require.NoError(t, server.Send(cluster.Resume{Term: 9}))
	m, err := client.Recv()
	require.NoError(t, err)
	require.Equal(t, cluster.Resume{Term: 9}, m)
}

func TestStreamLargeFrame(t *testing.T) {
	client, server := connect(t)
	rng := rand.New(rand.NewSource(7))
	big := cluster.Batch{
		Term:     1,
		FirstLSN: 2,
		Count:    200_000,
		Data:     cluster.AppendRecords(nil, mixedBatch(rng, 200_000)),
	}
	small := cluster.Batch{
		Term:     1,
		FirstLSN: 200_002,
		Count:    10,
		Data:     cluster.AppendRecords(nil, mixedBatch(rng, 10)),
	}
	go func() {
		_ = client.Send(big)
		_ = client.Send(small)
	}()
	for _, want := range []cluster.Batch{big, small} {
		m, err := server.Recv()
		require.NoError(t, err)
		require.Equal(t, want, m)
	}
}

func TestStreamRefusesFrameAboveLimit(t *testing.T) {
	ln, accepted := listen(t)
	conn, err := net.Dial("tcp", ln.Addr().String())
	require.NoError(t, err)
	defer conn.Close()
	server := soon(t, accepted)
	defer server.Close()

	_, err = conn.Write(binary.BigEndian.AppendUint32(nil, maxFrame+1))
	require.NoError(t, err)
	_, err = server.Recv()
	require.ErrorIs(t, err, cluster.ErrStreamBroken)
	require.ErrorContains(t, err, "above the limit")
	require.Error(t, server.Send(cluster.Ack{}))
}

func TestStreamBadMessageBreaksStream(t *testing.T) {
	client, server := connect(t)

	// a type with no codec ends the stream on the sending end.
	require.Error(t, client.Send("no codec"))
	require.Error(t, client.Send(cluster.Ack{}))
	_, err := server.Recv()
	require.ErrorIs(t, err, cluster.ErrStreamClosed)
}

func TestStreamCloseUnblocksRecvAndSend(t *testing.T) {
	client, server := connect(t)

	got := recvAsync(client)
	select {
	case <-got:
		t.Fatal("Recv returned with nothing sent")
	case <-time.After(50 * time.Millisecond):
	}
	require.NoError(t, client.Close())
	require.ErrorIs(t, soon(t, got).err, cluster.ErrStreamClosed)
	require.ErrorIs(t, client.Send(cluster.Ack{}), cluster.ErrStreamClosed)
	_, err := client.Recv()
	require.ErrorIs(t, err, cluster.ErrStreamClosed)
	require.NoError(t, client.Close())

	// the peer does not read, so Send fills the socket buffers and blocks.
	_, server = connect(t)
	batch := cluster.Batch{
		Count: benchBatch,
		Data:  cluster.AppendRecords(nil, mixedBatch(rand.New(rand.NewSource(8)), benchBatch)),
	}
	sent := make(chan int, 1024)
	sendErr := make(chan error, 1)
	go func() {
		for i := 0; ; i++ {
			if err := server.Send(batch); err != nil {
				sendErr <- err
				return
			}
			select {
			case sent <- i:
			default:
			}
		}
	}()
	for blocked := false; !blocked; {
		select {
		case <-sent:
		case err := <-sendErr:
			t.Fatalf("Send failed before the Close, %v", err)
		case <-time.After(200 * time.Millisecond):
			blocked = true
		}
	}
	require.NoError(t, server.Close())
	require.ErrorIs(t, soon(t, sendErr), cluster.ErrStreamClosed)
}

func TestStreamPeerCloseDeliversThenErrors(t *testing.T) {
	client, server := connect(t)
	const n = 500
	for i := range n {
		require.NoError(t, client.Send(cluster.Ack{LSN: uint64(i)}))
	}
	require.NoError(t, client.Close())

	for i := range n {
		m, err := server.Recv()
		require.NoError(t, err)
		require.Equal(t, cluster.Ack{LSN: uint64(i)}, m)
	}
	_, err := server.Recv()
	require.ErrorIs(t, err, cluster.ErrStreamClosed)
	_, err = server.Recv()
	require.ErrorIs(t, err, cluster.ErrStreamClosed)
	require.ErrorIs(t, server.Send(cluster.Ack{}), cluster.ErrStreamClosed)
}

func TestListenDialAndListenAgain(t *testing.T) {
	tr := New()
	ln, accepted := listen(t)
	addr := ln.Addr().String()

	open, err := tr.Dial(context.Background(), addr)
	require.NoError(t, err)
	defer open.Close()
	server := soon(t, accepted)
	defer server.Close()

	_, err = tr.Listen(addr, func(cluster.Stream) {})
	require.Error(t, err, "the address is in use")

	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	_, err = tr.Dial(ctx, addr)
	require.ErrorIs(t, err, context.Canceled)

	// a closed listener refuses dials and leaves open streams open.
	require.NoError(t, ln.Close())
	_, err = tr.Dial(context.Background(), addr)
	require.ErrorIs(t, err, cluster.ErrDialRefused)
	require.NoError(t, open.Send(cluster.Ack{LSN: 1}))
	m, err := server.Recv()
	require.NoError(t, err)
	require.Equal(t, cluster.Ack{LSN: 1}, m)

	again := make(chan cluster.Stream, 1)
	ln2, err := tr.Listen(addr, func(s cluster.Stream) { again <- s })
	require.NoError(t, err)
	defer ln2.Close()
	client, err := tr.Dial(context.Background(), addr)
	require.NoError(t, err)
	defer client.Close()
	server2 := soon(t, again)
	defer server2.Close()
	require.NoError(t, client.Send(cluster.Ack{LSN: 2}))
	m, err = server2.Recv()
	require.NoError(t, err)
	require.Equal(t, cluster.Ack{LSN: 2}, m)
}

// canonState is the state of a manager as sorted strings, in the form two
// replicas of one shard must agree on.  Export emits no acquire or extend
// idempotency record, so they are not part of it.
func canonState(t testing.TB, m *memory.Manager) []string {
	t.Helper()
	if m == nil {
		return nil
	}
	var recs []memory.Record
	m.Freeze(func() {
		m.Export(func(r memory.Record) { recs = append(recs, r) })
	})
	var out []string
	for _, r := range recs {
		switch r.Kind {
		case memory.RecSet:
			def, err := json.Marshal(r.Set)
			require.NoError(t, err)
			out = append(out, fmt.Sprintf("set %d %s", r.SetID, def))
		case memory.RecGrant:
			out = append(out, fmt.Sprintf("lease %v set %d exp %d req %d granted %d", r.Seqs, r.SetID, r.ExpiresAtMS, r.Requested, r.Granted))
		case memory.RecCell:
			if r.Value != 0 {
				out = append(out, fmt.Sprintf("cell %x.%x %d", r.KeyA, r.KeyB, r.Value))
			}
		}
	}
	sort.Strings(out)
	return out
}

func TestNodesReplicateOverTCP(t *testing.T) {
	const ackTimeout = 2 * time.Second
	names := []string{"a", "b", "c"}
	co := cluster.NewMemCoordinator(20*time.Millisecond, ackTimeout)
	t.Cleanup(func() { _ = co.Close() })
	tr := New()
	nodes := map[string]*cluster.Node{}
	for _, name := range names {
		// the listener starts first because the node needs the real port for
		// the address it registers.
		mux := cluster.NewMux()
		ln, err := tr.Listen("127.0.0.1:0", mux.Accept)
		require.NoError(t, err)
		node, err := cluster.NewNode(cluster.Config{
			Name:              name,
			Addr:              ln.(*Listener).Addr().String(),
			Transport:         tr,
			Coordinator:       co.Node(name),
			Mux:               mux,
			AckTimeout:        ackTimeout,
			HeartbeatInterval: 20 * time.Millisecond,
			DialBackoff:       5 * time.Millisecond,
		})
		require.NoError(t, err)
		nodes[name] = node
		t.Cleanup(func() {
			_ = node.Close()
			_ = ln.Close()
		})
	}
	ctx := context.Background()
	require.NoError(t, co.Node("test").Propose(ctx, cluster.Init{
		Shards: 1,
		RF:     3,
		Nodes:  names,
	}))

	// the shard is ready when its primary is open and both followers are in
	// the in-sync set.
	var primary *memory.Manager
	var row cluster.ShardRow
	require.Eventually(t, func() bool {
		tbl, _ := co.Node("test").Table()
		if len(tbl.Shards) != 1 || len(tbl.Shards[0].InSync) != 3 {
			return false
		}
		row = tbl.Shards[0]
		mgr, err := nodes[row.Primary].Primary(0)
		primary = mgr
		return err == nil
	}, 15*time.Second, 5*time.Millisecond)

	account, env, fn := uuid.New(), uuid.New(), uuid.New()
	for i := range 20 {
		idem := fmt.Sprintf("grant-%d", i)
		resp, err := primary.Acquire(ctx, &constraintapi.CapacityAcquireRequest{
			IdempotencyKey: idem + "-acquire",
			AccountID:      account,
			EnvID:          env,
			FunctionID:     fn,
			Configuration: constraintapi.ConstraintConfig{
				FunctionVersion: 1,
				Concurrency: constraintapi.ConcurrencyConfig{
					FunctionConcurrency: 100,
				},
			},
			Constraints: []constraintapi.ConstraintItem{
				{
					Kind: constraintapi.ConstraintKindConcurrency,
					Concurrency: &constraintapi.ConcurrencyConstraint{
						Mode:  enums.ConcurrencyModeStep,
						Scope: enums.ConcurrencyScopeFn,
					},
				},
			},
			Amount:               1,
			LeaseIdempotencyKeys: []string{idem},
			LeaseRunIDs:          map[string]ulid.ULID{},
			CurrentTime:          time.Now(),
			Duration:             30 * time.Second,
			MaximumLifetime:      time.Hour,
			Source: constraintapi.LeaseSource{
				Service:  constraintapi.ServiceExecutor,
				Location: constraintapi.CallerLocationItemLease,
			},
			CommitLevel: constraintapi.CommitLevelAll,
		})
		require.NoError(t, err)
		require.Len(t, resp.Leases, 1)
	}

	want := canonState(t, nodes[row.Primary].Replica(0))
	require.Len(t, want, 22, "one set, twenty leases and one usage counter")
	for _, name := range row.Replicas {
		if name == row.Primary {
			continue
		}
		require.Eventually(t, func() bool {
			return slices.Equal(want, canonState(t, nodes[name].Replica(0)))
		}, 5*time.Second, 5*time.Millisecond, "follower %s does not match the primary", name)
	}
}

// BenchmarkStreamBatches sends batches of records over loopback the way a
// primary and a follower do.  the sender encodes each batch once and the
// receiver decodes it into a buffer it uses again.
func BenchmarkStreamBatches(b *testing.B) {
	client, server := connect(b)
	recs := mixedBatch(rand.New(rand.NewSource(6)), benchBatch)
	done := make(chan error, 1)
	b.ReportAllocs()
	b.ResetTimer()
	go func() {
		var buf []memory.Record
		for range b.N {
			m, err := server.Recv()
			if err == nil {
				buf, err = cluster.DecodeRecords(buf[:0], m.(cluster.Batch).Data)
			}
			if err == nil && len(buf) != benchBatch {
				err = fmt.Errorf("got a batch of %d records", len(buf))
			}
			if err != nil {
				done <- err
				return
			}
		}
		done <- nil
	}()
	var scratch []byte
	for range b.N {
		scratch = cluster.AppendRecords(scratch[:0], recs)
		err := client.Send(cluster.Batch{
			Term:     1,
			FirstLSN: 1,
			Count:    benchBatch,
			Data:     append([]byte(nil), scratch...),
		})
		if err != nil {
			b.Fatal(err)
		}
	}
	if err := <-done; err != nil {
		b.Fatal(err)
	}
	b.ReportMetric(float64(b.N*benchBatch)/b.Elapsed().Seconds(), "records/s")
}

const benchBatch = 1000

// mixedBatch is n records in the mix one acquire and one release produce.
// each lease has a grant, a take and two TAT states.
func mixedBatch(rng *rand.Rand, n int) []memory.Record {
	now := time.Now().UnixMilli()
	recs := make([]memory.Record, 0, n)
	for i := 0; len(recs) < n; i++ {
		seq := uint64(i%16)<<44 | uint64(1_000_000+i)
		tat := memory.Record{
			Kind:        memory.RecTAT,
			KeyA:        rng.Uint64(),
			KeyB:        rng.Uint64(),
			TAT:         float64(now) * 1e6,
			ExpiresAtMS: now + 60_000,
			Version:     uint64(now) << 20,
		}
		recs = append(recs, tat, memory.Record{
			Kind:            memory.RecGrant,
			SetID:           uint64(rng.Intn(5000)),
			Seqs:            []uint64{seq},
			ExpiresAtMS:     now + 30_000,
			Requested:       1,
			Granted:         1,
			MaximumLifetime: time.Hour,
			Source: constraintapi.LeaseSource{
				Service:  constraintapi.ServiceExecutor,
				Location: constraintapi.CallerLocationItemLease,
			},
			KeyA:  rng.Uint64(),
			Value: now + 5_000,
		}, tat, memory.Record{
			Kind: memory.RecTake,
			Seq:  seq,
		})
	}
	return recs[:n]
}

func TestListenerMaxConns(t *testing.T) {
	tr := &Transport{MaxConns: 2}
	accepted := make(chan cluster.Stream, 4)
	ln, err := tr.Listen("127.0.0.1:0", func(s cluster.Stream) {
		accepted <- s
	})
	require.NoError(t, err)
	defer ln.Close()
	addr := ln.(*Listener).Addr().String()

	c1, err := tr.Dial(context.Background(), addr)
	require.NoError(t, err)
	defer c1.Close()
	s1 := soon(t, accepted)
	defer s1.Close()

	c2, err := tr.Dial(context.Background(), addr)
	require.NoError(t, err)
	defer c2.Close()
	s2 := soon(t, accepted)
	defer s2.Close()

	// Third concurrent connection exceeds MaxConns=2 and is closed immediately.
	c3, err := tr.Dial(context.Background(), addr)
	require.NoError(t, err)
	defer c3.Close()
	_, err = c3.Recv()
	require.Error(t, err)

	// Closing one accepted stream frees a slot for a new connection.
	require.NoError(t, s1.Close())
	require.Eventually(t, func() bool {
		return ln.(*Listener).active.Load() == 1
	}, 2*time.Second, 5*time.Millisecond)

	c4, err := tr.Dial(context.Background(), addr)
	require.NoError(t, err)
	defer c4.Close()
	s4 := soon(t, accepted)
	defer s4.Close()
	require.NoError(t, c4.Send(cluster.Ack{LSN: 42}))
	m, err := s4.Recv()
	require.NoError(t, err)
	require.Equal(t, cluster.Ack{LSN: 42}, m)
}

func TestMuxHandshakeTimeoutClosesIdleTCPConn(t *testing.T) {
	tr := New()
	mux := cluster.NewMux()
	mux.HandshakeTimeout = 100 * time.Millisecond
	ln, err := tr.Listen("127.0.0.1:0", mux.Accept)
	require.NoError(t, err)
	defer ln.Close()

	// Connect and send nothing (port-scan / idle client).
	conn, err := net.Dial("tcp", ln.(*Listener).Addr().String())
	require.NoError(t, err)
	defer conn.Close()

	_ = conn.SetReadDeadline(time.Now().Add(2 * time.Second))
	buf := make([]byte, 1)
	_, err = conn.Read(buf)
	require.Error(t, err, "idle connection should be closed by mux handshake timeout")
}

func TestStreamWriteTimeout(t *testing.T) {
	tr := &Transport{WriteTimeout: 100 * time.Millisecond}
	accepted := make(chan cluster.Stream, 1)
	ln, err := tr.Listen("127.0.0.1:0", func(s cluster.Stream) {
		accepted <- s
	})
	require.NoError(t, err)
	defer ln.Close()

	client, err := tr.Dial(context.Background(), ln.(*Listener).Addr().String())
	require.NoError(t, err)
	defer client.Close()
	server := soon(t, accepted)
	defer server.Close()

	// Peer never reads; Send fills socket buffers and must fail with a write
	// timeout instead of blocking forever.
	batch := cluster.Batch{
		Count: benchBatch,
		Data:  cluster.AppendRecords(nil, mixedBatch(rand.New(rand.NewSource(9)), benchBatch)),
	}
	done := make(chan error, 1)
	go func() {
		for {
			if err := client.Send(batch); err != nil {
				done <- err
				return
			}
		}
	}()
	select {
	case err := <-done:
		require.ErrorIs(t, err, cluster.ErrStreamBroken)
	case <-time.After(5 * time.Second):
		t.Fatal("Send blocked past WriteTimeout")
	}
}

// generateTestPKI creates an ephemeral CA and leaf certificate signed by that
// CA with the given DNS SANs (and no IP SANs, so tests verify ServerName
// verification when dialing 127.0.0.1).
func generateTestPKI(t testing.TB, dnsNames ...string) (caPEM, certPEM, keyPEM []byte) {
	t.Helper()
	caKey, err := ecdsa.GenerateKey(elliptic.P256(), cryptorand.Reader)
	require.NoError(t, err)
	caTmpl := &x509.Certificate{
		SerialNumber:          big.NewInt(1),
		Subject:               pkix.Name{CommonName: "test-ca"},
		NotBefore:             time.Now().Add(-time.Hour),
		NotAfter:              time.Now().Add(time.Hour),
		KeyUsage:              x509.KeyUsageCertSign | x509.KeyUsageCRLSign,
		BasicConstraintsValid: true,
		IsCA:                  true,
	}
	caDER, err := x509.CreateCertificate(cryptorand.Reader, caTmpl, caTmpl, &caKey.PublicKey, caKey)
	require.NoError(t, err)
	caCert, err := x509.ParseCertificate(caDER)
	require.NoError(t, err)

	leafKey, err := ecdsa.GenerateKey(elliptic.P256(), cryptorand.Reader)
	require.NoError(t, err)
	leafTmpl := &x509.Certificate{
		SerialNumber: big.NewInt(2),
		Subject:      pkix.Name{CommonName: dnsNames[0]},
		DNSNames:     dnsNames,
		NotBefore:    time.Now().Add(-time.Hour),
		NotAfter:     time.Now().Add(time.Hour),
		KeyUsage:     x509.KeyUsageDigitalSignature,
		ExtKeyUsage:  []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth, x509.ExtKeyUsageClientAuth},
	}
	leafDER, err := x509.CreateCertificate(cryptorand.Reader, leafTmpl, caCert, &leafKey.PublicKey, caKey)
	require.NoError(t, err)
	leafKeyDER, err := x509.MarshalECPrivateKey(leafKey)
	require.NoError(t, err)

	caPEM = pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: caDER})
	certPEM = pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: leafDER})
	keyPEM = pem.EncodeToMemory(&pem.Block{Type: "EC PRIVATE KEY", Bytes: leafKeyDER})
	return caPEM, certPEM, keyPEM
}

func TestTransportTLS(t *testing.T) {
	caPEM, certPEM, keyPEM := generateTestPKI(t, "constraint-store")
	otherCAPEM, _, _ := generateTestPKI(t, "constraint-store")

	serverTLS, clientTLS, err := PeerTLSFromPEM(certPEM, keyPEM, caPEM, "constraint-store")
	require.NoError(t, err)

	serverTr := &Transport{ServerTLS: serverTLS}
	accepted := make(chan cluster.Stream, 4)
	ln, err := serverTr.Listen("127.0.0.1:0", func(s cluster.Stream) {
		accepted <- s
	})
	require.NoError(t, err)
	defer ln.Close()
	addr := ln.(*Listener).Addr().String()

	// Valid CA + matching ServerName succeeds when dialing 127.0.0.1.
	clientTr := &Transport{ClientTLS: clientTLS}
	c, err := clientTr.Dial(context.Background(), addr)
	require.NoError(t, err)
	defer c.Close()
	s := soon(t, accepted)
	defer s.Close()

	require.NoError(t, c.Send(cluster.Ack{LSN: 77}))
	m, err := s.Recv()
	require.NoError(t, err)
	require.Equal(t, cluster.Ack{LSN: 77}, m)

	// File-based constructors also work.
	dir := t.TempDir()
	certFile := filepath.Join(dir, "cert.pem")
	keyFile := filepath.Join(dir, "key.pem")
	caFile := filepath.Join(dir, "ca.pem")
	require.NoError(t, os.WriteFile(certFile, certPEM, 0o600))
	require.NoError(t, os.WriteFile(keyFile, keyPEM, 0o600))
	require.NoError(t, os.WriteFile(caFile, caPEM, 0o600))

	fileSrvTLS, err := ServerTLSFromFiles(certFile, keyFile)
	require.NoError(t, err)
	fileCliTLS, err := ClientTLSFromCAFile(caFile, "constraint-store")
	require.NoError(t, err)

	fileAccepted := make(chan cluster.Stream, 1)
	fileLn, err := (&Transport{ServerTLS: fileSrvTLS}).Listen("127.0.0.1:0", func(st cluster.Stream) {
		fileAccepted <- st
	})
	require.NoError(t, err)
	defer fileLn.Close()
	fc, err := (&Transport{ClientTLS: fileCliTLS}).Dial(context.Background(), fileLn.(*Listener).Addr().String())
	require.NoError(t, err)
	defer fc.Close()
	fs := soon(t, fileAccepted)
	defer fs.Close()
	require.NoError(t, fc.Send(cluster.Ack{LSN: 88}))
	m, err = fs.Recv()
	require.NoError(t, err)
	require.Equal(t, cluster.Ack{LSN: 88}, m)

	// Untrusted CA is rejected.
	untrustedTLS, err := ClientTLSFromCA(otherCAPEM, "constraint-store")
	require.NoError(t, err)
	_, err = (&Transport{ClientTLS: untrustedTLS}).Dial(context.Background(), addr)
	require.ErrorIs(t, err, cluster.ErrDialRefused)

	// Wrong ServerName is rejected.
	wrongNameTLS, err := ClientTLSFromCA(caPEM, "wrong-name")
	require.NoError(t, err)
	_, err = (&Transport{ClientTLS: wrongNameTLS}).Dial(context.Background(), addr)
	require.ErrorIs(t, err, cluster.ErrDialRefused)
}

func TestTransportPasswordAuth(t *testing.T) {
	serverTr := &Transport{
		Password:          "new-secret",
		AcceptedPasswords: []string{"old-secret"},
	}
	accepted := make(chan cluster.Stream, 4)
	ln, err := serverTr.Listen("127.0.0.1:0", func(s cluster.Stream) {
		accepted <- s
	})
	require.NoError(t, err)
	defer ln.Close()
	addr := ln.(*Listener).Addr().String()

	// Primary password succeeds.
	c1, err := (&Transport{Password: "new-secret"}).Dial(context.Background(), addr)
	require.NoError(t, err)
	defer c1.Close()
	s1 := soon(t, accepted)
	defer s1.Close()
	require.NoError(t, c1.Send(cluster.Ack{LSN: 1}))
	m, err := s1.Recv()
	require.NoError(t, err)
	require.Equal(t, cluster.Ack{LSN: 1}, m)

	// Rotated password in AcceptedPasswords also succeeds.
	c2, err := (&Transport{Password: "old-secret"}).Dial(context.Background(), addr)
	require.NoError(t, err)
	defer c2.Close()
	s2 := soon(t, accepted)
	defer s2.Close()
	require.NoError(t, c2.Send(cluster.Ack{LSN: 2}))
	m, err = s2.Recv()
	require.NoError(t, err)
	require.Equal(t, cluster.Ack{LSN: 2}, m)

	// Wrong password fails with ErrAuthFailed + ErrDialRefused.
	_, err = (&Transport{Password: "wrong-secret"}).Dial(context.Background(), addr)
	require.ErrorIs(t, err, ErrAuthFailed)
	require.ErrorIs(t, err, cluster.ErrDialRefused)

	// Missing password: client sends a normal frame, server rejects and closes.
	cNoAuth, err := New().Dial(context.Background(), addr)
	require.NoError(t, err)
	defer cNoAuth.Close()
	_ = cNoAuth.Send(cluster.Ack{LSN: 3})
	_, err = cNoAuth.Recv()
	require.Error(t, err)
}

func TestTransportTLSAndPassword(t *testing.T) {
	caPEM, certPEM, keyPEM := generateTestPKI(t, "constraint-store")
	serverTLS, clientTLS, err := PeerTLSFromPEM(certPEM, keyPEM, caPEM, "constraint-store")
	require.NoError(t, err)

	serverTr := &Transport{
		ServerTLS: serverTLS,
		Password:  "top-secret",
	}
	accepted := make(chan cluster.Stream, 4)
	ln, err := serverTr.Listen("127.0.0.1:0", func(s cluster.Stream) {
		accepted <- s
	})
	require.NoError(t, err)
	defer ln.Close()
	addr := ln.(*Listener).Addr().String()

	// Both TLS and password match.
	c, err := (&Transport{ClientTLS: clientTLS, Password: "top-secret"}).Dial(context.Background(), addr)
	require.NoError(t, err)
	defer c.Close()
	s := soon(t, accepted)
	defer s.Close()
	require.NoError(t, c.Send(cluster.Ack{LSN: 99}))
	m, err := s.Recv()
	require.NoError(t, err)
	require.Equal(t, cluster.Ack{LSN: 99}, m)

	// Valid TLS + wrong password fails.
	_, err = (&Transport{ClientTLS: clientTLS, Password: "bad"}).Dial(context.Background(), addr)
	require.ErrorIs(t, err, ErrAuthFailed)
	require.ErrorIs(t, err, cluster.ErrDialRefused)
}

func TestTransportLoopbackOnly(t *testing.T) {
	// LoopbackOnly explicitly allows zero TLS and zero password.
	tr := &Transport{LoopbackOnly: true}

	for _, bad := range []string{"0.0.0.0:0", ":0", "[::]:0", "192.0.2.1:9000", "example.com:9000"} {
		_, err := tr.Listen(bad, func(cluster.Stream) {})
		require.ErrorIs(t, err, ErrLoopbackOnly, "Listen(%q) should fail", bad)
	}

	for _, bad := range []string{"192.0.2.1:9000", "example.com:9000", "0.0.0.0:9000"} {
		_, err := tr.Dial(context.Background(), bad)
		require.ErrorIs(t, err, ErrLoopbackOnly, "Dial(%q) should fail", bad)
		require.ErrorIs(t, err, cluster.ErrDialRefused, "Dial(%q) should wrap ErrDialRefused", bad)
	}

	accepted := make(chan cluster.Stream, 1)
	ln, err := tr.Listen("127.0.0.1:0", func(s cluster.Stream) {
		accepted <- s
	})
	require.NoError(t, err)
	defer ln.Close()

	c, err := tr.Dial(context.Background(), ln.(*Listener).Addr().String())
	require.NoError(t, err)
	defer c.Close()
	s := soon(t, accepted)
	defer s.Close()
	require.NoError(t, c.Send(cluster.Ack{LSN: 123}))
	m, err := s.Recv()
	require.NoError(t, err)
	require.Equal(t, cluster.Ack{LSN: 123}, m)
}

type countingDeadlineConn struct {
	net.Conn
	writeDeadlines atomic.Int64
}

func (c *countingDeadlineConn) SetWriteDeadline(t time.Time) error {
	c.writeDeadlines.Add(1)
	return c.Conn.SetWriteDeadline(t)
}

func TestStreamWriteDeadlineThrottled(t *testing.T) {
	c1, c2 := net.Pipe()
	defer c1.Close()
	defer c2.Close()

	wrapped := &countingDeadlineConn{Conn: c1}
	sender := newStream(wrapped, 80*time.Millisecond, 0, nil)
	receiver := newStream(c2, 80*time.Millisecond, 0, nil)

	const burst = 25
	done := make(chan struct{})
	go func() {
		defer close(done)
		for range burst + 1 {
			_, _ = receiver.Recv()
		}
	}()

	// Rapid burst within writeTimeout/4 (20ms) should only set the deadline once.
	for i := range burst {
		require.NoError(t, sender.Send(cluster.Ack{LSN: uint64(i + 1)}))
	}
	require.Equal(t, int64(1), wrapped.writeDeadlines.Load(), "rapid sends must throttle SetWriteDeadline")

	// After writeTimeout/4 elapses, the next Send refreshes the write deadline.
	time.Sleep(25 * time.Millisecond)
	require.NoError(t, sender.Send(cluster.Ack{LSN: burst + 1}))
	require.Equal(t, int64(2), wrapped.writeDeadlines.Load(), "send after writeTimeout/4 must refresh SetWriteDeadline")
	<-done
}
