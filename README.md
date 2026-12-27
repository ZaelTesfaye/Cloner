# cloner

Clone a website into a folder and run it offline. Works on JavaScript-heavy and 3D/WebGL sites, because it loads every page in a real Chrome and records what the page actually downloads (models, textures, WASM, fonts, API responses), instead of guessing from the HTML.

## Requirements

- Go 1.25+
- Chrome or Edge installed

## Build

```
go build -o cloner.exe ./cmd/cloner
```

## Usage

Clone a site:

```
cloner clone https://example.com
cloner clone https://example.com -pages 200 -depth 5 -out clones/example
```

Run the clone:

```
cloner serve clones/example.com
```

Then open the address it prints (default `http://localhost:8080`).

### Interactive mode

Some sites only load assets when you click, drag or reach a certain scene. For those, record while you use the site yourself:

```
cloner clone https://example.com -interactive
```

A browser window opens. Use every part of the site you want in the clone, then press Enter in the terminal. This is also how you clone pages behind a login: log in inside that window.

### Flags

| Command | Flag | Meaning |
|---|---|---|
| clone | `-out <dir>` | Output folder. Default `clones/<host>` |
| clone | `-pages <n>` | Maximum pages to crawl. Default 50 |
| clone | `-depth <n>` | Maximum link depth from the start page. Default 3 |
| clone | `-interactive` | Record while you browse |
| clone | `-show` | Show the browser window while crawling |
| clone | `-no-verify` | Skip the offline check |
| serve | `-addr <host:port>` | Listen address. Default `localhost:8080` |
| serve | `-live` | Download anything missing from the original site and add it to the clone |

### Environment

Optional, via `.env` or the environment:

| Variable | Default | Meaning |
|---|---|---|
| `OUTPUT_DIR` | `clones` | Parent folder for clones |
| `MAX_PAGES` | `50` | Default for `-pages` |
| `MAX_DEPTH` | `3` | Default for `-depth` |
| `PAGE_TIMEOUT` | `45s` | How long to wait for a page's load event |
| `MAX_PAGE_TIME` | `5m` | Upper limit per page, including downloads still in progress |
| `IDLE_WAIT` | `2s` | How long the network must be quiet before a page counts as loaded |
| `SCROLL_STEPS` | `40` | Mouse wheel steps per page. Raise for long scroll-driven sites |
| `HEADLESS` | `true` | Set `false` to always show the browser |
| `CHROME_PATH` | auto | Path to a specific Chrome/Edge binary |
| `SERVE_ADDR` | `localhost:8080` | Default for `-addr` |
| `MAX_RESOURCE_MB` | `300` | Largest single file to download directly |

## How it works

**Capture.** Each page is opened in Chrome over the DevTools protocol. The cloner scrolls it with real mouse wheel events (so scroll-driven 3D scenes advance), waits for the network to go quiet, and saves every response. Requests made inside web workers are captured once the worker is attached; the offline check picks up the ones made before that. Bodies Chrome cannot hand over (video, range requests, aborted downloads) are downloaded directly.

**Offline check.** After the crawl, every page is loaded once more from the clone itself. Whatever the page asks for that is not in the clone is downloaded and added.

**Replay.** `serve` runs a local server plus a service worker. The service worker reroutes every request the page makes to another host (CDNs, asset servers, APIs) back to the local server, which answers from the cloned files. The page's code is not rewritten, so it behaves as it did live. Requests that differ only by a cache-buster or timestamp are matched to the closest captured response.

## Output

```
clones/example.com/
  manifest.json            every captured URL and the file that holds it
  files/<host>/<path>      response bodies, mirroring the original URLs
```

The files are the original, unmodified responses, so you can open and edit them. Run the clone through `cloner serve`; opening the HTML files directly will not work for sites that load assets from other hosts.

## Limits

- Server-side logic is not cloned. Search, logins, forms and live APIs replay only the responses seen during capture.
- WebSocket and streaming connections are not recorded.
- DRM video and sites behind bot protection that blocks automated Chrome may not capture.
- Only pages on the start URL's host are crawled; assets are captured from any host.
- A crawl only sees what loads on its own or on scroll. Use `-interactive` for content behind clicks.

## Project layout

```
cmd/cloner/            entry point, wires everything together
config/                settings from the environment
domain/                entities and interfaces
usecase/               clone (crawl + capture) and replay (lookup + fill) logic
repository/            the clone on disk
infrastructure/        Chrome driver, HTTP downloader, logger
delivery/              replay HTTP controller, routes, service worker
test/                  end-to-end test: clone a site, shut it down, replay offline
```

## Test

```
go test ./test/ -v
```

Needs Chrome. Skipped with `-short`.
