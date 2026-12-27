package repository

import (
	"bytes"
	"context"
	"crypto/sha1"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"mime"
	"net/url"
	"os"
	"path"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"cloner/domain"
)

const (
	manifestName = "manifest.json"
	filesDir     = "files"
	maxSegment   = 100
	maxPath      = 200
)

// siteModel is the manifest.json representation of a domain.Site
type siteModel struct {
	StartURL  string          `json:"start_url"`
	Origin    string          `json:"origin"`
	CreatedAt time.Time       `json:"created_at"`
	Pages     []pageModel     `json:"pages"`
	Resources []resourceModel `json:"resources"`
}

type pageModel struct {
	URL   string `json:"url"`
	Title string `json:"title"`
}

type resourceModel struct {
	URL         string            `json:"url"`
	Method      string            `json:"method"`
	BodyHash    string            `json:"body_hash,omitempty"`
	Status      int               `json:"status"`
	ContentType string            `json:"content_type,omitempty"`
	Headers     map[string]string `json:"headers,omitempty"`
	RedirectTo  string            `json:"redirect_to,omitempty"`
	File        string            `json:"file,omitempty"`
	Size        int64             `json:"size"`
}

type siteRepository struct {
	dir   string
	mu    sync.Mutex
	taken map[string]string // file -> resource key
}

// NewSiteRepository stores a cloned site as plain files under dir:
// manifest.json plus files/<host>/<path> for every response body.
func NewSiteRepository(dir string) domain.SiteRepository {
	return &siteRepository{dir: dir, taken: make(map[string]string)}
}

func (r *siteRepository) SaveResource(ctx context.Context, res *domain.Resource, body []byte) error {
	if len(body) == 0 {
		res.File = ""
		res.Size = 0
		return nil
	}

	file := r.reserve(res)
	full := filepath.Join(r.dir, filepath.FromSlash(file))
	err := writeFile(full, body)
	if err != nil {
		// The URL path clashes with something on disk, fall back to a flat name
		file = r.reserveFlat(res)
		full = filepath.Join(r.dir, filepath.FromSlash(file))
		if err = writeFile(full, body); err != nil {
			return err
		}
	}
	res.File = file
	res.Size = int64(len(body))
	return nil
}

func (r *siteRepository) OpenResource(ctx context.Context, res *domain.Resource) (io.ReadSeekCloser, error) {
	if res.File == "" {
		return emptyBody{bytes.NewReader(nil)}, nil
	}
	return os.Open(filepath.Join(r.dir, filepath.FromSlash(res.File)))
}

func (r *siteRepository) SaveSite(ctx context.Context, site *domain.Site) error {
	model := siteModel{
		StartURL:  site.StartURL,
		Origin:    site.Origin,
		CreatedAt: site.CreatedAt,
		Pages:     make([]pageModel, len(site.Pages)),
		Resources: make([]resourceModel, len(site.Resources)),
	}
	for i, p := range site.Pages {
		model.Pages[i] = pageModel{URL: p.URL, Title: p.Title}
	}
	for i, res := range site.Resources {
		model.Resources[i] = resourceModel{
			URL:         res.URL,
			Method:      res.Method,
			BodyHash:    res.BodyHash,
			Status:      res.Status,
			ContentType: res.ContentType,
			Headers:     res.Headers,
			RedirectTo:  res.RedirectTo,
			File:        res.File,
			Size:        res.Size,
		}
	}

	data, err := json.MarshalIndent(model, "", "  ")
	if err != nil {
		return err
	}
	if err := os.MkdirAll(r.dir, 0755); err != nil {
		return err
	}
	// Write to a temp file first so an interrupted save never corrupts the manifest
	tmp := filepath.Join(r.dir, manifestName+".tmp")
	if err := os.WriteFile(tmp, data, 0644); err != nil {
		return err
	}
	return os.Rename(tmp, filepath.Join(r.dir, manifestName))
}

func (r *siteRepository) LoadSite(ctx context.Context) (*domain.Site, error) {
	data, err := os.ReadFile(filepath.Join(r.dir, manifestName))
	if errors.Is(err, os.ErrNotExist) {
		return nil, domain.ErrSiteNotFound
	}
	if err != nil {
		return nil, err
	}
	var model siteModel
	if err := json.Unmarshal(data, &model); err != nil {
		return nil, err
	}

	site := &domain.Site{
		StartURL:  model.StartURL,
		Origin:    model.Origin,
		CreatedAt: model.CreatedAt,
		Pages:     make([]domain.Page, len(model.Pages)),
		Resources: make([]*domain.Resource, len(model.Resources)),
	}
	for i, p := range model.Pages {
		site.Pages[i] = domain.Page{URL: p.URL, Title: p.Title}
	}

	r.mu.Lock()
	defer r.mu.Unlock()
	for i, m := range model.Resources {
		res := &domain.Resource{
			URL:         m.URL,
			Method:      m.Method,
			BodyHash:    m.BodyHash,
			Status:      m.Status,
			ContentType: m.ContentType,
			Headers:     m.Headers,
			RedirectTo:  m.RedirectTo,
			File:        m.File,
			Size:        m.Size,
		}
		site.Resources[i] = res
		if res.File != "" {
			r.taken[strings.ToLower(res.File)] = res.Key()
		}
	}
	return site, nil
}

// reserve picks the file for a resource, mirroring the URL path where possible.
func (r *siteRepository) reserve(res *domain.Resource) string {
	key := res.Key()
	file := filePathFor(res)

	r.mu.Lock()
	defer r.mu.Unlock()
	// Windows file names are case-insensitive, so compare lowercased
	if owner, ok := r.taken[strings.ToLower(file)]; ok && owner != key {
		ext := path.Ext(file)
		file = strings.TrimSuffix(file, ext) + "__" + shortHash(key) + ext
	}
	r.taken[strings.ToLower(file)] = key
	return file
}

func (r *siteRepository) reserveFlat(res *domain.Resource) string {
	key := res.Key()
	file := flatPathFor(res)

	r.mu.Lock()
	defer r.mu.Unlock()
	r.taken[strings.ToLower(file)] = key
	return file
}

func filePathFor(res *domain.Resource) string {
	u, err := url.Parse(res.URL)
	if err != nil || u.Host == "" {
		return flatPathFor(res)
	}

	segments := []string{}
	for _, s := range strings.Split(u.Path, "/") {
		if s != "" {
			segments = append(segments, sanitizeSegment(s))
		}
	}
	isHTML := strings.Contains(res.ContentType, "html")
	if len(segments) == 0 || strings.HasSuffix(u.Path, "/") {
		segments = append(segments, "index")
	}

	last := segments[len(segments)-1]
	ext := path.Ext(last)
	if len(ext) > 10 {
		ext = ""
	}
	base := strings.TrimSuffix(last, ext)
	if ext == "" {
		ext = extensionFor(res.ContentType)
		// An extensionless page becomes <name>/index.html so it can also be a directory
		if isHTML && base != "index" {
			segments = append(segments, "index")
			base = "index"
		}
	}
	// Query strings and request bodies give different responses for the same path
	if u.RawQuery != "" || res.BodyHash != "" || (res.Method != "" && res.Method != "GET") {
		base += "__" + shortHash(res.Key())
	}
	segments[len(segments)-1] = base + ext

	file := path.Join(append([]string{filesDir, sanitizeSegment(u.Host)}, segments...)...)
	if len(file) > maxPath {
		return flatPathFor(res)
	}
	return file
}

func flatPathFor(res *domain.Resource) string {
	host := "unknown"
	ext := extensionFor(res.ContentType)
	if u, err := url.Parse(res.URL); err == nil && u.Host != "" {
		host = sanitizeSegment(u.Host)
		if e := path.Ext(u.Path); e != "" && len(e) <= 10 {
			ext = sanitizeSegment(e)
		}
	}
	return path.Join(filesDir, host, "_flat", shortHash(res.Key())+ext)
}

func sanitizeSegment(s string) string {
	s = strings.Map(func(c rune) rune {
		if c < 32 || strings.ContainsRune(`<>:"/\|?*`, c) {
			return '_'
		}
		return c
	}, s)
	s = strings.TrimRight(s, ". ")
	if s == "" || s == "." || s == ".." {
		return "_"
	}
	// CON, NUL, COM1... are reserved device names on Windows
	switch strings.ToUpper(strings.SplitN(s, ".", 2)[0]) {
	case "CON", "PRN", "AUX", "NUL", "COM1", "COM2", "COM3", "COM4", "LPT1", "LPT2", "LPT3":
		s = "_" + s
	}
	if len(s) > maxSegment {
		ext := path.Ext(s)
		if len(ext) > 10 {
			ext = ""
		}
		s = s[:maxSegment-20] + "_" + shortHash(s) + ext
	}
	return s
}

func extensionFor(contentType string) string {
	mediaType, _, _ := mime.ParseMediaType(contentType)
	switch mediaType {
	case "text/html", "application/xhtml+xml":
		return ".html"
	case "application/json":
		return ".json"
	case "text/javascript", "application/javascript":
		return ".js"
	case "text/css":
		return ".css"
	case "text/plain":
		return ".txt"
	case "application/wasm":
		return ".wasm"
	case "model/gltf-binary":
		return ".glb"
	case "model/gltf+json":
		return ".gltf"
	case "image/jpeg":
		return ".jpg"
	case "image/svg+xml":
		return ".svg"
	}
	if exts, err := mime.ExtensionsByType(mediaType); err == nil && len(exts) > 0 {
		return exts[0]
	}
	return ".bin"
}

func shortHash(s string) string {
	sum := sha1.Sum([]byte(s))
	return hex.EncodeToString(sum[:])[:10]
}

func writeFile(full string, body []byte) error {
	if err := os.MkdirAll(filepath.Dir(full), 0755); err != nil {
		return err
	}
	return os.WriteFile(full, body, 0644)
}

type emptyBody struct{ *bytes.Reader }

func (emptyBody) Close() error { return nil }
