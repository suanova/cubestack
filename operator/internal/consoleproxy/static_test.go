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
	"io"
	"net/http"
	"strings"
	"testing"
	"time"
)

func TestStaticConsolePages(t *testing.T) {
	token := validSession(t, time.Now())
	_, api := newFakeAPI(t)
	srv, proxy := newTestProxy(t, api.URL, time.Time{})
	client := proxy.Client()

	pages := []struct {
		sub  string
		want []string
	}{
		{sub: "", want: []string{"vnc.html", "serial.html"}},
		{sub: "vnc.html", want: []string{"vendor/novnc/core/rfb.js", "wsProtocols"}},
		{sub: "serial.html", want: []string{"vendor/xterm/xterm.js", "vendor/addon-fit/addon-fit.js", "vendor/xterm/xterm.css"}},
	}
	for _, page := range pages {
		t.Run("page "+page.sub, func(t *testing.T) {
			resp, err := client.Do(consoleRequest(t, proxy.URL+testConsolePath+page.sub, token, nil))
			if err != nil {
				t.Fatalf("request: %v", err)
			}
			defer func() { _ = resp.Body.Close() }()
			if resp.StatusCode != http.StatusOK {
				t.Fatalf("status = %d, want 200", resp.StatusCode)
			}
			body, _ := io.ReadAll(resp.Body)
			for _, want := range page.want {
				if !strings.Contains(string(body), want) {
					t.Errorf("page %q does not contain %q", page.sub, want)
				}
			}
		})
	}

	assets := []string{
		"vendor/novnc/core/rfb.js",
		"vendor/novnc/core/display.js",
		"vendor/novnc/vendor/pako/lib/zlib/deflate.js",
		"vendor/novnc/vendor/pako/lib/zlib/inflate.js",
		"vendor/novnc/vendor/pako/lib/zlib/zstream.js",
		"vendor/xterm/xterm.js",
		"vendor/xterm/xterm.css",
		"vendor/addon-fit/addon-fit.js",
	}
	for _, asset := range assets {
		t.Run("asset "+asset, func(t *testing.T) {
			resp, err := client.Do(consoleRequest(t, proxy.URL+testConsolePath+asset, token, nil))
			if err != nil {
				t.Fatalf("request: %v", err)
			}
			defer func() { _ = resp.Body.Close() }()
			if resp.StatusCode != http.StatusOK {
				t.Fatalf("status = %d, want 200", resp.StatusCode)
			}
			if got := resp.Header.Get("X-Content-Type-Options"); got != "nosniff" {
				t.Errorf("X-Content-Type-Options = %q", got)
			}
		})
	}

	t.Run("redirects to the console directory", func(t *testing.T) {
		noRedirect := *client
		noRedirect.CheckRedirect = func(*http.Request, []*http.Request) error {
			return http.ErrUseLastResponse
		}
		resp, err := noRedirect.Do(consoleRequest(t, proxy.URL+strings.TrimSuffix(testConsolePath, "/"), token, nil))
		if err != nil {
			t.Fatalf("request: %v", err)
		}
		defer func() { _ = resp.Body.Close() }()
		if resp.StatusCode != http.StatusPermanentRedirect {
			t.Fatalf("status = %d, want 308", resp.StatusCode)
		}
		if got := resp.Header.Get("Location"); got != testConsolePath {
			t.Errorf("Location = %q, want %q", got, testConsolePath)
		}
	})

	t.Run("unknown asset is not found", func(t *testing.T) {
		resp, err := client.Do(consoleRequest(t, proxy.URL+testConsolePath+"unknown/asset.js", token, nil))
		if err != nil {
			t.Fatalf("request: %v", err)
		}
		defer func() { _ = resp.Body.Close() }()
		if resp.StatusCode != http.StatusNotFound {
			t.Fatalf("status = %d, want 404", resp.StatusCode)
		}
	})

	t.Run("rejects dot segments", func(t *testing.T) {
		req := consoleRequest(t, proxy.URL+testConsolePath+"index.html", token, nil)
		recorder := &recordingWriter{header: http.Header{}}
		srv.handleStatic(recorder, req, "../index.html")
		if recorder.status != http.StatusNotFound {
			t.Fatalf("status = %d, want 404", recorder.status)
		}
		resp, err := client.Do(consoleRequest(t,
			proxy.URL+testConsolePath+"../index.html", token, nil))
		if err != nil {
			t.Fatalf("request: %v", err)
		}
		defer func() { _ = resp.Body.Close() }()
		if resp.StatusCode != http.StatusNotFound {
			t.Fatalf("cleaned traversal status = %d, want 404", resp.StatusCode)
		}
	})

	t.Run("rejects invalid environment names", func(t *testing.T) {
		for _, path := range []string{
			"/dev/BAD_NS/" + testVMName + "/console/",
			"/dev/" + testNamespace + "/BAD_NAME/console/",
			"/dev/" + testNamespace + "/" + testVMName + "/other/",
		} {
			resp, err := client.Do(consoleRequest(t, proxy.URL+path, token, nil))
			if err != nil {
				t.Fatalf("request %s: %v", path, err)
			}
			_ = resp.Body.Close()
			if resp.StatusCode != http.StatusNotFound {
				t.Errorf("%s: status = %d, want 404", path, resp.StatusCode)
			}
		}
	})
}

func TestConsolePathsRequireSession(t *testing.T) {
	_, api := newFakeAPI(t)
	_, proxy := newTestProxy(t, api.URL, time.Time{})
	for _, sub := range []string{"", "index.html", "vnc", "serial"} {
		resp, err := proxy.Client().Do(consoleRequest(t, proxy.URL+testConsolePath+sub, "", nil))
		if err != nil {
			t.Fatalf("request %q: %v", sub, err)
		}
		_ = resp.Body.Close()
		if resp.StatusCode != http.StatusUnauthorized {
			t.Errorf("path %q: status = %d, want 401", sub, resp.StatusCode)
		}
	}
}

type recordingWriter struct {
	header http.Header
	status int
	body   []byte
}

func (w *recordingWriter) Header() http.Header { return w.header }

func (w *recordingWriter) WriteHeader(status int) { w.status = status }

func (w *recordingWriter) Write(p []byte) (int, error) {
	w.body = append(w.body, p...)
	if w.status == 0 {
		w.status = http.StatusOK
	}
	return len(p), nil
}
