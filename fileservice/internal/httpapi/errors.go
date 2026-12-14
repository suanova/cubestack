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
)

type errorBody struct {
	Code    string `json:"code"`
	Message string `json:"message"`
}

func writeError(w http.ResponseWriter, status int, code, message string) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(errorBody{Code: code, Message: message})
}
