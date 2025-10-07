# url2gfm

**url2gfm** is a self‑contained Go service that converts any public web page
into [GitHub‑Flavoured Markdown](https://github.github.com/gfm/).  It
fully renders the target URL in a headless Chromium instance, extracts
the main article content using [go-readability], normalises the DOM for
Markdown conversion, and emits Markdown with optional YAML front matter.

## Features

- **Fully rendered pages:** Uses [Rod] to drive headless Chromium.  The
  renderer waits for the browser’s load event, a period of network
  idleness and DOM quiescence, and scrolls the page to trigger lazy
  content.
- **Article extraction:** Defaults to extracting the main article body
  using [go-readability].  Falls back to the full `<body>` if
  readability fails or when `mode` is set to `full`.
- **Fidelity controls:** Clients can specify device emulation (desktop
  or mobile), locale, timezone, dark mode, canonical redirects,
  automatic scrolling, consent busting and read‑more expansion.
- **DOM normalisation:** Upgrades lazy images, normalises code block
  languages, extracts TeX math, marks figure captions and flattens
  footnotes so that the Markdown converter produces high‑quality
  output.
- **Custom Markdown rules:** Custom rules handle figures with
  captions, embeds (YouTube/Vimeo/Twitter) and footnotes.  Footnote
  references are rewritten to `[^n]` and definitions are appended in
  numeric order at the end of the document.
- **Front matter:** Optionally prepends YAML front matter containing
  metadata like title, author, site, published date, canonical URL,
  retrieval timestamp, word count and estimated reading time.

## API

### `POST /v1/convert`

Accepts a JSON payload of type `ConvertRequest` and returns a
`ConvertResponse`.  The request fields are:

| Field              | Type    | Description                                                                                                    | Default                    |
|--------------------|---------|----------------------------------------------------------------------------------------------------------------|----------------------------|
| `url`              | string  | Target URL to convert.  Must be `http` or `https`.                                                             | —                          |
| `mode`             | string  | `"article"` or `"full"`.  `article` runs go‑readability; `full` converts the entire body.                  | `"article"`               |
| `timeout_sec`      | int     | Maximum time in seconds for the conversion including rendering.                                                | `45`                       |
| `wait_idle_ms`     | int     | Window of network inactivity in milliseconds before assuming the page is done loading.                        | `800`                      |
| `clean_urls`       | bool    | Strip `utm_*`, `fbclid`, `gclid` and similar tracking parameters from links and plain URLs.                   | `false`                    |
| `keep_images`      | bool    | Include images in the Markdown.  When `false` all `<img>` tags are removed.                                   | `true`                     |
| `include_front_matter` | bool | Prepend YAML front matter with extracted metadata.                                                           | `true`                     |
| `device`           | string  | `"desktop"` or `"mobile"`.  Controls viewport size and user agent.                                         | `"desktop"`              |
| `locale`           | string  | Value for `Accept-Language` header to influence localisation.                                                 | `"en-US,en;q=0.9"`        |
| `timezone`         | string  | IANA timezone identifier (e.g. `America/Denver`).                                                             | host timezone              |
| `dark_mode`        | bool    | Emulate `prefers-color-scheme: dark`.                                                                         | `false`                    |
| `prefer_canonical` | bool    | If `true`, follow the `<link rel="canonical">` when landing on AMP pages.                                     | `true`                     |
| `auto_scroll_steps`| int     | Number of scrolls to trigger lazy loading.  Scrolls are 80% of the viewport or 600 px whichever is larger.   | `6`                        |
| `click_read_more`  | bool    | Click “read more/show more/expand” buttons heuristically.                                                      | `true`                     |
| `bust_consent`     | bool    | Attempt to dismiss cookie/consent overlays.                                                                    | `true`                     |

The response contains two keys:

- `markdown`: the generated GitHub‑Flavoured Markdown.
 - `meta`: a map containing metadata fields such as `title`, `byline`, `site`, `published`, `retrieved`, `source_url`, `mode`, `word_count` (number of words) and `reading_time` (minutes).  When front matter is enabled the same fields appear there as well.

### Example request

```
POST /v1/convert HTTP/1.1
Content-Type: application/json

{
  "url": "https://example.com/some-article",
  "mode": "article",
  "clean_urls": true,
  "include_front_matter": true,
  "device": "desktop",
  "dark_mode": false,
  "auto_scroll_steps": 8
}
```

### Running locally

You need Go 1.25 or newer to build the binary.  Clone this repository and run:

```sh
go run ./url2gfm
# or build and run in docker
docker build -t url2gfm ./url2gfm
docker run --rm -p 8080:8080 -e DISABLE_SANDBOX=1 url2gfm
```

The service will listen on port 8080 by default.  Override by setting the `PORT` environment variable.

## Acknowledgements

This project relies on several excellent open source libraries:

- [Rod](https://github.com/go-rod/rod) for headless Chrome automation.
- [go-readability](https://github.com/go-shiori/go-readability) for article extraction.
- [goquery](https://github.com/PuerkitoBio/goquery) for HTML manipulation.
- [html-to-markdown](https://github.com/JohannesKaufmann/html-to-markdown) for Markdown conversion.

Use responsibly and respect the terms of the sites you fetch.  See the Go
module documentation for each library for more information.
