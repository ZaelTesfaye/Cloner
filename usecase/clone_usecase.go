package usecase

import (
	"context"
	"net/url"
	"path"
	"strings"
	"sync"
	"time"

	"cloner/domain"
	"cloner/infrastructure"
)

// Links to these are downloaded directly instead of being opened as pages
var assetExtensions = map[string]bool{
	".pdf": true, ".zip": true, ".rar": true, ".7z": true, ".gz": true, ".tar": true,
	".jpg": true, ".jpeg": true, ".png": true, ".gif": true, ".webp": true, ".avif": true, ".svg": true, ".ico": true,
	".mp4": true, ".webm": true, ".mov": true, ".mp3": true, ".wav": true, ".ogg": true,
	".glb": true, ".gltf": true, ".obj": true, ".fbx": true, ".usdz": true, ".hdr": true, ".exr": true, ".ktx2": true,
	".doc": true, ".docx": true, ".xls": true, ".xlsx": true, ".ppt": true, ".pptx": true, ".csv": true,
	".exe": true, ".dmg": true, ".apk": true, ".msi": true,
	".xml": true, ".json": true, ".txt": true, ".css": true, ".js": true, ".wasm": true,
}

type cloneUsecase struct {
	repo    domain.SiteRepository
	browser domain.Browser
	fetcher domain.Fetcher
}

func NewCloneUsecase(repo domain.SiteRepository, browser domain.Browser, fetcher domain.Fetcher) domain.CloneUsecase {
	return &cloneUsecase{repo: repo, browser: browser, fetcher: fetcher}
}

// cloneRun is the state of one Clone call, shared with the browser's sink goroutines.
type cloneRun struct {
	mu      sync.Mutex
	site    *domain.Site
	saved   map[string]*domain.Resource
	bytes   int64
	failed  []string
	referer string
}

type queuedPage struct {
	url   string
	depth int
}

func (u *cloneUsecase) Clone(ctx context.Context, opts domain.CloneOptions) (*domain.CloneSummary, error) {
	startURL, err := normalizeStartURL(opts.StartURL)
	if err != nil {
		return nil, err
	}
	started := time.Now()

	session, err := u.browser.NewSession(ctx, opts.Interactive)
	if err != nil {
		return nil, err
	}
	defer session.Close()

	run := &cloneRun{
		site:    &domain.Site{StartURL: startURL, CreatedAt: started},
		saved:   make(map[string]*domain.Resource),
		referer: startURL,
	}
	// Saving must still work after ctx is cancelled (Ctrl+C keeps what was captured)
	saveCtx := context.WithoutCancel(ctx)
	sink := func(captured *domain.CapturedResource) {
		u.store(ctx, run, captured)
	}

	if opts.Interactive {
		err = u.record(ctx, session, run, startURL, sink)
	} else {
		err = u.crawl(ctx, session, run, startURL, opts, sink)
	}
	if err != nil {
		return nil, err
	}

	run.mu.Lock()
	defer run.mu.Unlock()
	if len(run.site.Resources) == 0 {
		return nil, domain.ErrNothingCaptured
	}
	if err := u.repo.SaveSite(saveCtx, run.site); err != nil {
		return nil, err
	}
	return &domain.CloneSummary{
		Site:      run.site,
		Pages:     len(run.site.Pages),
		Resources: len(run.site.Resources),
		Bytes:     run.bytes,
		Failed:    run.failed,
		Duration:  time.Since(started),
	}, nil
}

// crawl visits pages breadth first, following links that stay on the start host.
func (u *cloneUsecase) crawl(ctx context.Context, session domain.BrowserSession, run *cloneRun, startURL string, opts domain.CloneOptions, sink domain.ResourceSink) error {
	queue := []queuedPage{{url: startURL}}
	visited := map[string]bool{pageKey(startURL): true}
	host := ""

	for len(queue) > 0 && ctx.Err() == nil {
		if opts.MaxPages > 0 && len(run.site.Pages) >= opts.MaxPages {
			break
		}
		page := queue[0]
		queue = queue[1:]

		infrastructure.Log.Printf("[%d] %s", len(run.site.Pages)+1, page.url)
		capture, err := session.Visit(ctx, page.url, sink)
		if err != nil {
			if page.url == startURL {
				return err
			}
			infrastructure.Log.Printf("    skipped: %v", err)
			run.fail(page.url)
			continue
		}

		if host == "" {
			// Redirects decide the real origin (http -> https, bare -> www)
			run.site.Origin = domain.OriginOf(capture.FinalURL)
			host = hostOf(capture.FinalURL)
		}
		if hostOf(capture.FinalURL) != host {
			continue
		}
		visited[pageKey(capture.FinalURL)] = true
		run.addPage(capture.FinalURL, capture.Title)

		for _, link := range capture.Links {
			link = domain.StripFragment(link)
			if hostOf(link) != host || visited[pageKey(link)] {
				continue
			}
			visited[pageKey(link)] = true
			if isAssetLink(link) {
				u.download(ctx, run, link)
				continue
			}
			if opts.MaxDepth <= 0 || page.depth < opts.MaxDepth {
				queue = append(queue, queuedPage{url: link, depth: page.depth + 1})
			}
		}
	}
	return nil
}

// record captures while the user drives the browser themselves.
func (u *cloneUsecase) record(ctx context.Context, session domain.BrowserSession, run *cloneRun, startURL string, sink domain.ResourceSink) error {
	capture, err := session.Record(ctx, startURL, sink)
	if err != nil {
		return err
	}

	// The first document the browser loaded is the start page after redirects
	origin := domain.OriginOf(capture.FinalURL)
	if len(capture.Documents) > 0 {
		origin = domain.OriginOf(capture.Documents[0])
	}
	run.site.Origin = origin

	seen := map[string]bool{}
	for _, doc := range capture.Documents {
		if domain.OriginOf(doc) == origin && !seen[pageKey(doc)] {
			seen[pageKey(doc)] = true
			run.addPage(doc, "")
		}
	}
	if len(run.site.Pages) == 0 {
		run.addPage(capture.FinalURL, capture.Title)
	}
	return nil
}

func (u *cloneUsecase) Verify(ctx context.Context, site *domain.Site, baseURL string) (int, error) {
	session, err := u.browser.NewSession(ctx, false)
	if err != nil {
		return 0, err
	}
	defer session.Close()

	visited := 0
	for _, page := range site.Pages {
		if ctx.Err() != nil {
			break
		}
		parsed, err := url.Parse(page.URL)
		if err != nil {
			continue
		}
		// The first visit installs the replay service worker and reloads
		if _, err := session.Visit(ctx, baseURL+parsed.RequestURI(), nil); err != nil {
			infrastructure.Log.Printf("    verify skipped %s: %v", page.URL, err)
			continue
		}
		visited++
	}
	return visited, ctx.Err()
}

// store saves one captured resource. It runs on the browser's sink goroutines.
func (u *cloneUsecase) store(ctx context.Context, run *cloneRun, captured *domain.CapturedResource) {
	res := captured.Resource
	key := res.Key()

	run.mu.Lock()
	_, exists := run.saved[key]
	referer := run.referer
	run.mu.Unlock()
	if exists {
		return
	}

	body := captured.Body
	if captured.Incomplete {
		// The browser had no full body (media, range requests, closed tab): download it
		if res.Method != "GET" {
			run.fail(res.URL)
			return
		}
		fetched, err := u.fetcher.Fetch(ctx, res.URL, referer)
		if err != nil {
			infrastructure.Log.Printf("    could not download %s: %v", res.URL, err)
			run.fail(res.URL)
			return
		}
		body = fetched.Body
		if res.ContentType == "" {
			res.ContentType = fetched.Resource.ContentType
		}
		res.Status = fetched.Resource.Status
	}

	run.mu.Lock()
	defer run.mu.Unlock()
	if _, exists := run.saved[key]; exists {
		return
	}
	if err := u.repo.SaveResource(context.WithoutCancel(ctx), res, body); err != nil {
		infrastructure.Log.Printf("    could not save %s: %v", res.URL, err)
		run.failed = append(run.failed, res.URL)
		return
	}
	run.saved[key] = res
	run.site.Resources = append(run.site.Resources, res)
	run.bytes += res.Size
}

// download fetches a linked file (pdf, zip, model...) that is not a page.
func (u *cloneUsecase) download(ctx context.Context, run *cloneRun, link string) {
	run.mu.Lock()
	_, exists := run.saved[domain.ResourceKey("GET", link, "")]
	run.mu.Unlock()
	if exists {
		return
	}
	u.store(ctx, run, &domain.CapturedResource{
		Resource:   &domain.Resource{URL: link, Method: "GET", Status: 200, Headers: map[string]string{}},
		Incomplete: true,
	})
}

func (r *cloneRun) addPage(pageURL, title string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.site.Pages = append(r.site.Pages, domain.Page{URL: domain.StripFragment(pageURL), Title: title})
}

func (r *cloneRun) fail(resourceURL string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.failed = append(r.failed, resourceURL)
}

func normalizeStartURL(raw string) (string, error) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return "", domain.ErrInvalidURL
	}
	if !strings.Contains(raw, "://") {
		raw = "https://" + raw
	}
	u, err := url.Parse(raw)
	if err != nil || u.Host == "" || (u.Scheme != "http" && u.Scheme != "https") {
		return "", domain.ErrInvalidURL
	}
	if u.Path == "" {
		u.Path = "/"
	}
	u.Fragment = ""
	return u.String(), nil
}

func hostOf(rawURL string) string {
	u, err := url.Parse(rawURL)
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") {
		return ""
	}
	return strings.TrimPrefix(strings.ToLower(u.Host), "www.")
}

// pageKey treats /about and /about/ as the same page.
func pageKey(rawURL string) string {
	u, err := url.Parse(domain.StripFragment(rawURL))
	if err != nil {
		return rawURL
	}
	return hostOf(rawURL) + strings.TrimSuffix(u.Path, "/") + "?" + u.RawQuery
}

func isAssetLink(link string) bool {
	u, err := url.Parse(link)
	if err != nil {
		return false
	}
	return assetExtensions[strings.ToLower(path.Ext(u.Path))]
}
