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

package consoleproxy

import (
	"fmt"
	"log/slog"
	"net/http"
	"net/http/httputil"
	"net/textproto"
	"net/url"
	"strings"
)

// kubevirtSubresourcePrefix is the apiserver path of the KubeVirt console
// websocket subresources.
const kubevirtSubresourcePrefix = "/apis/subresources.kubevirt.io/v1"

// websocketRequestHeaders are the only client headers forwarded to the
// API server. Everything else, including the platform session cookie and any
// identity headers a gateway might inject, is dropped.
var websocketRequestHeaders = []string{
	"Connection",
	"Upgrade",
	"Sec-Websocket-Key",
	"Sec-Websocket-Version",
	"Sec-Websocket-Protocol",
	"Sec-Websocket-Extensions",
}

// keptWebsocketHeaders holds the canonical forms of websocketRequestHeaders.
var keptWebsocketHeaders = func() map[string]struct{} {
	kept := make(map[string]struct{}, len(websocketRequestHeaders))
	for _, key := range websocketRequestHeaders {
		kept[textproto.CanonicalMIMEHeaderKey(key)] = struct{}{}
	}
	return kept
}()

// handleConsole authenticates and authorizes one console websocket and then
// forwards it to the KubeVirt subresource without interpreting frames.
func (s *server) handleConsole(w http.ResponseWriter, r *http.Request, namespace, name, kind string) {
	s.work.Add(1)
	defer s.work.Done()
	if !validWebsocketOrigin(r) {
		http.Error(w, "forbidden", http.StatusForbidden)
		return
	}
	user, ok := s.sessionUser(r)
	if !ok {
		http.Error(w, "unauthorized", http.StatusUnauthorized)
		return
	}
	allowed, err := s.authorize(r.Context(), user, namespace, name)
	if err != nil {
		slog.Error("Could not review console access", "namespace", namespace, "name", name, "err", err)
		http.Error(w, "authorization check failed", http.StatusInternalServerError)
		return
	}
	if !allowed {
		http.Error(w, "forbidden", http.StatusForbidden)
		return
	}

	connected := false
	proxy := s.consoleProxy(namespace, name, kind, func() {
		connected = true
		s.markSession(namespace, name)
	})
	tracked := &trackingResponseWriter{ResponseWriter: w, s: s}
	defer tracked.release()
	proxy.ServeHTTP(tracked, r)
	if connected {
		s.markSession(namespace, name)
	}
}

// validWebsocketOrigin rejects browser websocket handshakes from another
// origin. SameSite=Lax does not stop a sibling subdomain from attaching the
// session cookie, and a page loaded over HTTP on the same host could otherwise
// open a WSS connection carrying the Secure cookie, so an Origin header must
// match the externally visible scheme and host the request arrived on.
// Non-browser clients that omit Origin are allowed.
func validWebsocketOrigin(r *http.Request) bool {
	origin := r.Header.Get("Origin")
	if origin == "" {
		return true
	}
	parsed, err := url.Parse(origin)
	if err != nil || parsed.Host == "" {
		return false
	}
	return strings.EqualFold(parsed.Host, r.Host) &&
		strings.EqualFold(parsed.Scheme, requestScheme(r))
}

// requestScheme resolves the scheme the browser used. The proxy sits behind
// the Gateway, which terminates TLS and forwards X-Forwarded-Proto; a direct
// HTTP or TLS connection falls back to the request itself.
func requestScheme(r *http.Request) string {
	if forwarded := r.Header.Get("X-Forwarded-Proto"); forwarded != "" {
		if proto, _, _ := strings.Cut(forwarded, ","); strings.TrimSpace(proto) != "" {
			return strings.ToLower(strings.TrimSpace(proto))
		}
	}
	if r.TLS != nil {
		return "https"
	}
	return "http"
}

// consoleProxy builds the reverse proxy for one console request. The Connect
// callback runs once the upstream has accepted the websocket upgrade.
func (s *server) consoleProxy(namespace, name, kind string, onUpgrade func()) *httputil.ReverseProxy {
	subresource := "console"
	if kind == consoleKindVNC {
		subresource = consoleKindVNC
	}
	upstreamPath := fmt.Sprintf("%s/namespaces/%s/virtualmachineinstances/%s/%s",
		kubevirtSubresourcePrefix, namespace, name, subresource)
	return &httputil.ReverseProxy{
		Rewrite: func(pr *httputil.ProxyRequest) {
			pr.Out.URL.Scheme = s.apiURL.Scheme
			pr.Out.URL.Host = s.apiURL.Host
			pr.Out.URL.Path = upstreamPath
			pr.Out.URL.RawPath = ""
			pr.Out.URL.RawQuery = ""
			pr.Out.Host = s.apiURL.Host
			filterWebsocketHeaders(pr.Out.Header)
		},
		Transport: s.transport,
		ModifyResponse: func(res *http.Response) error {
			if res.StatusCode == http.StatusSwitchingProtocols {
				onUpgrade()
			}
			return nil
		},
		ErrorHandler: func(w http.ResponseWriter, _ *http.Request, err error) {
			slog.Error("Could not proxy console connection", "namespace", namespace, "name", name, "err", err)
			http.Error(w, "console backend unavailable", http.StatusBadGateway)
		},
	}
}

// filterWebsocketHeaders drops every header that is not part of the websocket
// handshake. ReverseProxy has already normalized Connection and Upgrade by the
// time Rewrite runs.
func filterWebsocketHeaders(header http.Header) {
	for key := range header {
		if _, ok := keptWebsocketHeaders[textproto.CanonicalMIMEHeaderKey(key)]; !ok {
			header.Del(key)
		}
	}
}
