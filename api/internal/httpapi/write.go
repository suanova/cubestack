// The write endpoints: upload, directory, rename, delete. They share the rules
// that nothing may name the staging directory, that creating content needs the
// claim's type for an owner (refused rather than guessed, §5.4), and that a
// failure is reported as the failure it was.
package httpapi

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net/http"
	"os"
	"path"
	"strings"
	"sync"
	"syscall"
	"time"

	"k8s.io/apimachinery/pkg/types"

	"github.com/suanova/cubestack/api/internal/resolve"
	"github.com/suanova/cubestack/api/internal/store"
	"github.com/suanova/cubestack/api/internal/vfs"
)

// maxBodyBytes bounds the JSON bodies these endpoints take. A path is a few
// hundred bytes, and anything larger is not a request this API makes.
const maxBodyBytes = 1 << 12

// ownerFor is the uid/gid this space's content belongs to. A space whose type is
// missing or unknown is refused rather than guessed (design §5.4).
func (s *Server) ownerFor(w http.ResponseWriter, vol *resolve.Volume) (int, int, bool) {
	uid, gid, err := vol.Owner()
	if err != nil {
		writeError(w, http.StatusUnprocessableEntity, codeTypeInvalid, err.Error())
		return 0, 0, false
	}
	return uid, gid, true
}

// decodeBody reads a bounded JSON body under a read deadline that stays in
// force through the response write: net/http drains unconsumed body bytes there.
func (s *Server) decodeBody(w http.ResponseWriter, r *http.Request, into any) bool {
	controller := http.NewResponseController(w)
	if err := controller.SetReadDeadline(time.Now().Add(s.cfg.OpTimeout)); err != nil {
		// Not every response writer can carry a deadline (HTTP/2 cannot), and
		// saying so beats silently leaving the read unbounded.
		s.log.Warn("json body read deadline unavailable", "err", err)
	}

	dec := json.NewDecoder(http.MaxBytesReader(w, r.Body, maxBodyBytes))
	err := dec.Decode(into)
	if err == nil {
		// Trailing bytes after the document are a malformed body, not ignored;
		// a timeout still reads as one.
		var extra json.RawMessage
		if terr := dec.Decode(&extra); terr != io.EOF {
			err = terr
			if !errors.Is(terr, os.ErrDeadlineExceeded) {
				err = errors.New("trailing data after the JSON body")
			}
		}
	}
	switch {
	case err == nil:
		return true
	case errors.Is(err, os.ErrDeadlineExceeded):
		writeError(w, http.StatusGatewayTimeout, codeTimeout, "reading the request body timed out")
		// A deadline that fired leaves the connection unusable, and net/http
		// drops what is still buffered on one — so the reply has to go out now
		// rather than when the handler returns.
		_ = controller.Flush()
		return false
	default:
		writeError(w, http.StatusBadRequest, codeBadRequest, "the request body is not the expected JSON")
		return false
	}
}

// upload writes one file into the space and commits it under :path. The
// pre-flight checks are courtesy — they keep a doomed request from streaming a
// gigabyte first — and the commit plus the recheck before it are what decide.
func (s *Server) upload(w http.ResponseWriter, r *http.Request) {
	s.withSpace(w, r, func(_ context.Context, fsys *vfs.FS, vol *resolve.Volume) {
		rel, ok := s.relativePath(w, r)
		if !ok {
			return
		}
		uid, gid, ok := s.ownerFor(w, vol)
		if !ok {
			return
		}

		dir, name := path.Split(rel)
		dir = strings.TrimSuffix(dir, "/")
		if dir == "" {
			dir = "."
		}
		if err := vfs.Name(name); err != nil {
			s.writePathError(w, err)
			return
		}

		// An upload gets its own deadline rather than the operation timeout: a
		// gigabyte over a slow link is a long request by design, and a client
		// that stops sending is cut off at the body instead of holding a slot.
		ctx, cancel := context.WithTimeout(r.Context(), s.cfg.UploadTimeout)
		defer cancel()
		if err := http.NewResponseController(w).SetReadDeadline(time.Now().Add(s.cfg.UploadTimeout)); err != nil {
			// Nothing else bounds a body read that never completes: a context is
			// not consulted while a Read blocks, so a client that stops sending
			// would hold this slot until it goes away.
			s.log.Warn("upload read deadline unavailable", "err", err)
		}

		switch _, err := fsys.Stat(rel); {
		case err == nil:
			writeError(w, http.StatusConflict, codeFileExists, fmt.Sprintf("%s already exists", rel))
			return
		case errors.Is(err, fs.ErrNotExist):
		default:
			s.writePathError(w, err)
			return
		}
		switch info, err := fsys.Stat(dir); {
		case err != nil:
			// The parent is the client's to create (a directory upload walks the
			// tree), so a missing one is a missing path, not a missing space.
			s.writeMutationError(w, err)
			return
		case !info.IsDir():
			writeError(w, http.StatusConflict, codeNotADir, fmt.Sprintf("%s is not a directory", dir))
			return
		}
		if err := fsys.InitRoot(uid, gid); err != nil {
			s.writeMutationError(w, err)
			return
		}

		written, err := store.Upload(ctx, fsys, dir, name, r.Body, store.UploadOptions{
			UID:      uid,
			GID:      gid,
			MaxBytes: s.cfg.UploadMaxBytes,
			Recheck: func() error {
				_, err := s.resolver.Resolve(ctx, vol.Namespace, vol.PVCName, vol.PVCUID)
				return err
			},
		})
		if err != nil {
			s.writeUploadError(w, err)
			return
		}
		writeJSON(w, http.StatusCreated, map[string]any{"path": rel, "size": written})
	})
}

// createDirectory makes one directory. Repeating it for a directory that exists
// is success — a directory upload walks a tree level by level and reuses what is
// already there — and a conflict when the name is taken by a file (§8.2).
func (s *Server) createDirectory(w http.ResponseWriter, r *http.Request) {
	s.withSpace(w, r, func(_ context.Context, fsys *vfs.FS, vol *resolve.Volume) {
		var body struct {
			Path string `json:"path"`
		}
		if !s.decodeBody(w, r, &body) {
			return
		}
		rel, err := vfs.Rel(body.Path)
		if err != nil {
			s.writePathError(w, err)
			return
		}
		if vfs.Reserved(rel) {
			writeError(w, http.StatusBadRequest, codeBadPath, "the staging directory is not reachable through the API")
			return
		}
		uid, gid, ok := s.ownerFor(w, vol)
		if !ok {
			return
		}
		if err := fsys.InitRoot(uid, gid); err != nil {
			s.writeMutationError(w, err)
			return
		}
		if err := store.CreateDirectory(fsys, rel, uid, gid); err != nil {
			s.writeMutationError(w, err)
			return
		}
		w.WriteHeader(http.StatusNoContent)
	})
}

// rename moves one entry within its own directory. It needs no owner: nothing is
// created, so the claim's type is not consulted and a space that states none can
// still have its files renamed.
func (s *Server) rename(w http.ResponseWriter, r *http.Request) {
	s.withSpace(w, r, func(_ context.Context, fsys *vfs.FS, _ *resolve.Volume) {
		var body struct {
			Path    string `json:"path"`
			NewName string `json:"newName"`
		}
		if !s.decodeBody(w, r, &body) {
			return
		}
		rel, err := vfs.Rel(body.Path)
		if err != nil {
			s.writePathError(w, err)
			return
		}
		// The destination is the source's own directory plus the new name, so the
		// check is on the path the rename would leave behind: a file may be
		// called .cubestack-tmp inside a subdirectory, and only the space root's
		// one is the staging directory.
		dest := body.NewName
		if dir := path.Dir(rel); dir != "." {
			dest = path.Join(dir, body.NewName)
		}
		if vfs.Reserved(rel) || vfs.Reserved(dest) {
			writeError(w, http.StatusBadRequest, codeBadPath, "the staging directory is not reachable through the API")
			return
		}
		if err := store.Rename(fsys, rel, body.NewName); err != nil {
			s.writeMutationError(w, err)
			return
		}
		w.WriteHeader(http.StatusNoContent)
	})
}

// deleteEntry removes one entry, recursively when the caller says so. The whole
// tree is deleted inside this request, bounded by the same entry, depth and time
// budgets a listing has (design §8.2).
func (s *Server) deleteEntry(w http.ResponseWriter, r *http.Request) {
	s.withSpace(w, r, func(ctx context.Context, fsys *vfs.FS, _ *resolve.Volume) {
		rel, ok := s.relativePath(w, r)
		if !ok {
			return
		}
		recursive := r.URL.Query().Get("recursive") == "true"
		removed, err := store.Delete(ctx, fsys, rel, recursive, vfs.RemoveLimits{
			MaxDepth:   s.cfg.MaxDirDepth,
			MaxEntries: s.cfg.MaxDirScan,
		})
		if err != nil {
			status, code, message := mutationError(err)
			// A recursive delete that failed partway says so: the client must
			// refresh rather than assume the directory is intact (§8.2).
			writeErrorBody(w, status, errorBody{Code: code, Message: message, Partial: removed > 0})
			return
		}
		w.WriteHeader(http.StatusNoContent)
	})
}

// writeUploadError maps an upload failure. A failure from the recheck is a
// resolve error — the space went away or started deleting — and is answered as
// one, so the client sees the same code a read of that space would give.
func (s *Server) writeUploadError(w http.ResponseWriter, err error) {
	for _, sentinel := range []error{
		resolve.ErrNotFound, resolve.ErrUIDMismatch, resolve.ErrNotManaged,
		resolve.ErrDeleting, resolve.ErrNotBound, resolve.ErrUnsupported,
		resolve.ErrConfig, resolve.ErrUnavailable,
	} {
		if errors.Is(err, sentinel) {
			s.writeResolveError(w, err)
			return
		}
	}
	if errors.Is(err, os.ErrDeadlineExceeded) {
		writeError(w, http.StatusGatewayTimeout, codeTimeout, "the upload ran out of time")
		return
	}
	s.writeMutationError(w, err)
}

// writeMutationError answers a failed mutation, logging what is not a client
// mistake.
func (s *Server) writeMutationError(w http.ResponseWriter, err error) {
	status, code, message := mutationError(err)
	if status >= http.StatusInternalServerError {
		s.log.Error("write operation failed", "err", err)
	}
	writeError(w, status, code, message)
}

// mutationError maps a write failure to its status and code. The sentinels come
// from three packages — vfs for the path and the filesystem, store for the
// protocol — and this is the one place they become protocol.
func mutationError(err error) (int, string, string) {
	switch {
	case errors.Is(err, vfs.ErrBadPath), errors.Is(err, vfs.ErrSymlink), errors.Is(err, syscall.ENOTDIR):
		return http.StatusBadRequest, codeBadPath, err.Error()
	case errors.Is(err, store.ErrTooLarge):
		return http.StatusRequestEntityTooLarge, codeTooLarge, err.Error()
	case errors.Is(err, vfs.ErrExists):
		return http.StatusConflict, codeFileExists, err.Error()
	case errors.Is(err, vfs.ErrNotEmpty):
		return http.StatusConflict, codeDirNotEmpty, err.Error()
	case errors.Is(err, store.ErrNotADirectory):
		return http.StatusConflict, codeNotADir, err.Error()
	case errors.Is(err, vfs.ErrUnsupportedType):
		// The same answer the read side gives a FIFO, socket or device.
		return http.StatusUnprocessableEntity, codeFileType, err.Error()
	case errors.Is(err, vfs.ErrTooManyEntries):
		return http.StatusUnprocessableEntity, codeDirLimit, err.Error()
	case errors.Is(err, os.ErrNotExist):
		return http.StatusNotFound, codeEntryMissing, err.Error()
	case errors.Is(err, resolve.ErrTypeInvalid):
		return http.StatusUnprocessableEntity, codeTypeInvalid, err.Error()
	case errors.Is(err, syscall.EDQUOT), errors.Is(err, syscall.ENOSPC):
		// The CephFS subvolume quota refused the write (design §9.4); it is a
		// full space, not a file-service fault.
		return http.StatusInsufficientStorage, codeSpaceFull, "the data space is full"
	case errors.Is(err, store.ErrSourceReplaced):
		// The entry the caller meant to rename is gone: something replaced it
		// between the link and the unlink, and nothing was renamed.
		return http.StatusNotFound, codeEntryMissing, err.Error()
	case errors.Is(err, store.ErrStagingReplaced):
		// Nothing the caller did: the staging path stopped naming the file the
		// lock was taken on. It must be visible, not folded into the 400s.
		return http.StatusInternalServerError, codeInternal, "the staging file was replaced"
	case errors.Is(err, context.DeadlineExceeded), errors.Is(err, context.Canceled):
		return http.StatusGatewayTimeout, codeTimeout, "the operation timed out"
	default:
		return http.StatusInternalServerError, codeInternal, "the write failed"
	}
}

// The staging sweep, triggered by space access and rate-limited per space
// (design §8.1). It runs off the request path, and it re-verifies the space
// before it touches anything: a sweep must not be a way back into a space that
// has gone.
type sweepTrigger struct {
	mu   sync.Mutex
	last map[types.UID]time.Time
}

// claim reports whether this space is due a sweep, and records the attempt.
func (t *sweepTrigger) claim(uid types.UID, now time.Time, interval time.Duration) bool {
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.last == nil {
		t.last = make(map[types.UID]time.Time)
	}
	// An entry older than the interval can no longer suppress anything, so
	// dropping it keeps the map to the spaces this replica touched in one
	// interval instead of every space it has ever served.
	for seen, at := range t.last {
		if now.Sub(at) >= interval {
			delete(t.last, seen)
		}
	}
	if _, ok := t.last[uid]; ok {
		return false
	}
	t.last[uid] = now
	return true
}

// maybeSweep starts a sweep in the background when this space is due one. A
// space that is never visited keeps its staging files until it is: the retention
// is a threshold for what may be removed, not a deadline for removing it.
func (s *Server) maybeSweep(vol *resolve.Volume) {
	if s.cfg.SweepInterval <= 0 || s.cfg.TempRetention <= 0 {
		return
	}
	select {
	case s.sweepSem <- struct{}{}:
	default:
		return
	}
	if !s.swept.claim(vol.PVCUID, s.now(), s.cfg.SweepInterval) {
		<-s.sweepSem
		return
	}
	go func() {
		defer func() { <-s.sweepSem }()
		s.sweepStaging(vol)
	}()
}

func (s *Server) sweepStaging(vol *resolve.Volume) {
	ctx, cancel := context.WithTimeout(context.Background(), s.cfg.OpTimeout)
	defer cancel()

	fresh, err := s.resolver.Resolve(ctx, vol.Namespace, vol.PVCName, vol.PVCUID)
	if err != nil {
		s.log.Debug("staging sweep skipped", "pvc", vol.PVCName, "err", err)
		return
	}
	fsys, err := s.open(fresh.SpaceRoot)
	if err != nil {
		s.log.Warn("staging sweep could not open the space", "pvc", vol.PVCName, "err", err)
		return
	}
	defer func() { _ = fsys.Close() }()

	result, err := store.Sweep(ctx, fsys, s.now(), store.SweepOptions{
		Retention:  s.cfg.TempRetention,
		MaxEntries: s.cfg.MaxDirScan,
	})
	if err != nil {
		s.log.Warn("staging sweep failed", "pvc", vol.PVCName, "err", err)
		return
	}
	if result.Removed > 0 || result.Failed > 0 {
		s.log.Info("staging sweep", "pvc", vol.PVCName, "removed", result.Removed, "failed", result.Failed)
	}
}
