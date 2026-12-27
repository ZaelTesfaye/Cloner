package domain

import "context"

// ResourceSink receives resources while a page is loading.
// It is called from several goroutines.
type ResourceSink func(res *CapturedResource)

type Browser interface {
	NewSession(ctx context.Context, visible bool) (BrowserSession, error)
}

type BrowserSession interface {
	// Visit loads a page, scrolls through it and waits for the network to settle.
	// A nil sink loads the page without capturing anything.
	Visit(ctx context.Context, pageURL string, sink ResourceSink) (*PageCapture, error)
	// Record opens a page and captures until the browser window is closed or ctx is done.
	Record(ctx context.Context, pageURL string, sink ResourceSink) (*PageCapture, error)
	Close()
}

type Fetcher interface {
	Fetch(ctx context.Context, rawURL, referer string) (*CapturedResource, error)
}
