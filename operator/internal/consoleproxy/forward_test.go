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
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"strings"
	"testing"
	"time"
)

const testHeaderOrigin = "Origin"

func TestWebsocketForwarding(t *testing.T) {
	fake, api := newFakeAPI(t)
	fixedNow := time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)
	_, proxy := newTestProxy(t, api.URL, fixedNow)
	token := validSession(t, time.Now())

	conn, reader, resp := dialConsole(t, proxy.URL, testConsolePath+"vnc", token, map[string]string{
		testHeaderAuthorization: "Bearer user-spoof",
		testHeaderRemoteUser:    testSpoofedUser,
		testHeaderForwardedFor:  "203.0.113.9",
	})
	if resp.StatusCode != http.StatusSwitchingProtocols {
		body, _ := io.ReadAll(resp.Body)
		t.Fatalf("status = %d, want 101 (body %q)", resp.StatusCode, body)
	}
	if got := resp.Header.Get("Sec-WebSocket-Protocol"); got != testProtocol {
		t.Errorf("response subprotocol = %q, want %q", got, testProtocol)
	}
	if got := resp.Header.Get("Sec-WebSocket-Accept"); got != "dummy-accept" {
		t.Errorf("response accept = %q", got)
	}

	if _, err := io.WriteString(conn, "hello"); err != nil {
		t.Fatalf("write to proxy: %v", err)
	}
	echoed := make([]byte, len("hello"))
	if _, err := io.ReadFull(reader, echoed); err != nil {
		t.Fatalf("read from proxy: %v", err)
	}
	if string(echoed) != "hello" {
		t.Fatalf("echoed %q, want %q", echoed, "hello")
	}
	_ = conn.Close()

	patches := fake.waitPatches(t, 2)
	wantStamp := "2026-01-02T03:04:05Z"
	for i, patch := range patches {
		if patch.path != testVMPatchPre+testVMName {
			t.Errorf("patch %d path = %q", i, patch.path)
		}
		if patch.contentType != "application/merge-patch+json" {
			t.Errorf("patch %d content type = %q", i, patch.contentType)
		}
		var body struct {
			Metadata struct {
				ResourceVersion string            `json:"resourceVersion"`
				Annotations     map[string]string `json:"annotations"`
			} `json:"metadata"`
		}
		if err := json.Unmarshal([]byte(patch.body), &body); err != nil {
			t.Errorf("patch %d body = %q: %v", i, patch.body, err)
			continue
		}
		if body.Metadata.ResourceVersion == "" {
			t.Errorf("patch %d body = %q, want a resourceVersion precondition", i, patch.body)
		}
		if got := body.Metadata.Annotations[sessionAnnotation]; got != wantStamp {
			t.Errorf("patch %d annotation = %q, want %q", i, got, wantStamp)
		}
	}

	upstreamPath, header := fake.snapshotUpstream()
	if upstreamPath != testUpstreamPre+"vnc" {
		t.Errorf("upstream path = %q, want %q", upstreamPath, testUpstreamPre+"vnc")
	}
	if got := header.Get(testHeaderAuthorization); got != "Bearer "+testSAToken {
		t.Errorf("upstream Authorization = %q", got)
	}
	if got := header.Get("Sec-Websocket-Protocol"); got != "binary, "+testProtocol {
		t.Errorf("upstream subprotocol = %q", got)
	}
	for _, dropped := range []string{"Cookie", testHeaderRemoteUser, testHeaderForwardedFor} {
		if got := header.Get(dropped); got != "" {
			t.Errorf("upstream header %s = %q, want it dropped", dropped, got)
		}
	}
}

func TestSerialMapsToConsoleSubresource(t *testing.T) {
	fake, api := newFakeAPI(t)
	_, proxy := newTestProxy(t, api.URL, time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC))
	token := validSession(t, time.Now())

	conn, _, resp := dialConsole(t, proxy.URL, testConsolePath+"serial", token, nil)
	if resp.StatusCode != http.StatusSwitchingProtocols {
		t.Fatalf("status = %d, want 101", resp.StatusCode)
	}
	_ = conn.Close()

	fake.waitPatches(t, 2)
	upstreamPath, _ := fake.snapshotUpstream()
	if upstreamPath != testUpstreamPre+"console" {
		t.Errorf("upstream path = %q, want %q", upstreamPath, testUpstreamPre+"console")
	}
}

func TestWebsocketCrossOriginIsForbidden(t *testing.T) {
	fake, api := newFakeAPI(t)
	_, proxy := newTestProxy(t, api.URL, time.Time{})
	token := validSession(t, time.Now())

	conn, reader, resp := dialConsole(t, proxy.URL, testConsolePath+"vnc", token, map[string]string{
		testHeaderOrigin: "https://evil.example",
	})
	_ = conn.Close()
	if resp.StatusCode != http.StatusForbidden {
		t.Fatalf("status = %d, want 403", resp.StatusCode)
	}
	body, _ := io.ReadAll(reader)
	if !strings.Contains(string(body), "forbidden") {
		t.Errorf("body = %q", body)
	}
	if len(fake.snapshotSARs()) != 0 {
		t.Errorf("cross-origin request issued %d access reviews", len(fake.snapshotSARs()))
	}
	if len(fake.snapshotPatch()) != 0 {
		t.Errorf("cross-origin request recorded %d activity patches", len(fake.snapshotPatch()))
	}
}

func TestWebsocketSameOriginIsAllowed(t *testing.T) {
	_, api := newFakeAPI(t)
	_, proxy := newTestProxy(t, api.URL, time.Time{})
	token := validSession(t, time.Now())
	host := strings.TrimPrefix(proxy.URL, "http://")

	conn, _, resp := dialConsole(t, proxy.URL, testConsolePath+"vnc", token, map[string]string{
		testHeaderOrigin: "http://" + host,
	})
	_ = conn.Close()
	if resp.StatusCode != http.StatusSwitchingProtocols {
		t.Fatalf("status = %d, want 101", resp.StatusCode)
	}
}

func TestWebsocketSchemeMismatchIsForbidden(t *testing.T) {
	fake, api := newFakeAPI(t)
	_, proxy := newTestProxy(t, api.URL, time.Time{})
	token := validSession(t, time.Now())
	host := strings.TrimPrefix(proxy.URL, "http://")

	conn, _, resp := dialConsole(t, proxy.URL, testConsolePath+"vnc", token, map[string]string{
		testHeaderOrigin: "https://" + host,
	})
	_ = conn.Close()
	if resp.StatusCode != http.StatusForbidden {
		t.Fatalf("status = %d, want 403", resp.StatusCode)
	}
	if len(fake.snapshotSARs()) != 0 {
		t.Errorf("scheme-mismatched request issued %d access reviews", len(fake.snapshotSARs()))
	}
}

func TestWebsocketForwardedHTTPSOriginIsAllowed(t *testing.T) {
	_, api := newFakeAPI(t)
	_, proxy := newTestProxy(t, api.URL, time.Time{})
	token := validSession(t, time.Now())
	host := strings.TrimPrefix(proxy.URL, "http://")

	conn, _, resp := dialConsole(t, proxy.URL, testConsolePath+"vnc", token, map[string]string{
		testHeaderOrigin:    "https://" + host,
		"X-Forwarded-Proto": "https, http",
	})
	_ = conn.Close()
	if resp.StatusCode != http.StatusSwitchingProtocols {
		t.Fatalf("status = %d, want 101", resp.StatusCode)
	}
}

func TestWebsocketUpstreamFailureReturns502(t *testing.T) {
	fake, api := newFakeAPI(t)
	srv, proxy := newTestProxy(t, api.URL, time.Time{})
	srv.transport = roundTripFunc(func(*http.Request) (*http.Response, error) {
		return nil, errors.New("dial failed")
	})
	token := validSession(t, time.Now())

	conn, reader, resp := dialConsole(t, proxy.URL, testConsolePath+"vnc", token, nil)
	_ = conn.Close()
	if resp.StatusCode != http.StatusBadGateway {
		t.Fatalf("status = %d, want 502", resp.StatusCode)
	}
	body, _ := io.ReadAll(reader)
	if !strings.Contains(string(body), "console backend unavailable") {
		t.Errorf("body = %q", body)
	}
	if len(fake.snapshotPatch()) != 0 {
		t.Errorf("failed connection recorded %d activity patches", len(fake.snapshotPatch()))
	}
}
