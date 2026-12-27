package domain

import (
	"context"
	"errors"
	"io"
)

type CloneUsecase interface {
	Clone(ctx context.Context, opts CloneOptions) (*CloneSummary, error)
	// Verify reloads every cloned page through a replay server at baseURL,
	// so the replay side can fill in whatever the capture missed.
	Verify(ctx context.Context, site *Site, baseURL string) (int, error)
}

type ReplayUsecase interface {
	Site() *Site
	// Resolve finds the captured response for a request. A redirect is returned
	// with a nil body; the caller decides how to follow it.
	Resolve(ctx context.Context, method, rawURL string, body []byte) (*Resource, io.ReadSeekCloser, error)
	// LocalPath maps an original URL to its path on the replay server.
	LocalPath(rawURL string) string
	Filled() int
}

var ErrResourceNotFound = errors.New("resource not found in clone")
var ErrInvalidURL = errors.New("invalid url")
var ErrSiteNotFound = errors.New("no cloned site in this directory")
var ErrNothingCaptured = errors.New("nothing was captured")
