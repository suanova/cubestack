// Package store turns a resolved space directory into the bytes the file API
// serves. It knows nothing about PVCs and nothing about HTTP.
package store

import (
	"context"

	"github.com/suanova/cubestack/fileservice/internal/vfs"
)

// List returns one page of a directory. Paging, name ordering, the bounded scan
// and the listing status all belong to vfs; this is the seam the HTTP layer
// calls, so it stays a pass-through.
func List(ctx context.Context, fsys *vfs.FS, rel, after string, page, scanBudget int) (vfs.Page, error) {
	return fsys.ReadDir(ctx, rel, after, page, scanBudget)
}
