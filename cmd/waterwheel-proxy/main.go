// SPDX-License-Identifier: Apache-2.0

// Command waterwheel-proxy is the per-pod sidecar. It is a CONNECT proxy that
// terminates TLS only for destinations the pod has a CredentialBinding for,
// exchanges the pod's identity (its projected service account token, or with
// SPIRE a JWT-SVID) for the provider's token with tokenex, and adds it to
// each request. Everything else passes through as a plain tunnel.
//
//	waterwheel-proxy                    run the proxy
//	waterwheel-proxy healthcheck        exit 0 if the proxy accepts connections
//	waterwheel-proxy token [audience]   print the claims of the pod's subject token
//	                                    for an audience: its projected token, or with
//	                                    SPIRE its JWT-SVID (default: the projected
//	                                    token for the controller)
package main

import (
	"cmp"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"strings"
	"syscall"
	"time"

	"github.com/spiffe/go-spiffe/v2/spiffeid"
	"github.com/spiffe/go-spiffe/v2/svid/jwtsvid"
	"github.com/spiffe/go-spiffe/v2/workloadapi"
	_ "golang.org/x/crypto/x509roots/fallback" // the image is FROM scratch

	"go.riptides.io/waterwheel/internal/bindings"
	"go.riptides.io/waterwheel/internal/proxy"
	"go.riptides.io/waterwheel/internal/telemetry"
	"go.riptides.io/waterwheel/internal/version"
)

var errNotJWT = errors.New("not a JWT")

func main() {
	var (
		listen     = flag.String("listen", "127.0.0.1:3128", "proxy address (HTTPS_PROXY)")
		controller = flag.String("controller", "waterwheel-controller.waterwheel-system.svc:8443", "bindings API of waterwheel-controller")
		tokens     = flag.String("token-dir", "/run/waterwheel-proxy/tokens", "projected service account tokens, one file per audience")
		bundle     = flag.String("ca-bundle-out", "/run/waterwheel-proxy/bundle/ca-bundle.crt", "where to write the combined CA bundle for the app")
		caKeyDir   = flag.String("ca-key-dir", "/run/waterwheel-proxy/ca-key", "where the pod CA's key is kept across sidecar restarts")
		source     = flag.String("identity-source", cmp.Or(os.Getenv("WATERWHEEL_IDENTITY_SOURCE"), "serviceAccountToken"),
			"the subject token: serviceAccountToken, or spire for JWT-SVIDs from SPIFFE_ENDPOINT_SOCKET")
	)
	flag.Parse()

	var err error

	switch flag.Arg(0) {
	case "":
		err = run(*listen, *controller, *tokens, *bundle, *caKeyDir, *source == "spire")
	case "healthcheck":
		err = healthcheck(*listen)
	case "token":
		if *source == "spire" && flag.Arg(1) != "" {
			err = printSVIDs(flag.Arg(1))
		} else {
			err = printToken(*tokens, cmp.Or(flag.Arg(1), "waterwheel-controller"))
		}
	default:
		err = fmt.Errorf("unknown command %q", flag.Arg(0))
	}

	if err != nil {
		fmt.Fprintln(os.Stderr, "waterwheel-proxy:", err)
		os.Exit(1)
	}
}

func run(listen, controller, tokens, bundle, caKeyDir string, spire bool) error {
	ctx, cancel := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer cancel()

	// The bundle has to exist before the app starts, and the startup probe
	// passes only once the proxy listens, so write it first.
	ca, err := proxy.LoadOrCreateCA(caKeyDir)
	if err != nil {
		return err
	}

	// Extra roots (a corporate TLS proxy's, or a private provider's) go into the
	// app's bundle, and into the roots this process trusts upstream: Go reads
	// SSL_CERT_FILE when it first loads the system roots, which covers tokenex
	// and the cloud SDKs too.
	extra := []byte(os.Getenv("WATERWHEEL_EXTRA_ROOTS"))

	if err := proxy.WriteBundle(bundle, ca.PEM, extra); err != nil {
		return err
	}

	upstreamRoots := filepath.Join(caKeyDir, "upstream-roots.crt")
	if err := proxy.WriteRoots(upstreamRoots, extra); err != nil {
		return err
	}

	if err := os.Setenv("SSL_CERT_FILE", upstreamRoots); err != nil {
		return err
	}

	subjects := proxy.TokenFiles(tokens)

	var workload *workloadapi.Client

	if spire {
		// Dials lazily, from SPIFFE_ENDPOINT_SOCKET.
		workload, err = workloadapi.New(ctx)
		if err != nil {
			return err
		}
		defer workload.Close()

		subjects = proxy.SPIRE(workload)
	}

	// Metrics are off unless the OTEL_* variables name an OTLP endpoint.
	stopMetrics, err := telemetry.Setup(ctx, "waterwheel-proxy", version.Version())
	if err != nil {
		// Metrics are optional; a mistake in their settings mustn't keep the
		// sidecar, and so the app, from starting.
		slog.Warn("metrics are off", "err", err)

		stopMetrics = func(context.Context) error { return nil }
	}

	defer func() {
		sctx, scancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer scancel()

		if err := stopMetrics(sctx); err != nil {
			slog.Warn("flushing metrics", "err", err)
		}
	}()

	p := proxy.New(ca, subjects)

	client, err := proxy.NewBindingsClient(controller, filepath.Join(tokens, bindings.TokenFile("waterwheel-controller")),
		[]byte(os.Getenv("WATERWHEEL_CONTROLLER_CA")))
	if err != nil {
		return err
	}

	p.Report = proxy.NewReporter(ctx, client.Report).Report

	go client.Watch(ctx, func(snap bindings.Snapshot) { p.Update(ctx, snap) })

	// The startup probe gives the sidecar 30 seconds to listen.
	start := time.Now()

	// The app starts once the proxy listens. Wait a while for the bindings,
	// so its first requests already get credentials; until they arrive, every
	// destination is passed through.
	select {
	case <-p.Ready():
	case <-time.After(15 * time.Second):
		slog.Warn("no bindings yet; starting anyway, passing everything through until they arrive")
	case <-ctx.Done():
		return nil
	}

	// SPIRE issues a new pod's SVIDs several seconds after it starts. Wait
	// for them too, so the app's first requests don't fail.
	if id, aud := p.SVIDParams(); workload != nil && id != "" && aud != "" {
		waitForSVID(ctx, workload, id, aud, 25*time.Second-time.Since(start))
	}

	slog.Info("listening", "version", version.Version(), "addr", listen, "ca", ca.Cert.Subject.CommonName, "caBundle", bundle)

	srv := &http.Server{Addr: listen, Handler: p, ReadHeaderTimeout: 10 * time.Second}

	go func() {
		<-ctx.Done()
		_ = srv.Close()
	}()

	if err := srv.ListenAndServe(); err != nil && ctx.Err() == nil {
		return err
	}

	return nil
}

// waitForSVID waits until the Workload API issues the pod's SPIFFE ID a
// JWT-SVID for audience, as the exchange will ask, or for at most limit.
func waitForSVID(ctx context.Context, workload *workloadapi.Client, id, audience string, limit time.Duration) {
	subject, err := spiffeid.FromString(id)
	if err != nil {
		return // the exchange reports it
	}

	ctx, cancel := context.WithTimeout(ctx, limit)
	defer cancel()

	for {
		if _, err := workload.FetchJWTSVID(ctx, jwtsvid.Params{Audience: audience, Subject: subject}); err == nil {
			return
		}

		select {
		case <-ctx.Done():
			slog.Warn("SPIRE hasn't issued the pod's SVID yet; starting anyway", "spiffeID", id)

			return
		case <-time.After(500 * time.Millisecond):
		}
	}
}

func healthcheck(listen string) error {
	d := net.Dialer{Timeout: time.Second}

	conn, err := d.DialContext(context.Background(), "tcp", listen)
	if err != nil {
		return err
	}

	return conn.Close()
}

// printToken prints the header and claims of the projected token for an
// audience, without its signature, so the token itself isn't revealed.
func printToken(dir, audience string) error {
	raw, err := os.ReadFile(filepath.Join(dir, bindings.TokenFile(audience)))
	if err != nil {
		return err
	}

	return printJWT(strings.TrimSpace(string(raw)))
}

// printSVIDs prints the header and claims of each JWT-SVID the pod gets for
// an audience, from SPIFFE_ENDPOINT_SOCKET; usually one.
func printSVIDs(audience string) error {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	svids, err := workloadapi.FetchJWTSVIDs(ctx, jwtsvid.Params{Audience: audience})
	if err != nil {
		return err
	}

	for _, s := range svids {
		if err := printJWT(s.Marshal()); err != nil {
			return err
		}
	}

	return nil
}

func printJWT(raw string) error {
	parts := strings.Split(raw, ".")
	if len(parts) != 3 {
		return errNotJWT
	}

	out := map[string]json.RawMessage{}

	for i, name := range []string{"header", "claims"} {
		b, err := base64.RawURLEncoding.DecodeString(parts[i])
		if err != nil {
			return fmt.Errorf("%w: %w", errNotJWT, err)
		}

		out[name] = b
	}

	enc := json.NewEncoder(os.Stdout)
	enc.SetIndent("", "  ")

	return enc.Encode(out)
}
