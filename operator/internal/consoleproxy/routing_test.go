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
	"net/http"
	"testing"
	"time"
)

func TestConsoleRoutesOnlyWebsocketEndpoints(t *testing.T) {
	_, api := newFakeAPI(t)
	_, proxy := newTestProxy(t, api.URL, time.Time{})
	token := validSession(t, time.Now())
	paths := []string{
		"/dev/" + testNamespace + "/" + testVMName + "/console",
		testConsolePath,
		testConsolePath + "index.html",
		testConsolePath + "vendor/novnc/core/rfb.js",
		testConsolePath + "vnc/extra",
		"/dev/BAD_NS/" + testVMName + "/console/vnc",
		"/dev/" + testNamespace + "/BAD_NAME/console/vnc",
		"/dev/" + testNamespace + "/" + testVMName + "/other/vnc",
	}
	for _, path := range paths {
		resp, err := proxy.Client().Do(consoleRequest(t, proxy.URL+path, token, nil))
		if err != nil {
			t.Fatalf("GET %s: %v", path, err)
		}
		_ = resp.Body.Close()
		if resp.StatusCode != http.StatusNotFound {
			t.Errorf("GET %s status = %d, want 404", path, resp.StatusCode)
		}
	}
}

func TestConsoleEndpointsRequireSession(t *testing.T) {
	_, api := newFakeAPI(t)
	_, proxy := newTestProxy(t, api.URL, time.Time{})
	for _, kind := range []string{consoleKindVNC, consoleKindSerial} {
		resp, err := proxy.Client().Do(consoleRequest(t, proxy.URL+testConsolePath+kind, "", nil))
		if err != nil {
			t.Fatalf("GET %s: %v", kind, err)
		}
		_ = resp.Body.Close()
		if resp.StatusCode != http.StatusUnauthorized {
			t.Errorf("GET %s status = %d, want 401", kind, resp.StatusCode)
		}
	}
}

func TestConsoleEndpointRejectsNonGet(t *testing.T) {
	_, api := newFakeAPI(t)
	_, proxy := newTestProxy(t, api.URL, time.Time{})
	req, err := http.NewRequest(http.MethodPost, proxy.URL+testConsolePath+"vnc", nil)
	if err != nil {
		t.Fatalf("request: %v", err)
	}
	resp, err := proxy.Client().Do(req)
	if err != nil {
		t.Fatalf("POST: %v", err)
	}
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusMethodNotAllowed {
		t.Fatalf("status = %d, want 405", resp.StatusCode)
	}
	if got := resp.Header.Get("Allow"); got != http.MethodGet {
		t.Errorf("Allow = %q, want GET", got)
	}
}
