package httpapi

import (
	"archive/zip"
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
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

func do(t *testing.T, srv *Server, target string, uid string) *httptest.ResponseRecorder {
	t.Helper()
	req := httptest.NewRequest(http.MethodGet, target, nil)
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

// TestFilesOmitsNamesThatJSONCannotCarry: encoding/json would replace the bytes
// with U+FFFD and so name a file that does not exist. The entry is absent from
// the listing instead — the archive still carries it, and an explicit path
// reaches it.
func TestFilesOmitsNamesThatJSONCannotCarry(t *testing.T) {
	const raw = "bad\xff.txt"
	root := newSpace(t, map[string][]byte{"ok.txt": []byte("ok"), raw: []byte("bad")})
	srv := newServer(t, &stubResolver{vol: &resolve.Volume{SpaceRoot: root}}, root)

	rec := do(t, srv, base+"/files", "uid-1")
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200", rec.Code)
	}
	if got := entryNames(decodeList(t, rec).Entries); !slices.Equal(got, []string{"ok.txt"}) {
		t.Errorf("names = %v, want [ok.txt]", got)
	}
	if strings.Contains(rec.Body.String(), "�") {
		t.Errorf("listing carries a replacement character: %q", rec.Body.String())
	}
}

func TestHealthAndReadiness(t *testing.T) {
	root := newSpace(t, nil)
	srv := newServer(t, &stubResolver{}, root)
	if rec := do(t, srv, "/healthz", ""); rec.Code != http.StatusOK {
		t.Errorf("healthz = %d", rec.Code)
	}
	if rec := do(t, srv, "/readyz", ""); rec.Code != http.StatusOK {
		t.Errorf("readyz = %d", rec.Code)
	}

	missing := newServer(t, &stubResolver{}, filepath.Join(root, "absent"))
	if rec := do(t, missing, "/readyz", ""); rec.Code != http.StatusServiceUnavailable {
		t.Errorf("readyz without the mount = %d, want 503", rec.Code)
	}
}

func TestFileAccessReportsReady(t *testing.T) {
	root := newSpace(t, nil)
	srv := newServer(t, &stubResolver{vol: &resolve.Volume{SpaceRoot: root}}, root)

	rec := do(t, srv, base+"/file-access", "uid-1")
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

	rec := do(t, srv, base+"/preview?path=note.md", "uid-1")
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

	rec = do(t, srv, base+"/preview?path=bin.dat", "uid-1")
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

	rec := do(t, srv, base+"/preview?path=big.txt", "uid-1")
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

	rec := do(t, srv, base+"/preview?path=absent.txt", "uid-1")
	if rec.Code != http.StatusNotFound {
		t.Errorf("status = %d, want 404", rec.Code)
	}
}

func TestDownloadServesFile(t *testing.T) {
	root := newSpace(t, map[string][]byte{"a.txt": []byte("hello")})
	srv := newServer(t, &stubResolver{vol: &resolve.Volume{SpaceRoot: root}}, root)

	rec := do(t, srv, base+"/download?path=a.txt", "uid-1")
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

	rec := do(t, srv, base+"/download?path=dir", "uid-1")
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

// TestDownloadRootArchiveIsNamedAfterTheSpace: for the space root rel is ".", so
// path.Base would render the archive as "..zip". The space name is the sensible
// name, and it is server-side either way.
func TestDownloadRootArchiveIsNamedAfterTheSpace(t *testing.T) {
	root := newSpace(t, map[string][]byte{"dir/b.txt": []byte("B")})
	srv := newServer(t, &stubResolver{vol: &resolve.Volume{PVCName: "data-7c91f2", SpaceRoot: root}}, root)

	rec := do(t, srv, base+"/download", "uid-1")
	if rec.Code != http.StatusOK {
		t.Fatalf("root download status = %d", rec.Code)
	}
	if cd := rec.Header().Get("Content-Disposition"); cd != `attachment; filename="data-7c91f2.zip"` {
		t.Errorf("root content-disposition = %q", cd)
	}
}

// TestDownloadPassesCleanedPath: store.Zip names entries from rel and mis-names
// them if it carries a trailing slash or a redundant separator, so the handler
// must hand it exactly the vfs.Rel-cleaned path, never the raw query value.
func TestDownloadPassesCleanedPath(t *testing.T) {
	root := newSpace(t, map[string][]byte{"dir/b.txt": []byte("B")})
	srv := newServer(t, &stubResolver{vol: &resolve.Volume{SpaceRoot: root}}, root)

	var got string
	srv.downloadFile = func(file *os.File, _ int64, w io.Writer) error {
		got = file.Name()
		_, err := io.WriteString(w, "B")
		return err
	}
	if rec := do(t, srv, base+"/download?path=dir//b.txt", "uid-1"); rec.Code != http.StatusOK {
		t.Fatalf("status = %d", rec.Code)
	}
	if !strings.HasSuffix(got, filepath.Join("dir", "b.txt")) {
		t.Errorf("file opened for streaming = %q, want the cleaned dir/b.txt", got)
	}
}

// TestDownloadContentLengthMatchesStreamedDescriptor pins the stat-then-open
// fix: the declared length comes from the same descriptor the bytes are read
// from, never from a separate path stat that a concurrent replace could make
// stale.
func TestDownloadContentLengthMatchesStreamedDescriptor(t *testing.T) {
	root := newSpace(t, map[string][]byte{"a.txt": []byte("hello")})
	srv := newServer(t, &stubResolver{vol: &resolve.Volume{SpaceRoot: root}}, root)

	srv.downloadFile = func(file *os.File, _ int64, w io.Writer) error {
		info, err := file.Stat()
		if err != nil {
			return err
		}
		declared := w.(http.ResponseWriter).Header().Get("Content-Length")
		if want := strconv.FormatInt(info.Size(), 10); declared != want {
			t.Errorf("content-length = %q, want the streamed descriptor's size %q", declared, want)
		}
		_, err = io.Copy(w, file)
		return err
	}

	rec := do(t, srv, base+"/download?path=a.txt", "uid-1")
	if rec.Code != http.StatusOK || rec.Body.String() != "hello" {
		t.Errorf("status = %d, body = %q", rec.Code, rec.Body.String())
	}
	if cl := rec.Header().Get("Content-Length"); cl != "5" {
		t.Errorf("content-length = %q, want 5", cl)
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
	if rec := do(t, srv, base+"/download?path=dir", "uid-1"); rec.Code != http.StatusOK {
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
	srv.downloadFile = func(_ *os.File, _ int64, w io.Writer) error {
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
		rec := do(t, srv, target, "")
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
		rec := do(t, srv, base+"/file-access", "uid-1")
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
		rec := do(t, srv, base+"/preview?path="+p, "uid-1")
		if rec.Code != http.StatusBadRequest {
			t.Errorf("path %q: status = %d, want 400", p, rec.Code)
		}
		if code := decodeError(t, rec).Code; code != codeBadPath {
			t.Errorf("path %q: code = %q, want %q", p, code, codeBadPath)
		}
	}
}

// TestPathThroughAFileIsRejected: a path that descends through a regular file
// makes the open fail with ENOTDIR. That is a client mistake, so it must answer
// with an invalid-path error rather than the 500 the default branch would give.
func TestPathThroughAFileIsRejected(t *testing.T) {
	root := newSpace(t, map[string][]byte{"notes.txt": []byte("N")})
	srv := newServer(t, &stubResolver{vol: &resolve.Volume{SpaceRoot: root}}, root)

	rec := do(t, srv, base+"/download?path=notes.txt%2Fchild", "uid-1")
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("status = %d, want 400", rec.Code)
	}
	if code := decodeError(t, rec).Code; code != codeBadPath {
		t.Errorf("code = %q, want %q", code, codeBadPath)
	}
}

// TestSpecialFileReportsFileTypeNotStorage: a FIFO is an unservable entry, not an
// unsupported storage backend, and the BFF tells the two apart by the code.
func TestSpecialFileReportsFileTypeNotStorage(t *testing.T) {
	root := newSpace(t, nil)
	if err := syscall.Mkfifo(filepath.Join(root, "pipe"), 0o600); err != nil {
		t.Skipf("mkfifo unavailable: %v", err)
	}
	srv := newServer(t, &stubResolver{vol: &resolve.Volume{SpaceRoot: root}}, root)

	rec := do(t, srv, base+"/preview?path=pipe", "uid-1")
	if rec.Code != http.StatusUnprocessableEntity {
		t.Fatalf("status = %d, want 422", rec.Code)
	}
	if code := decodeError(t, rec).Code; code != codeFileType {
		t.Errorf("code = %q, want %q", code, codeFileType)
	}
}

// TestUnopenableSpaceIsUnavailable: the resolver may hand back a root that the
// process cannot open (e.g. a torn-down mount), which is a storage outage, not a
// programming error.
func TestUnopenableSpaceIsUnavailable(t *testing.T) {
	root := newSpace(t, nil)
	srv := newServer(t, &stubResolver{vol: &resolve.Volume{SpaceRoot: root}}, root)
	srv.open = func(string) (*vfs.FS, error) { return nil, errors.New("mount is gone") }

	rec := do(t, srv, base+"/preview?path=a.txt", "uid-1")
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
		do(t, srv, base+"/file-access", "uid-1")
		close(first)
	}()

	<-resolver.entered // the first request holds the only slot

	second := make(chan struct{})
	wg.Add(1)
	go func() {
		defer wg.Done()
		do(t, srv, base+"/file-access", "uid-1")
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

// TestAdmissionTimeoutReturnsServerBusy: a request that cannot get a concurrency
// slot within AdmissionTimeout is declined with 503 SERVER_BUSY rather than left
// waiting on the slot forever. A download holds its slot for the whole stream, so
// without this bound a few long downloads would make every later request queue
// indefinitely.
func TestAdmissionTimeoutReturnsServerBusy(t *testing.T) {
	root := newSpace(t, nil)
	resolver := &gateResolver{
		entered: make(chan struct{}),
		release: make(chan struct{}),
		vol:     &resolve.Volume{SpaceRoot: root},
	}
	srv := New(resolver, Config{
		MountRoot:        root,
		PreviewMaxBytes:  1024,
		MaxDirEntries:    100,
		MaxDirDepth:      4,
		MaxZipEntries:    100,
		MaxDirScan:       100,
		MaxConcurrent:    1,
		OpTimeout:        5 * time.Second,
		AdmissionTimeout: 50 * time.Millisecond,
	}, discardLogger())

	// The first request holds the only concurrency slot inside Resolve.
	first := make(chan struct{})
	go func() {
		defer close(first)
		do(t, srv, base+"/file-access", "uid-1")
	}()
	<-resolver.entered

	start := time.Now()
	rec := do(t, srv, base+"/file-access", "uid-1")
	elapsed := time.Since(start)

	close(resolver.release)
	select {
	case <-first:
	case <-time.After(5 * time.Second):
		t.Fatal("first request never finished")
	}

	if rec.Code != http.StatusServiceUnavailable {
		t.Fatalf("status = %d, body = %s; want 503", rec.Code, rec.Body)
	}
	if code := decodeError(t, rec).Code; code != codeServerBusy {
		t.Errorf("code = %q, want %q", code, codeServerBusy)
	}
	if elapsed < 50*time.Millisecond {
		t.Errorf("declined after %s, want the admission timeout to have fired", elapsed)
	}
	if elapsed > 5*time.Second {
		t.Errorf("declined after %s, want it bounded by the admission timeout", elapsed)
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
	rec := do(t, srv, base+"/file-access", "uid-1")
	if elapsed := time.Since(start); elapsed < 50*time.Millisecond {
		t.Errorf("returned after %s, want the op timeout to have fired", elapsed)
	}
	if rec.Code != http.StatusServiceUnavailable {
		t.Errorf("status = %d, want 503", rec.Code)
	}
}

// lateResolver returns a valid volume only once the request deadline has passed,
// so the handler reaches the listing with an already-expired context.
type lateResolver struct{ vol *resolve.Volume }

func (l *lateResolver) Resolve(ctx context.Context, _, _ string, _ types.UID) (*resolve.Volume, error) {
	<-ctx.Done()
	return l.vol, nil
}

// TestFilesDeadlineMapsToGatewayTimeout: vfs.ReadDir returns the context error
// once the OpTimeout deadline passes, so a listing that runs out of time is a 504
// REQUEST_TIMEOUT, not an internal error.
func TestFilesDeadlineMapsToGatewayTimeout(t *testing.T) {
	root := newSpace(t, map[string][]byte{"a": []byte("a")})
	srv := New(&lateResolver{vol: &resolve.Volume{SpaceRoot: root}}, Config{
		MountRoot:       root,
		PreviewMaxBytes: 1024,
		MaxDirEntries:   100,
		MaxDirDepth:     4,
		MaxZipEntries:   100,
		MaxDirScan:      100,
		MaxConcurrent:   2,
		OpTimeout:       30 * time.Millisecond,
	}, discardLogger())

	rec := do(t, srv, base+"/files?path=.", "uid-1")
	if rec.Code != http.StatusGatewayTimeout {
		t.Fatalf("status = %d, body = %s; want 504", rec.Code, rec.Body)
	}
	if code := decodeError(t, rec).Code; code != codeTimeout {
		t.Errorf("code = %q, want %q", code, codeTimeout)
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

	if rec := do(t, srv, base+"/preview?path=absent.txt", "uid-1"); rec.Code != http.StatusNotFound {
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

// listBody mirrors the /files response so tests can assert its shape; the cursor
// is opaque and only round-tripped, never interpreted.
type listBody struct {
	Path       string      `json:"path"`
	Entries    []listEntry `json:"entries"`
	Status     string      `json:"status"`
	NextCursor string      `json:"nextCursor"`
}

func decodeList(t *testing.T, rec *httptest.ResponseRecorder) listBody {
	t.Helper()
	var body listBody
	if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
		t.Fatalf("decode list body %q: %v", rec.Body, err)
	}
	return body
}

func entryNames(entries []listEntry) []string {
	names := make([]string, 0, len(entries))
	for _, e := range entries {
		names = append(names, e.Name)
	}
	return names
}

// TestFilesListsEntriesInNameOrder: a directory that fits in one page comes back
// name-ordered and complete, and a completed listing carries no next cursor.
func TestFilesListsEntriesInNameOrder(t *testing.T) {
	root := newSpace(t, map[string][]byte{"dir/a.txt": []byte("A"), "b.txt": []byte("B")})
	srv := newServer(t, &stubResolver{vol: &resolve.Volume{SpaceRoot: root}}, root)

	rec := do(t, srv, base+"/files?path=.", "uid-1")
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, body = %s", rec.Code, rec.Body)
	}
	// A listing names a space the caller may lose access to; like a preview it must
	// never be cached.
	if cc := rec.Header().Get("Cache-Control"); cc != "no-store" {
		t.Errorf("cache-control = %q, want no-store", cc)
	}
	body := decodeList(t, rec)
	if body.Path != "." {
		t.Errorf("path = %q, want .", body.Path)
	}
	if got, want := entryNames(body.Entries), []string{"b.txt", "dir"}; !slices.Equal(got, want) {
		t.Errorf("entries = %v, want name order %v", got, want)
	}
	if body.Status != "complete" {
		t.Errorf("status = %q, want complete", body.Status)
	}
	if body.NextCursor != "" {
		t.Errorf("nextCursor = %q, want none on a completed listing", body.NextCursor)
	}
}

// TestFilesPagesThroughEveryEntryOnce follows the cursor from page to page and
// requires the union to be the whole directory, with no name seen twice.
func TestFilesPagesThroughEveryEntryOnce(t *testing.T) {
	root := newSpace(t, map[string][]byte{
		"a": []byte("a"), "b": []byte("b"), "c": []byte("c"), "d": []byte("d"), "e": []byte("e"),
	})
	srv := newServer(t, &stubResolver{vol: &resolve.Volume{SpaceRoot: root}}, root)

	after := ""
	seen := map[string]bool{}
	var union, statuses []string
	for {
		target := base + "/files?path=.&limit=2"
		if after != "" {
			target += "&after=" + after
		}
		rec := do(t, srv, target, "uid-1")
		if rec.Code != http.StatusOK {
			t.Fatalf("page %d: status = %d, body = %s", len(statuses)+1, rec.Code, rec.Body)
		}
		body := decodeList(t, rec)
		statuses = append(statuses, body.Status)
		for _, e := range body.Entries {
			if seen[e.Name] {
				t.Errorf("entry %q returned twice", e.Name)
			}
			seen[e.Name] = true
			union = append(union, e.Name)
		}
		if body.NextCursor == "" {
			break
		}
		after = body.NextCursor
		if len(statuses) > 10 {
			t.Fatal("paging did not terminate")
		}
	}
	if want := []string{"more", "more", "complete"}; !slices.Equal(statuses, want) {
		t.Errorf("statuses = %v, want %v", statuses, want)
	}
	slices.Sort(union)
	if want := []string{"a", "b", "c", "d", "e"}; !slices.Equal(union, want) {
		t.Errorf("union = %v, want %v", union, want)
	}
}

// TestFilesClampsLimitToMaxDirEntries: a limit above the configured cap is
// clamped, and the clamped page still offers the rest of the directory.
func TestFilesClampsLimitToMaxDirEntries(t *testing.T) {
	root := newSpace(t, map[string][]byte{
		"a": []byte("a"), "b": []byte("b"), "c": []byte("c"), "d": []byte("d"), "e": []byte("e"),
	})
	srv := New(&stubResolver{vol: &resolve.Volume{SpaceRoot: root}}, Config{
		MountRoot:       root,
		PreviewMaxBytes: 1024,
		MaxDirEntries:   3,
		MaxDirDepth:     4,
		MaxZipEntries:   100,
		MaxDirScan:      100,
		MaxConcurrent:   2,
		OpTimeout:       5 * time.Second,
	}, discardLogger())

	rec := do(t, srv, base+"/files?path=.&limit=50", "uid-1")
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, body = %s", rec.Code, rec.Body)
	}
	body := decodeList(t, rec)
	if len(body.Entries) != 3 {
		t.Errorf("entries = %v, want the clamped page of 3", entryNames(body.Entries))
	}
	if body.Status != "more" || body.NextCursor == "" {
		t.Errorf("status = %q, cursor = %q; a clamped page over a larger dir must offer more", body.Status, body.NextCursor)
	}
}

func TestFilesRejectsBadLimit(t *testing.T) {
	root := newSpace(t, map[string][]byte{"a": []byte("a")})
	srv := newServer(t, &stubResolver{vol: &resolve.Volume{SpaceRoot: root}}, root)

	for _, limit := range []string{"0", "-3", "abc", "1.5"} {
		rec := do(t, srv, base+"/files?path=.&limit="+limit, "uid-1")
		if rec.Code != http.StatusBadRequest {
			t.Errorf("limit=%s: status = %d, want 400", limit, rec.Code)
		}
		if code := decodeError(t, rec).Code; code != codeBadLimit {
			t.Errorf("limit=%s: code = %q, want %q", limit, code, codeBadLimit)
		}
	}
}

func TestFilesRejectsBadCursor(t *testing.T) {
	root := newSpace(t, map[string][]byte{"a": []byte("a")})
	srv := newServer(t, &stubResolver{vol: &resolve.Volume{SpaceRoot: root}}, root)

	// "YS50eHQ=" is valid base64url but padded; the cursor is emitted unpadded
	// and only that form is accepted. "a" is not a decodable length.
	for _, after := range []string{"!!!", "a", "YS50eHQ="} {
		rec := do(t, srv, base+"/files?path=.&after="+after, "uid-1")
		if rec.Code != http.StatusBadRequest {
			t.Errorf("after=%s: status = %d, want 400", after, rec.Code)
		}
		if code := decodeError(t, rec).Code; code != codeBadCursor {
			t.Errorf("after=%s: code = %q, want %q", after, code, codeBadCursor)
		}
	}
}

// TestFilesCursorPastMissingNameStillLists: a name cursor is a position, not a
// lookup; a name that has since vanished starts the page at the next one.
func TestFilesCursorPastMissingNameStillLists(t *testing.T) {
	root := newSpace(t, map[string][]byte{
		"a": []byte("a"), "b": []byte("b"), "d": []byte("d"), "e": []byte("e"), // "c" is absent
	})
	srv := newServer(t, &stubResolver{vol: &resolve.Volume{SpaceRoot: root}}, root)

	cursor := base64.RawURLEncoding.EncodeToString([]byte("c"))
	rec := do(t, srv, base+"/files?path=.&after="+cursor, "uid-1")
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, body = %s", rec.Code, rec.Body)
	}
	body := decodeList(t, rec)
	if got, want := entryNames(body.Entries), []string{"d", "e"}; !slices.Equal(got, want) {
		t.Errorf("entries = %v, want %v", got, want)
	}
	if body.Status != "complete" {
		t.Errorf("status = %q, want complete", body.Status)
	}
}

// TestFilesWindowLimitedPagingReachesTerminal drives the clipped-window path: a
// scan budget smaller than the directory makes the first page window-limited, and
// paging ends on the short window-exhausted page that follows. That page still
// carries entries, but windowExhausted is terminal: it must come back without a
// cursor, because the window holds no unconsumed names.
func TestFilesWindowLimitedPagingReachesTerminal(t *testing.T) {
	root := newSpace(t, map[string][]byte{
		"a": []byte("a"), "b": []byte("b"), "c": []byte("c"), "d": []byte("d"),
		"e": []byte("e"), "f": []byte("f"), "g": []byte("g"), "h": []byte("h"),
	})
	srv := New(&stubResolver{vol: &resolve.Volume{SpaceRoot: root}}, Config{
		MountRoot:       root,
		PreviewMaxBytes: 1024,
		MaxDirEntries:   2,
		MaxDirDepth:     4,
		MaxZipEntries:   100,
		MaxDirScan:      3,
		MaxConcurrent:   2,
		OpTimeout:       5 * time.Second,
	}, discardLogger())

	after := ""
	pages := 0
	var last listBody
	for {
		target := base + "/files?path=."
		if after != "" {
			target += "&after=" + after
		}
		rec := do(t, srv, target, "uid-1")
		if rec.Code != http.StatusOK {
			t.Fatalf("page %d: status = %d, body = %s", pages+1, rec.Code, rec.Body)
		}
		body := decodeList(t, rec)
		if pages == 0 {
			if body.Status != "moreWindowLimited" {
				t.Fatalf("first status = %q, want moreWindowLimited", body.Status)
			}
			if body.NextCursor == "" {
				t.Fatal("a window-limited page with entries must carry a cursor")
			}
			if len(body.Entries) != 2 {
				t.Fatalf("first page = %v, want a full page of 2", entryNames(body.Entries))
			}
		}
		last = body
		pages++
		if body.NextCursor == "" {
			break
		}
		after = body.NextCursor
		if pages > 20 {
			t.Fatal("paging did not terminate")
		}
	}
	if pages != 2 {
		t.Fatalf("pages = %d, want 2: the short windowExhausted page is terminal", pages)
	}
	// The second page holds the last unconsumed name in the window (one entry, as
	// the window had three names and the first page consumed two), reports
	// windowExhausted and, being terminal, offers no cursor.
	if last.Status != "windowExhausted" || len(last.Entries) != 1 || last.NextCursor != "" {
		t.Errorf("terminal page = %v, status %q, cursor %q; want 1 entry + windowExhausted + no cursor",
			entryNames(last.Entries), last.Status, last.NextCursor)
	}
}

// TestFilesCursorPastWindowReturnsEmptyTerminal is the other terminal shape: once
// the cursor sorts past every name in the clipped window the window is empty, so
// the page must come back empty with windowExhausted and no cursor rather than
// keep offering more.
func TestFilesCursorPastWindowReturnsEmptyTerminal(t *testing.T) {
	root := newSpace(t, map[string][]byte{
		"a": []byte("a"), "b": []byte("b"), "c": []byte("c"), "d": []byte("d"),
		"e": []byte("e"), "f": []byte("f"), "g": []byte("g"), "h": []byte("h"),
	})
	srv := New(&stubResolver{vol: &resolve.Volume{SpaceRoot: root}}, Config{
		MountRoot:       root,
		PreviewMaxBytes: 1024,
		MaxDirEntries:   2,
		MaxDirDepth:     4,
		MaxZipEntries:   100,
		MaxDirScan:      3,
		MaxConcurrent:   2,
		OpTimeout:       5 * time.Second,
	}, discardLogger())

	// "z" sorts after every name in the directory, so it sorts past the whole
	// clipped window whatever readdir's order put in it.
	cursor := base64.RawURLEncoding.EncodeToString([]byte("z"))
	rec := do(t, srv, base+"/files?path=.&after="+cursor, "uid-1")
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, body = %s", rec.Code, rec.Body)
	}
	body := decodeList(t, rec)
	if body.Status != "windowExhausted" || len(body.Entries) != 0 || body.NextCursor != "" {
		t.Errorf("page = %v, status %q, cursor %q; want empty + windowExhausted + no cursor",
			entryNames(body.Entries), body.Status, body.NextCursor)
	}
}

// TestFilesEntryMetadata: directories report size 0 and every modTime is RFC3339
// in UTC.
func TestFilesEntryMetadata(t *testing.T) {
	root := t.TempDir()
	if err := os.WriteFile(filepath.Join(root, "data.txt"), []byte("hello"), 0o644); err != nil {
		t.Fatalf("write: %v", err)
	}
	if err := os.Mkdir(filepath.Join(root, "sub"), 0o755); err != nil {
		t.Fatalf("mkdir: %v", err)
	}
	want := time.Date(2026, 12, 7, 9, 0, 0, 0, time.UTC)
	if err := os.Chtimes(filepath.Join(root, "data.txt"), want, want); err != nil {
		t.Fatalf("chtimes: %v", err)
	}
	srv := newServer(t, &stubResolver{vol: &resolve.Volume{SpaceRoot: root}}, root)

	body := decodeList(t, do(t, srv, base+"/files?path=.", "uid-1"))
	byName := map[string]listEntry{}
	for _, e := range body.Entries {
		byName[e.Name] = e
	}
	file, ok := byName["data.txt"]
	if !ok {
		t.Fatalf("data.txt missing from %v", entryNames(body.Entries))
	}
	if file.IsDir || file.Size != 5 {
		t.Errorf("data.txt = %+v, want a 5-byte file", file)
	}
	sub, ok := byName["sub"]
	if !ok {
		t.Fatalf("sub missing from %v", entryNames(body.Entries))
	}
	if !sub.IsDir || sub.Size != 0 {
		t.Errorf("sub = %+v, want a directory of size 0", sub)
	}
	for _, e := range body.Entries {
		if !strings.HasSuffix(e.ModTime, "Z") {
			t.Errorf("%s modTime = %q, want RFC3339 UTC (…Z)", e.Name, e.ModTime)
		}
		parsed, err := time.Parse(time.RFC3339, e.ModTime)
		if err != nil {
			t.Errorf("%s modTime %q: %v", e.Name, e.ModTime, err)
		} else if parsed.Location() != time.UTC {
			t.Errorf("%s modTime = %q, want UTC", e.Name, e.ModTime)
		}
	}
	if parsed, err := time.Parse(time.RFC3339, file.ModTime); err != nil || !parsed.Equal(want) {
		t.Errorf("data.txt modTime = %q, want %s", file.ModTime, want.Format(time.RFC3339))
	}
}

// TestFilesResponseCarriesNoExtraFields pins the response to the four contract
// fields: no scan count or other internal knob leaks into the payload.
func TestFilesResponseCarriesNoExtraFields(t *testing.T) {
	root := newSpace(t, map[string][]byte{"dir/a.txt": []byte("A"), "b.txt": []byte("B")})
	srv := newServer(t, &stubResolver{vol: &resolve.Volume{SpaceRoot: root}}, root)

	rec := do(t, srv, base+"/files?path=.", "uid-1")
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, body = %s", rec.Code, rec.Body)
	}
	var raw map[string]json.RawMessage
	if err := json.Unmarshal(rec.Body.Bytes(), &raw); err != nil {
		t.Fatalf("decode: %v", err)
	}
	allowed := map[string]bool{"path": true, "entries": true, "status": true, "nextCursor": true}
	for k := range raw {
		if !allowed[k] {
			t.Errorf("unexpected top-level field %q", k)
		}
	}
	var entries []map[string]json.RawMessage
	if err := json.Unmarshal(raw["entries"], &entries); err != nil {
		t.Fatalf("decode entries: %v", err)
	}
	entryAllowed := map[string]bool{"name": true, "isDir": true, "size": true, "modTime": true}
	for _, e := range entries {
		for k := range e {
			if !entryAllowed[k] {
				t.Errorf("unexpected entry field %q", k)
			}
		}
	}
}
