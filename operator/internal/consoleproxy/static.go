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
	"embed"
	"io/fs"
	"net/http"
	"strings"
)

// staticFiles carries the bundled console pages and their vendored libraries.
// The URL prefix varies per environment, so the pages use relative URLs.
//
//go:embed all:static
var staticFiles embed.FS

var staticServer = func() http.Handler {
	root, err := fs.Sub(staticFiles, "static")
	if err != nil {
		panic(err)
	}
	return http.FileServer(http.FS(root))
}()

// handleStatic serves the console pages to requests carrying a valid platform
// session. No per-asset authorization call is made: the assets are identical
// for every environment, and the websocket connection is what is authorized.
func (s *server) handleStatic(w http.ResponseWriter, r *http.Request, sub string) {
	for segment := range strings.SplitSeq(sub, "/") {
		if segment == "." || segment == ".." || strings.ContainsAny(segment, "\\\x00") {
			http.NotFound(w, r)
			return
		}
	}
	if _, ok := s.sessionUser(r); !ok {
		http.Error(w, "unauthorized", http.StatusUnauthorized)
		return
	}
	w.Header().Set("X-Content-Type-Options", "nosniff")
	req := r.Clone(r.Context())
	req.URL.Path = "/" + sub
	req.URL.RawPath = ""
	req.RequestURI = ""
	staticServer.ServeHTTP(w, req)
}
