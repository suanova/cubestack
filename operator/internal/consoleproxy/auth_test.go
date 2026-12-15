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

	"github.com/golang-jwt/jwt/v5"
)

func TestSessionCookieVerification(t *testing.T) {
	now := time.Now()
	secret := []byte(testSecret)
	signed := func(method jwt.SigningMethod, key []byte, claims jwt.MapClaims) string {
		return signSession(t, method, key, claims)
	}
	validClaims := func() jwt.MapClaims {
		return jwt.MapClaims{
			testClaimSub: testUser,
			testClaimIat: float64(now.Unix()),
			testClaimExp: float64(now.Add(time.Hour).Unix()),
		}
	}
	cases := []struct {
		name      string
		token     string
		setCookie bool
		wantCode  int
	}{
		{name: "valid", token: validSession(t, now), setCookie: true, wantCode: http.StatusOK},
		{
			name: "fractional iat and exp",
			token: signed(jwt.SigningMethodHS256, secret, jwt.MapClaims{
				testClaimSub: testUser,
				testClaimIat: float64(now.Unix()) + 0.25,
				testClaimExp: float64(now.Add(time.Hour).Unix()) + 0.75,
			}),
			setCookie: true,
			wantCode:  http.StatusOK,
		},
		{name: "missing cookie", wantCode: http.StatusUnauthorized},
		{name: "empty cookie", token: "", setCookie: true, wantCode: http.StatusUnauthorized},
		{
			name: "expired",
			token: signed(jwt.SigningMethodHS256, secret, jwt.MapClaims{
				testClaimSub: testUser,
				testClaimIat: float64(now.Add(-2 * time.Hour).Unix()),
				testClaimExp: float64(now.Add(-time.Hour).Unix()),
			}),
			setCookie: true,
			wantCode:  http.StatusUnauthorized,
		},
		{
			name:      "tampered signature",
			token:     signed(jwt.SigningMethodHS256, []byte("another-secret"), validClaims()),
			setCookie: true,
			wantCode:  http.StatusUnauthorized,
		},
		{
			name: "missing subject",
			token: signed(jwt.SigningMethodHS256, secret, jwt.MapClaims{
				testClaimIat: float64(now.Unix()),
				testClaimExp: float64(now.Add(time.Hour).Unix()),
			}),
			setCookie: true,
			wantCode:  http.StatusUnauthorized,
		},
		{
			name: "empty subject",
			token: signed(jwt.SigningMethodHS256, secret, jwt.MapClaims{
				testClaimSub: "",
				testClaimIat: float64(now.Unix()),
				testClaimExp: float64(now.Add(time.Hour).Unix()),
			}),
			setCookie: true,
			wantCode:  http.StatusUnauthorized,
		},
		{
			name: "missing iat",
			token: signed(jwt.SigningMethodHS256, secret, jwt.MapClaims{
				testClaimSub: testUser,
				testClaimExp: float64(now.Add(time.Hour).Unix()),
			}),
			setCookie: true,
			wantCode:  http.StatusUnauthorized,
		},
		{
			name: "string iat",
			token: signed(jwt.SigningMethodHS256, secret, jwt.MapClaims{
				testClaimSub: testUser,
				testClaimIat: "yesterday",
				testClaimExp: float64(now.Add(time.Hour).Unix()),
			}),
			setCookie: true,
			wantCode:  http.StatusUnauthorized,
		},
		{
			name: "missing exp",
			token: signed(jwt.SigningMethodHS256, secret, jwt.MapClaims{
				testClaimSub: testUser,
				testClaimIat: float64(now.Unix()),
			}),
			setCookie: true,
			wantCode:  http.StatusUnauthorized,
		},
		{
			name:      "wrong algorithm",
			token:     signed(jwt.SigningMethodHS512, secret, validClaims()),
			setCookie: true,
			wantCode:  http.StatusUnauthorized,
		},
	}

	fake, api := newFakeAPI(t)
	_, proxy := newTestProxy(t, api.URL, time.Time{})
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			req := consoleRequest(t, proxy.URL+testConsolePath+"index.html", "", nil)
			if tc.setCookie {
				req.AddCookie(&http.Cookie{Name: defaultSessionCookieName, Value: tc.token})
			}
			resp, err := proxy.Client().Do(req)
			if err != nil {
				t.Fatalf("request: %v", err)
			}
			defer func() { _ = resp.Body.Close() }()
			if resp.StatusCode != tc.wantCode {
				body, _ := io.ReadAll(resp.Body)
				t.Fatalf("status = %d, want %d (body %q)", resp.StatusCode, tc.wantCode, body)
			}
			if tc.wantCode == http.StatusOK {
				body, _ := io.ReadAll(resp.Body)
				if !strings.Contains(string(body), "Virtual machine console") {
					t.Errorf("unexpected page body: %q", body)
				}
			}
		})
	}
	if reviews := fake.snapshotSARs(); len(reviews) != 0 {
		t.Errorf("static requests created %d SubjectAccessReviews, want 0", len(reviews))
	}
}

func TestConsoleAuthorization(t *testing.T) {
	now := time.Now()
	token := validSession(t, now)

	t.Run("rejects requests without a session before reviewing", func(t *testing.T) {
		fake, api := newFakeAPI(t)
		_, proxy := newTestProxy(t, api.URL, time.Time{})
		req := consoleRequest(t, proxy.URL+testConsolePath+"vnc", "", nil)
		resp, err := proxy.Client().Do(req)
		if err != nil {
			t.Fatalf("request: %v", err)
		}
		defer func() { _ = resp.Body.Close() }()
		if resp.StatusCode != http.StatusUnauthorized {
			t.Fatalf("status = %d, want 401", resp.StatusCode)
		}
		if reviews := fake.snapshotSARs(); len(reviews) != 0 {
			t.Fatalf("created %d SubjectAccessReviews, want 0", len(reviews))
		}
	})

	t.Run("denies a denied SubjectAccessReview with 403", func(t *testing.T) {
		fake, api := newFakeAPI(t)
		fake.allowed = false
		_, proxy := newTestProxy(t, api.URL, time.Time{})
		req := consoleRequest(t, proxy.URL+testConsolePath+"vnc", token, map[string]string{
			testHeaderRemoteUser:    testSpoofedUser,
			testHeaderAuthorization: "Bearer spoofed",
		})
		resp, err := proxy.Client().Do(req)
		if err != nil {
			t.Fatalf("request: %v", err)
		}
		defer func() { _ = resp.Body.Close() }()
		if resp.StatusCode != http.StatusForbidden {
			t.Fatalf("status = %d, want 403", resp.StatusCode)
		}
		reviews := fake.snapshotSARs()
		if len(reviews) != 1 {
			t.Fatalf("SubjectAccessReviews = %d, want 1", len(reviews))
		}
		spec := reviews[0].Spec
		if spec.User != testUser {
			t.Errorf("review user = %q, want %q", spec.User, testUser)
		}
		attrs := spec.ResourceAttributes
		if attrs == nil {
			t.Fatal("review has no resource attributes")
		}
		if attrs.Namespace != testNamespace || attrs.Verb != "get" || attrs.Group != "ai.cubestack.io" ||
			attrs.Resource != "vmenvironments" || attrs.Name != testVMName {
			t.Errorf("resource attributes = %+v", *attrs)
		}
	})

	t.Run("reports review failures as 500", func(t *testing.T) {
		fake, api := newFakeAPI(t)
		fake.sarStatus = http.StatusInternalServerError
		_, proxy := newTestProxy(t, api.URL, time.Time{})
		req := consoleRequest(t, proxy.URL+testConsolePath+"vnc", token, nil)
		resp, err := proxy.Client().Do(req)
		if err != nil {
			t.Fatalf("request: %v", err)
		}
		defer func() { _ = resp.Body.Close() }()
		if resp.StatusCode != http.StatusInternalServerError {
			t.Fatalf("status = %d, want 500", resp.StatusCode)
		}
	})

	t.Run("allowed request forwards only handshake headers with the service account token", func(t *testing.T) {
		fake, api := newFakeAPI(t)
		fake.consoleStatus = http.StatusNotFound
		_, proxy := newTestProxy(t, api.URL, time.Time{})
		req := consoleRequest(t, proxy.URL+testConsolePath+"vnc", token, map[string]string{
			testHeaderRemoteUser:    testSpoofedUser,
			testHeaderForwardedFor:  "203.0.113.9",
			testHeaderAuthorization: "Bearer spoofed",
		})
		resp, err := proxy.Client().Do(req)
		if err != nil {
			t.Fatalf("request: %v", err)
		}
		defer func() { _ = resp.Body.Close() }()
		if resp.StatusCode != http.StatusNotFound {
			t.Fatalf("status = %d, want upstream 404", resp.StatusCode)
		}
		path, header := fake.snapshotUpstream()
		if path != testUpstreamPre+"vnc" {
			t.Errorf("upstream path = %q, want %q", path, testUpstreamPre+"vnc")
		}
		if got := header.Get(testHeaderAuthorization); got != "Bearer "+testSAToken {
			t.Errorf("upstream Authorization = %q", got)
		}
		for _, dropped := range []string{"Cookie", testHeaderRemoteUser, testHeaderForwardedFor, "X-Forwarded-User"} {
			if got := header.Get(dropped); got != "" {
				t.Errorf("upstream header %s = %q, want it dropped", dropped, got)
			}
		}
	})
}
