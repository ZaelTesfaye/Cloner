package fetcher

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"time"

	"cloner/domain"
)

const maxAttempts = 3

const userAgent = "Mozilla/5.0 (Windows NT 10.0; Win64; x64) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/131.0.0.0 Safari/537.36"

// Ensure httpFetcher implements the Fetcher interface at compile time.
var _ domain.Fetcher = (*httpFetcher)(nil)

type httpFetcher struct {
	client   *http.Client
	maxBytes int64
}

// NewHTTPFetcher downloads resources directly, without the browser.
// It is the fallback for bodies the browser could not hand over (media, large files).
func NewHTTPFetcher(maxBytes int64) domain.Fetcher {
	return &httpFetcher{
		client:   &http.Client{Timeout: 5 * time.Minute},
		maxBytes: maxBytes,
	}
}

func (f *httpFetcher) Fetch(ctx context.Context, rawURL, referer string) (*domain.CapturedResource, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, rawURL, nil)
	if err != nil {
		return nil, domain.ErrInvalidURL
	}
	req.Header.Set("User-Agent", userAgent)
	req.Header.Set("Accept", "*/*")
	if referer != "" {
		req.Header.Set("Referer", referer)
	}

	// Transport errors (resets, TLS hiccups) are worth a second and third try
	var resp *http.Response
	for attempt := 1; ; attempt++ {
		resp, err = f.client.Do(req)
		if err == nil {
			break
		}
		if attempt == maxAttempts || ctx.Err() != nil {
			return nil, err
		}
		time.Sleep(time.Duration(attempt) * time.Second)
	}
	defer resp.Body.Close()

	if resp.StatusCode < 200 || resp.StatusCode >= 400 {
		return nil, fmt.Errorf("unexpected status %d", resp.StatusCode)
	}

	body, err := io.ReadAll(io.LimitReader(resp.Body, f.maxBytes+1))
	if err != nil {
		return nil, err
	}
	if int64(len(body)) > f.maxBytes {
		return nil, fmt.Errorf("larger than %d MB", f.maxBytes>>20)
	}

	return &domain.CapturedResource{
		Resource: &domain.Resource{
			URL:         domain.StripFragment(rawURL),
			Method:      http.MethodGet,
			Status:      http.StatusOK,
			ContentType: resp.Header.Get("Content-Type"),
			Headers:     map[string]string{},
		},
		Body: body,
	}, nil
}
