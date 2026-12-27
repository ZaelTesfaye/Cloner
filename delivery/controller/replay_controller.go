package controller

import (
	"bytes"
	"embed"
	"encoding/json"
	"errors"
	"html"
	"io"
	"net/http"
	"net/url"
	"regexp"
	"strings"
	"time"

	"cloner/domain"
	"cloner/infrastructure"

	"github.com/gin-gonic/gin"
)

//go:embed assets/sw.js assets/inject.js
var assets embed.FS

const (
	injectTag   = `<script src="/__cloner__/inject.js"></script>`
	maxBodySize = 32 << 20
)

var (
	headTag    = regexp.MustCompile(`(?i)<head(\s[^>]*)?>`)
	htmlTag    = regexp.MustCompile(`(?i)<html(\s[^>]*)?>`)
	doctypeTag = regexp.MustCompile(`(?i)<!doctype[^>]*>`)
	baseTag    = regexp.MustCompile(`(?i)<base\s[^>]*href`)
	// Cross-origin frames are navigations the service worker cannot intercept
	frameSrc = regexp.MustCompile(`(?i)(<i?frame\b[^>]*?\ssrc\s*=\s*)(["'])(https?://[^"']+)(["'])`)
)

// SiteInfoDTO describes the clone being served
type SiteInfoDTO struct {
	StartURL  string    `json:"start_url"`
	Origin    string    `json:"origin"`
	CreatedAt time.Time `json:"created_at"`
	Pages     []PageDTO `json:"pages"`
	Resources int       `json:"resources"`
}

type PageDTO struct {
	URL   string `json:"url"`
	Title string `json:"title"`
	Local string `json:"local"`
}

type ReplayController struct {
	replayUsecase domain.ReplayUsecase
}

func NewReplayController(replayUsecase domain.ReplayUsecase) *ReplayController {
	return &ReplayController{replayUsecase: replayUsecase}
}

// Info lists the cloned pages
func (c *ReplayController) Info(ctx *gin.Context) {
	site := c.replayUsecase.Site()
	pages := make([]PageDTO, len(site.Pages))
	for i, p := range site.Pages {
		pages[i] = PageDTO{URL: p.URL, Title: p.Title, Local: c.replayUsecase.LocalPath(p.URL)}
	}
	ctx.JSON(http.StatusOK, SiteInfoDTO{
		StartURL:  site.StartURL,
		Origin:    site.Origin,
		CreatedAt: site.CreatedAt,
		Pages:     pages,
		Resources: len(site.Resources),
	})
}

// ServiceWorker serves the worker that keeps every request inside the clone
func (c *ReplayController) ServiceWorker(ctx *gin.Context) {
	script, _ := assets.ReadFile("assets/sw.js")
	// Lets a worker under /__cloner__/ control the whole site
	ctx.Header("Service-Worker-Allowed", "/")
	ctx.Header("Cache-Control", "no-store")
	ctx.Data(http.StatusOK, "text/javascript; charset=utf-8", script)
}

// InjectScript serves the bootstrap script added to every replayed page
func (c *ReplayController) InjectScript(ctx *gin.Context) {
	script, _ := assets.ReadFile("assets/inject.js")
	config, _ := json.Marshal(gin.H{"origin": c.replayUsecase.Site().Origin})
	ctx.Header("Cache-Control", "no-store")
	ctx.Data(http.StatusOK, "text/javascript; charset=utf-8", append([]byte("window.__CLONER__="+string(config)+";\n"), script...))
}

// HandleProxy replays a request for another origin: /__cloner__/r?u=<original url>
func (c *ReplayController) HandleProxy(ctx *gin.Context) {
	target := ctx.Query("u")
	if target == "" {
		ctx.JSON(http.StatusBadRequest, gin.H{"error": "missing u parameter"})
		return
	}
	c.serve(ctx, target, true)
}

// HandleSite replays a request for the cloned site itself
func (c *ReplayController) HandleSite(ctx *gin.Context) {
	site := c.replayUsecase.Site()
	c.serve(ctx, site.Origin+ctx.Request.URL.RequestURI(), false)
}

func (c *ReplayController) serve(ctx *gin.Context, target string, proxied bool) {
	body, _ := io.ReadAll(io.LimitReader(ctx.Request.Body, maxBodySize))

	res, content, err := c.replayUsecase.Resolve(ctx.Request.Context(), ctx.Request.Method, target, body)
	if err != nil {
		c.notFound(ctx, target, proxied, err)
		return
	}
	if res.RedirectTo != "" {
		ctx.Redirect(http.StatusFound, c.replayUsecase.LocalPath(res.RedirectTo))
		return
	}
	defer content.Close()

	header := ctx.Writer.Header()
	for name, value := range res.Headers {
		header.Set(name, value)
	}
	if res.ContentType != "" {
		header.Set("Content-Type", res.ContentType)
	}
	header.Set("Cache-Control", "no-store")

	if isNavigation(ctx.Request) && strings.Contains(res.ContentType, "html") {
		page, err := io.ReadAll(content)
		if err != nil {
			ctx.JSON(http.StatusInternalServerError, gin.H{"error": "failed to read cloned page"})
			return
		}
		baseHref := ""
		if proxied {
			baseHref = target
		}
		ctx.Data(statusOf(res), res.ContentType, c.injectHTML(page, baseHref))
		return
	}

	if statusOf(res) == http.StatusOK {
		// ServeContent answers Range requests, which video and audio players rely on
		http.ServeContent(ctx.Writer, ctx.Request, "", time.Time{}, content)
		return
	}
	ctx.Status(statusOf(res))
	_, _ = io.Copy(ctx.Writer, content)
}

func (c *ReplayController) notFound(ctx *gin.Context, target string, proxied bool, err error) {
	if !errors.Is(err, domain.ErrResourceNotFound) {
		ctx.JSON(http.StatusBadRequest, gin.H{"error": err.Error()})
		return
	}
	// The clone may have started on a deep link, send "/" there
	site := c.replayUsecase.Site()
	if !proxied && ctx.Request.URL.Path == "/" && isNavigation(ctx.Request) {
		if start := c.replayUsecase.LocalPath(site.StartURL); start != "/" && !strings.HasPrefix(start, "/__cloner__/") {
			ctx.Redirect(http.StatusFound, start)
			return
		}
	}
	infrastructure.Log.Printf("miss %s %s", ctx.Request.Method, target)
	ctx.Data(http.StatusNotFound, "text/plain; charset=utf-8", []byte("not in clone: "+target))
}

// injectHTML adds the bootstrap script to a page without touching the file on disk.
func (c *ReplayController) injectHTML(page []byte, baseHref string) []byte {
	inject := injectTag
	// A page served from the proxy path needs its original URL to resolve relative links.
	// The script tag comes first so the base does not apply to it.
	if baseHref != "" && !baseTag.Match(page) {
		inject += `<base href="` + html.EscapeString(baseHref) + `">`
	}

	page = frameSrc.ReplaceAllFunc(page, func(match []byte) []byte {
		parts := frameSrc.FindSubmatch(match)
		src := html.UnescapeString(string(parts[3]))
		if domain.OriginOf(src) == c.replayUsecase.Site().Origin {
			return match
		}
		local := html.EscapeString("/__cloner__/r?u=" + url.QueryEscape(src))
		return bytes.Join([][]byte{parts[1], parts[2], []byte(local), parts[4]}, nil)
	})

	for _, tag := range []*regexp.Regexp{headTag, htmlTag, doctypeTag} {
		if loc := tag.FindIndex(page); loc != nil {
			out := make([]byte, 0, len(page)+len(inject))
			out = append(out, page[:loc[1]]...)
			out = append(out, inject...)
			return append(out, page[loc[1]:]...)
		}
	}
	return append([]byte(inject), page...)
}

func isNavigation(r *http.Request) bool {
	switch r.Header.Get("Sec-Fetch-Dest") {
	case "document", "iframe", "frame":
		return true
	case "":
		// Older browsers and plain HTTP clients do not send Sec-Fetch-Dest
		return r.Method == http.MethodGet && strings.Contains(r.Header.Get("Accept"), "text/html")
	}
	return false
}

func statusOf(res *domain.Resource) int {
	if res.Status < 200 || res.Status > 599 {
		return http.StatusOK
	}
	return res.Status
}
