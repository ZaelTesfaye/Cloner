package domain

import (
	"net/url"
	"strings"
	"time"
)

// Site is a cloned website: every captured resource plus the pages visited.
type Site struct {
	StartURL  string
	Origin    string
	CreatedAt time.Time
	Pages     []Page
	Resources []*Resource
}

type Page struct {
	URL   string
	Title string
}

// Resource is one captured HTTP response.
type Resource struct {
	URL         string
	Method      string
	BodyHash    string // hash of the request body, empty for GET
	Status      int
	ContentType string
	Headers     map[string]string
	RedirectTo  string // absolute target when the response was a redirect
	File        string // path of the body, relative to the clone directory
	Size        int64
}

// Key identifies a resource by method, URL and request body.
func (r *Resource) Key() string {
	return ResourceKey(r.Method, r.URL, r.BodyHash)
}

func ResourceKey(method, rawURL, bodyHash string) string {
	method = strings.ToUpper(method)
	if method == "" || method == "HEAD" {
		method = "GET"
	}
	key := method + " " + StripFragment(rawURL)
	if bodyHash != "" {
		key += " " + bodyHash
	}
	return key
}

func StripFragment(rawURL string) string {
	if i := strings.IndexByte(rawURL, '#'); i >= 0 {
		return rawURL[:i]
	}
	return rawURL
}

// OriginOf returns scheme://host of a URL, or "" if it is not http(s).
func OriginOf(rawURL string) string {
	u, err := url.Parse(rawURL)
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
		return ""
	}
	return u.Scheme + "://" + u.Host
}

type CloneOptions struct {
	StartURL    string
	MaxPages    int
	MaxDepth    int
	Interactive bool
}

type CloneSummary struct {
	Site      *Site
	Pages     int
	Resources int
	Bytes     int64
	Failed    []string
	Duration  time.Duration
}

// CapturedResource is a resource as seen by the browser, before it is stored.
type CapturedResource struct {
	Resource   *Resource
	Body       []byte
	Incomplete bool // the browser could not provide the full body
}

// PageCapture is what the browser reports after loading one page.
type PageCapture struct {
	FinalURL  string
	Title     string
	Links     []string
	Documents []string // every document URL loaded during the capture
}
