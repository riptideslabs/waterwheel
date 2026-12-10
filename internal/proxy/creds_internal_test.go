// SPDX-License-Identifier: Apache-2.0

package proxy

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"net/http"
	"slices"
	"strings"
	"testing"
	"time"

	sdkmetric "go.opentelemetry.io/otel/sdk/metric"
	"go.opentelemetry.io/otel/sdk/metric/metricdata"

	"go.riptides.io/waterwheel/api/v1alpha1"
	"go.riptides.io/waterwheel/internal/bindings"
)

const supportNamespace = "support"

var (
	errTimeout = errors.New("dial tcp: i/o timeout")
	errDenied  = errors.New("status 401: invalid_grant")
)

// reports collects the reasons of a credentials' reports.
func reports(t *testing.T) (*credentials, *[]string) {
	t.Helper()

	b := bindings.Binding{
		Namespace: supportNamespace, Name: "support-bot-anthropic",
		Provider: v1alpha1.CredentialSourceSpec{Anthropic: &v1alpha1.AnthropicWIFCredentialProvider{}},
	}

	var got []string

	c := newCredentials(nil, b, nil, slog.New(slog.DiscardHandler), func(r bindings.Report) {
		if r.Binding != "support/support-bot-anthropic" {
			t.Errorf("report about %q", r.Binding)
		}

		got = append(got, r.Reason)
	}, nil)

	return c, &got
}

func TestCredentialsReportChanges(t *testing.T) {
	t.Parallel()

	c, got := reports(t)
	expiry := time.Now().Add(time.Hour)

	c.fail(t.Context(), errTimeout) // held back: it may fix itself
	c.set(t.Context(), "tok-1", expiry)
	c.set(t.Context(), "tok-2", expiry) // a refresh
	c.fail(t.Context(), errTimeout)
	c.fail(t.Context(), errTimeout) // the same failure again
	c.fail(t.Context(), errDenied)
	c.set(t.Context(), "tok-3", expiry)

	want := []string{
		bindings.ReasonCredentialIssued,
		bindings.ReasonTokenExchangeFailed,
		bindings.ReasonTokenExchangeFailed,
		bindings.ReasonCredentialIssued,
	}
	if !slices.Equal(*got, want) {
		t.Errorf("reports %v; want %v", *got, want)
	}
}

func TestCredentialsReportFirstFailure(t *testing.T) {
	t.Parallel()

	// A denied exchange won't fix itself, so it's reported right away.
	denied, got := reports(t)
	denied.fail(t.Context(), errDenied)

	if len(*got) != 1 {
		t.Errorf("denied: reports %v", *got)
	}

	// Other failures are reported once they last.
	lasting, got := reports(t)
	lasting.started = time.Now().Add(-reportGrace)
	lasting.fail(t.Context(), errTimeout)

	if len(*got) != 1 {
		t.Errorf("lasting: reports %v", *got)
	}
}

// TestCredentialsCancelled: an exchange that fails because its route goes
// away isn't a failure to report.
func TestCredentialsCancelled(t *testing.T) {
	t.Parallel()

	c, got := reports(t)
	c.set(t.Context(), "tok-1", time.Now().Add(time.Hour))

	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	c.fail(ctx, context.Canceled)

	if want := []string{bindings.ReasonCredentialIssued}; !slices.Equal(*got, want) {
		t.Errorf("reports %v; want %v", *got, want)
	}
}

func TestDenied(t *testing.T) {
	t.Parallel()

	for msg, want := range map[string]bool{
		"could not exchange token: token endpoint returned status 404: 404 page not found":   true,
		"could not exchange token: token endpoint error 401: invalid_grant — invalid aud":    true,
		"failed to exchange ID token for STS token: googleapi: Error 400: Invalid value":     true,
		"googleapi: got HTTP response code 403 with body: denied":                            true,
		"ClientAssertionCredential authentication failed\nRESPONSE 400: 400 Bad Request":     true,
		"could not exchange token: token endpoint returned status 429: slow down":            false,
		"could not exchange token: token endpoint error 400: temporarily_unavailable — busy": false,
		"could not exchange token: token endpoint error 400: server_error — try again":       false,
		"could not exchange token: token endpoint returned status 503: service unavailable":  false,
		"dial tcp 10.96.0.10:443: i/o timeout":                                               false,
		"open /run/waterwheel-proxy/tokens/aud.token: no such file or directory":             false,
	} {
		if got := denied(errors.New(msg)); got != want { //nolint:err113 // test errors
			t.Errorf("denied(%q) = %v; want %v", msg, got, want)
		}
	}
}

// azureError is an exchange error the way tokenex passes on Azure SDK errors.
func azureError(status int, code, desc, traceID string) error {
	return fmt.Errorf("failed to retrieve credentials: ClientAssertionCredential authentication failed. \n"+ //nolint:err113 // test errors
		"POST https://login.microsoftonline.com/660ef1de-f447-4cf2-b1ba-1194e8f5b0fc/oauth2/v2.0/token\n"+
		"--------------------------------------------------------------------------------\n"+
		"RESPONSE %d: %d %s\n"+
		"--------------------------------------------------------------------------------\n"+
		"{\n  \"error\": %q,\n  \"error_description\": %q,\n  \"trace_id\": %q\n}\n"+
		"--------------------------------------------------------------------------------\n"+
		"To troubleshoot, visit https://aka.ms/azsdk/go/identity/troubleshoot#workload",
		status, status, http.StatusText(status), code,
		desc+"\r\nTrace ID: "+traceID+"\r\nCorrelation ID: 9a1c\r\nTimestamp: 2026-11-09 09:52:22Z", traceID)
}

func TestDescribeAzure(t *testing.T) {
	t.Parallel()

	got := describe(azureError(http.StatusBadRequest, "invalid_client",
		"AADSTS700016: Application with identifier 'support-bot' was not found in the directory 'Riptides'.", "3f0b"))

	want := "failed to retrieve credentials: ClientAssertionCredential authentication failed: status 400: " +
		"invalid_client — AADSTS700016: Application with identifier 'support-bot' was not found in the directory 'Riptides'."
	if got != want {
		t.Errorf("describe() =\n%s\nwant\n%s", got, want)
	}
}

// TestDescribeOneLine: tokenex's one-line errors keep their OAuth error,
// without Entra ID's request IDs.
func TestDescribeOneLine(t *testing.T) {
	t.Parallel()

	for msg, want := range map[string]string{
		"could not exchange token: token endpoint error 400: invalid_grant — AADSTS70021: No matching federated identity " +
			"record found for presented assertion. Trace ID: 5d2c8e1a-0b7f-4c3e-9a21-6f4d3b2e1c00 Correlation ID: " +
			"a41f0c2e-7d3b-4e8a-b5c6-2f1e0d9c8b7a Timestamp: 2026-11-09 10:14:03Z": "could not exchange token: token endpoint " +
			"error 400: invalid_grant — AADSTS70021: No matching federated identity record found for presented assertion.",
		"could not exchange token: context deadline exceeded":                           "could not exchange token: context deadline exceeded",
		"could not exchange token: unexpected EOF\ngoroutine 1 [running]:\nmain.main()": "could not exchange token: unexpected EOF",
	} {
		if got := describe(errors.New(msg)); got != want { //nolint:err113 // test errors
			t.Errorf("describe(%q) =\n%s\nwant\n%s", msg, got, want)
		}
	}
}

// TestCredentialsReportAzureFailures: Azure failures share their first line,
// so the rest tells them apart; a new trace ID alone doesn't.
func TestCredentialsReportAzureFailures(t *testing.T) {
	t.Parallel()

	c, got := reports(t)
	c.started = time.Now().Add(-reportGrace)

	c.fail(t.Context(), azureError(http.StatusBadRequest, "invalid_client", "AADSTS700016: Application not found.", "3f0b"))
	c.fail(t.Context(), azureError(http.StatusBadRequest, "invalid_client", "AADSTS700016: Application not found.", "77c2"))
	c.fail(t.Context(), azureError(http.StatusUnauthorized, "invalid_grant", "AADSTS70021: No matching federated identity record.", "77c2"))

	want := []string{bindings.ReasonTokenExchangeFailed, bindings.ReasonTokenExchangeFailed}
	if !slices.Equal(*got, want) {
		t.Errorf("reports %v; want %v", *got, want)
	}
}

// Each exchange is counted, a refused one as such.
func TestExchangeMetrics(t *testing.T) {
	t.Parallel()

	reader := sdkmetric.NewManualReader()
	b := bindings.Binding{
		Namespace: supportNamespace, Name: "support-bot-anthropic",
		Provider: v1alpha1.CredentialSourceSpec{Anthropic: &v1alpha1.AnthropicWIFCredentialProvider{}},
	}
	c := newCredentials(nil, b, nil, slog.New(slog.DiscardHandler), nil,
		NewMetrics(sdkmetric.NewMeterProvider(sdkmetric.WithReader(reader))))

	c.set(t.Context(), "token", time.Now().Add(time.Hour))
	c.fail(t.Context(), errDenied)
	c.fail(t.Context(), errTimeout)

	var rm metricdata.ResourceMetrics
	if err := reader.Collect(t.Context(), &rm); err != nil {
		t.Fatal(err)
	}

	got := map[string]int64{}

	for _, sm := range rm.ScopeMetrics {
		for _, m := range sm.Metrics {
			if m.Name != "waterwheel.proxy.token_exchanges" {
				continue
			}

			sum, ok := m.Data.(metricdata.Sum[int64])
			if !ok {
				t.Fatalf("token_exchanges is a %T", m.Data)
			}

			for _, dp := range sum.DataPoints {
				kind, _ := dp.Attributes.Value("error.type")
				if p, _ := dp.Attributes.Value("waterwheel.provider"); p.AsString() != "anthropic" {
					t.Errorf("provider %q", p.AsString())
				}

				got[kind.AsString()] += dp.Value
			}
		}
	}

	want := map[string]int64{"": 1, "refused": 1, other: 1}
	if !maps.Equal(got, want) {
		t.Errorf("exchanges by error.type %v; want %v", got, want)
	}
}

// Logs show enough of a token to tell it from another, and nothing of one too
// short for that to be safe.
func TestRedact(t *testing.T) {
	t.Parallel()

	opaque := "5f4dcc3b5aa765d61d8327deb882cf99" // 32 characters
	if got := redact(opaque); strings.Contains(got, opaque[:4]) || strings.Contains(got, opaque[len(opaque)-4:]) {
		t.Errorf("redact(%d characters) = %q", len(opaque), got)
	}

	long := strings.Repeat("a", 8) + strings.Repeat("x", 100) + strings.Repeat("z", 4)
	if got := redact(long); got != "aaaaaaaa…zzzz" {
		t.Errorf("redact(long) = %q", got)
	}
}
