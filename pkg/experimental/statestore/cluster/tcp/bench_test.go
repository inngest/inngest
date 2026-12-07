package tcp

import (
	"context"
	"slices"
	"sync"
	"testing"
	"time"
)

func BenchmarkTCPControlParallel(b *testing.B) {
	srv := New(Config{})
	addr, err := srv.Listen("127.0.0.1:0", func(ctx context.Context, msgID uint8, payload []byte) (uint8, []byte, error) {
		return msgID, payload, nil
	})
	if err != nil {
		b.Fatalf("Listen: %v", err)
	}
	defer func() { _ = srv.Close() }()

	cli := New(Config{
		ControlStreamsPerNode: DefaultControlStreamsPerNode,
	})
	defer func() { _ = cli.Close() }()

	payload := make([]byte, 256)
	for i := range payload {
		payload[i] = byte(i)
	}

	ctx := context.Background()
	for i := 0; i < DefaultControlStreamsPerNode*2; i++ {
		if _, _, err := cli.Call(ctx, addr, 1, payload); err != nil {
			b.Fatalf("warmup: %v", err)
		}
	}

	var (
		mu      sync.Mutex
		samples []time.Duration
	)

	b.ReportAllocs()
	b.SetBytes(int64(len(payload) * 2))
	b.ResetTimer()
	start := time.Now()

	b.RunParallel(func(pb *testing.PB) {
		local := make([]time.Duration, 0, 1024)
		for pb.Next() {
			t0 := time.Now()
			if _, _, callErr := cli.Call(ctx, addr, 1, payload); callErr != nil {
				b.Error(callErr)
				return
			}
			if len(local) < 8192 {
				local = append(local, time.Since(t0))
			}
		}
		mu.Lock()
		samples = append(samples, local...)
		mu.Unlock()
	})

	elapsed := time.Since(start)
	b.StopTimer()

	b.ReportMetric(float64(b.N)/elapsed.Seconds(), "ops/s")
	if len(samples) > 0 {
		slices.Sort(samples)
		p99 := samples[(len(samples)*99)/100]
		b.ReportMetric(float64(p99.Microseconds()), "p99-us")
	}
}

func BenchmarkTCPBulk16MB(b *testing.B) {
	const bulkSize = 16 << 20

	srv := New(Config{})
	addr, err := srv.Listen("127.0.0.1:0", func(ctx context.Context, msgID uint8, payload []byte) (uint8, []byte, error) {
		// Acknowledge receipt with a tiny response to measure one-way 16 MiB transfer throughput.
		return msgID, nil, nil
	})
	if err != nil {
		b.Fatalf("Listen: %v", err)
	}
	defer func() { _ = srv.Close() }()

	cli := New(Config{
		BulkStreamsPerNode: DefaultBulkStreamsPerNode,
	})
	defer func() { _ = cli.Close() }()

	payload := make([]byte, bulkSize)
	for i := range payload {
		payload[i] = byte(i)
	}

	ctx := context.Background()
	if _, _, err := cli.CallBulk(ctx, addr, 2, payload); err != nil {
		b.Fatalf("warmup: %v", err)
	}

	samples := make([]time.Duration, 0, 256)

	b.ReportAllocs()
	b.SetBytes(int64(bulkSize))
	b.ResetTimer()
	start := time.Now()

	for i := 0; i < b.N; i++ {
		t0 := time.Now()
		if _, _, err := cli.CallBulk(ctx, addr, 2, payload); err != nil {
			b.Fatalf("CallBulk: %v", err)
		}
		samples = append(samples, time.Since(t0))
	}

	elapsed := time.Since(start)
	b.StopTimer()

	b.ReportMetric(float64(b.N)/elapsed.Seconds(), "ops/s")
	if len(samples) > 0 {
		slices.Sort(samples)
		p99 := samples[(len(samples)*99)/100]
		b.ReportMetric(float64(p99.Microseconds())/1000.0, "p99-ms")
	}
}

func BenchmarkTCPBulk16MBDownloadPooled(b *testing.B) {
	const bulkSize = 16 << 20

	payload := make([]byte, bulkSize)
	for i := range payload {
		payload[i] = byte(i)
	}

	srv := New(Config{})
	addr, err := srv.Listen("127.0.0.1:0", func(ctx context.Context, msgID uint8, _ []byte) (uint8, []byte, error) {
		return msgID, payload, nil
	})
	if err != nil {
		b.Fatalf("Listen: %v", err)
	}
	defer func() { _ = srv.Close() }()

	cli := New(Config{
		BulkStreamsPerNode: DefaultBulkStreamsPerNode,
	})
	defer func() { _ = cli.Close() }()

	ctx := context.Background()
	_, _, rel, err := cli.CallBulkPooled(ctx, addr, 2, []byte("get"))
	if err != nil {
		b.Fatalf("warmup: %v", err)
	}
	rel()

	samples := make([]time.Duration, 0, 256)

	b.ReportAllocs()
	b.SetBytes(int64(bulkSize))
	b.ResetTimer()
	start := time.Now()

	for i := 0; i < b.N; i++ {
		t0 := time.Now()
		_, resp, release, err := cli.CallBulkPooled(ctx, addr, 2, []byte("get"))
		if err != nil {
			b.Fatalf("CallBulkPooled: %v", err)
		}
		if len(resp) != bulkSize {
			release()
			b.Fatalf("unexpected len %d", len(resp))
		}
		release()
		samples = append(samples, time.Since(t0))
	}

	elapsed := time.Since(start)
	b.StopTimer()

	b.ReportMetric(float64(b.N)/elapsed.Seconds(), "ops/s")
	if len(samples) > 0 {
		slices.Sort(samples)
		p99 := samples[(len(samples)*99)/100]
		b.ReportMetric(float64(p99.Microseconds())/1000.0, "p99-ms")
	}
}
