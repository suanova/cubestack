package httpapi

import (
	"archive/zip"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"k8s.io/apimachinery/pkg/types"

	"github.com/suanova/cubestack/fileservice/internal/resolve"
	"github.com/suanova/cubestack/fileservice/internal/store"
	"github.com/suanova/cubestack/fileservice/internal/vfs"
)

type stubResolver struct {
	vol *resolve.Volume
	err error
}

func (s *stubResolver) Resolve(context.Context, string, string, types.UID) (*resolve.Volume, error) {
	return s.vol, s.err
}

func discardLogger() *slog.Logger {
	return slog.New(slog.NewTextHandler(io.Discard, nil))
}

func newSpace(t *testing.T, files map[string][]byte) string {
	t.Helper()
	root := t.TempDir()
	for name, body := range files {
		path := filepath.Join(root, name)
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			t.Fatalf("mkdir: %v", err)
		}
		if err := os.WriteFile(path, body, 0o644); err != nil {
			t.Fatalf("write: %v", err)
		}
	}
	return root
}

func newServer(t *testing.T, resolver Resolver, mountRoot string) *Server {
	t.Helper()
	return New(resolver, Config{
		MountRoot:       mountRoot,
		PreviewMaxBytes: 1024,
		MaxDirEntries:   100,
		MaxDirDepth:     4,
		MaxZipEntries:   100,
		MaxDirScan:      100,
		MaxConcurrent:   2,
		OpTimeout:       5 * time.Second,
	}, discardLogger())
}

func do(t *testing.T, srv *Server, method, target string, uid string) *httptest.ResponseRecorder {
	t.Helper()
	req := httptest.NewRequest(method, target, nil)
	if uid != "" {
		req.Header.Set("X-PVC-UID", uid)
	}
	rec := httptest.NewRecorder()
	srv.Handler().ServeHTTP(rec, req)
	return rec
}

// decodeError reads the JSON error body the API contract promises.
func decodeError(t *testing.T, rec *httptest.ResponseRecorder) errorBody {
	t.Helper()
	var body errorBody
	if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
		t.Fatalf("decode error body %q: %v", rec.Body, err)
	}
	return body
}

const base = "/internal/v1/namespaces/research-a/pvcs/data-7c91f2"

func TestHealthAndReadiness(t *testing.T) {
	root := newSpace(t, nil)
	srv := newServer(t, &stubResolver{}, root)
	if rec := do(t, srv, http.MethodGet, "/healthz", ""); rec.Code != http.StatusOK {
		t.Errorf("healthz = %d", rec.Code)
	}
	if rec := do(t, srv, http.MethodGet, "/readyz", ""); rec.Code != http.StatusOK {
		t.Errorf("readyz = %d", rec.Code)
	}

	missing := newServer(t, &stubResolver{}, filepath.Join(root, "absent"))
	if rec := do(t, missing, http.MethodGet, "/readyz", ""); rec.Code != http.StatusServiceUnavailable {
		t.Errorf("readyz without the mount = %d, want 503", rec.Code)
	}
}

func TestFileAccessReportsReady(t *testing.T) {
	root := newSpace(t, nil)
	srv := newServer(t, &stubResolver{vol: &resolve.Volume{SpaceRoot: root}}, root)

	rec := do(t, srv, http.MethodGet, base+"/file-access", "uid-1")
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, body = %s", rec.Code, rec.Body)
	}
	var body struct {
		State string `json:"state"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if body.State != "Ready" {
		t.Errorf("state = %q, want Ready", body.State)
	}
}

func TestPreviewServesTextAndRefusesBinary(t *testing.T) {
	root := newSpace(t, map[string][]byte{"note.md": []byte("hi"), "bin.dat": {0x00, 0x01}})
	srv := newServer(t, &stubResolver{vol: &resolve.Volume{SpaceRoot: root}}, root)

	rec := do(t, srv, http.MethodGet, base+"/preview?path=note.md", "uid-1")
	if rec.Code != http.StatusOK || rec.Body.String() != "hi" {
		t.Errorf("status = %d, body = %q", rec.Code, rec.Body.String())
	}
	if ct := rec.Header().Get("Content-Type"); ct != "text/plain; charset=utf-8" {
		t.Errorf("content-type = %q", ct)
	}
	// A preview must never be cached: the user may lose access to the space.
	if cc := rec.Header().Get("Cache-Control"); cc != "no-store" {
		t.Errorf("cache-control = %q, want no-store", cc)
	}

	rec = do(t, srv, http.MethodGet, base+"/preview?path=bin.dat", "uid-1")
	if rec.Code != http.StatusUnsupportedMediaType {
		t.Errorf("binary preview status = %d, want 415", rec.Code)
	}
	if code := decodeError(t, rec).Code; code != codeNotText {
		t.Errorf("binary preview code = %q, want %q", code, codeNotText)
	}
}

func TestPreviewTooLargeIsRejected(t *testing.T) {
	root := newSpace(t, map[string][]byte{"big.txt": bytes.Repeat([]byte("x"), 4096)})
	srv := newServer(t, &stubResolver{vol: &resolve.Volume{SpaceRoot: root}}, root)

	rec := do(t, srv, http.MethodGet, base+"/preview?path=big.txt", "uid-1")
	if rec.Code != http.StatusRequestEntityTooLarge {
		t.Fatalf("status = %d, want 413", rec.Code)
	}
	if code := decodeError(t, rec).Code; code != codeTooLarge {
		t.Errorf("code = %q, want %q", code, codeTooLarge)
	}
}

func TestPreviewMissingFileIsNotFound(t *testing.T) {
	root := newSpace(t, nil)
	srv := newServer(t, &stubResolver{vol: &resolve.Volume{SpaceRoot: root}}, root)

	rec := do(t, srv, http.MethodGet, base+"/preview?path=absent.txt", "uid-1")
	if rec.Code != http.StatusNotFound {
		t.Errorf("status = %d, want 404", rec.Code)
	}
}

func TestDownloadServesFile(t *testing.T) {
	root := newSpace(t, map[string][]byte{"a.txt": []byte("hello")})
	srv := newServer(t, &stubResolver{vol: &resolve.Volume{SpaceRoot: root}}, root)

	rec := do(t, srv, http.MethodGet, base+"/download?path=a.txt", "uid-1")
	if rec.Code != http.StatusOK || rec.Body.String() != "hello" {
		t.Errorf("status = %d, body = %q", rec.Code, rec.Body.String())
	}
	if ct := rec.Header().Get("Content-Type"); ct != "application/octet-stream" {
		t.Errorf("content-type = %q", ct)
	}
	if cd := rec.Header().Get("Content-Disposition"); cd != `attachment; filename="a.txt"` {
		t.Errorf("content-disposition = %q", cd)
	}
	if cl := rec.Header().Get("Content-Length"); cl != "5" {
		t.Errorf("content-length = %q, want 5", cl)
	}
}

func TestDownloadServesDirectoryArchive(t *testing.T) {
	root := newSpace(t, map[string][]byte{"a.txt": []byte("hello"), "dir/b.txt": []byte("B")})
	srv := newServer(t, &stubResolver{vol: &resolve.Volume{SpaceRoot: root}}, root)

	rec := do(t, srv, http.MethodGet, base+"/download?path=dir", "uid-1")
	if rec.Code != http.StatusOK {
		t.Fatalf("dir download status = %d", rec.Code)
	}
	if ct := rec.Header().Get("Content-Type"); ct != "application/zip" {
		t.Errorf("dir content-type = %q", ct)
	}
	if cd := rec.Header().Get("Content-Disposition"); cd != `attachment; filename="dir.zip"` {
		t.Errorf("dir content-disposition = %q", cd)
	}
	zr, err := zip.NewReader(bytes.NewReader(rec.Body.Bytes()), int64(rec.Body.Len()))
	if err != nil {
		t.Fatalf("zip: %v", err)
	}
	names := []string{}
	for _, f := range zr.File {
		names = append(names, f.Name)
	}
	if len(names) != 2 || names[0] != "dir/" || names[1] != "dir/b.txt" {
		t.Errorf("zip names = %v", names)
	}
}

// TestDownloadPassesCleanedPath: store.Zip names entries from rel and mis-names
// them if it carries a trailing slash or a redundant separator, so the handler
// must hand it exactly the vfs.Rel-cleaned path, never the raw query value.
func TestDownloadPassesCleanedPath(t *testing.T) {
	root := newSpace(t, map[string][]byte{"dir/b.txt": []byte("B")})
	srv := newServer(t, &stubResolver{vol: &resolve.Volume{SpaceRoot: root}}, root)

	var got string
	srv.downloadFile = func(_ *vfs.FS, rel string, w io.Writer) error {
		got = rel
		_, err := io.WriteString(w, "B")
		return err
	}
	if rec := do(t, srv, http.MethodGet, base+"/download?path=dir//b.txt", "uid-1"); rec.Code != http.StatusOK {
		t.Fatalf("status = %d", rec.Code)
	}
	if got != "dir/b.txt" {
		t.Errorf("path handed to store = %q, want dir/b.txt", got)
	}
}

// TestArchiveLimitsComeFromConfig pins the mapping from the service limits onto
// store.Limits: the archive's own entry cap bounds MaxEntries, the per-directory
// scan window bounds ScanBudget, and depth bounds the walk.
func TestArchiveLimitsComeFromConfig(t *testing.T) {
	root := newSpace(t, map[string][]byte{"dir/a.txt": []byte("A")})
	srv := New(&stubResolver{vol: &resolve.Volume{SpaceRoot: root}}, Config{
		PreviewMaxBytes: 1024,
		MaxDirEntries:   100,
		MaxDirDepth:     4,
		MaxZipEntries:   7,
		MaxDirScan:      9,
		MaxConcurrent:   2,
		OpTimeout:       5 * time.Second,
	}, discardLogger())

	var got store.Limits
	srv.zip = func(_ context.Context, _ *vfs.FS, _ string, _ io.Writer, limits store.Limits) error {
		got = limits
		return nil
	}
	if rec := do(t, srv, http.MethodGet, base+"/download?path=dir", "uid-1"); rec.Code != http.StatusOK {
		t.Fatalf("status = %d", rec.Code)
	}
	if got.MaxDepth != 4 || got.MaxEntries != 7 || got.ScanBudget != 9 {
		t.Errorf("limits = %+v, want MaxDepth=4 MaxEntries=7 ScanBudget=9", got)
	}
}

// assertAbortHandlerPanic runs fn and requires it to panic with
// http.ErrAbortHandler: the net/http idiom that closes the connection without
// dumping a stack trace to the log.
func assertAbortHandlerPanic(t *testing.T, fn func()) {
	t.Helper()
	defer func() {
		switch r := recover(); r {
		case http.ErrAbortHandler:
		case nil:
			t.Error("handler returned normally; want the connection aborted")
		default:
			t.Errorf("panic = %v, want http.ErrAbortHandler", r)
		}
	}()
	fn()
}

// TestArchiveFailureAbortsTheConnection: store.Zip never finalises a failed
// archive, so once the response has started the only honest failure is a broken
// transfer. The handler must cut the connection, not return a valid-looking
// short zip.
func TestArchiveFailureAbortsTheConnection(t *testing.T) {
	root := newSpace(t, map[string][]byte{"dir/a.txt": []byte("A")})
	srv := newServer(t, &stubResolver{vol: &resolve.Volume{SpaceRoot: root}}, root)
	srv.zip = func(_ context.Context, _ *vfs.FS, _ string, w io.Writer, _ store.Limits) error {
		// Bytes really reach the wire before the failure, as they would for a
		// directory that outgrows the entry cap mid-archive.
		if _, err := io.WriteString(w, "PK\x03\x04partial"); err != nil {
			return err
		}
		return errors.New("archive failed mid-stream")
	}

	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodGet, base+"/download?path=dir", nil)
	req.Header.Set("X-PVC-UID", "uid-1")
	assertAbortHandlerPanic(t, func() { srv.Handler().ServeHTTP(rec, req) })
	if rec.Code != http.StatusOK {
		t.Errorf("status before the abort = %d, want 200", rec.Code)
	}
	if ct := rec.Header().Get("Content-Type"); ct != "application/zip" {
		t.Errorf("content-type = %q, want application/zip", ct)
	}
}

// TestDownloadFailureAbortsTheConnection is the same rule for a plain file: the
// header is already out, so a stream error must break the transfer.
func TestDownloadFailureAbortsTheConnection(t *testing.T) {
	root := newSpace(t, map[string][]byte{"a.txt": []byte("hello")})
	srv := newServer(t, &stubResolver{vol: &resolve.Volume{SpaceRoot: root}}, root)
	srv.downloadFile = func(_ *vfs.FS, _ string, w io.Writer) error {
		if _, err := io.WriteString(w, "hel"); err != nil {
			return err
		}
		return errors.New("read failed mid-stream")
	}

	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodGet, base+"/download?path=a.txt", nil)
	req.Header.Set("X-PVC-UID", "uid-1")
	assertAbortHandlerPanic(t, func() { srv.Handler().ServeHTTP(rec, req) })
	if rec.Code != http.StatusOK {
		t.Errorf("status before the abort = %d, want 200", rec.Code)
	}
}

func TestMissingUIDIsRejected(t *testing.T) {
	root := newSpace(t, map[string][]byte{"a.txt": []byte("A")})
	srv := newServer(t, &stubResolver{vol: &resolve.Volume{SpaceRoot: root}}, root)

	for _, target := range []string{base + "/file-access", base + "/preview?path=a.txt", base + "/download?path=a.txt"} {
		rec := do(t, srv, http.MethodGet, target, "")
		if rec.Code != http.StatusBadRequest {
			t.Errorf("%s: status = %d, want 400", target, rec.Code)
		}
	}
}

func TestResolverErrorsMapToStatusAndCode(t *testing.T) {
	root := newSpace(t, nil)
	cases := []struct {
		err    error
		status int
		code   string
	}{
		{resolve.ErrNotFound, http.StatusNotFound, codeNotFound},
		{resolve.ErrUIDMismatch, http.StatusConflict, codeUIDMismatch},
		{resolve.ErrNotManaged, http.StatusNotFound, codeNotManaged},
		{resolve.ErrDeleting, http.StatusConflict, codeDeleting},
		{resolve.ErrNotBound, http.StatusConflict, codeNotBound},
		{resolve.ErrUnsupported, http.StatusUnprocessableEntity, codeUnsupported},
		{resolve.ErrConfig, http.StatusInternalServerError, codeConfig},
		{resolve.ErrUnavailable, http.StatusServiceUnavailable, codeUnavailable},
	}
	for _, tc := range cases {
		srv := newServer(t, &stubResolver{err: tc.err}, root)
		rec := do(t, srv, http.MethodGet, base+"/file-access", "uid-1")
		if rec.Code != tc.status {
			t.Errorf("%v: status = %d, want %d", tc.err, rec.Code, tc.status)
		}
		if code := decodeError(t, rec).Code; code != tc.code {
			t.Errorf("%v: code = %q, want %q", tc.err, code, tc.code)
		}
	}
}

func TestPathEscapeIsRejected(t *testing.T) {
	root := newSpace(t, map[string][]byte{"a.txt": []byte("A")})
	srv := newServer(t, &stubResolver{vol: &resolve.Volume{SpaceRoot: root}}, root)

	for _, p := range []string{"..%2Fetc%2Fpasswd", "%2Fetc%2Fpasswd"} {
		rec := do(t, srv, http.MethodGet, base+"/preview?path="+p, "uid-1")
		if rec.Code != http.StatusBadRequest {
			t.Errorf("path %q: status = %d, want 400", p, rec.Code)
		}
		if code := decodeError(t, rec).Code; code != codeBadPath {
			t.Errorf("path %q: code = %q, want %q", p, code, codeBadPath)
		}
	}
}

// TestUnopenableSpaceIsUnavailable: the resolver may hand back a root that the
// process cannot open (e.g. a torn-down mount), which is a storage outage, not a
// programming error.
func TestUnopenableSpaceIsUnavailable(t *testing.T) {
	root := newSpace(t, nil)
	srv := newServer(t, &stubResolver{vol: &resolve.Volume{SpaceRoot: root}}, root)
	srv.open = func(string) (*vfs.FS, error) { return nil, errors.New("mount is gone") }

	rec := do(t, srv, http.MethodGet, base+"/preview?path=a.txt", "uid-1")
	if rec.Code != http.StatusServiceUnavailable {
		t.Fatalf("status = %d, want 503", rec.Code)
	}
	if code := decodeError(t, rec).Code; code != codeUnavailable {
		t.Errorf("code = %q, want %q", code, codeUnavailable)
	}
}

// gateResolver blocks the first Resolve until it is released, so a test can hold
// the concurrency slot open.
type gateResolver struct {
	entered chan struct{}
	release chan struct{}
	calls   atomic.Int32
	vol     *resolve.Volume
}

func (g *gateResolver) Resolve(context.Context, string, string, types.UID) (*resolve.Volume, error) {
	if g.calls.Add(1) == 1 {
		close(g.entered)
		<-g.release
	}
	return g.vol, nil
}

func TestMaxConcurrentBoundsInFlightRequests(t *testing.T) {
	root := newSpace(t, nil)
	resolver := &gateResolver{
		entered: make(chan struct{}),
		release: make(chan struct{}),
		vol:     &resolve.Volume{SpaceRoot: root},
	}
	srv := New(resolver, Config{
		MountRoot:       root,
		PreviewMaxBytes: 1024,
		MaxDirEntries:   100,
		MaxDirDepth:     4,
		MaxZipEntries:   100,
		MaxDirScan:      100,
		MaxConcurrent:   1,
		OpTimeout:       5 * time.Second,
	}, discardLogger())

	var wg sync.WaitGroup
	first := make(chan struct{})
	wg.Add(1)
	go func() {
		defer wg.Done()
		do(t, srv, http.MethodGet, base+"/file-access", "uid-1")
		close(first)
	}()

	<-resolver.entered // the first request holds the only slot

	second := make(chan struct{})
	wg.Add(1)
	go func() {
		defer wg.Done()
		do(t, srv, http.MethodGet, base+"/file-access", "uid-1")
		close(second)
	}()

	select {
	case <-second:
		t.Fatal("second request ran while the only concurrency slot was held")
	case <-time.After(100 * time.Millisecond):
	}

	close(resolver.release)
	wg.Wait()
	select {
	case <-first:
	case <-time.After(5 * time.Second):
		t.Fatal("first request never finished")
	}
}

// ctxResolver only returns when the request context ends, so OpTimeout is what
// unblocks it.
type ctxResolver struct{ vol *resolve.Volume }

func (c *ctxResolver) Resolve(ctx context.Context, _, _ string, _ types.UID) (*resolve.Volume, error) {
	<-ctx.Done()
	return c.vol, ctx.Err()
}

func TestOpTimeoutCancelsResolution(t *testing.T) {
	root := newSpace(t, nil)
	srv := New(&ctxResolver{vol: &resolve.Volume{SpaceRoot: root}}, Config{
		MountRoot:       root,
		PreviewMaxBytes: 1024,
		MaxDirEntries:   100,
		MaxDirDepth:     4,
		MaxZipEntries:   100,
		MaxDirScan:      100,
		MaxConcurrent:   2,
		OpTimeout:       50 * time.Millisecond,
	}, discardLogger())

	start := time.Now()
	rec := do(t, srv, http.MethodGet, base+"/file-access", "uid-1")
	if elapsed := time.Since(start); elapsed < 50*time.Millisecond {
		t.Errorf("returned after %s, want the op timeout to have fired", elapsed)
	}
	if rec.Code != http.StatusServiceUnavailable {
		t.Errorf("status = %d, want 503", rec.Code)
	}
}

func TestAccessLogRecordsStatusAndPath(t *testing.T) {
	root := newSpace(t, nil)
	var buf bytes.Buffer
	srv := New(&stubResolver{vol: &resolve.Volume{SpaceRoot: root}}, Config{
		MountRoot:       root,
		PreviewMaxBytes: 1024,
		MaxDirEntries:   100,
		MaxDirDepth:     4,
		MaxZipEntries:   100,
		MaxDirScan:      100,
		MaxConcurrent:   2,
		OpTimeout:       5 * time.Second,
	}, slog.New(slog.NewTextHandler(&buf, nil)))

	if rec := do(t, srv, http.MethodGet, base+"/preview?path=absent.txt", "uid-1"); rec.Code != http.StatusNotFound {
		t.Fatalf("status = %d, want 404", rec.Code)
	}
	logged := buf.String()
	if !strings.Contains(logged, "status=404") {
		t.Errorf("access log does not record the status: %q", logged)
	}
	if !strings.Contains(logged, base+"/preview") {
		t.Errorf("access log does not record the path: %q", logged)
	}
}
