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
// project membership with one SubjectAccessReview, forwards the KubeVirt VNC
// and serial consoles transparently, and records console activity on the
// VMEnvironment.
package consoleproxy

import (
	"bufio"
	"context"
	"errors"
	"flag"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/signal"
	"strings"
	"sync"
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

	// shutdownGrace bounds how long in-flight requests, hijacked console
	// sessions, and their activity writes get to finish on SIGTERM.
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

	// work tracks active console handlers and their asynchronous activity
	// writes so shutdown can drain them.
	work sync.WaitGroup
	// conns tracks hijacked websocket connections, which http.Server.Shutdown
	// does not wait for; draining closes them so their handlers can return.
	connsMu  sync.Mutex
	conns    map[net.Conn]struct{}
	draining bool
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

	serveErr := make(chan error, 1)
	go func() {
		serveErr <- httpServer.ListenAndServe()
	}()

	slog.Info("Starting console proxy", "addr", *listenAddr)
	select {
	case err := <-serveErr:
		if errors.Is(err, http.ErrServerClosed) {
			return nil
		}
		return err
	case <-ctx.Done():
	}

	shutdownCtx, cancel := context.WithTimeout(context.Background(), shutdownGrace)
	defer cancel()
	if err := httpServer.Shutdown(shutdownCtx); err != nil {
		slog.Warn("Console proxy HTTP server did not shut down cleanly", "err", err)
		_ = httpServer.Close()
	}
	srv.closeHijackedConnections()
	if err := srv.waitWork(shutdownCtx); err != nil {
		slog.Warn("Console sessions did not finish before shutdown", "err", err)
	}
	if err := <-serveErr; err != nil && !errors.Is(err, http.ErrServerClosed) {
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
		conns:      make(map[net.Conn]struct{}),
	}, nil
}

// waitWork waits for active console handlers and activity writes until ctx
// expires.
func (s *server) waitWork(ctx context.Context) error {
	done := make(chan struct{})
	go func() {
		s.work.Wait()
		close(done)
	}()
	select {
	case <-done:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

func (s *server) trackConn(conn net.Conn) {
	s.connsMu.Lock()
	defer s.connsMu.Unlock()
	if s.draining {
		_ = conn.Close()
		return
	}
	if s.conns == nil {
		s.conns = make(map[net.Conn]struct{})
	}
	s.conns[conn] = struct{}{}
}

func (s *server) untrackConn(conn net.Conn) {
	s.connsMu.Lock()
	delete(s.conns, conn)
	s.connsMu.Unlock()
}

// closeHijackedConnections closes every active websocket connection and any
// connection hijacked afterward, so handlers blocked on them return.
func (s *server) closeHijackedConnections() {
	s.connsMu.Lock()
	s.draining = true
	conns := make([]net.Conn, 0, len(s.conns))
	for conn := range s.conns {
		conns = append(conns, conn)
	}
	s.conns = make(map[net.Conn]struct{})
	s.connsMu.Unlock()
	for _, conn := range conns {
		_ = conn.Close()
	}
}

// trackingResponseWriter records the connection ReverseProxy hijacks for a
// console websocket so shutdown can close it and wait for the handler.
type trackingResponseWriter struct {
	http.ResponseWriter
	s    *server
	conn net.Conn
}

func (w *trackingResponseWriter) Unwrap() http.ResponseWriter {
	return w.ResponseWriter
}

func (w *trackingResponseWriter) Hijack() (net.Conn, *bufio.ReadWriter, error) {
	hijacker, ok := w.ResponseWriter.(http.Hijacker)
	if !ok {
		return nil, nil, fmt.Errorf("response writer %T does not support hijacking", w.ResponseWriter)
	}
	conn, rw, err := hijacker.Hijack()
	if err != nil {
		return nil, nil, err
	}
	w.conn = conn
	w.s.trackConn(conn)
	return conn, rw, nil
}

func (w *trackingResponseWriter) release() {
	if w.conn != nil {
		w.s.untrackConn(w.conn)
	}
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

// handleDev routes /dev/<namespace>/<name>/console/{vnc,serial} to the
// console websocket forwarder and rejects every other path.
func (s *server) handleDev(w http.ResponseWriter, r *http.Request) {
	segments := strings.Split(strings.TrimPrefix(r.URL.Path, "/dev/"), "/")
	if len(segments) != 4 || segments[2] != consoleSegment ||
		(segments[3] != consoleKindVNC && segments[3] != consoleKindSerial) {
		http.NotFound(w, r)
		return
	}
	namespace, name, kind := segments[0], segments[1], segments[3]
	if len(validation.IsDNS1123Label(namespace)) > 0 || len(validation.IsDNS1123Subdomain(name)) > 0 {
		http.NotFound(w, r)
		return
	}
	if r.Method != http.MethodGet {
		w.Header().Set("Allow", http.MethodGet)
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	s.handleConsole(w, r, namespace, name, kind)
}
