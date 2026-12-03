// Package datastore reads and writes the CyVerse Data Store as a user,
// through terrain, presenting DE JWTs the operator signs for that user.
package datastore

import (
	"context"
	"io"

	opapi "github.com/cyverse-de/app-exposer/operatorapi/v1"
)

// Entry is one item in a folder.
type Entry struct {
	Path string
	Dir  bool
}

// Store is the Data Store as the data broker uses it. Paths are absolute.
type Store interface {
	// List returns a folder's direct children.
	List(ctx context.Context, user, dir string) ([]Entry, error)
	// Download returns a file's contents.
	Download(ctx context.Context, user, path string) (io.ReadCloser, error)
	// Upload writes a file, creating its folder and replacing an existing
	// file, and adds avus to it.
	Upload(ctx context.Context, user, path string, body io.Reader, avus []opapi.MetadataAVU) error
}

// NotFoundError reports a path that doesn't exist or the user can't see.
type NotFoundError struct {
	Path string
}

func (e *NotFoundError) Error() string {
	return e.Path + " was not found in the Data Store"
}
