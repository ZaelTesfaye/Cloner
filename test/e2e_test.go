package test

import (
	"context"
	"encoding/json"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"cloner/delivery/controller"
	"cloner/delivery/route"
	"cloner/domain"
	"cloner/infrastructure"
	"cloner/infrastructure/browser"
	"cloner/infrastructure/fetcher"
	"cloner/repository"
	"cloner/usecase"

	"github.com/chromedp/chromedp"
)

const indexPage = `<!doctype html>
<html>
<head>
<title>loading</title>
<link rel="stylesheet" href="/style.css">
</head>
<body>
<canvas id="scene" width="300" height="150"></canvas>
<a href="/about">About</a>
<div style="height:4000px"></div>
<img id="lazy" loading="lazy" src="/lazy.png" width="10" height="10">
<script type="module" src="/app.js"></script>
</body>
</html>`

// appScript exercises what a 3D site does: modules, WebGL, binary assets from
// another origin, an API with a cache buster, a POST, a redirect and a worker.
const appScript = `import { label } from './lib/mod.js';
const results = { label };
try {
  const gl = document.getElementById('scene').getContext('webgl');
  results.webgl = !!gl;
  const model = await fetch('ASSETS/models/scene.glb').then(r => r.arrayBuffer());
  results.model = model.byteLength;
  const api = await fetch('/api/data?t=' + Date.now()).then(r => r.json());
  results.api = api.value;
  const post = await fetch('/api/echo', { method: 'POST', body: JSON.stringify({ q: 1 }) }).then(r => r.json());
  results.post = post.ok;
  results.redirect = await fetch('/old').then(r => r.text());
  const worker = new Worker('/worker.js');
  results.worker = await new Promise((resolve, reject) => {
    worker.onmessage = e => resolve(e.data);
    worker.onerror = e => reject(new Error('worker failed'));
  });
} catch (err) {
  results.error = String(err);
}
window.__results = results;
document.title = 'ready';
`

const workerScript = `importScripts('/worker-lib.js');
fetch('ASSETS/worker-data.bin')
  .then(r => r.arrayBuffer())
  .then(b => postMessage(b.byteLength + bonus));
`

type pageResults struct {
	Label    string `json:"label"`
	WebGL    bool   `json:"webgl"`
	Model    int    `json:"model"`
	API      int    `json:"api"`
	Post     bool   `json:"post"`
	Redirect string `json:"redirect"`
	Worker   int    `json:"worker"`
	Error    string `json:"error"`
}

func newAssetServer() *httptest.Server {
	mux := http.NewServeMux()
	cors := func(w http.ResponseWriter) { w.Header().Set("Access-Control-Allow-Origin", "*") }
	mux.HandleFunc("/models/scene.glb", func(w http.ResponseWriter, r *http.Request) {
		cors(w)
		w.Header().Set("Content-Type", "model/gltf-binary")
		w.Write(make([]byte, 5000))
	})
	mux.HandleFunc("/worker-data.bin", func(w http.ResponseWriter, r *http.Request) {
		cors(w)
		w.Header().Set("Content-Type", "application/octet-stream")
		w.Write(make([]byte, 700))
	})
	return httptest.NewServer(mux)
}

func newSiteServer(assetsURL string) *httptest.Server {
	text := func(contentType, body string) http.HandlerFunc {
		return func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", contentType)
			io.WriteString(w, strings.ReplaceAll(body, "ASSETS", assetsURL))
		}
	}
	mux := http.NewServeMux()
	mux.HandleFunc("/{$}", text("text/html; charset=utf-8", indexPage))
	mux.HandleFunc("/about", text("text/html; charset=utf-8", `<!doctype html><html><head><title>About</title></head><body><h1>About page</h1><a href="/">Home</a></body></html>`))
	mux.HandleFunc("/style.css", text("text/css", `body { background: #123; }`))
	mux.HandleFunc("/app.js", text("text/javascript", appScript))
	mux.HandleFunc("/lib/mod.js", text("text/javascript", `export const label = 'module-ok';`))
	mux.HandleFunc("/worker.js", text("text/javascript", workerScript))
	mux.HandleFunc("/worker-lib.js", text("text/javascript", `var bonus = 7;`))
	mux.HandleFunc("/lazy.png", text("image/png", "not-really-a-png"))
	mux.HandleFunc("/api/data", text("application/json", `{"value": 42}`))
	mux.HandleFunc("/api/echo", text("application/json", `{"ok": true}`))
	mux.HandleFunc("/new", text("text/plain", "redirect-ok"))
	mux.HandleFunc("/old", func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, "/new", http.StatusFound)
	})
	return httptest.NewServer(mux)
}

// TestCloneAndReplayOffline clones a small site, shuts the original down and
// checks that the clone still runs completely from disk.
func TestCloneAndReplayOffline(t *testing.T) {
	if testing.Short() {
		t.Skip("needs a real Chrome")
	}
	infrastructure.InitLogger()
	ctx, cancel := context.WithTimeout(context.Background(), 4*time.Minute)
	defer cancel()

	assets := newAssetServer()
	site := newSiteServer(assets.URL)

	siteRepo := repository.NewSiteRepository(t.TempDir())
	chrome := browser.NewChromeBrowser("", true, 30*time.Second, time.Minute, time.Second, 12)
	httpFetcher := fetcher.NewHTTPFetcher(10 << 20)
	cloneUsecase := usecase.NewCloneUsecase(siteRepo, chrome, httpFetcher)

	summary, err := cloneUsecase.Clone(ctx, domain.CloneOptions{StartURL: site.URL, MaxPages: 5, MaxDepth: 2})
	if err != nil {
		t.Fatalf("clone failed: %v", err)
	}
	if summary.Pages != 2 {
		t.Errorf("expected 2 pages, got %d", summary.Pages)
	}
	t.Logf("captured %d pages, %d resources, failed: %v", summary.Pages, summary.Resources, summary.Failed)

	// Same flow as the clone command: replay once with live filling
	filled := serveAndVerify(t, ctx, siteRepo, httpFetcher, cloneUsecase, summary.Site)
	t.Logf("offline check filled %d resources", filled)

	// The original site is gone from here on
	site.Close()
	assets.Close()

	replayUsecase, err := usecase.NewReplayUsecase(ctx, siteRepo, httpFetcher, false)
	if err != nil {
		t.Fatalf("failed to load clone: %v", err)
	}
	baseURL, stop := startReplayServer(t, replayUsecase)
	defer stop()

	tabCtx, cancelTab := chromedp.NewContext(ctx)
	defer cancelTab()
	if err := chromedp.Do(tabCtx, chromedp.Navigate(baseURL+"/")); err != nil {
		t.Fatalf("failed to open clone: %v", err)
	}

	var raw string
	deadline := time.Now().Add(40 * time.Second)
	for time.Now().Before(deadline) {
		raw, _ = chromedp.Run(tabCtx, chromedp.Evaluate[string](`window.__results ? JSON.stringify(window.__results) : ""`))
		if raw != "" {
			break
		}
		time.Sleep(300 * time.Millisecond)
	}
	if raw == "" {
		t.Fatal("cloned page never finished loading")
	}
	var results pageResults
	if err := json.Unmarshal([]byte(raw), &results); err != nil {
		t.Fatalf("bad results %q: %v", raw, err)
	}
	t.Logf("replayed page results: %s", raw)

	if results.Error != "" {
		t.Errorf("page reported an error: %s", results.Error)
	}
	if results.Label != "module-ok" {
		t.Errorf("module import: got %q", results.Label)
	}
	if !results.WebGL {
		t.Error("webgl context was not created")
	}
	if results.Model != 5000 {
		t.Errorf("cross-origin model: got %d bytes, want 5000", results.Model)
	}
	if results.API != 42 {
		t.Errorf("api with cache buster: got %d, want 42", results.API)
	}
	if !results.Post {
		t.Error("post request was not replayed")
	}
	if results.Redirect != "redirect-ok" {
		t.Errorf("redirect: got %q", results.Redirect)
	}
	if results.Worker != 707 {
		t.Errorf("worker: got %d, want 707", results.Worker)
	}

	controlled, _ := chromedp.Run(tabCtx, chromedp.Evaluate[bool](`!!navigator.serviceWorker.controller`))
	if !controlled {
		t.Error("replay service worker is not controlling the page")
	}

	for _, path := range []string{"/about", "/lazy.png", "/style.css"} {
		resp, err := http.Get(baseURL + path)
		if err != nil {
			t.Errorf("%s: %v", path, err)
			continue
		}
		resp.Body.Close()
		if resp.StatusCode != http.StatusOK {
			t.Errorf("%s: status %d", path, resp.StatusCode)
		}
	}
}

func serveAndVerify(t *testing.T, ctx context.Context, siteRepo domain.SiteRepository, httpFetcher domain.Fetcher, cloneUsecase domain.CloneUsecase, site *domain.Site) int {
	replayUsecase, err := usecase.NewReplayUsecase(ctx, siteRepo, httpFetcher, true)
	if err != nil {
		t.Fatalf("failed to load clone: %v", err)
	}
	baseURL, stop := startReplayServer(t, replayUsecase)
	defer stop()
	if _, err := cloneUsecase.Verify(ctx, site, baseURL); err != nil {
		t.Fatalf("verify failed: %v", err)
	}
	return replayUsecase.Filled()
}

func startReplayServer(t *testing.T, replayUsecase domain.ReplayUsecase) (string, func()) {
	r := route.NewRouter()
	route.ReplayRouter(r, controller.NewReplayController(replayUsecase))

	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("failed to listen: %v", err)
	}
	server := &http.Server{Handler: r}
	go server.Serve(listener)
	return "http://" + listener.Addr().String(), func() { server.Close() }
}
