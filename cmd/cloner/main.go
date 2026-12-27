package main

import (
	"bufio"
	"context"
	"errors"
	"flag"
	"fmt"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/signal"
	"path/filepath"
	"strings"

	"cloner/config"
	"cloner/delivery/controller"
	"cloner/delivery/route"
	"cloner/domain"
	"cloner/infrastructure"
	"cloner/infrastructure/browser"
	"cloner/infrastructure/fetcher"
	"cloner/repository"
	"cloner/usecase"
)

const usage = `cloner - clone a website, including JavaScript and 3D/WebGL sites, and run it offline

Usage:
  cloner clone <url> [flags]    capture a site into a folder
  cloner serve <dir> [flags]    run a cloned site locally

Clone flags:
  -out <dir>       output folder (default: clones/<host>)
  -pages <n>       maximum pages to crawl (default 50)
  -depth <n>       maximum link depth from the start page (default 3)
  -interactive     open a browser window and record while you use the site yourself
  -show            show the browser window while crawling
  -no-verify       skip the offline check that fills in missed files

Serve flags:
  -addr <host:port>  address to listen on (default localhost:8080)
  -live              download anything missing from the original site and add it to the clone
`

func main() {
	// Initialize configuration
	infrastructure.InitLogger()
	config.LoadConfig()

	if len(os.Args) < 2 {
		fmt.Print(usage)
		os.Exit(2)
	}

	// Ctrl+C stops the crawl but keeps everything captured so far
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt)
	defer stop()

	var err error
	switch os.Args[1] {
	case "clone":
		err = runClone(ctx, os.Args[2:])
	case "serve":
		err = runServe(ctx, os.Args[2:])
	default:
		fmt.Print(usage)
		os.Exit(2)
	}
	if err != nil {
		infrastructure.Log.Printf("error: %v", err)
		os.Exit(1)
	}
}

func runClone(ctx context.Context, args []string) error {
	cfg := config.AppConfig
	target, args := splitTarget(args)

	flags := flag.NewFlagSet("clone", flag.ExitOnError)
	outDir := flags.String("out", "", "output folder")
	maxPages := flags.Int("pages", cfg.MaxPages, "maximum pages to crawl")
	maxDepth := flags.Int("depth", cfg.MaxDepth, "maximum link depth")
	interactive := flags.Bool("interactive", false, "record while you browse")
	show := flags.Bool("show", !cfg.Headless, "show the browser window")
	noVerify := flags.Bool("no-verify", false, "skip the offline check")
	flags.Parse(args)
	if target == "" {
		target = flags.Arg(0)
	}
	if target == "" {
		return errors.New("usage: cloner clone <url> [flags]")
	}
	if *outDir == "" {
		*outDir = filepath.Join(cfg.OutputDir, hostFolder(target))
	}

	// Initialize infrastructure
	siteRepo := repository.NewSiteRepository(*outDir)
	chrome := browser.NewChromeBrowser(cfg.ChromePath, !*show, cfg.PageTimeout, cfg.MaxPageTime, cfg.IdleWait, cfg.ScrollSteps)
	httpFetcher := fetcher.NewHTTPFetcher(cfg.MaxResourceBytes)

	// Initialize clone usecase
	cloneUsecase := usecase.NewCloneUsecase(siteRepo, chrome, httpFetcher)

	cloneCtx := ctx
	if *interactive {
		infrastructure.Log.Println("Recording. Use the site in the browser window: scroll, click, open every part you want.")
		infrastructure.Log.Println("Press Enter here (or close the browser) when you are done.")
		var finish context.CancelFunc
		cloneCtx, finish = context.WithCancel(ctx)
		defer finish()
		go func() {
			_, _ = bufio.NewReader(os.Stdin).ReadString('\n')
			finish()
		}()
	}

	summary, err := cloneUsecase.Clone(cloneCtx, domain.CloneOptions{
		StartURL:    target,
		MaxPages:    *maxPages,
		MaxDepth:    *maxDepth,
		Interactive: *interactive,
	})
	if err != nil {
		return err
	}
	infrastructure.Log.Printf("Captured %d pages, %d files, %.1f MB in %s",
		summary.Pages, summary.Resources, float64(summary.Bytes)/(1<<20), summary.Duration.Round(100_000_000))

	// Replay the clone once and download whatever the capture missed
	if !*noVerify && ctx.Err() == nil {
		filled, err := verifyClone(ctx, siteRepo, httpFetcher, cloneUsecase, summary.Site)
		if err != nil {
			infrastructure.Log.Printf("offline check did not finish: %v", err)
		} else {
			infrastructure.Log.Printf("Offline check done, %d missing files filled in", filled)
		}
	}

	if len(summary.Failed) > 0 {
		infrastructure.Log.Printf("%d resources could not be captured:", len(summary.Failed))
		for i, failed := range summary.Failed {
			if i == 10 {
				infrastructure.Log.Printf("  ... and %d more", len(summary.Failed)-10)
				break
			}
			infrastructure.Log.Printf("  %s", failed)
		}
	}
	infrastructure.Log.Printf("Saved to %s", *outDir)
	infrastructure.Log.Printf("Run it with: cloner serve %s", *outDir)
	return nil
}

// verifyClone serves the fresh clone on a free local port and loads every page from it.
func verifyClone(ctx context.Context, siteRepo domain.SiteRepository, httpFetcher domain.Fetcher, cloneUsecase domain.CloneUsecase, site *domain.Site) (int, error) {
	replayUsecase, err := usecase.NewReplayUsecase(ctx, siteRepo, httpFetcher, true)
	if err != nil {
		return 0, err
	}
	replayController := controller.NewReplayController(replayUsecase)

	r := route.NewRouter()
	route.ReplayRouter(r, replayController)

	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		return 0, err
	}
	server := &http.Server{Handler: r}
	go server.Serve(listener)
	defer server.Close()

	infrastructure.Log.Println("Checking the clone offline...")
	if _, err := cloneUsecase.Verify(ctx, site, "http://"+listener.Addr().String()); err != nil {
		return replayUsecase.Filled(), err
	}
	return replayUsecase.Filled(), nil
}

func runServe(ctx context.Context, args []string) error {
	cfg := config.AppConfig
	dir, args := splitTarget(args)

	flags := flag.NewFlagSet("serve", flag.ExitOnError)
	addr := flags.String("addr", cfg.ServeAddr, "address to listen on")
	live := flags.Bool("live", false, "download missing files from the original site")
	flags.Parse(args)
	if dir == "" {
		dir = flags.Arg(0)
	}
	if dir == "" {
		return errors.New("usage: cloner serve <dir> [flags]")
	}

	// Initialize repository, usecase, controller for replay
	siteRepo := repository.NewSiteRepository(dir)
	httpFetcher := fetcher.NewHTTPFetcher(cfg.MaxResourceBytes)
	replayUsecase, err := usecase.NewReplayUsecase(ctx, siteRepo, httpFetcher, *live)
	if err != nil {
		return err
	}
	replayController := controller.NewReplayController(replayUsecase)

	// Initialize router
	r := route.NewRouter()
	route.ReplayRouter(r, replayController)

	site := replayUsecase.Site()
	infrastructure.Log.Printf("Serving clone of %s (%d pages, %d files)", site.Origin, len(site.Pages), len(site.Resources))
	infrastructure.Log.Printf("Open http://%s%s", *addr, replayUsecase.LocalPath(site.StartURL))

	server := &http.Server{Addr: *addr, Handler: r}
	go func() {
		<-ctx.Done()
		server.Close()
	}()
	if err := server.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
		return err
	}
	return nil
}

// splitTarget lets the url or folder come before the flags: "clone <url> -pages 5".
func splitTarget(args []string) (string, []string) {
	if len(args) > 0 && !strings.HasPrefix(args[0], "-") {
		return args[0], args[1:]
	}
	return "", args
}

func hostFolder(target string) string {
	if !strings.Contains(target, "://") {
		target = "https://" + target
	}
	u, err := url.Parse(target)
	if err != nil || u.Host == "" {
		return "site"
	}
	return strings.ReplaceAll(u.Host, ":", "_")
}
