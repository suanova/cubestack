/*
Copyright 2026.

Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
You may obtain a copy of the License at

    http://www.apache.org/licenses/LICENSE-2.0

Unless required by applicable law or agreed to in writing, software
distributed under the License is distributed on an "AS IS" BASIS,
WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
See the License for the specific language governing permissions and
limitations under the License.
*/

// Package consoleproxy implements the platform's vm-console-proxy. It accepts
// browser websocket connections carrying the portal session cookie, checks
// project membership with one SubjectAccessReview, and forwards the KubeVirt
// VNC and serial consoles transparently. It also serves the static console
// pages and records console activity on the VMEnvironment.
package consoleproxy

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"log/slog"
	"net/http"
	"net/url"
	"os"
	"os/signal"
	"strings"
	"syscall"
	"time"

	"k8s.io/apimachinery/pkg/util/validation"
	"k8s.io/client-go/dynamic"
	authzclient "k8s.io/client-go/kubernetes/typed/authorization/v1"
	"k8s.io/client-go/rest"
)

const (
	sessionSecretEnv     = "SESSION_SECRET"
	sessionCookieNameEnv = "SESSION_COOKIE_NAME"

	consoleSegment = "console"
	// consoleKindVNC and consoleKindSerial are the path segments a browser
	// connects to; serial is KubeVirt's "console" subresource.
	consoleKindVNC    = "vnc"
	consoleKindSerial = "serial"

	// shutdownGrace bounds how long in-flight HTTP requests get to finish on
	// SIGTERM. Hijacked websocket connections are closed by the clients.
	shutdownGrace = 10 * time.Second
)

// server holds the console proxy's API access and request handling.
type server struct {
	secret     []byte
	cookieName string
	// apiURL is the apiserver base URL. The console websocket is proxied to
	// its KubeVirt subresource path.
	apiURL    *url.URL
	transport http.RoundTripper
	authz     authzclient.SubjectAccessReviewInterface
	dyn       dynamic.Interface
	now       func() time.Time
}

// Main runs the console proxy process with the arguments that follow the
// --mode=console-proxy selector. It returns only when the server stops; a
// graceful signal shutdown returns nil.
func Main(args []string) error {
	flags := flag.NewFlagSet("console-proxy", flag.ContinueOnError)
	listenAddr := flags.String("listen-addr", ":8080", "The address the console proxy listens on.")
	if err := flags.Parse(args); err != nil {
		return err
	}
	secret := os.Getenv(sessionSecretEnv)
	if secret == "" {
		return fmt.Errorf("%s must be set to the portal session signing secret", sessionSecretEnv)
	}
	cookieName := os.Getenv(sessionCookieNameEnv)
	if cookieName == "" {
		cookieName = defaultSessionCookieName
	}
	cfg, err := rest.InClusterConfig()
	if err != nil {
		return fmt.Errorf("read in-cluster config: %w", err)
	}
	srv, err := newServer(cfg, []byte(secret), cookieName)
	if err != nil {
		return err
	}
	httpServer := &http.Server{
		Addr:              *listenAddr,
		Handler:           srv.handler(),
		ReadHeaderTimeout: 10 * time.Second,
	}

	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()
	go func() {
		<-ctx.Done()
		shutdownCtx, cancel := context.WithTimeout(context.Background(), shutdownGrace)
		defer cancel()
		_ = httpServer.Shutdown(shutdownCtx)
	}()

	slog.Info("Starting console proxy", "addr", *listenAddr)
	if err := httpServer.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
		return err
	}
	return nil
}

// newServer builds a server from a REST config. Every apiserver client and
// the forwarding transport carry the process ServiceAccount credentials.
func newServer(cfg *rest.Config, secret []byte, cookieName string) (*server, error) {
	apiURL, err := url.Parse(cfg.Host)
	if err != nil {
		return nil, fmt.Errorf("parse apiserver host: %w", err)
	}
	transport, err := rest.TransportFor(cfg)
	if err != nil {
		return nil, fmt.Errorf("build apiserver transport: %w", err)
	}
	authz, err := authzclient.NewForConfig(cfg)
	if err != nil {
		return nil, fmt.Errorf("build authorization client: %w", err)
	}
	sarClient := authz.SubjectAccessReviews()
	dyn, err := dynamic.NewForConfig(cfg)
	if err != nil {
		return nil, fmt.Errorf("build dynamic client: %w", err)
	}
	return &server{
		secret:     secret,
		cookieName: cookieName,
		apiURL:     apiURL,
		transport:  transport,
		authz:      sarClient,
		dyn:        dyn,
		now:        time.Now,
	}, nil
}

func (s *server) handler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /healthz", handleHealth)
	mux.HandleFunc("GET /readyz", handleHealth)
	mux.HandleFunc("/dev/", s.handleDev)
	return mux
}

func handleHealth(w http.ResponseWriter, _ *http.Request) {
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write([]byte("ok"))
}

// handleDev routes /dev/<namespace>/<name>/console/... to either the console
// websocket or the embedded static pages.
func (s *server) handleDev(w http.ResponseWriter, r *http.Request) {
	segments := strings.Split(strings.TrimPrefix(r.URL.Path, "/dev/"), "/")
	if len(segments) < 3 || segments[2] != consoleSegment {
		http.NotFound(w, r)
		return
	}
	namespace, name := segments[0], segments[1]
	if len(validation.IsDNS1123Label(namespace)) > 0 || len(validation.IsDNS1123Subdomain(name)) > 0 {
		http.NotFound(w, r)
		return
	}
	switch {
	case len(segments) == 3:
		// Relative asset and websocket URLs need the trailing slash.
		http.Redirect(w, r, r.URL.Path+"/", http.StatusPermanentRedirect)
	case r.Method != http.MethodGet:
		w.Header().Set("Allow", http.MethodGet)
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
	case len(segments) == 4 && (segments[3] == consoleKindVNC || segments[3] == consoleKindSerial):
		s.handleConsole(w, r, namespace, name, segments[3])
	default:
		s.handleStatic(w, r, strings.Join(segments[3:], "/"))
	}
}
