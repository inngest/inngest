package server

import (
	"testing"

	itrace "github.com/inngest/inngest/pkg/telemetry/trace"
	"github.com/stretchr/testify/require"
)

func TestSystemTracerOpts(t *testing.T) {
	const local = "localhost:8288"
	const collector = "collector:4318"
	for _, tt := range []struct {
		name                   string
		endpoint, path         string
		wantType               itrace.TracerType
		wantEndpoint, wantPath string
	}{
		{"default", "", "", itrace.TracerTypeNoop, "", ""},
		{"endpoint only", collector, "", itrace.TracerTypeOTLPHTTP, collector, "/dev/traces/system"},
		{"path only", "", "/custom", itrace.TracerTypeOTLPHTTP, local, "/custom"},
		{"endpoint and path", collector, "/custom", itrace.TracerTypeOTLPHTTP, collector, "/custom"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			opts := systemTracerOpts(local, tt.endpoint, tt.path)
			require.Equal(t, tt.wantType, opts.Type)
			require.Equal(t, tt.wantEndpoint, opts.TraceEndpoint)
			require.Equal(t, tt.wantPath, opts.TraceURLPath)
		})
	}
}
