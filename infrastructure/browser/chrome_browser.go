package browser

import (
	"context"
	"crypto/sha1"
	"encoding/hex"
	"fmt"
	"strings"
	"sync"
	"time"

	"cloner/domain"

	"github.com/chromedp/cdproto/emulation"
	"github.com/chromedp/cdproto/input"
	"github.com/chromedp/cdproto/network"
	"github.com/chromedp/cdproto/target"
	"github.com/chromedp/chromedp"
)

const (
	windowWidth  = 1440
	windowHeight = 900
	// A request that received no data for this long no longer keeps the page "busy"
	stuckRequestAge = 15 * time.Second
)

// Response headers worth replaying. Cross-origin isolation headers are needed
// by sites that use SharedArrayBuffer (threaded WASM, some 3D engines).
var keptHeaders = []string{
	"cross-origin-opener-policy",
	"cross-origin-embedder-policy",
	"cross-origin-resource-policy",
	"content-language",
}

// Ensure chromeBrowser implements the Browser interface at compile time.
var _ domain.Browser = (*chromeBrowser)(nil)

type chromeBrowser struct {
	execPath    string
	headless    bool
	pageTimeout time.Duration
	maxPageTime time.Duration
	idleWait    time.Duration
	scrollSteps int
}

// NewChromeBrowser drives a real Chrome over the DevTools protocol.
// An empty execPath lets chromedp find the installed Chrome or Edge.
//
// pageTimeout: how long to wait for a page's load event.
// maxPageTime: upper limit for one page, including downloads that are still making progress.
// idleWait: how long the network must stay quiet before a page counts as loaded.
func NewChromeBrowser(execPath string, headless bool, pageTimeout, maxPageTime, idleWait time.Duration, scrollSteps int) domain.Browser {
	return &chromeBrowser{
		execPath:    execPath,
		headless:    headless,
		pageTimeout: pageTimeout,
		maxPageTime: maxPageTime,
		idleWait:    idleWait,
		scrollSteps: scrollSteps,
	}
}

type pendingRequest struct {
	id       network.RequestID
	owner    context.Context // the page or worker that made the request
	url      string
	method   string
	bodyHash string
	status   int
	mimeType string
	headers  map[string]string
}

type chromeSession struct {
	browser     *chromeBrowser
	ctx         context.Context
	cancelTab   context.CancelFunc
	cancelAlloc context.CancelFunc

	mu           sync.Mutex
	sink         domain.ResourceSink
	pending      map[string]*pendingRequest
	inflight     map[string]time.Time // last time the request made progress
	seen         map[string]bool
	documents    []string
	lastActivity time.Time
	wg           sync.WaitGroup
}

func (b *chromeBrowser) NewSession(ctx context.Context, visible bool) (domain.BrowserSession, error) {
	opts := append(chromedp.DefaultExecAllocatorOptions[:],
		chromedp.WindowSize(windowWidth, windowHeight),
		// Keep cross-origin iframes in the page's process so their requests are captured too
		chromedp.Flag("disable-features", "Translate,IsolateOrigins,site-per-process"),
		chromedp.Flag("disable-site-isolation-trials", true),
		// WebGL must work even without a GPU, otherwise 3D sites never request their assets
		chromedp.Flag("ignore-gpu-blocklist", true),
		chromedp.Flag("enable-unsafe-swiftshader", true),
		chromedp.Flag("autoplay-policy", "no-user-gesture-required"),
		chromedp.Flag("enable-automation", false),
		chromedp.Flag("disable-blink-features", "AutomationControlled"),
	)
	if visible || !b.headless {
		opts = append(opts, chromedp.VisibleWindow)
	}
	if b.execPath != "" {
		opts = append(opts, chromedp.ExecPath(b.execPath))
	}

	// The browser must outlive a cancelled ctx so pending bodies can still be read.
	// Close() is what stops it.
	allocCtx, cancelAlloc := chromedp.NewExecAllocator(context.WithoutCancel(ctx), opts...)
	tabCtx, cancelTab := chromedp.NewContext(allocCtx)

	s := &chromeSession{
		browser:      b,
		ctx:          tabCtx,
		cancelTab:    cancelTab,
		cancelAlloc:  cancelAlloc,
		pending:      make(map[string]*pendingRequest),
		inflight:     make(map[string]time.Time),
		seen:         make(map[string]bool),
		lastActivity: time.Now(),
	}

	// The first call starts the browser
	userAgent, err := chromedp.Run(tabCtx, chromedp.Evaluate[string](`navigator.userAgent`))
	if err != nil {
		s.Close()
		return nil, fmt.Errorf("failed to start chrome: %w", err)
	}
	if err := chromedp.Listen(tabCtx, func(ev any) { s.onEvent(tabCtx, "", ev) }); err != nil {
		s.Close()
		return nil, err
	}
	if err := enableNetwork(tabCtx); err != nil {
		s.Close()
		return nil, err
	}
	// Headless Chrome announces itself in the user agent, many sites block that
	if strings.Contains(userAgent, "Headless") {
		_, _ = chromedp.Call(tabCtx, emulation.SetUserAgentOverride, emulation.SetUserAgentOverrideParams{
			UserAgent: strings.Replace(userAgent, "HeadlessChrome", "Chrome", 1),
		})
	}
	return s, nil
}

// enableNetwork turns on network events with buffers large enough for 3D assets.
func enableNetwork(ctx context.Context) error {
	bufferSize := int64(1 << 30)
	resourceSize := int64(512 << 20)
	_, err := chromedp.Call(ctx, network.Enable, network.EnableParams{
		MaxTotalBufferSize:    &bufferSize,
		MaxResourceBufferSize: &resourceSize,
		MaxPostDataSize:       &resourceSize,
	})
	return err
}

// attachWorker listens to a web worker. Requests made inside a worker are
// reported on the worker's own session, not on the page's.
func (s *chromeSession) attachWorker(id target.ID) {
	prefix := string(id) + ":"
	var workerCtx context.Context
	workerCtx, _ = chromedp.NewContext(s.ctx, chromedp.WithTargetID(id), chromedp.WithListener(func(ev any) {
		s.onEvent(workerCtx, prefix, ev)
	}))
	// A worker that already ended simply fails here, nothing to capture then
	_ = enableNetwork(workerCtx)
}

func (s *chromeSession) Close() {
	s.cancelTab()
	s.cancelAlloc()
}

func (s *chromeSession) Visit(ctx context.Context, pageURL string, sink domain.ResourceSink) (*domain.PageCapture, error) {
	s.begin(ctx, sink)
	defer s.end()
	deadline := time.Now().Add(s.browser.maxPageTime)

	opCtx, cancel := s.opContext(ctx, s.browser.pageTimeout)
	err := chromedp.Do(opCtx, chromedp.Navigate(pageURL))
	timedOut := opCtx.Err() != nil
	cancel()
	if ctx.Err() != nil {
		return nil, ctx.Err()
	}
	// A page that never fires "load" is still worth capturing
	if err != nil && !timedOut {
		return nil, err
	}

	s.waitIdle(ctx, deadline)
	s.scroll(ctx)
	s.waitIdle(ctx, deadline)

	capture := s.describe(ctx, pageURL)
	s.flushUnfinished()
	s.waitBodies(ctx)
	return capture, nil
}

func (s *chromeSession) Record(ctx context.Context, pageURL string, sink domain.ResourceSink) (*domain.PageCapture, error) {
	s.begin(ctx, sink)
	defer s.end()

	opCtx, cancel := s.opContext(ctx, s.browser.pageTimeout)
	err := chromedp.Do(opCtx, chromedp.Navigate(pageURL))
	timedOut := opCtx.Err() != nil
	cancel()
	if err != nil && !timedOut && ctx.Err() == nil {
		return nil, err
	}

	// Wait for the user: either they close the window or the caller stops us
	closed := make(chan struct{})
	go func() {
		_ = chromedp.WaitClosed(s.ctx)
		close(closed)
	}()
	capture := &domain.PageCapture{FinalURL: pageURL}
	select {
	case <-closed:
	case <-ctx.Done():
		capture = s.describe(context.Background(), pageURL)
		s.flushUnfinished()
		s.waitBodies(context.Background())
	}

	s.mu.Lock()
	capture.Documents = append([]string(nil), s.documents...)
	s.mu.Unlock()
	return capture, nil
}

func (s *chromeSession) begin(ctx context.Context, sink domain.ResourceSink) {
	// While capturing, the site's own service worker would answer requests
	// before we can see them. Without a sink the page is a replay, and there
	// the service worker is what keeps the page inside the clone.
	opCtx, cancel := s.opContext(ctx, 10*time.Second)
	_, _ = chromedp.Call(opCtx, network.SetBypassServiceWorker, network.SetBypassServiceWorkerParams{Bypass: sink != nil})
	cancel()

	s.mu.Lock()
	defer s.mu.Unlock()
	s.sink = sink
	s.documents = nil
	s.lastActivity = time.Now()
}

func (s *chromeSession) end() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.sink = nil
}

// opContext derives a browser context that also ends when the caller's ctx does.
func (s *chromeSession) opContext(ctx context.Context, timeout time.Duration) (context.Context, context.CancelFunc) {
	opCtx, cancel := context.WithTimeout(s.ctx, timeout)
	stop := context.AfterFunc(ctx, cancel)
	return opCtx, func() {
		stop()
		cancel()
	}
}

// describe reads the final URL, title and links of the current page.
func (s *chromeSession) describe(ctx context.Context, pageURL string) *domain.PageCapture {
	capture := &domain.PageCapture{FinalURL: pageURL}
	opCtx, cancel := s.opContext(ctx, 10*time.Second)
	defer cancel()

	if location, err := chromedp.Run(opCtx, chromedp.Evaluate[string](`location.href`)); err == nil && strings.HasPrefix(location, "http") {
		capture.FinalURL = location
	}
	if title, err := chromedp.Run(opCtx, chromedp.Evaluate[string](`document.title`)); err == nil {
		capture.Title = title
	}
	links, err := chromedp.Run(opCtx, chromedp.Evaluate[[]string](`Array.from(document.querySelectorAll('a[href]'), a => a.href)`))
	if err == nil {
		capture.Links = links
	}

	s.mu.Lock()
	capture.Documents = append([]string(nil), s.documents...)
	s.mu.Unlock()
	return capture
}

// scroll sends real mouse wheel events. Unlike window.scrollTo this also drives
// sites that listen to the wheel directly, which most scroll-based 3D sites do.
func (s *chromeSession) scroll(ctx context.Context) {
	steps := s.browser.scrollSteps
	if steps <= 0 {
		return
	}
	x, y := float64(windowWidth/2), float64(windowHeight/2)
	// Hovering triggers lazy loading on some sites
	for _, p := range [][2]float64{{x / 2, y / 2}, {x * 1.5, y / 2}, {x * 1.5, y * 1.5}, {x, y}} {
		s.mouse(ctx, input.DispatchMouseEventTypeMouseMoved, p[0], p[1], 0)
	}

	const atBottom = `window.scrollY + window.innerHeight >= document.documentElement.scrollHeight - 2`
	minSteps := steps / 3
	for i := 0; i < steps && ctx.Err() == nil; i++ {
		s.mouse(ctx, input.DispatchMouseEventTypeMouseWheel, x, y, 600)
		time.Sleep(200 * time.Millisecond)
		if i >= minSteps && i%3 == 0 {
			opCtx, cancel := s.opContext(ctx, 5*time.Second)
			done, err := chromedp.Run(opCtx, chromedp.Evaluate[bool](atBottom))
			cancel()
			if err == nil && done {
				break
			}
		}
	}
}

func (s *chromeSession) mouse(ctx context.Context, kind input.DispatchMouseEventType, x, y, deltaY float64) {
	opCtx, cancel := s.opContext(ctx, 5*time.Second)
	defer cancel()
	// Sent as a raw call: the typed params drop a zero deltaX, and Chrome
	// rejects a wheel event without it.
	params := map[string]any{"type": string(kind), "x": x, "y": y}
	if kind == input.DispatchMouseEventTypeMouseWheel {
		params["deltaX"] = 0
		params["deltaY"] = deltaY
	}
	if c := chromedp.FromContext(opCtx); c != nil && c.Target != nil {
		_ = c.Target.Call(opCtx, input.CommandDispatchMouseEvent, params, nil)
	}
}

// waitIdle blocks until no request has started, progressed or finished for idleWait.
func (s *chromeSession) waitIdle(ctx context.Context, deadline time.Time) {
	ticker := time.NewTicker(100 * time.Millisecond)
	defer ticker.Stop()

	for time.Now().Before(deadline) {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}

		s.mu.Lock()
		busy := 0
		for _, progressed := range s.inflight {
			if time.Since(progressed) < stuckRequestAge {
				busy++
			}
		}
		quiet := time.Since(s.lastActivity)
		s.mu.Unlock()

		if busy == 0 && quiet >= s.browser.idleWait {
			return
		}
	}
}

// flushUnfinished hands over the requests that are still loading when the page
// is done, so the caller can download them directly instead of losing them.
func (s *chromeSession) flushUnfinished() {
	s.mu.Lock()
	defer s.mu.Unlock()
	for key := range s.inflight {
		req, ok := s.pending[key]
		if !ok || req.method != "GET" {
			continue
		}
		key := domain.ResourceKey(req.method, req.url, req.bodyHash)
		if s.seen[key] {
			continue
		}
		s.seen[key] = true
		s.emit(&domain.CapturedResource{Resource: s.toResource(req), Incomplete: true})
	}
}

// waitBodies waits for the sink goroutines: bodies still being read from the
// browser and downloads the sink does itself. A cancelled ctx gets a short grace period.
func (s *chromeSession) waitBodies(ctx context.Context) {
	done := make(chan struct{})
	go func() {
		s.wg.Wait()
		close(done)
	}()
	select {
	case <-done:
	case <-ctx.Done():
		select {
		case <-done:
		case <-time.After(5 * time.Second):
		}
	}
}

// onEvent runs on the browser's read loop: it must not block or call the browser.
// owner is the page or worker the event came from, prefix keeps their request ids apart.
func (s *chromeSession) onEvent(owner context.Context, prefix string, ev any) {
	switch ev := ev.(type) {
	case *network.EventRequestWillBeSent:
		s.onRequest(owner, prefix+string(ev.RequestID), ev)
	case *network.EventResponseReceived:
		s.onResponse(prefix+string(ev.RequestID), ev)
	case *network.EventDataReceived:
		s.onProgress(prefix + string(ev.RequestID))
	case *network.EventLoadingFinished:
		s.onFinished(prefix + string(ev.RequestID))
	case *network.EventLoadingFailed:
		s.onFailed(prefix+string(ev.RequestID), ev)
	case *target.EventAttachedToTarget:
		if ev.TargetInfo != nil && ev.TargetInfo.Type == "worker" {
			s.releaseWorkerScript(ev.TargetInfo.URL)
			go s.attachWorker(ev.TargetInfo.TargetID)
		}
	}
}

// releaseWorkerScript deals with the request for a worker's own script. The page
// announces it, but the response is reported to the worker's session before we
// can listen there, so the request would look unfinished forever.
func (s *chromeSession) releaseWorkerScript(scriptURL string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for key, req := range s.pending {
		if req.url != scriptURL || req.status != 0 {
			continue
		}
		delete(s.pending, key)
		delete(s.inflight, key)
		resourceKey := domain.ResourceKey(req.method, req.url, req.bodyHash)
		if req.method == "GET" && !s.seen[resourceKey] {
			s.seen[resourceKey] = true
			s.emit(&domain.CapturedResource{Resource: s.toResource(req), Incomplete: true})
		}
	}
}

func (s *chromeSession) onRequest(owner context.Context, id string, ev *network.EventRequestWillBeSent) {
	if ev.Request == nil || !strings.HasPrefix(ev.Request.URL, "http") {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.lastActivity = time.Now()

	// A redirect reuses the request id: the previous hop is finished now
	if prev, ok := s.pending[id]; ok && ev.RedirectResponse != nil {
		s.emit(&domain.CapturedResource{Resource: &domain.Resource{
			URL:        prev.url,
			Method:     prev.method,
			BodyHash:   prev.bodyHash,
			Status:     int(ev.RedirectResponse.Status),
			RedirectTo: ev.Request.URL,
			Headers:    map[string]string{},
		}})
	}

	req := &pendingRequest{id: ev.RequestID, owner: owner, url: ev.Request.URL, method: ev.Request.Method}
	if ev.Request.HasPostData {
		hash := sha1.New()
		for _, entry := range ev.Request.PostDataEntries {
			hash.Write(entry.Bytes)
		}
		req.bodyHash = hex.EncodeToString(hash.Sum(nil))[:16]
	}
	s.pending[id] = req

	// Sockets and event streams never finish, they must not block idle detection
	if ev.Type != network.ResourceTypeWebSocket && ev.Type != network.ResourceTypeEventSource {
		s.inflight[id] = time.Now()
	}
}

func (s *chromeSession) onResponse(id string, ev *network.EventResponseReceived) {
	if ev.Response == nil {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.lastActivity = time.Now()

	req, ok := s.pending[id]
	if !ok {
		return
	}
	req.status = int(ev.Response.Status)
	req.mimeType = ev.Response.MimeType
	req.headers = map[string]string{}
	for name, value := range ev.Response.Headers {
		lower := strings.ToLower(name)
		text, _ := value.(string)
		if lower == "content-type" && text != "" {
			req.mimeType = text
		}
		for _, kept := range keptHeaders {
			if lower == kept {
				req.headers[lower] = text
			}
		}
	}
	if ev.Type == network.ResourceTypeDocument && req.status == 200 {
		s.documents = append(s.documents, req.url)
	}
}

func (s *chromeSession) onProgress(id string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.lastActivity = time.Now()
	if _, ok := s.inflight[id]; ok {
		s.inflight[id] = time.Now()
	}
}

func (s *chromeSession) onFinished(id string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.lastActivity = time.Now()
	delete(s.inflight, id)

	req, ok := s.pending[id]
	if !ok {
		return
	}
	delete(s.pending, id)
	if s.sink == nil || req.method == "OPTIONS" || req.status == 304 || req.status == 0 {
		return
	}
	key := domain.ResourceKey(req.method, req.url, req.bodyHash)
	if s.seen[key] {
		return
	}
	s.seen[key] = true

	sink := s.sink
	s.wg.Add(1)
	go func() {
		defer s.wg.Done()
		sink(s.readBody(req))
	}()
}

func (s *chromeSession) onFailed(id string, ev *network.EventLoadingFailed) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.lastActivity = time.Now()
	delete(s.inflight, id)

	req, ok := s.pending[id]
	if !ok {
		return
	}
	delete(s.pending, id)
	// Media is often aborted after the first bytes, and flaky connections drop
	// requests. Unless the browser refused the request itself, let the caller
	// download the whole thing directly.
	answered := req.status >= 200 && req.status < 300
	dropped := req.status == 0 && !ev.Canceled && ev.BlockedReason == ""
	if s.sink == nil || req.method != "GET" || !(answered || dropped) {
		return
	}
	key := domain.ResourceKey(req.method, req.url, req.bodyHash)
	if s.seen[key] {
		return
	}
	s.seen[key] = true
	s.emit(&domain.CapturedResource{Resource: s.toResource(req), Incomplete: true})
}

// emit hands a resource to the sink without blocking the read loop. Callers hold s.mu.
func (s *chromeSession) emit(res *domain.CapturedResource) {
	if s.sink == nil {
		return
	}
	sink := s.sink
	s.wg.Add(1)
	go func() {
		defer s.wg.Done()
		sink(res)
	}()
}

func (s *chromeSession) readBody(req *pendingRequest) *domain.CapturedResource {
	captured := &domain.CapturedResource{Resource: s.toResource(req)}
	// 206 is a slice of the file (range request), never the whole body
	if req.status == 206 {
		captured.Resource.Status = 200
		captured.Incomplete = true
		return captured
	}
	if req.status == 204 || req.status == 205 {
		return captured
	}

	// The body lives in the session that made the request
	opCtx, cancel := context.WithTimeout(req.owner, 60*time.Second)
	defer cancel()
	res, err := chromedp.Call(opCtx, network.GetResponseBody, network.GetResponseBodyParams{RequestID: req.id})
	if err != nil {
		captured.Incomplete = true
		return captured
	}
	captured.Body = res.Body
	return captured
}

func (s *chromeSession) toResource(req *pendingRequest) *domain.Resource {
	headers := req.headers
	if headers == nil {
		headers = map[string]string{}
	}
	return &domain.Resource{
		URL:         domain.StripFragment(req.url),
		Method:      req.method,
		BodyHash:    req.bodyHash,
		Status:      req.status,
		ContentType: req.mimeType,
		Headers:     headers,
	}
}
