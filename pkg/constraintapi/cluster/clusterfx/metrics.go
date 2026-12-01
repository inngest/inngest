package clusterfx

import (
	"context"
	"net/http"
	"time"

	"github.com/inngest/inngest/pkg/constraintapi/cluster/admin"
	"github.com/inngest/inngest/pkg/constraintapi/cluster/internal/storemetrics"
	"github.com/inngest/inngest/pkg/telemetry/metrics"
	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/common/expfmt"
)

// metricsEvery is how often the store sends its readiness metrics.
const metricsEvery = time.Second

// setupMeter makes the global meter provider send the metrics of the
// process where Config.Metrics says.  it returns nil when they go nowhere.
// it can run once in a process, because the Prometheus exporter registers
// with the default registry.
func setupMeter(kind string) (func(), error) {
	switch kind {
	case MetricsPrometheus:
		return metrics.MeterSetup(storemetrics.PkgName, metrics.MeterTypePrometheus)
	case MetricsOTLP:
		return metrics.MeterSetup(storemetrics.PkgName, metrics.MeterTypeOTLP)
	}
	return nil, nil
}

// metricsHandler serves every metric of g in the format the scraper asks
// for.
func metricsHandler(g prometheus.Gatherer) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		families, err := g.Gather()
		if err != nil && len(families) == 0 {
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}
		format := expfmt.Negotiate(r.Header)
		w.Header().Set("Content-Type", string(format))
		enc := expfmt.NewEncoder(w, format)
		for _, f := range families {
			if err := enc.Encode(f); err != nil {
				return
			}
		}
	})
}

// reportReady sends whether the node is ready and why not.  every reason
// gets a value, so the reason that stopped applying goes back to 0.
func (s *Store) reportReady(ctx context.Context) {
	if s.node == nil {
		return
	}
	reason, _ := s.readiness()
	ready := int64(0)
	if reason == admin.ReasonReady {
		ready = 1
	}
	metrics.GaugeConstraintStoreNodeReady(ctx, ready, metrics.GaugeOpt{
		PkgName: storemetrics.PkgName,
	})
	for _, r := range admin.UnreadyReasons {
		v := int64(0)
		if r == reason {
			v = 1
		}
		metrics.GaugeConstraintStoreNodeUnready(ctx, v, metrics.GaugeOpt{
			PkgName: storemetrics.PkgName,
			Tags:    map[string]any{"reason": string(r)},
		})
	}
}
