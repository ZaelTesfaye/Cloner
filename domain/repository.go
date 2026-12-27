package domain

import (
	"context"
	"io"
)

type SiteRepository interface {
	// SaveResource writes the body to disk and fills in res.File and res.Size.
	SaveResource(ctx context.Context, res *Resource, body []byte) error
	OpenResource(ctx context.Context, res *Resource) (io.ReadSeekCloser, error)
	SaveSite(ctx context.Context, site *Site) error
	LoadSite(ctx context.Context) (*Site, error)
}
