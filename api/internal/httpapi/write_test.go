package httpapi

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	"k8s.io/apimachinery/pkg/types"

	"github.com/suanova/cubestack/api/internal/config"
	"github.com/suanova/cubestack/api/internal/resolve"
	"github.com/suanova/cubestack/api/internal/store"
	"github.com/suanova/cubestack/api/internal/vfs"
)

// requireOwnerChown skips a case this process cannot run.
//
// Committing a file the space's owner cannot be given is refused by design, so a
// test that expects a committed file has to be able to give it away. The service
// runs as root and always can; a developer's run is usually uid 1000, which is
// the container type's owner; a CI runner that is neither would only be testing
// the refusal.
func requireOwnerChown(t *testing.T, uid, gid int) {
	t.Helper()
	if os.Geteuid() == 0 || (os.Getuid() == uid && os.Getgid() == gid) {
		return
	}
	t.Skipf("cannot chown to %d:%d as uid %d", uid, gid, os.Getuid())
}

// writeServer is the read tests' server with what the write path needs: a space
// whose type is known (so its owner is), and limits small enough to reach.
func writeServer(t *testing.T, root string, tune func(*Config)) *Server {
	t.Helper()
	cfg := Config{
		MountRoot:       root,
		PreviewMaxBytes: 1024,
		MaxDirEntries:   100,
		MaxDirDepth:     4,
		MaxZipEntries:   100,
		MaxDirScan:      100,
		MaxConcurrent:   2,
		OpTimeout:       5 * time.Second,
		UploadMaxBytes:  1 << 20,
		UploadTimeout:   time.Minute,
	}
	if tune != nil {
		tune(&cfg)
	}
	return New(&stubResolver{vol: &resolve.Volume{
		Namespace: "research-a",
		PVCName:   "data-7c91f2",
		PVCUID:    "uid-1",
		SpaceRoot: root,
		Type:      config.DataSpaceTypeContainer,
	}}, cfg, discardLogger())
}

func doReq(t *testing.T, srv *Server, method, target string, body io.Reader) *httptest.ResponseRecorder {
	t.Helper()
	req := httptest.NewRequest(method, target, body)
	req.Header.Set("X-PVC-UID", "uid-1")
	rec := httptest.NewRecorder()
	srv.Handler().ServeHTTP(rec, req)
	return rec
}

func jsonBody(v any) io.Reader {
	body, _ := json.Marshal(v)
	return strings.NewReader(string(body))
}

const containerOwner = 1000

// TestTheStagingDirectoryIsRefusedByEveryRoute: hiding it from a listing is not
// the same as refusing to name it, and every route takes a path.
func TestTheStagingDirectoryIsRefusedByEveryRoute(t *testing.T) {
	root := newSpace(t, nil)
	staging := filepath.Join(root, vfs.TempDirName)
	if err := os.MkdirAll(staging, 0o700); err != nil {
		t.Fatalf("mkdir staging: %v", err)
	}
	if err := os.WriteFile(filepath.Join(staging, "up-1"), []byte("in flight"), 0o600); err != nil {
		t.Fatalf("seed staging: %v", err)
	}
	srv := writeServer(t, root, nil)

	reads := []string{
		base + "/files?path=" + vfs.TempDirName,
		base + "/files?path=" + vfs.TempDirName + "/up-1",
		base + "/preview?path=" + vfs.TempDirName + "/up-1",
		base + "/download?path=" + vfs.TempDirName + "/up-1",
		base + "/download?path=" + vfs.TempDirName,
	}
	for _, target := range reads {
		rec := do(t, srv, target, "uid-1")
		if rec.Code != http.StatusBadRequest {
			t.Errorf("%s = %d, want 400", target, rec.Code)
		}
		if code := decodeError(t, rec).Code; code != codeBadPath {
			t.Errorf("%s code = %q, want %q", target, code, codeBadPath)
		}
	}

	writes := []struct {
		method, target string
		body           io.Reader
	}{
		{http.MethodPost, base + "/uploads?path=" + vfs.TempDirName + "/up-2", strings.NewReader("x")},
		{http.MethodPost, base + "/directories", jsonBody(map[string]string{"path": vfs.TempDirName + "/sub"})},
		{http.MethodPost, base + "/rename", jsonBody(map[string]string{"path": vfs.TempDirName + "/up-1", "newName": "moved"})},
		{http.MethodPost, base + "/rename", jsonBody(map[string]string{"path": "notes", "newName": vfs.TempDirName})},
		{http.MethodDelete, base + "/entry?path=" + vfs.TempDirName + "&recursive=true", nil},
	}
	for _, w := range writes {
		rec := doReq(t, srv, w.method, w.target, w.body)
		if rec.Code != http.StatusBadRequest {
			t.Errorf("%s %s = %d, want 400", w.method, w.target, rec.Code)
		}
	}
	// Nothing the refusals touched is gone: the staging file is still there for
	// the sweep to decide about.
	if _, err := os.Lstat(filepath.Join(staging, "up-1")); err != nil {
		t.Errorf("a refused request removed the staging file: %v", err)
	}
}

func TestUploadCommitsAndIsInvisibleWhileItRuns(t *testing.T) {
	requireOwnerChown(t, containerOwner, containerOwner)
	root := newSpace(t, nil)
	srv := writeServer(t, root, nil)

	// The parent has to exist, and creating it is the client's call — which is
	// also how a directory upload walks a tree.
	if rec := doReq(t, srv, http.MethodPost, base+"/directories", jsonBody(map[string]string{"path": "notes"})); rec.Code != http.StatusNoContent {
		t.Fatalf("create notes = %d, body %s", rec.Code, rec.Body)
	}

	rec := doReq(t, srv, http.MethodPost, base+"/uploads?path=notes/hello.txt", strings.NewReader("hello"))
	if rec.Code != http.StatusCreated {
		t.Fatalf("upload = %d, body %s", rec.Code, rec.Body)
	}
	var created struct {
		Path string `json:"path"`
		Size int64  `json:"size"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &created); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if created.Path != "notes/hello.txt" || created.Size != 5 {
		t.Errorf("created = %+v, want the path it was given and 5 bytes", created)
	}
	if body, err := os.ReadFile(filepath.Join(root, "notes", "hello.txt")); err != nil || string(body) != "hello" {
		t.Fatalf("committed content = %q, %v", body, err)
	}
	// The staging directory the upload went through is not part of the listing.
	list := do(t, srv, base+"/files?path=.", "uid-1")
	if names := entryNames(decodeList(t, list).Entries); len(names) != 1 || names[0] != "notes" {
		t.Errorf("listing = %v, want [notes]", names)
	}
}

func TestUploadRefusesWhatItCannotSettle(t *testing.T) {
	root := newSpace(t, map[string][]byte{"taken.txt": []byte("first")})

	// A name that is already there: refused before a byte is sent, and refused
	// again at the commit if it appears meanwhile.
	srv := writeServer(t, root, nil)
	rec := doReq(t, srv, http.MethodPost, base+"/uploads?path=taken.txt", strings.NewReader("second"))
	if rec.Code != http.StatusConflict {
		t.Fatalf("upload onto an existing name = %d, want 409", rec.Code)
	}
	if code := decodeError(t, rec).Code; code != codeFileExists {
		t.Errorf("code = %q, want %q", code, codeFileExists)
	}
	if body, _ := os.ReadFile(filepath.Join(root, "taken.txt")); string(body) != "first" {
		t.Errorf("the existing file changed: %q", body)
	}

	// The staging directory is not reachable through the API.
	rec = doReq(t, srv, http.MethodPost, base+"/uploads?path="+vfs.TempDirName+"/up-1", strings.NewReader("x"))
	if rec.Code != http.StatusBadRequest {
		t.Errorf("upload into the staging directory = %d, want 400", rec.Code)
	}

	// A space whose type is missing has no owner to give the file to, and the
	// design forbids guessing one.
	untyped := New(&stubResolver{vol: &resolve.Volume{SpaceRoot: newSpace(t, nil), PVCUID: "uid-1"}}, Config{
		MountRoot: root, MaxConcurrent: 1, MaxDirEntries: 10, MaxDirScan: 10, MaxDirDepth: 2, OpTimeout: time.Second,
		UploadMaxBytes: 1 << 20, UploadTimeout: time.Minute,
	}, discardLogger())
	rec = doReq(t, untyped, http.MethodPost, base+"/uploads?path=x.txt", strings.NewReader("x"))
	if rec.Code != http.StatusUnprocessableEntity {
		t.Fatalf("upload into an untyped space = %d, want 422", rec.Code)
	}
	if code := decodeError(t, rec).Code; code != codeTypeInvalid {
		t.Errorf("code = %q, want %q", code, codeTypeInvalid)
	}

	// Over the cap: refused, and nothing committed. No chown happens on this
	// path, so this case runs wherever the tests do.
	capped := writeServer(t, newSpace(t, nil), func(c *Config) { c.UploadMaxBytes = 8 })
	rec = doReq(t, capped, http.MethodPost, base+"/uploads?path=big.bin", strings.NewReader(strings.Repeat("x", 64)))
	if rec.Code != http.StatusRequestEntityTooLarge {
		t.Fatalf("upload over the cap = %d, want 413", rec.Code)
	}
}

// TestUploadCutsOffAClientThatStopsSending drives a real server, because the
// property under test is a deadline on the connection: a handler wrapper that
// hides the ResponseWriter turns it into a no-op, and a recorder cannot tell.
func TestUploadCutsOffAClientThatStopsSending(t *testing.T) {
	root := newSpace(t, nil)
	srv := writeServer(t, root, func(c *Config) { c.UploadTimeout = 300 * time.Millisecond })
	ts := httptest.NewServer(srv.Handler())
	defer ts.Close()

	conn, err := net.Dial("tcp", strings.TrimPrefix(ts.URL, "http://"))
	if err != nil {
		t.Fatalf("dial the test server: %v", err)
	}
	defer func() { _ = conn.Close() }()

	// Headers, then a body that never completes. Without the read deadline this
	// read blocks forever, holding one of the replica's concurrency slots.
	_, _ = fmt.Fprintf(conn, "POST %s/uploads?path=stalled.txt HTTP/1.1\r\nHost: test\r\nX-PVC-UID: uid-1\r\nContent-Length: 10\r\n\r\n", base)
	if _, err := conn.Write([]byte("abc")); err != nil {
		t.Fatalf("write the partial body: %v", err)
	}

	if err := conn.SetReadDeadline(time.Now().Add(10 * time.Second)); err != nil {
		t.Fatalf("set the test read deadline: %v", err)
	}
	answer, err := io.ReadAll(conn)
	if err != nil {
		t.Fatalf("the stalled upload was never answered: %v", err)
	}
	if !strings.Contains(string(answer), "504") {
		t.Errorf("the stalled upload was answered with %q, want a 504 timeout", firstLine(answer))
	}
	if _, err := os.Lstat(filepath.Join(root, "stalled.txt")); !os.IsNotExist(err) {
		t.Error("a stalled upload committed a file")
	}
}

func firstLine(b []byte) string {
	if i := strings.IndexByte(string(b), '\n'); i >= 0 {
		return strings.TrimSpace(string(b[:i]))
	}
	return strings.TrimSpace(string(b))
}

// TestStorageFullIsReportedAsSpaceFull covers the CephFS subvolume quota: the
// kernel answers EDQUOT/ENOSPC on a full space, and the protocol must call that
// a full data space rather than a generic internal failure (design §9.4).
func TestStorageFullIsReportedAsSpaceFull(t *testing.T) {
	for _, cause := range []error{syscall.EDQUOT, syscall.ENOSPC} {
		root := newSpace(t, nil)
		srv := writeServer(t, root, nil)
		rec := httptest.NewRecorder()
		err := &os.PathError{Op: "write", Path: filepath.Join(vfs.TempDirName, "up-1"), Err: cause}
		srv.writeMutationError(rec, err)
		if rec.Code != http.StatusInsufficientStorage {
			t.Fatalf("%v: status = %d, want %d", cause, rec.Code, http.StatusInsufficientStorage)
		}
		if got := rec.Header().Get("Cache-Control"); got != "no-store" {
			t.Errorf("%v: cache-control = %q, want no-store", cause, got)
		}
		body := decodeError(t, rec)
		if body.Code != codeSpaceFull {
			t.Errorf("%v: code = %q, want %q", cause, body.Code, codeSpaceFull)
		}
	}
}

func TestUploadNeedsItsParentToExist(t *testing.T) {
	root := newSpace(t, nil)
	srv := writeServer(t, root, nil)
	rec := doReq(t, srv, http.MethodPost, base+"/uploads?path=missing/hello.txt", strings.NewReader("x"))
	if rec.Code != http.StatusNotFound {
		t.Fatalf("upload into a missing directory = %d, want 404", rec.Code)
	}
	if code := decodeError(t, rec).Code; code != codeEntryMissing {
		t.Errorf("code = %q, want %q", code, codeEntryMissing)
	}
}

// flakyResolver answers the request's own resolve and fails the recheck, which
// is the shape of a space deleted while its bytes were in flight.
type flakyResolver struct {
	vol   *resolve.Volume
	calls int
}

func (f *flakyResolver) Resolve(_ context.Context, _, _ string, _ types.UID) (*resolve.Volume, error) {
	f.calls++
	if f.calls > 1 {
		return nil, resolve.ErrDeleting
	}
	return f.vol, nil
}

func TestUploadRefusesToCommitWhenTheSpaceWentAway(t *testing.T) {
	root := newSpace(t, nil)
	resolver := &flakyResolver{vol: &resolve.Volume{SpaceRoot: root, PVCUID: "uid-1", Type: config.DataSpaceTypeContainer}}
	srv := New(resolver, Config{
		MountRoot: root, MaxConcurrent: 1, MaxDirEntries: 10, MaxDirScan: 10, MaxDirDepth: 2, OpTimeout: time.Second,
		UploadMaxBytes: 1 << 20, UploadTimeout: time.Minute,
	}, discardLogger())

	rec := doReq(t, srv, http.MethodPost, base+"/uploads?path=doc.txt", strings.NewReader("payload"))
	if rec.Code != http.StatusConflict {
		t.Fatalf("upload whose recheck failed = %d, want 409 (the space is deleting)", rec.Code)
	}
	if code := decodeError(t, rec).Code; code != codeDeleting {
		t.Errorf("code = %q, want %q", code, codeDeleting)
	}
	if _, err := os.Lstat(filepath.Join(root, "doc.txt")); !os.IsNotExist(err) {
		t.Error("the file was committed into a space that was going away")
	}
	if entries, _ := os.ReadDir(filepath.Join(root, vfs.TempDirName)); len(entries) != 0 {
		t.Errorf("the staging file outlived the refused upload: %v", entries)
	}
}

// TestCreateDirectoryIsIdempotent: the two creates succeed and the second is not
// a conflict. Creating a directory gives it to the space's owner, so this needs
// the permission the service's container has and a developer's run may not.
func TestCreateDirectoryIsIdempotent(t *testing.T) {
	requireOwnerChown(t, containerOwner, containerOwner)
	root := newSpace(t, nil)
	srv := writeServer(t, root, nil)

	for _, path := range []string{"notes", "notes"} {
		rec := doReq(t, srv, http.MethodPost, base+"/directories", jsonBody(map[string]string{"path": path}))
		if rec.Code != http.StatusNoContent {
			t.Fatalf("create %q = %d, want 204", path, rec.Code)
		}
	}
	if info, err := os.Stat(filepath.Join(root, "notes")); err != nil || !info.IsDir() {
		t.Fatalf("notes is not a directory: %v", err)
	}
}

// TestCreateDirectoryDoesNotCommitWhatItCannotOwn is the mirror of the guard
// above: this one runs where the process *cannot* give a directory to the
// container type's owner (a CI runner that is neither root nor 1000), and pins
// that the request fails instead of leaving a directory nobody can write to.
func TestCreateDirectoryDoesNotCommitWhatItCannotOwn(t *testing.T) {
	if os.Geteuid() == 0 || os.Getuid() == containerOwner {
		t.Skip("this process can give a directory to the container type's owner")
	}
	root := newSpace(t, nil)
	srv := writeServer(t, root, nil)

	rec := doReq(t, srv, http.MethodPost, base+"/directories", jsonBody(map[string]string{"path": "notes"}))
	if rec.Code != http.StatusInternalServerError {
		t.Fatalf("create directory = %d, want 500 (the owner cannot be set)", rec.Code)
	}
	if _, err := os.Lstat(filepath.Join(root, "notes")); !os.IsNotExist(err) {
		t.Error("a directory that could not be given to the space's owner was left behind")
	}
}

// TestCreateDirectoryRefusesWhatIsThere covers the refusals, none of which
// creates anything — so they run wherever the tests do, owner permission or not.
func TestCreateDirectoryRefusesWhatIsThere(t *testing.T) {
	root := newSpace(t, map[string][]byte{"file.txt": []byte("x")})
	srv := writeServer(t, root, nil)

	rec := doReq(t, srv, http.MethodPost, base+"/directories", jsonBody(map[string]string{"path": "file.txt"}))
	if rec.Code != http.StatusConflict {
		t.Fatalf("create onto a file = %d, want 409", rec.Code)
	}
	if code := decodeError(t, rec).Code; code != codeNotADir {
		t.Errorf("code = %q, want %q", code, codeNotADir)
	}

	rec = doReq(t, srv, http.MethodPost, base+"/directories", jsonBody(map[string]string{"path": vfs.TempDirName}))
	if rec.Code != http.StatusBadRequest {
		t.Errorf("create in the staging directory = %d, want 400", rec.Code)
	}
	rec = doReq(t, srv, http.MethodPost, base+"/directories", strings.NewReader("not json"))
	if rec.Code != http.StatusBadRequest {
		t.Errorf("create with a malformed body = %d, want 400", rec.Code)
	}
	if code := decodeError(t, rec).Code; code != codeBadRequest {
		t.Errorf("code = %q, want %q", code, codeBadRequest)
	}
}

func TestRenameMovesWithinTheDirectoryAndRefusesToReplace(t *testing.T) {
	root := newSpace(t, map[string][]byte{"hello.txt": []byte("one"), "taken.txt": []byte("two")})
	srv := writeServer(t, root, nil)

	rec := doReq(t, srv, http.MethodPost, base+"/rename", jsonBody(map[string]string{"path": "hello.txt", "newName": "hello-v2.txt"}))
	if rec.Code != http.StatusNoContent {
		t.Fatalf("rename = %d, body %s", rec.Code, rec.Body)
	}
	if body, err := os.ReadFile(filepath.Join(root, "hello-v2.txt")); err != nil || string(body) != "one" {
		t.Fatalf("renamed content = %q, %v", body, err)
	}

	rec = doReq(t, srv, http.MethodPost, base+"/rename", jsonBody(map[string]string{"path": "hello-v2.txt", "newName": "taken.txt"}))
	if rec.Code != http.StatusConflict {
		t.Fatalf("rename onto an existing name = %d, want 409", rec.Code)
	}
	if code := decodeError(t, rec).Code; code != codeFileExists {
		t.Errorf("code = %q, want %q", code, codeFileExists)
	}
	if body, _ := os.ReadFile(filepath.Join(root, "taken.txt")); string(body) != "two" {
		t.Errorf("the target was replaced: %q", body)
	}

	// newName is one component: a separator would be a move into a subdirectory.
	rec = doReq(t, srv, http.MethodPost, base+"/rename", jsonBody(map[string]string{"path": "hello-v2.txt", "newName": "notes/x.txt"}))
	if rec.Code != http.StatusBadRequest {
		t.Errorf("rename with a path in newName = %d, want 400", rec.Code)
	}
	rec = doReq(t, srv, http.MethodPost, base+"/rename", jsonBody(map[string]string{"path": "hello-v2.txt", "newName": vfs.TempDirName}))
	if rec.Code != http.StatusBadRequest {
		t.Errorf("rename onto the staging directory = %d, want 400", rec.Code)
	}
	// The space root is not a thing to rename, and saying so beats the EBUSY a
	// rename of "." would surface as an internal error.
	rec = doReq(t, srv, http.MethodPost, base+"/rename", jsonBody(map[string]string{"path": ".", "newName": "whole-space"}))
	if rec.Code != http.StatusBadRequest {
		t.Errorf("renaming the space root = %d, want 400", rec.Code)
	}

	// An entry the read side would not serve is refused with the code it uses
	// there, not with an internal error.
	if err := syscall.Mkfifo(filepath.Join(root, "pipe"), 0o600); err != nil {
		t.Skipf("mkfifo unavailable: %v", err)
	}
	rec = doReq(t, srv, http.MethodPost, base+"/rename", jsonBody(map[string]string{"path": "pipe", "newName": "pipe2"}))
	if rec.Code != http.StatusUnprocessableEntity {
		t.Fatalf("renaming a FIFO = %d, want 422", rec.Code)
	}
	if code := decodeError(t, rec).Code; code != codeFileType {
		t.Errorf("code = %q, want %q", code, codeFileType)
	}
}

func TestSweepTriggerIsRateLimitedAndBounded(t *testing.T) {
	trigger := &sweepTrigger{}
	start := time.Now()
	interval := 5 * time.Minute

	if !trigger.claim("uid-1", start, interval) {
		t.Error("the first visit to a space should be due a sweep")
	}
	if trigger.claim("uid-1", start.Add(time.Minute), interval) {
		t.Error("a second visit inside the interval should not be")
	}
	if !trigger.claim("uid-1", start.Add(interval), interval) {
		t.Error("a visit after the interval should be due one")
	}

	// A long-lived replica must not accumulate one entry per space it has ever
	// served. Claims an interval apart: each one makes the previous stale, and a
	// stale entry cannot suppress anything, so it goes.
	for i := 0; i < 100; i++ {
		at := start.Add(time.Duration(i) * interval)
		trigger.claim(types.UID(fmt.Sprintf("space-%d", i)), at, interval)
	}
	if len(trigger.last) > 1 {
		t.Errorf("the trigger kept %d entries, want only those inside one interval", len(trigger.last))
	}
}

func TestDeleteRulesThroughTheAPI(t *testing.T) {
	root := newSpace(t, map[string][]byte{
		"one.txt":          []byte("x"),
		"tree/a":           []byte("x"),
		"tree/sub/b":       []byte("x"),
		"tree/sub/c":       []byte("x"),
		"empty/.keepme":    []byte("x"),
		"counted/1":        []byte("x"),
		"counted/2":        []byte("x"),
		"counted/3":        []byte("x"),
		"counted/nested/4": []byte("x"),
	})
	srv := writeServer(t, root, nil)

	rec := doReq(t, srv, http.MethodDelete, base+"/entry?path=one.txt", nil)
	if rec.Code != http.StatusNoContent {
		t.Fatalf("delete a file = %d, body %s", rec.Code, rec.Body)
	}
	if _, err := os.Lstat(filepath.Join(root, "one.txt")); !os.IsNotExist(err) {
		t.Error("the file is still there")
	}

	// A non-empty directory needs the caller to say so.
	rec = doReq(t, srv, http.MethodDelete, base+"/entry?path=tree", nil)
	if rec.Code != http.StatusConflict {
		t.Fatalf("delete a non-empty dir without recursive = %d, want 409", rec.Code)
	}
	if code := decodeError(t, rec).Code; code != codeDirNotEmpty {
		t.Errorf("code = %q, want %q", code, codeDirNotEmpty)
	}
	if _, err := os.Stat(filepath.Join(root, "tree", "a")); err != nil {
		t.Errorf("a refused delete removed something: %v", err)
	}
	rec = doReq(t, srv, http.MethodDelete, base+"/entry?path=tree&recursive=true", nil)
	if rec.Code != http.StatusNoContent {
		t.Fatalf("recursive delete = %d, body %s", rec.Code, rec.Body)
	}
	if _, err := os.Lstat(filepath.Join(root, "tree")); !os.IsNotExist(err) {
		t.Error("the tree is still there")
	}

	// The space root and the staging directory are out of reach.
	for _, path := range []string{".", vfs.TempDirName, vfs.TempDirName + "/up-1"} {
		rec = doReq(t, srv, http.MethodDelete, base+"/entry?path="+path+"&recursive=true", nil)
		if rec.Code != http.StatusBadRequest {
			t.Errorf("delete %q = %d, want 400", path, rec.Code)
		}
	}
}

func TestDeleteReportsAPartialDelete(t *testing.T) {
	root := newSpace(t, map[string][]byte{"many/1": []byte("x"), "many/2": []byte("x"), "many/3": []byte("x")})
	// One entry of budget: the delete stops partway, which is a state the client
	// has to be told about rather than left to guess.
	srv := writeServer(t, root, func(c *Config) { c.MaxDirScan = 1 })

	rec := doReq(t, srv, http.MethodDelete, base+"/entry?path=many&recursive=true", nil)
	if rec.Code != http.StatusUnprocessableEntity {
		t.Fatalf("bounded recursive delete = %d, body %s", rec.Code, rec.Body)
	}
	body := decodeError(t, rec)
	if body.Code != codeDirLimit {
		t.Errorf("code = %q, want %q", body.Code, codeDirLimit)
	}
	if !body.Partial {
		t.Error("partial is false after a delete that removed entries and then failed")
	}
}

// TestJSONBodyCutsOffAClientThatStopsSending is the upload's property on the
// endpoints whose bodies are small: MaxBytesReader caps the size, and only a
// read deadline caps the time a half-sent body can hold a slot.
func TestJSONBodyCutsOffAClientThatStopsSending(t *testing.T) {
	root := newSpace(t, nil)
	srv := writeServer(t, root, func(c *Config) { c.OpTimeout = 300 * time.Millisecond })
	ts := httptest.NewServer(srv.Handler())
	defer ts.Close()

	conn, err := net.Dial("tcp", strings.TrimPrefix(ts.URL, "http://"))
	if err != nil {
		t.Fatalf("dial the test server: %v", err)
	}
	defer func() { _ = conn.Close() }()

	// A JSON body that stops in the middle and never finishes.
	_, _ = fmt.Fprintf(conn, "POST %s/directories HTTP/1.1\r\nHost: test\r\nX-PVC-UID: uid-1\r\nContent-Type: application/json\r\nContent-Length: 40\r\n\r\n{\"path\":", base)
	if err := conn.SetReadDeadline(time.Now().Add(10 * time.Second)); err != nil {
		t.Fatalf("set the test read deadline: %v", err)
	}
	// Read the answer, not to EOF: the reply is flushed as soon as the deadline
	// fires, before the server gives up on the connection.
	var answer []byte
	buf := make([]byte, 512)
	for !strings.Contains(string(answer), "\r\n\r\n") {
		n, err := conn.Read(buf)
		answer = append(answer, buf[:n]...)
		if err != nil {
			t.Fatalf("the stalled request was never answered: %v (got %q)", err, firstLine(answer))
		}
	}
	if first := firstLine(answer); !strings.Contains(first, "504") {
		t.Errorf("the stalled request was answered with %q, want a 504 timeout", first)
	}
}

// TestRenameMayUseTheStagingNameInsideItsOwnDirectory: only the space root's
// .cubestack-tmp is the staging directory. A file may bear that name deeper,
// and a rename to one must not be refused for it.
func TestRenameMayUseTheStagingNameInsideItsOwnDirectory(t *testing.T) {
	root := newSpace(t, nil)
	srv := writeServer(t, root, nil)
	if err := os.Mkdir(filepath.Join(root, "notes"), 0o755); err != nil {
		t.Fatalf("mkdir notes: %v", err)
	}
	if err := os.WriteFile(filepath.Join(root, "notes", "a.txt"), []byte("x"), 0o644); err != nil {
		t.Fatalf("write notes/a.txt: %v", err)
	}

	rec := doReq(t, srv, http.MethodPost, base+"/rename", jsonBody(map[string]string{"path": "notes/a.txt", "newName": vfs.TempDirName}))
	if rec.Code != http.StatusNoContent {
		t.Fatalf("rename to a nested staging name = %d, want 204: %s", rec.Code, rec.Body)
	}
	if _, err := os.Stat(filepath.Join(root, "notes", vfs.TempDirName)); err != nil {
		t.Errorf("the renamed entry is not there: %v", err)
	}

	// At the root the same name is the staging directory itself.
	if err := os.WriteFile(filepath.Join(root, "b.txt"), []byte("x"), 0o644); err != nil {
		t.Fatalf("write b.txt: %v", err)
	}
	rec = doReq(t, srv, http.MethodPost, base+"/rename", jsonBody(map[string]string{"path": "b.txt", "newName": vfs.TempDirName}))
	if rec.Code != http.StatusBadRequest {
		t.Errorf("rename to the root staging name = %d, want 400", rec.Code)
	}
}

// TestJSONBodyDrainsUnderTheDeadline: a body that declares more bytes than it
// sends must not leave the connection blocked with no deadline. The trailing
// check reads to the end under the same deadline and answers 504.
func TestJSONBodyDrainsUnderTheDeadline(t *testing.T) {
	root := newSpace(t, nil)
	srv := writeServer(t, root, func(c *Config) { c.OpTimeout = 300 * time.Millisecond })
	ts := httptest.NewServer(srv.Handler())
	defer ts.Close()

	conn, err := net.Dial("tcp", strings.TrimPrefix(ts.URL, "http://"))
	if err != nil {
		t.Fatalf("dial the test server: %v", err)
	}
	defer func() { _ = conn.Close() }()

	// Declares 40 bytes, sends 15: a complete JSON document inside a longer body.
	body := `{"path":"newdir"}`
	_, _ = fmt.Fprintf(conn, "POST %s/directories HTTP/1.1\r\nHost: test\r\nX-PVC-UID: uid-1\r\nContent-Type: application/json\r\nContent-Length: 40\r\n\r\n%s", base, body)

	if err := conn.SetReadDeadline(time.Now().Add(5 * time.Second)); err != nil {
		t.Fatalf("set the test read deadline: %v", err)
	}
	answer, err := io.ReadAll(conn)
	if err != nil {
		t.Fatalf("the connection was not released within the read deadline: %v (got %q)", err, firstLine(answer))
	}
	if first := firstLine(answer); !strings.Contains(first, "504") {
		t.Errorf("the request was answered with %q, want a 504 timeout", first)
	}
}

// TestRefusalsCarryNoStore: a refusal must not be cacheable either — a proxy
// caching a transient 404 would keep serving it after the file appears.
func TestRefusalsCarryNoStore(t *testing.T) {
	root := newSpace(t, nil)
	srv := writeServer(t, root, nil)

	rec := doReq(t, srv, http.MethodPost, base+"/directories", strings.NewReader("{"))
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("malformed body = %d, want 400", rec.Code)
	}
	if cc := rec.Header().Get("Cache-Control"); cc != "no-store" {
		t.Errorf("refusal Cache-Control = %q, want no-store", cc)
	}

	rec = doReq(t, srv, http.MethodGet, base+"/preview?path=missing.txt", nil)
	if rec.Code != http.StatusNotFound {
		t.Fatalf("preview of a missing file = %d, want 404", rec.Code)
	}
	if cc := rec.Header().Get("Cache-Control"); cc != "no-store" {
		t.Errorf("preview refusal Cache-Control = %q, want no-store", cc)
	}
}

// TestJSONBodyRejectsTrailingData: the decoder stops at the end of the object,
// so trailing bytes have to be refused explicitly.
func TestJSONBodyRejectsTrailingData(t *testing.T) {
	root := newSpace(t, nil)
	srv := writeServer(t, root, nil)
	for _, body := range []string{`{"path":"notes"}garbage`, `{"path":"notes"}{"path":"other"}`} {
		rec := doReq(t, srv, http.MethodPost, base+"/directories", strings.NewReader(body))
		if rec.Code != http.StatusBadRequest {
			t.Errorf("body %q = %d, want 400", body, rec.Code)
		}
	}
}

// TestHEADIsRefused: Go's ServeMux matches HEAD for a GET pattern; the file
// handlers only produce bodies, so HEAD is answered 405 rather than streaming
// a whole file or archive into a response nobody reads.
func TestHEADIsRefused(t *testing.T) {
	root := newSpace(t, nil)
	srv := writeServer(t, root, nil)
	rec := doReq(t, srv, http.MethodHead, base+"/files?path=.", nil)
	if rec.Code != http.StatusMethodNotAllowed {
		t.Errorf("HEAD = %d, want 405", rec.Code)
	}
}

// TestEarlyRejectionDoesNotHoldTheConnectionOnAnUnreadBody: a refusal that
// happens before the upload handler installs its own deadline must still bound
// the drain net/http performs on the unread body when the handler returns.
func TestEarlyRejectionDoesNotHoldTheConnectionOnAnUnreadBody(t *testing.T) {
	root := newSpace(t, nil)
	srv := writeServer(t, root, func(c *Config) { c.OpTimeout = 300 * time.Millisecond })
	ts := httptest.NewServer(srv.Handler())
	defer ts.Close()

	conn, err := net.Dial("tcp", strings.TrimPrefix(ts.URL, "http://"))
	if err != nil {
		t.Fatalf("dial the test server: %v", err)
	}
	defer func() { _ = conn.Close() }()

	// The reserved path is refused before the upload handler sets its deadline.
	_, _ = fmt.Fprintf(conn, "POST %s/uploads?path=%s HTTP/1.1\r\nHost: test\r\nX-PVC-UID: uid-1\r\nContent-Length: 100000\r\n\r\nx", base, vfs.TempDirName)
	if err := conn.SetReadDeadline(time.Now().Add(5 * time.Second)); err != nil {
		t.Fatalf("set the test read deadline: %v", err)
	}
	answer, err := io.ReadAll(conn)
	if err != nil {
		t.Fatalf("the connection was not released within the read deadline: %v (got %q)", err, firstLine(answer))
	}
	if first := firstLine(answer); !strings.Contains(first, "400") {
		t.Errorf("the early refusal was answered with %q, want 400", first)
	}
}

// TestBodylessDownloadIsNotCanceledByTheOperationDeadline: a long download is
// bound by the connection, not by OpTimeout. A read deadline on a bodyless GET
// expires into a background read and cancels r.Context(), which kills the
// stream; the request deadline belongs only to requests that carry a body.
func TestBodylessDownloadIsNotCanceledByTheOperationDeadline(t *testing.T) {
	root := newSpace(t, map[string][]byte{"d/x": []byte("x")})
	srv := writeServer(t, root, func(c *Config) { c.OpTimeout = 150 * time.Millisecond })
	srv.zip = func(ctx context.Context, _ *vfs.FS, _ string, w io.Writer, _ store.Limits) error {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(400 * time.Millisecond):
			_, err := w.Write([]byte("zipped"))
			return err
		}
	}
	ts := httptest.NewServer(srv.Handler())
	defer ts.Close()

	req, err := http.NewRequest(http.MethodGet, ts.URL+base+"/download?path=d", nil)
	if err != nil {
		t.Fatalf("new request: %v", err)
	}
	req.Header.Set("X-PVC-UID", "uid-1")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("download: %v", err)
	}
	defer func() { _ = resp.Body.Close() }()
	body, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatalf("reading the download: %v", err)
	}
	if resp.StatusCode != http.StatusOK || string(body) != "zipped" {
		t.Errorf("download = %d %q, want 200 \"zipped\"", resp.StatusCode, body)
	}
}
