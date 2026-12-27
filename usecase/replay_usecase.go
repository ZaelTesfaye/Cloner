package usecase

import (
	"context"
	"crypto/sha1"
	"encoding/hex"
	"io"
	"net/url"
	"strings"
	"sync"

	"cloner/domain"
	"cloner/infrastructure"
)

const proxyPath = "/__cloner__/r"

type replayUsecase struct {
	repo    domain.SiteRepository
	fetcher domain.Fetcher
	live    bool

	mu      sync.Mutex
	site    *domain.Site
	byKey   map[string]*domain.Resource
	byPath  map[string][]*domain.Resource // method + URL without query
	filling map[string]*fillCall
	fills   sync.WaitGroup
	filled  int
}

// fillCall is a download in progress, shared by every request for the same URL.
type fillCall struct {
	done chan struct{}
	res  *domain.Resource
}

// NewReplayUsecase loads the cloned site from the repository.
// With live set, anything missing from the clone is downloaded from the
// original site on first request and added to the clone.
func NewReplayUsecase(ctx context.Context, repo domain.SiteRepository, fetcher domain.Fetcher, live bool) (domain.ReplayUsecase, error) {
	site, err := repo.LoadSite(ctx)
	if err != nil {
		return nil, err
	}
	u := &replayUsecase{
		repo:    repo,
		fetcher: fetcher,
		live:    live,
		site:    site,
		byKey:   make(map[string]*domain.Resource, len(site.Resources)),
		byPath:  make(map[string][]*domain.Resource, len(site.Resources)),
		filling: make(map[string]*fillCall),
	}
	for _, res := range site.Resources {
		u.index(res)
	}
	return u, nil
}

func (u *replayUsecase) Site() *domain.Site {
	return u.site
}

// Filled waits for the downloads still running and returns how many
// resources were added to the clone.
func (u *replayUsecase) Filled() int {
	u.fills.Wait()
	u.mu.Lock()
	defer u.mu.Unlock()
	return u.filled
}

func (u *replayUsecase) LocalPath(rawURL string) string {
	parsed, err := url.Parse(rawURL)
	if err == nil && domain.OriginOf(rawURL) == u.site.Origin {
		return parsed.RequestURI()
	}
	return proxyPath + "?u=" + url.QueryEscape(rawURL)
}

func (u *replayUsecase) Resolve(ctx context.Context, method, rawURL string, body []byte) (*domain.Resource, io.ReadSeekCloser, error) {
	if domain.OriginOf(rawURL) == "" {
		return nil, nil, domain.ErrInvalidURL
	}
	rawURL = domain.StripFragment(rawURL)
	bodyHash := ""
	if len(body) > 0 {
		sum := sha1.Sum(body)
		bodyHash = hex.EncodeToString(sum[:])[:16]
	}

	res, exact := u.find(method, rawURL, bodyHash)
	if !exact && u.live {
		// A loose match may be a different resource, prefer the real one
		if filled := u.fill(ctx, method, rawURL); filled != nil {
			res = filled
		}
	}
	if res == nil {
		return nil, nil, domain.ErrResourceNotFound
	}
	if res.RedirectTo != "" {
		return res, nil, nil
	}

	content, err := u.repo.OpenResource(ctx, res)
	if err != nil {
		return nil, nil, err
	}
	return res, content, nil
}

// find looks for the best captured response: exact match first, then
// progressively looser ones, because pages rarely repeat a request byte for byte
// (cache busters, timestamps, session ids).
func (u *replayUsecase) find(method, rawURL, bodyHash string) (*domain.Resource, bool) {
	u.mu.Lock()
	defer u.mu.Unlock()

	if res, ok := u.byKey[domain.ResourceKey(method, rawURL, bodyHash)]; ok {
		return res, true
	}

	candidates := u.byPath[pathKey(method, rawURL)]
	if len(candidates) == 0 {
		// /docs and /docs/ are usually the same thing
		if base, query, _ := strings.Cut(rawURL, "?"); strings.HasSuffix(base, "/") {
			candidates = u.byPath[pathKey(method, strings.TrimSuffix(base, "/")+"?"+query)]
		} else {
			candidates = u.byPath[pathKey(method, base+"/?"+query)]
		}
	}
	if len(candidates) == 0 {
		return nil, false
	}

	// Same path, different query or body: take the one sharing the most parameters
	wanted := queryOf(rawURL)
	var best *domain.Resource
	bestScore := -1
	for _, candidate := range candidates {
		score := 0
		have := queryOf(candidate.URL)
		for name, values := range wanted {
			if other, ok := have[name]; ok {
				score++
				if strings.Join(values, ",") == strings.Join(other, ",") {
					score += 2
				}
			}
		}
		if candidate.BodyHash == bodyHash {
			score++
		}
		if score > bestScore {
			best, bestScore = candidate, score
		}
	}
	return best, false
}

// fill downloads a resource the capture missed and adds it to the clone.
func (u *replayUsecase) fill(ctx context.Context, method, rawURL string) *domain.Resource {
	if method != "GET" && method != "HEAD" {
		return nil
	}
	key := domain.ResourceKey(method, rawURL, "")

	u.mu.Lock()
	call, running := u.filling[key]
	if !running {
		call = &fillCall{done: make(chan struct{})}
		u.filling[key] = call
		u.fills.Add(1)
		// The request ends when the page moves on, the download must not
		go u.download(context.WithoutCancel(ctx), key, rawURL, call)
	}
	u.mu.Unlock()

	select {
	case <-call.done:
		return call.res
	case <-ctx.Done():
		return nil
	}
}

func (u *replayUsecase) download(saveCtx context.Context, key, rawURL string, call *fillCall) {
	defer u.fills.Done()
	defer close(call.done)

	fetched, err := u.fetcher.Fetch(saveCtx, rawURL, u.site.Origin+"/")

	u.mu.Lock()
	defer u.mu.Unlock()
	delete(u.filling, key)
	if err != nil {
		return
	}
	res := fetched.Resource
	if existing, ok := u.byKey[res.Key()]; ok {
		call.res = existing
		return
	}
	if err := u.repo.SaveResource(saveCtx, res, fetched.Body); err != nil {
		return
	}
	u.site.Resources = append(u.site.Resources, res)
	u.indexLocked(res)
	u.filled++
	if err := u.repo.SaveSite(saveCtx, u.site); err != nil {
		infrastructure.Log.Printf("could not update manifest: %v", err)
	}
	infrastructure.Log.Printf("    filled %s", rawURL)
	call.res = res
}

func (u *replayUsecase) index(res *domain.Resource) {
	u.mu.Lock()
	defer u.mu.Unlock()
	u.indexLocked(res)
}

func (u *replayUsecase) indexLocked(res *domain.Resource) {
	u.byKey[res.Key()] = res
	key := pathKey(res.Method, res.URL)
	u.byPath[key] = append(u.byPath[key], res)
}

func pathKey(method, rawURL string) string {
	base, _, _ := strings.Cut(domain.StripFragment(rawURL), "?")
	return domain.ResourceKey(method, base, "")
}

func queryOf(rawURL string) url.Values {
	_, query, _ := strings.Cut(rawURL, "?")
	values, _ := url.ParseQuery(query)
	return values
}
