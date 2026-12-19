package clusterfx

import (
	"context"
	"net"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/inngest/inngest/pkg/logger"
	"github.com/stretchr/testify/require"
)

// TestReadyNamesMissingSeeds starts one node whose Join seeds include an
// address with no process and a name that does not resolve.  the node must
// stay not ready, and /ready must name both seeds.
func TestReadyNamesMissingSeeds(t *testing.T) {
	const srvSeed = "_statestore._tcp.cluster.local"
	const unresolved = "missing.cluster.local:9001"

	rpcAddr := reserveTCPAddr(t)
	deadAddr := reserveTCPAddr(t)
	var srvRecs []*net.SRV
	for _, addr := range []string{rpcAddr, deadAddr} {
		host, portStr, err := net.SplitHostPort(addr)
		require.NoError(t, err)
		port, err := strconv.Atoi(portStr)
		require.NoError(t, err)
		srvRecs = append(srvRecs, &net.SRV{
			Target:   host,
			Port:     uint16(port),
			Priority: 10,
			Weight:   10,
		})
	}
	resolver := &mockDNSResolver{
		hosts: map[string][]string{},
		srvs: map[string][]*net.SRV{
			srvSeed: srvRecs,
		},
	}

	s, err := New(Config{
		NodeID:            "seedless-1",
		Admission:         AdmissionConfig{DisableDiskAdmission: true},
		AZ:                "az-a",
		BindAddr:          rpcAddr,
		AdvertiseAddr:     rpcAddr,
		RaftAddr:          reserveTCPAddr(t),
		HTTPAddr:          "127.0.0.1:0",
		DataDir:           t.TempDir(),
		Join:              []string{srvSeed, unresolved},
		ShardCount:        6,
		IdemShardCount:    3,
		ReplicationFactor: 2,
		BootstrapExpect:   2,
		KeyTTL:            24 * time.Hour,
		Security: SecurityConfig{
			LoopbackOnly: true,
		},
		Tuning: TuningConfig{
			DNSResolver:       resolver,
			DiscoveryInterval: 40 * time.Millisecond,
			DiscoveryTimeout:  300 * time.Millisecond,
			ReportInterval:    60 * time.Millisecond,
			StepInterval:      100 * time.Millisecond,
			DrainTimeout:      5 * time.Second,
			EngineOpts:        testEngineOpts(),
			TuneRaft:          fastTestRaft,
		},
		Logger: logger.VoidLogger(),
	})
	require.NoError(t, err)
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	t.Cleanup(func() {
		stopCtx, stopCancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer stopCancel()
		s.CutDrain()
		_ = s.Stop(stopCtx)
	})
	require.NoError(t, s.Start(ctx))

	var code int
	var st HealthStatus
	require.Eventually(t, func() bool {
		code, st = fetchJSONStatus(t, "http://"+s.HTTPAddr()+"/ready")
		return slices.Contains(st.MissingSeeds, deadAddr) && slices.Contains(st.MissingSeeds, unresolved)
	}, 10*time.Second, 20*time.Millisecond, "/ready must name the seeds that did not answer")
	require.Equal(t, http.StatusServiceUnavailable, code)
	require.Equal(t, statusNotReady, st.Status)
	require.True(t, strings.Contains(st.Reason, deadAddr), "the reason must name the missing seed, got %q", st.Reason)
	require.False(t, s.RaftCoordinator().InCluster())
}
