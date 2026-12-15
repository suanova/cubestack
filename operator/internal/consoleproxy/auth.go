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
	"context"
	"fmt"
	"net/http"

	"github.com/golang-jwt/jwt/v5"
	authzv1 "k8s.io/api/authorization/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

const (
	// defaultSessionCookieName and defaultSessionCookieTTL mirror the portal's
	// web/lib/auth/session.ts.
	defaultSessionCookieName = "cubestack-session"

	vmEnvironmentGroup    = "ai.cubestack.io"
	vmEnvironmentResource = "vmenvironments"
)

// sessionClaims are the portal session's JWT claims. The portal mints HS256
// tokens with the session secret, a non-empty subject, and numeric iat and
// exp; verification accepts exactly those.
type sessionClaims struct {
	jwt.RegisteredClaims
}

// sessionUser returns the subject of a valid platform session cookie on the
// request. Any missing, malformed, expired, or tampered cookie yields false.
func (s *server) sessionUser(r *http.Request) (string, bool) {
	cookie, err := r.Cookie(s.cookieName)
	if err != nil || cookie.Value == "" {
		return "", false
	}
	claims := &sessionClaims{}
	token, err := jwt.ParseWithClaims(cookie.Value, claims, func(t *jwt.Token) (any, error) {
		if t.Method != jwt.SigningMethodHS256 {
			return nil, fmt.Errorf("unexpected signing method %q", t.Method.Alg())
		}
		return s.secret, nil
	}, jwt.WithValidMethods([]string{jwt.SigningMethodHS256.Alg()}), jwt.WithExpirationRequired())
	if err != nil || !token.Valid {
		return "", false
	}
	// The portal requires sub, iat, and exp; exp was validated by the parser.
	if claims.Subject == "" || claims.IssuedAt == nil || claims.ExpiresAt == nil {
		return "", false
	}
	return claims.Subject, true
}

// authorize asks the API server whether user may get the named VMEnvironment
// in namespace. Project membership is decided only by RBAC.
func (s *server) authorize(ctx context.Context, user, namespace, name string) (bool, error) {
	review := &authzv1.SubjectAccessReview{
		Spec: authzv1.SubjectAccessReviewSpec{
			User: user,
			ResourceAttributes: &authzv1.ResourceAttributes{
				Namespace: namespace,
				Verb:      "get",
				Group:     vmEnvironmentGroup,
				Resource:  vmEnvironmentResource,
				Name:      name,
			},
		},
	}
	result, err := s.authz.Create(ctx, review, metav1.CreateOptions{})
	if err != nil {
		return false, err
	}
	return result.Status.Allowed, nil
}
