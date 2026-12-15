// Package httpapi exposes the read-only file API the Portal's BFF calls. It owns
// the protocol: paths, status codes, limits and timeouts. It resolves a request
// to a space directory, then hands it to store; it never touches CephFS itself.
package httpapi

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"os"
	"path"
	"strconv"
	"syscall"
	"time"
	"unicode/utf8"

	"k8s.io/apimachinery/pkg/types"

	"github.com/suanova/cubestack/api/internal/resolve"
	"github.com/suanova/cubestack/api/internal/store"
	"github.com/suanova/cubestack/api/internal/vfs"
)

type Resolver interface {
	Resolve(ctx context.Context, namespace, name string, uid types.UID) (*resolve.Volume, error)
}

type Config struct {
	MountRoot       string
	PreviewMaxBytes int64
	MaxDirEntries   int
	MaxDirDepth     int
	MaxZipEntries   int
	MaxDirScan      int
	MaxConcurrent   int
	OpTimeout       time.Duration
	// The write path's own limits (design §8, §8.1).
	UploadMaxBytes int64
	UploadTimeout  time.Duration
	TempRetention  time.Duration
	// SweepInterval is how often a space may be swept for staging leftovers. Zero
	// or less disables the sweep, which is how the unit tests stay quiet.
	SweepInterval time.Duration
	// AdmissionTimeout bounds how long a request waits for a concurrency slot
	// before it is declined. It is separate from OpTimeout because a download
	// holds its slot for the whole (write-timeout-free) stream, so a queue of
	// them must be cut off rather than wait on the operation budget. Zero uses
	// defaultAdmissionTimeout.
	AdmissionTimeout time.Duration
}

type Server struct {
	resolver Resolver
	cfg      Config
	log      *slog.Logger
	// open, zip and downloadFile are seams over the store, so tests can drive
	// the paths that only take shape once a response is already on the wire.
	// (downloadFile, not download: the route handler is named download.)
	open         func(dir string) (*vfs.FS, error)
	zip          func(ctx context.Context, fsys *vfs.FS, rel string, w io.Writer, limits store.Limits) error
	downloadFile func(file *os.File, size int64, w io.Writer) error
	sem          chan struct{}
	// sweepSem bounds how many staging sweeps run at once, apart from the
	// request semaphore: sweeps are triggered by traffic but must not pile up.
	sweepSem chan struct{}
	// The staging sweep is rate-limited per space; tests move its clock.
	swept *sweepTrigger
	now   func() time.Time
}

// defaultAdmissionTimeout bounds a request's wait for a concurrency slot when the
// caller leaves Config.AdmissionTimeout unset.
const defaultAdmissionTimeout = 5 * time.Second

// sweepConcurrency caps background sweeps at once; an access over the cap is
// simply left for the next one, since a sweep is best-effort housekeeping.
const sweepConcurrency = 2

// The write path's own defaults, for a caller that builds a Config by hand (the
// service itself always gets them from config.Load). A zero here would otherwise
// mean "refuse every upload" and "expire every upload immediately".
const (
	defaultUploadTimeout  = 30 * time.Minute
	defaultUploadMaxBytes = 1 << 30
)

func New(resolver Resolver, cfg Config, log *slog.Logger) *Server {
	// A zero-value Config would make the semaphore unbuffered, deadlocking every
	// request; config validates it positive, but the constructor must not hang.
	if cfg.MaxConcurrent < 1 {
		cfg.MaxConcurrent = 1
	}
	if cfg.AdmissionTimeout <= 0 {
		cfg.AdmissionTimeout = defaultAdmissionTimeout
	}
	if cfg.UploadTimeout <= 0 {
		cfg.UploadTimeout = defaultUploadTimeout
	}
	if cfg.UploadMaxBytes <= 0 {
		cfg.UploadMaxBytes = defaultUploadMaxBytes
	}
	return &Server{
		resolver:     resolver,
		cfg:          cfg,
		log:          log,
		open:         vfs.Open,
		zip:          store.Zip,
		downloadFile: store.DownloadFile,
		sem:          make(chan struct{}, cfg.MaxConcurrent),
		sweepSem:     make(chan struct{}, sweepConcurrency),
		swept:        &sweepTrigger{},
		now:          time.Now,
	}
}

const pvcBase = "/internal/v1/namespaces/{namespace}/pvcs/{pvcName}"

func (s *Server) Handler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /healthz", func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusOK)
		_, _ = io.WriteString(w, "ok")
	})
	mux.HandleFunc("GET /readyz", s.readyz)
	mux.HandleFunc("GET "+pvcBase+"/files", s.files)
	mux.HandleFunc("GET "+pvcBase+"/preview", s.preview)
	mux.HandleFunc("GET "+pvcBase+"/download", s.download)
	mux.HandleFunc("POST "+pvcBase+"/uploads", s.upload)
	mux.HandleFunc("POST "+pvcBase+"/directories", s.createDirectory)
	mux.HandleFunc("POST "+pvcBase+"/rename", s.rename)
	mux.HandleFunc("DELETE "+pvcBase+"/entry", s.deleteEntry)
	return s.logRequests(mux)
}

// readyz reports whether the approved parent directory is mounted. An empty
// directory cache is not a readiness problem: paths are resolved per request.
func (s *Server) readyz(w http.ResponseWriter, _ *http.Request) {
	info, err := os.Stat(s.cfg.MountRoot)
	if err != nil || !info.IsDir() {
		http.Error(w, "parent mount unavailable", http.StatusServiceUnavailable)
		return
	}
	w.WriteHeader(http.StatusOK)
	_, _ = io.WriteString(w, "ok")
}

// withSpace resolves the request, opens the space directory and runs fn under
// the OpTimeout deadline. Every file endpoint goes through here, so the identity
// checks cannot be forgotten on one route.
func (s *Server) withSpace(w http.ResponseWriter, r *http.Request, fn func(ctx context.Context, fsys *vfs.FS, vol *resolve.Volume)) {
	if r.Method == http.MethodHead {
		w.Header().Set("Allow", "GET")
		writeError(w, http.StatusMethodNotAllowed, codeBadRequest, "HEAD is not supported")
		return
	}
	// Bound the body read for the whole request: an early refusal still leaves
	// net/http draining an unread body before it reuses the connection. Only a
	// request with a body: the deadline's expiry cancels r.Context(), which would
	// cut off a bodyless download that runs longer than OpTimeout.
	if r.ContentLength != 0 || len(r.TransferEncoding) > 0 {
		if err := http.NewResponseController(w).SetReadDeadline(time.Now().Add(s.cfg.OpTimeout)); err != nil {
			s.log.Warn("request read deadline unavailable", "err", err)
		}
	}
	// Bound the wait for a concurrency slot: a download holds its slot for the
	// whole stream, so without a deadline a few long downloads would make every
	// later request queue forever. r.Context() stays in the select so a client
	// disconnect still aborts the wait.
	admission, cancelAdmission := context.WithTimeout(r.Context(), s.cfg.AdmissionTimeout)
	defer cancelAdmission()
	select {
	case s.sem <- struct{}{}:
		defer func() { <-s.sem }()
	case <-r.Context().Done():
		return
	case <-admission.Done():
		writeError(w, http.StatusServiceUnavailable, codeServerBusy, "server is busy")
		return
	}

	uid := types.UID(r.Header.Get("X-PVC-UID"))
	if uid == "" {
		writeError(w, http.StatusBadRequest, codeBadPath, "X-PVC-UID header is required")
		return
	}

	ctx, cancel := context.WithTimeout(r.Context(), s.cfg.OpTimeout)
	defer cancel()

	namespace, name := r.PathValue("namespace"), r.PathValue("pvcName")
	vol, err := s.resolver.Resolve(ctx, namespace, name, uid)
	if err != nil {
		s.writeResolveError(w, err)
		return
	}
	// Access is when a space becomes due a sweep (design §8.1). It runs in the
	// background: a request never waits for the cleaner.
	s.maybeSweep(vol)

	fsys, err := s.open(vol.SpaceRoot)
	if err != nil {
		s.log.Warn("space root is not accessible", "namespace", namespace, "pvc", name, "err", err)
		writeError(w, http.StatusServiceUnavailable, codeUnavailable, "space is not accessible")
		return
	}
	defer func() { _ = fsys.Close() }()

	fn(ctx, fsys, vol)
}

// listEntry and listResponse are the wire shape of a listing. A directory's size
// is 0 (vfs already zeroes it) and modTime is RFC3339 in UTC.
type listEntry struct {
	Name    string `json:"name"`
	IsDir   bool   `json:"isDir"`
	Size    int64  `json:"size"`
	ModTime string `json:"modTime"`
}

type listResponse struct {
	Path       string      `json:"path"`
	Entries    []listEntry `json:"entries"`
	Status     string      `json:"status"`
	NextCursor string      `json:"nextCursor,omitempty"`
}

// listingStatuses is the API's whole vocabulary for a page: whether the client
// can ask for more, and whether the scan can prove it reached the end. A listing
// never fails for being large; a clipped window is a status, not an error.
var listingStatuses = map[vfs.Status]string{
	vfs.StatusComplete:          "complete",
	vfs.StatusMore:              "more",
	vfs.StatusMoreWindowLimited: "moreWindowLimited",
	vfs.StatusWindowExhausted:   "windowExhausted",
}

// files lists one page of a space directory. Both the page size and the scan
// window are bounded by config, and the scan runs under the OpTimeout deadline
// because it is a bounded operation, unlike a download.
func (s *Server) files(w http.ResponseWriter, r *http.Request) {
	s.withSpace(w, r, func(ctx context.Context, fsys *vfs.FS, _ *resolve.Volume) {
		rel, ok := s.relativePath(w, r)
		if !ok {
			return
		}
		after, ok := s.listCursor(r)
		if !ok {
			writeError(w, http.StatusBadRequest, codeBadCursor, "after is not a valid cursor")
			return
		}
		limit, ok := s.listLimit(r)
		if !ok {
			writeError(w, http.StatusBadRequest, codeBadLimit, "limit must be a positive integer")
			return
		}
		page, err := store.List(ctx, fsys, rel, after, limit, s.cfg.MaxDirScan)
		if err != nil {
			s.writePathError(w, err)
			return
		}
		s.writeListing(w, rel, page)
	})
}

func (s *Server) writeListing(w http.ResponseWriter, rel string, page vfs.Page) {
	entries := make([]listEntry, 0, len(page.Entries))
	for _, e := range page.Entries {
		// JSON cannot carry a name that is not valid UTF-8: encoding it would
		// replace the bytes with U+FFFD and name a file that does not exist, so
		// such entries are left out of the listing only. They stay in archives
		// (a ZIP entry name is bytes) and stay reachable by an explicit path.
		if !utf8.ValidString(e.Name) {
			s.log.Debug("listing omits a name JSON cannot carry", "path", rel)
			continue
		}
		entries = append(entries, listEntry{
			Name:    e.Name,
			IsDir:   e.IsDir,
			Size:    e.Size,
			ModTime: e.ModTime.UTC().Format(time.RFC3339),
		})
	}
	out := listResponse{Path: rel, Entries: entries, Status: listingStatuses[page.Status]}
	// A cursor is emitted only when another page is actually reachable. Even with
	// entries, windowExhausted is terminal: the window holds no unconsumed names,
	// so a cursor would buy one known-empty request, and a re-request rescans the
	// same first-N-names window, leaving the names past it unreachable either way.
	if page.Status == vfs.StatusMore || page.Status == vfs.StatusMoreWindowLimited {
		out.NextCursor = base64.RawURLEncoding.EncodeToString([]byte(page.Next))
	}
	noStore(w)
	writeJSON(w, http.StatusOK, out)
}

// listCursor decodes the opaque after cursor. It is emitted unpadded and only
// that form is accepted; the decoded name is a position, never inspected further.
func (s *Server) listCursor(r *http.Request) (string, bool) {
	raw := r.URL.Query().Get("after")
	if raw == "" {
		return "", true
	}
	name, err := base64.RawURLEncoding.DecodeString(raw)
	if err != nil {
		return "", false
	}
	return string(name), true
}

// listLimit reads the page size, defaulting to the cap and clamping anything
// above it; a missing, non-numeric or non-positive limit is refused.
func (s *Server) listLimit(r *http.Request) (int, bool) {
	raw := r.URL.Query().Get("limit")
	if raw == "" {
		return s.cfg.MaxDirEntries, true
	}
	limit, err := strconv.Atoi(raw)
	if err != nil || limit < 1 {
		return 0, false
	}
	if limit > s.cfg.MaxDirEntries {
		limit = s.cfg.MaxDirEntries
	}
	return limit, true
}

func (s *Server) preview(w http.ResponseWriter, r *http.Request) {
	s.withSpace(w, r, func(_ context.Context, fsys *vfs.FS, _ *resolve.Volume) {
		rel, ok := s.relativePath(w, r)
		if !ok {
			return
		}
		data, err := store.Preview(fsys, rel, s.cfg.PreviewMaxBytes)
		if err != nil {
			s.writePathError(w, err)
			return
		}
		w.Header().Set("Content-Type", "text/plain; charset=utf-8")
		noStore(w)
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write(data)
	})
}

func (s *Server) download(w http.ResponseWriter, r *http.Request) {
	s.withSpace(w, r, func(_ context.Context, fsys *vfs.FS, vol *resolve.Volume) {
		rel, ok := s.relativePath(w, r)
		if !ok {
			return
		}
		// Carries the most tenant bytes; same no-store policy as listing and preview.
		noStore(w)
		info, err := fsys.Stat(rel)
		if err != nil {
			s.writePathError(w, err)
			return
		}

		if info.IsDir() {
			// path.Base(".") is ".", so the space root is named after the space.
			name := path.Base(rel) + ".zip"
			if rel == "." {
				name = vol.PVCName + ".zip"
			}
			w.Header().Set("Content-Type", "application/zip")
			w.Header().Set("Content-Disposition", contentDisposition(name))
			w.WriteHeader(http.StatusOK)
			// The archive streams straight to the wire, so its own entry cap and
			// the per-directory scan window bound it rather than a pre-count pass.
			// Its context is the connection's: a long download is legitimate.
			limits := store.Limits{
				MaxDepth:   s.cfg.MaxDirDepth,
				MaxEntries: s.cfg.MaxZipEntries,
				ScanBudget: s.cfg.MaxDirScan,
			}
			if err := s.zip(r.Context(), fsys, rel, w, limits); err != nil {
				s.abortAfterWrite("directory archive aborted", rel, err)
			}
			return
		}

		// Open before sizing: the space is shared and writable, so a stat-then-open
		// lets a tenant resize the file between them and desync the declared length
		// from the bytes sent (a shrink truncates, a growth cuts the connection).
		file, err := fsys.OpenFile(rel)
		if err != nil {
			s.writePathError(w, err)
			return
		}
		defer func() { _ = file.Close() }()
		fi, err := file.Stat()
		if err != nil {
			s.writePathError(w, err)
			return
		}

		w.Header().Set("Content-Type", "application/octet-stream")
		w.Header().Set("Content-Disposition", contentDisposition(path.Base(rel)))
		w.Header().Set("Content-Length", strconv.FormatInt(fi.Size(), 10))
		w.WriteHeader(http.StatusOK)
		if err := s.downloadFile(file, fi.Size(), w); err != nil {
			s.abortAfterWrite("download aborted", rel, err)
		}
	})
}

// abortAfterWrite reports a failure that happened after the response headers
// were sent. store never finalises a failed archive, so the bytes the client has
// are already invalid; the only honest signal left is to break the transfer.
// http.ErrAbortHandler is net/http's idiom for exactly that — it closes the
// connection without logging a stack trace.
func (s *Server) abortAfterWrite(what, rel string, err error) {
	s.log.Warn(what, "path", rel, "err", err)
	panic(http.ErrAbortHandler)
}

// relativePath reads and validates the ?path= of any endpoint that takes one,
// and refuses the staging directory. Every route — read or write — goes through
// here, because the staging directory is the service's own and the API must not
// be able to reach it at all (design §8.1); hiding it from listings is not the
// same as refusing to name it.
func (s *Server) relativePath(w http.ResponseWriter, r *http.Request) (string, bool) {
	rel, err := vfs.Rel(r.URL.Query().Get("path"))
	if err != nil {
		s.writePathError(w, err)
		return "", false
	}
	if vfs.Reserved(rel) {
		writeError(w, http.StatusBadRequest, codeBadPath, "the staging directory is not reachable through the API")
		return "", false
	}
	return rel, true
}

func (s *Server) writeResolveError(w http.ResponseWriter, err error) {
	switch {
	case errors.Is(err, resolve.ErrNotFound):
		writeError(w, http.StatusNotFound, codeNotFound, "data space not found")
	case errors.Is(err, resolve.ErrNotManaged):
		writeError(w, http.StatusNotFound, codeNotManaged, "pvc is not a data space")
	case errors.Is(err, resolve.ErrUIDMismatch):
		writeError(w, http.StatusConflict, codeUIDMismatch, "pvc uid does not match the request")
	case errors.Is(err, resolve.ErrDeleting):
		writeError(w, http.StatusConflict, codeDeleting, "data space is being deleted")
	case errors.Is(err, resolve.ErrNotBound):
		writeError(w, http.StatusConflict, codeNotBound, "data space is not bound")
	case errors.Is(err, resolve.ErrUnsupported):
		writeError(w, http.StatusUnprocessableEntity, codeUnsupported, err.Error())
	case errors.Is(err, resolve.ErrConfig):
		s.log.Error("storage configuration error", "err", err)
		writeError(w, http.StatusInternalServerError, codeConfig, "storage configuration error")
	default:
		s.log.Error("storage lookup failed", "err", err)
		writeError(w, http.StatusServiceUnavailable, codeUnavailable, "storage lookup failed")
	}
}

func (s *Server) writePathError(w http.ResponseWriter, err error) {
	switch {
	case errors.Is(err, store.ErrTooLarge):
		writeError(w, http.StatusRequestEntityTooLarge, codeTooLarge, err.Error())
	case errors.Is(err, store.ErrArchiveTooLarge):
		// Mapped for completeness, but unreachable: the archive cap can only be
		// exceeded after WriteHeader, so the client sees the aborted transfer.
		writeError(w, http.StatusRequestEntityTooLarge, codeArchive, err.Error())
	case errors.Is(err, store.ErrNotText):
		writeError(w, http.StatusUnsupportedMediaType, codeNotText, "file is not utf-8 text")
	case errors.Is(err, vfs.ErrBadPath), errors.Is(err, vfs.ErrSymlink),
		errors.Is(err, syscall.ENOTDIR):
		// ENOTDIR is a client mistake too: a path that descends through a regular
		// file (notes.txt/x) is invalid, not a server fault.
		writeError(w, http.StatusBadRequest, codeBadPath, err.Error())
	case errors.Is(err, vfs.ErrUnsupportedType):
		writeError(w, http.StatusUnprocessableEntity, codeFileType, err.Error())
	case os.IsNotExist(err):
		writeError(w, http.StatusNotFound, codeNotFound, "path not found")
	case errors.Is(err, context.DeadlineExceeded), errors.Is(err, context.Canceled):
		// ReadDir surfaces the context error when the OpTimeout deadline passes; a
		// listing that ran out of time is a gateway timeout, not an internal fault.
		writeError(w, http.StatusGatewayTimeout, codeTimeout, "operation timed out")
	default:
		s.log.Warn("path operation failed", "err", err)
		writeError(w, http.StatusInternalServerError, codeInternal, "path operation failed")
	}
}

// noStore marks a response the caller may lose the right to read. Every file
// endpoint sets it, so no proxy or browser replays a cached copy of data the
// user may no longer be allowed to read.
func noStore(w http.ResponseWriter) {
	w.Header().Set("Cache-Control", "no-store")
}

func writeJSON(w http.ResponseWriter, status int, body any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(body)
}

// contentDisposition builds an attachment header from a server-side name: the
// name comes from the space, never from the client, and %q keeps a quote or a
// newline in a file name from splitting the header.
func contentDisposition(name string) string {
	return fmt.Sprintf("attachment; filename=%q", name)
}

// clientClosedStatus marks a request the handler answered with nothing because
// the client went away (nginx's 499), which is not a 200.
const clientClosedStatus = 499

// statusRecorder remembers what was written, so an unanswered request is not
// logged as a success.
type statusRecorder struct {
	http.ResponseWriter
	status int
	wrote  bool
}

// Unwrap lets http.NewResponseController reach the writer underneath. The
// upload's read deadline is set through it, and a wrapper that hides the real
// writer turns that deadline into a silent no-op.
func (r *statusRecorder) Unwrap() http.ResponseWriter { return r.ResponseWriter }

func (r *statusRecorder) WriteHeader(status int) {
	r.status = status
	r.wrote = true
	r.ResponseWriter.WriteHeader(status)
}

func (r *statusRecorder) Write(b []byte) (int, error) {
	if !r.wrote {
		r.WriteHeader(http.StatusOK)
	}
	return r.ResponseWriter.Write(b)
}

func (s *Server) logRequests(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		start := time.Now()
		rec := &statusRecorder{ResponseWriter: w}
		// Deferred so an aborted transfer, which leaves by panicking with
		// http.ErrAbortHandler, still produces its access-log line.
		defer func() {
			status := rec.status
			if !rec.wrote {
				status = clientClosedStatus
			}
			s.log.Info("request",
				"method", r.Method,
				"path", r.URL.Path,
				"namespace", r.PathValue("namespace"),
				"pvc", r.PathValue("pvcName"),
				"status", status,
				"duration", time.Since(start).String(),
			)
		}()
		next.ServeHTTP(rec, r)
	})
}
