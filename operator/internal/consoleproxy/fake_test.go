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
	"bufio"
	"encoding/json"
	"fmt"
	"io"
	"maps"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/golang-jwt/jwt/v5"
	authorizationv1 "k8s.io/api/authorization/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/client-go/rest"
)

const (
	testSecret      = "test-session-secret"
	testNamespace   = "team-a"
	testVMName      = "vm1"
	testUser        = "alice"
	testSAToken     = "sa-token"
	testSpoofedUser = "bob"

	testClaimSub = "sub"
	testClaimIat = "iat"
	testClaimExp = "exp"

	testHeaderAuthorization = "Authorization"
	testHeaderRemoteUser    = "X-Remote-User"
	testHeaderForwardedFor  = "X-Forwarded-For"

	testSARPath     = "/apis/authorization.k8s.io/v1/subjectaccessreviews"
	testVMPatchPre  = "/apis/ai.cubestack.io/v1alpha1/namespaces/" + testNamespace + "/vmenvironments/"
	testUpstreamPre = "/apis/subresources.kubevirt.io/v1/namespaces/" + testNamespace +
		"/virtualmachineinstances/" + testVMName + "/"
	testConsolePath = "/dev/" + testNamespace + "/" + testVMName + "/console/"
	testProtocol    = "plain.kubevirt.io"
)

type recordedPatch struct {
	path        string
	contentType string
	body        string
}

// fakeAPI stands in for the kube-apiserver: it answers SubjectAccessReviews,
// VMEnvironment merge patches, and the KubeVirt console websocket.
type fakeAPI struct {
	t *testing.T

	mu              sync.Mutex
	allowed         bool
	sarStatus       int
	consoleStatus   int
	sarBodies       []authorizationv1.SubjectAccessReview
	upstreamHeader  http.Header
	upstreamPath    string
	patches         []recordedPatch
	resourceVersion int
	annotations     map[string]string
	conflictOnce    bool
}

func (f *fakeAPI) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	switch {
	case r.Method == http.MethodPost && r.URL.Path == testSARPath:
		f.handleSAR(w, r)
	case r.Method == http.MethodGet && strings.HasPrefix(r.URL.Path, testVMPatchPre):
		f.handleGetVM(w, r)
	case r.Method == http.MethodPatch && strings.HasPrefix(r.URL.Path, testVMPatchPre):
		f.handlePatch(w, r)
	case strings.HasPrefix(r.URL.Path, testUpstreamPre):
		f.handleConsole(w, r)
	default:
		http.NotFound(w, r)
	}
}

func (f *fakeAPI) handleSAR(w http.ResponseWriter, r *http.Request) {
	raw, err := io.ReadAll(r.Body)
	if err != nil {
		f.t.Errorf("read SubjectAccessReview: %v", err)
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	var review authorizationv1.SubjectAccessReview
	if err := json.Unmarshal(raw, &review); err != nil {
		f.t.Errorf("decode SubjectAccessReview: %v (body %q)", err, raw)
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	f.mu.Lock()
	f.sarBodies = append(f.sarBodies, review)
	status := f.sarStatus
	allowed := f.allowed
	f.mu.Unlock()
	if status != 0 {
		http.Error(w, "review failed", status)
		return
	}
	response := authorizationv1.SubjectAccessReview{
		TypeMeta: metav1.TypeMeta{APIVersion: "authorization.k8s.io/v1", Kind: "SubjectAccessReview"},
		Status:   authorizationv1.SubjectAccessReviewStatus{Allowed: allowed},
	}
	writeJSON(w, response)
}

func (f *fakeAPI) vmEnvironmentResponseLocked() map[string]any {
	annotations := make(map[string]string, len(f.annotations))
	maps.Copy(annotations, f.annotations)
	return map[string]any{
		"apiVersion": "ai.cubestack.io/v1alpha1",
		"kind":       "VMEnvironment",
		"metadata": map[string]any{
			"name":            testVMName,
			"namespace":       testNamespace,
			"resourceVersion": strconv.Itoa(f.resourceVersion),
			"annotations":     annotations,
		},
	}
}

func (f *fakeAPI) handleGetVM(w http.ResponseWriter, _ *http.Request) {
	f.mu.Lock()
	response := f.vmEnvironmentResponseLocked()
	f.mu.Unlock()
	writeJSON(w, response)
}

func (f *fakeAPI) handlePatch(w http.ResponseWriter, r *http.Request) {
	body, err := io.ReadAll(r.Body)
	if err != nil {
		f.t.Errorf("read patch body: %v", err)
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	var patch struct {
		Metadata struct {
			ResourceVersion string            `json:"resourceVersion"`
			Annotations     map[string]string `json:"annotations"`
		} `json:"metadata"`
	}
	if err := json.Unmarshal(body, &patch); err != nil {
		f.t.Errorf("decode patch body: %v (body %q)", err, body)
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	f.mu.Lock()
	f.patches = append(f.patches, recordedPatch{
		path:        r.URL.Path,
		contentType: r.Header.Get("Content-Type"),
		body:        string(body),
	})
	conflict := f.conflictOnce || (patch.Metadata.ResourceVersion != "" &&
		patch.Metadata.ResourceVersion != strconv.Itoa(f.resourceVersion))
	if f.conflictOnce {
		f.conflictOnce = false
	}
	if conflict {
		f.mu.Unlock()
		status := metav1.Status{
			TypeMeta: metav1.TypeMeta{APIVersion: "v1", Kind: "Status"},
			Status:   "Failure",
			Reason:   metav1.StatusReasonConflict,
			Code:     http.StatusConflict,
			Message:  "resourceVersion conflict",
		}
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusConflict)
		_ = json.NewEncoder(w).Encode(status)
		return
	}
	if f.annotations == nil {
		f.annotations = make(map[string]string)
	}
	maps.Copy(f.annotations, patch.Metadata.Annotations)
	f.resourceVersion++
	response := f.vmEnvironmentResponseLocked()
	f.mu.Unlock()
	writeJSON(w, response)
}

func (f *fakeAPI) handleConsole(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	f.upstreamPath = r.URL.Path
	f.upstreamHeader = r.Header.Clone()
	status := f.consoleStatus
	f.mu.Unlock()
	if status != 0 {
		http.Error(w, "console refused", status)
		return
	}
	if !strings.EqualFold(r.Header.Get("Upgrade"), "websocket") {
		http.Error(w, "expected a websocket upgrade", http.StatusBadRequest)
		return
	}
	hijacker, ok := w.(http.Hijacker)
	if !ok {
		f.t.Errorf("response writer does not support hijacking")
		http.Error(w, "cannot hijack", http.StatusInternalServerError)
		return
	}
	conn, buf, err := hijacker.Hijack()
	if err != nil {
		f.t.Errorf("hijack: %v", err)
		return
	}
	defer func() { _ = conn.Close() }()
	if _, err := io.WriteString(buf, "HTTP/1.1 101 Switching Protocols\r\n"+
		"Upgrade: websocket\r\nConnection: Upgrade\r\n"+
		"Sec-WebSocket-Accept: dummy-accept\r\n"); err != nil {
		return
	}
	if strings.Contains(r.Header.Get("Sec-WebSocket-Protocol"), testProtocol) {
		if _, err := io.WriteString(buf, "Sec-WebSocket-Protocol: "+testProtocol+"\r\n"); err != nil {
			return
		}
	}
	if _, err := io.WriteString(buf, "\r\n"); err != nil {
		return
	}
	if err := buf.Flush(); err != nil {
		return
	}
	chunk := make([]byte, 4096)
	for {
		n, readErr := buf.Read(chunk)
		if n > 0 {
			if _, writeErr := conn.Write(chunk[:n]); writeErr != nil {
				return
			}
		}
		if readErr != nil {
			return
		}
	}
}

func (f *fakeAPI) snapshotSARs() []authorizationv1.SubjectAccessReview {
	f.mu.Lock()
	defer f.mu.Unlock()
	out := make([]authorizationv1.SubjectAccessReview, len(f.sarBodies))
	copy(out, f.sarBodies)
	return out
}

func (f *fakeAPI) snapshotPatch() []recordedPatch {
	f.mu.Lock()
	defer f.mu.Unlock()
	out := make([]recordedPatch, len(f.patches))
	copy(out, f.patches)
	return out
}

func (f *fakeAPI) sessionAnnotation() string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.annotations[sessionAnnotation]
}

func (f *fakeAPI) seedAnnotation(key, value string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.annotations == nil {
		f.annotations = make(map[string]string)
	}
	f.annotations[key] = value
	f.resourceVersion++
}

func (f *fakeAPI) snapshotUpstream() (string, http.Header) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.upstreamPath, f.upstreamHeader.Clone()
}

func (f *fakeAPI) waitPatches(t *testing.T, want int) []recordedPatch {
	t.Helper()
	deadline := time.Now().Add(3 * time.Second)
	for {
		patches := f.snapshotPatch()
		if len(patches) >= want {
			return patches
		}
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for %d activity patches; got %d", want, len(patches))
		}
		time.Sleep(10 * time.Millisecond)
	}
}

func newFakeAPI(t *testing.T) (*fakeAPI, *httptest.Server) {
	t.Helper()
	fake := &fakeAPI{t: t, allowed: true, resourceVersion: 1, annotations: map[string]string{}}
	server := httptest.NewServer(fake)
	t.Cleanup(server.Close)
	return fake, server
}

// newTestProxy starts a console proxy whose API clients point at apiURL.
func newTestProxy(t *testing.T, apiURL string, now time.Time) (*server, *httptest.Server) {
	t.Helper()
	// The fake API server speaks JSON; client-go otherwise prefers protobuf
	// for the built-in authorization types.
	cfg := &rest.Config{Host: apiURL, BearerToken: testSAToken, ContentType: runtime.ContentTypeJSON}
	srv, err := newServer(cfg, []byte(testSecret), defaultSessionCookieName)
	if err != nil {
		t.Fatalf("newServer: %v", err)
	}
	if !now.IsZero() {
		srv.now = func() time.Time { return now }
	}
	proxy := httptest.NewServer(srv.handler())
	t.Cleanup(proxy.Close)
	return srv, proxy
}

func writeJSON(w http.ResponseWriter, value any) {
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(value)
}

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) {
	return f(r)
}

func signSession(t *testing.T, method jwt.SigningMethod, secret []byte, claims jwt.MapClaims) string {
	t.Helper()
	signed, err := jwt.NewWithClaims(method, claims).SignedString(secret)
	if err != nil {
		t.Fatalf("sign session: %v", err)
	}
	return signed
}

func validSession(t *testing.T, now time.Time) string {
	t.Helper()
	return signSession(t, jwt.SigningMethodHS256, []byte(testSecret), jwt.MapClaims{
		testClaimSub: testUser,
		testClaimIat: float64(now.Unix()),
		testClaimExp: float64(now.Add(time.Hour).Unix()),
	})
}

func consoleRequest(t *testing.T, rawURL, token string, headers map[string]string) *http.Request {
	t.Helper()
	req, err := http.NewRequest(http.MethodGet, rawURL, nil)
	if err != nil {
		t.Fatalf("new request: %v", err)
	}
	if token != "" {
		req.AddCookie(&http.Cookie{Name: defaultSessionCookieName, Value: token})
	}
	for key, value := range headers {
		req.Header.Set(key, value)
	}
	return req
}

// dialConsole performs a raw websocket upgrade request against the proxy so
// the test can exchange arbitrary bytes after the 101 response.
func dialConsole(t *testing.T, proxyURL, path, token string, extra map[string]string) (net.Conn, *bufio.Reader, *http.Response) {
	t.Helper()
	u, err := url.Parse(proxyURL)
	if err != nil {
		t.Fatalf("parse proxy URL: %v", err)
	}
	conn, err := net.Dial("tcp", u.Host)
	if err != nil {
		t.Fatalf("dial proxy: %v", err)
	}
	t.Cleanup(func() { _ = conn.Close() })

	request := fmt.Sprintf("GET %s HTTP/1.1\r\nHost: %s\r\n"+
		"Connection: Upgrade\r\nUpgrade: websocket\r\n"+
		"Sec-WebSocket-Version: 13\r\nSec-WebSocket-Key: dGhlIHNhbXBsZSBub25jZQ==\r\n"+
		"Sec-WebSocket-Protocol: binary, "+testProtocol+"\r\n", path, u.Host)
	for key, value := range extra {
		request += key + ": " + value + "\r\n"
	}
	if token != "" {
		request += "Cookie: " + defaultSessionCookieName + "=" + token + "\r\n"
	}
	request += "\r\n"
	if _, err := io.WriteString(conn, request); err != nil {
		t.Fatalf("write upgrade request: %v", err)
	}
	reader := bufio.NewReader(conn)
	response, err := http.ReadResponse(reader, &http.Request{Method: http.MethodGet})
	if err != nil {
		t.Fatalf("read upgrade response: %v", err)
	}
	return conn, reader, response
}
