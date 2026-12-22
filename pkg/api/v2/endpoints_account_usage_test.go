package apiv2

import (
	"net/http"
	"net/http/httptest"
	"testing"

	apiv2 "github.com/inngest/inngest/proto/gen/api/v2"
	"github.com/stretchr/testify/require"
)

func TestHTTPGateway_GetAccountUsageCloudOnly(t *testing.T) {
	handler, err := newTestHTTPHandler(t.Context(), ServiceOptions{}, HTTPHandlerOptions{})
	require.NoError(t, err)

	for path, message := range map[string]string{
		"/v2/account/usage":             "Account usage is only available in Inngest Cloud. Run: inngest api --prod get-account-usage",
		"/v2/account/compute-allowance": "The compute allowance is only available in Inngest Cloud. Run: inngest api --prod get-compute-allowance",
	} {
		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, path, nil))
		require.Equal(t, http.StatusNotImplemented, rec.Code, rec.Body.String())
		require.JSONEq(t, `{"errors":[{"code":"not_implemented","message":"`+message+`"}]}`, rec.Body.String())
	}
}

func TestHTTPGateway_GetAccountUsageRateLimited(t *testing.T) {
	for path, tc := range map[string]struct{ method, message string }{
		"/v2/account/usage":             {apiv2.V2_GetAccountUsage_FullMethodName, "API rate limit exceeded. The request was rejected and no account usage was fetched."},
		"/v2/account/compute-allowance": {apiv2.V2_GetComputeAllowance_FullMethodName, "API rate limit exceeded. The request was rejected and no compute allowance was fetched."},
	} {
		limiter := &testEventRateLimiter{limited: true}
		handler, err := newTestHTTPHandler(t.Context(), ServiceOptions{RateLimitProvider: limiter}, HTTPHandlerOptions{})
		require.NoError(t, err)
		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, path, nil))
		require.Equal(t, http.StatusTooManyRequests, rec.Code, rec.Body.String())
		require.Equal(t, tc.method, limiter.method)
		require.JSONEq(t, `{"errors":[{"code":"rate_limited","message":"`+tc.message+`"}]}`, rec.Body.String())
	}
}
