package httpapi

import (
	"encoding/json"
	"net/http"
)

// Error codes follow the internal API contract (design §10.2).
const (
	codeNotFound    = "DATA_SPACE_NOT_FOUND"
	codeUIDMismatch = "PVC_UID_MISMATCH"
	codeNotManaged  = "NOT_A_DATA_SPACE"
	codeDeleting    = "DATA_SPACE_DELETING"
	codeNotBound    = "DATA_SPACE_NOT_READY"
	codeUnsupported = "UNSUPPORTED_STORAGE"
	// codeFileType is a path that names a FIFO, socket or device: the storage
	// backend is fine, the entry is simply not servable.
	codeFileType    = "UNSUPPORTED_FILE_TYPE"
	codeConfig      = "STORAGE_CONFIG_ERROR"
	codeUnavailable = "STORAGE_UNAVAILABLE"
	// codeServerBusy is the server declining to admit a request (no concurrency
	// slot within the admission timeout), as opposed to codeUnavailable, which
	// reports that storage itself is unreachable.
	codeServerBusy = "SERVER_BUSY"
	codeBadPath    = "INVALID_PATH"
	codeNotText    = "PREVIEW_UNSUPPORTED_TYPE"
	codeTooLarge   = "FILE_TOO_LARGE"
	codeArchive    = "ARCHIVE_TOO_LARGE"
	codeBadCursor  = "INVALID_CURSOR"
	codeBadLimit   = "INVALID_LIMIT"
	codeInternal   = "INTERNAL_ERROR"
	codeTimeout    = "REQUEST_TIMEOUT"
	codeBadRequest = "INVALID_REQUEST"

	// The write path's codes (design §8, §10.2).
	codeFileExists   = "FILE_ALREADY_EXISTS"
	codeDirNotEmpty  = "DIRECTORY_NOT_EMPTY"
	codeNotADir      = "NOT_A_DIRECTORY"
	codeEntryMissing = "ENTRY_NOT_FOUND"
	codeDirLimit     = "DIRECTORY_LIMIT_EXCEEDED"
	codeTypeInvalid  = "DATA_SPACE_TYPE_INVALID"
	// codeSpaceFull is the backend's own quota (CephFS subvolume quota), not the
	// project ResourceQuota checked at claim creation.
	codeSpaceFull = "DATA_SPACE_FULL"
)

type errorBody struct {
	Code    string `json:"code"`
	Message string `json:"message"`
	// Partial marks a recursive delete that failed after removing something:
	// the client is told both that it failed and that the directory is now
	// shorter than it was (design §10.2).
	Partial bool `json:"partial,omitempty"`
}

func writeError(w http.ResponseWriter, status int, code, message string) {
	writeErrorBody(w, status, errorBody{Code: code, Message: message})
}

func writeErrorBody(w http.ResponseWriter, status int, body errorBody) {
	noStore(w)
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(body)
}
