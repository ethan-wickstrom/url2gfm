// Package main implements a REST service that fetches and renders web pages
// with a headless browser, extracts the main article content and metadata
// using go-readability, normalises the HTML for Markdown conversion, and
// produces GitHub‑Flavoured Markdown.  The service exposes a single
// endpoint which accepts a JSON payload describing the URL to convert and
// various fidelity knobs.  It returns a JSON object with the generated
// Markdown and parsed metadata.
//
// The implementation aims to be idiomatic Go: impure operations (such as
// network and browser interactions) are encapsulated in dedicated
// functions, while pure transformations remain testable and deterministic.
// The code favours explicit error handling, minimal global state, and
// functional helpers where appropriate.  Modern Go features such as
// generics (introduced in Go 1.18) are leveraged for small utilities.
package main

import (
    "context"
    "encoding/json"
    "errors"
    "fmt"
    "log"
    "net/http"
    "net/url"
    "os"
    "regexp"
    "sort"
    "strconv"
    "strings"
    "time"

    "github.com/PuerkitoBio/goquery"
    "github.com/gin-contrib/cors"
    "github.com/gin-gonic/gin"
    readability "github.com/go-shiori/go-readability"
    "github.com/go-rod/rod"
    "github.com/go-rod/rod/lib/devices"
    "github.com/go-rod/rod/lib/proto"
    "github.com/go-rod/rod/lib/launcher"
    md "github.com/JohannesKaufmann/html-to-markdown"
    "github.com/JohannesKaufmann/html-to-markdown/plugin"
)

// ConvertRequest defines the JSON structure accepted by the API.  Fields are
// tagged for binding and default values are applied when they are omitted.
// Additional fields beyond those documented here are ignored.
type ConvertRequest struct {
    URL                string `json:"url" binding:"required"`
    Mode               string `json:"mode"`                 // "article" (default) or "full"
    TimeoutSec         int    `json:"timeout_sec"`         // overall timeout per conversion
    WaitIdleMillis     int    `json:"wait_idle_ms"`        // network idle window in milliseconds
    CleanURLs          bool   `json:"clean_urls"`          // strip UTM/fbclid/gclid params
    KeepImages         bool   `json:"keep_images"`         // whether to include <img> tags in output
    IncludeFrontMatter bool   `json:"include_front_matter"`// prepend YAML front matter

    // Fidelity controls.  See applyPagePreferences and smartNavigateAndRender
    // for details on how these fields influence rendering.
    Device           string `json:"device"`            // "desktop" (default) or "mobile"
    Locale           string `json:"locale"`            // Accept-Language header
    Timezone         string `json:"timezone"`          // IANA timezone ID
    DarkMode         bool   `json:"dark_mode"`         // emulate prefers-color-scheme: dark
    PreferCanonical  bool   `json:"prefer_canonical"`  // follow <link rel="canonical"> for AMP/
    AutoScrollSteps  int    `json:"auto_scroll_steps"` // how many times to scroll to reveal lazy content
    ClickReadMore    bool   `json:"click_read_more"`    // click "read more"/"show more" buttons
    BustConsent      bool   `json:"bust_consent"`      // attempt to dismiss cookie/consent overlays
}

// ConvertResponse defines the JSON returned to clients.  The Markdown field
// holds the GitHub‑Flavoured Markdown and meta contains extracted metadata.
type ConvertResponse struct {
    Markdown string                 `json:"markdown"`
    Meta     map[string]interface{} `json:"meta"`
}

func main() {
    // Run Gin in release mode for consistent performance.  Use debug mode
    // locally during development if required.
    gin.SetMode(gin.ReleaseMode)
    r := gin.New()
    r.Use(gin.Recovery())
    r.Use(cors.Default())

    // Start a Rod browser.  The launcher will download a compatible
    // Chromium if none exists.  To run inside unprivileged containers,
    // set DISABLE_SANDBOX=1 as described in the Rod documentation.
    browserURL := rodLauncher()
    browser := rod.New().ControlURL(browserURL).MustConnect()
    defer func() {
        _ = browser.Close()
    }()

    // Simple health check endpoint.  Returns "ok" when the service is up.
    r.GET("/healthz", func(c *gin.Context) { c.String(http.StatusOK, "ok") })

    // The main conversion endpoint.  Parse the request, apply defaults,
    // perform the conversion, and return the Markdown and metadata.
    r.POST("/v1/convert", func(c *gin.Context) {
        var req ConvertRequest
        if err := c.ShouldBindJSON(&req); err != nil {
            c.JSON(http.StatusBadRequest, gin.H{"error": "invalid request: " + err.Error()})
            return
        }

        // Apply defaults when optional fields were not provided.  To
        // distinguish between zero values and omitted fields we inspect
        // the raw JSON body via fieldWasProvided.  Defaults are chosen
        // conservatively: long timeouts, desktop device, etc.
        if req.TimeoutSec <= 0 {
            req.TimeoutSec = 45
        }
        if req.WaitIdleMillis <= 0 {
            req.WaitIdleMillis = 800
        }
        if req.Mode == "" {
            req.Mode = "article"
        }
        if req.Device == "" {
            req.Device = "desktop"
        }
        if req.Locale == "" {
            req.Locale = "en-US,en;q=0.9"
        }
        if req.AutoScrollSteps <= 0 {
            req.AutoScrollSteps = 6
        }
        // Provide defaults only when fields are omitted, not when false
        // values are explicitly passed.
        if !fieldWasProvided(c, "keep_images") {
            req.KeepImages = true
        }
        if !fieldWasProvided(c, "include_front_matter") {
            req.IncludeFrontMatter = true
        }
        if !fieldWasProvided(c, "click_read_more") {
            req.ClickReadMore = true
        }
        if !fieldWasProvided(c, "bust_consent") {
            req.BustConsent = true
        }
        if !fieldWasProvided(c, "prefer_canonical") {
            req.PreferCanonical = true
        }

        target := strings.TrimSpace(req.URL)
        if !validHTTPURL(target) {
            c.JSON(http.StatusBadRequest, gin.H{"error": "URL must be http(s)"})
            return
        }

        // Build a context with timeout.  All operations (navigation,
        // extraction and conversion) must complete within this window or
        // abort.
        ctx, cancel := context.WithTimeout(c.Request.Context(), time.Duration(req.TimeoutSec)*time.Second)
        defer cancel()

        // Navigate and render.  This step performs impure actions via Rod
        // and may return an error if navigation fails or the page lacks a
        // body element.
        html, finalURL, err := smartNavigateAndRender(ctx, browser, target, time.Duration(req.WaitIdleMillis)*time.Millisecond, req)
        if err != nil {
            c.JSON(http.StatusBadGateway, gin.H{"error": "render failed", "detail": err.Error()})
            return
        }

        // Enrich metadata from the full HTML head prior to extracting the
        // content.  This collects title, canonical, description, site
        // name, language and more.
        meta := enrichMetaFromHead(html, nil)

        // Choose the body or article content depending on mode.  This
        // returns the HTML fragment of the main content and updates meta
        // fields based on readability output where available.
        contentHTML, parsedMeta := chooseContent(html, finalURL, req.Mode)
        for k, v := range parsedMeta {
            // Merge readability metadata onto our meta map without
            // overwriting existing fields when they already have a
            // meaningful value.
            if _, ok := meta[k]; !ok || strings.TrimSpace(meta[k]) == "" {
                meta[k] = v
            }
        }
        // Always include the retrieval timestamp and mode.
        meta["retrieved"] = time.Now().UTC().Format(time.RFC3339)
        meta["mode"] = req.Mode
        meta["source_url"] = finalURL

        // Normalize the HTML fragment before conversion.  This step
        // upgrades lazy images, flattens footnotes, extracts math and
        // figure captions into more Markdown friendly shapes.
        contentHTML = normalizeHTMLForMarkdown(contentHTML, finalURL)

        // Strip tracking parameters from URLs inside the fragment, if
        // requested.  This is performed before Markdown conversion so
        // that the converter doesn’t embed unwanted query params.
        if req.CleanURLs {
            contentHTML = stripTrackingParams(contentHTML)
        }

        // Compute word count and reading time from the (normalised) HTML.
        // Word count is derived from the plain text content of the HTML
        // fragment and reading time is estimated at 250 words per
        // minute, rounded up.  These fields are added to meta for
        // inclusion in the response and front matter.
        {
            wc := countWords(contentHTML)
            if wc > 0 {
                meta["word_count"] = strconv.Itoa(wc)
                // Round up to the nearest minute.  When wc <= 249 the
                // reading time is 1 minute.
                meta["reading_time"] = strconv.Itoa((wc + 249) / 250)
            }
        }

        // Convert the cleaned HTML into GitHub‑Flavoured Markdown.
        mdOut, err := toGFM(contentHTML, finalURL, req.KeepImages)
        if err != nil {
            c.JSON(http.StatusInternalServerError, gin.H{"error": "markdown conversion failed", "detail": err.Error()})
            return
        }
        // Post‑conversion URL cleaning (defence in depth).  Some
        // tracking parameters may sneak into plain text; remove them.
        if req.CleanURLs {
            mdOut = cleanURLsInText(mdOut)
        }

        // Prepend YAML front matter if requested.  The front matter
        // includes common metadata and can be parsed by many static
        // site generators.
        if req.IncludeFrontMatter {
            mdOut = withFrontMatter(mdOut, meta)
        }

        // Build the response object.  Convert meta to a generic map
        // (string → interface{}) to allow additional values later on.
        responseMeta := make(map[string]interface{}, len(meta))
        for k, v := range meta {
            responseMeta[k] = v
        }
        c.JSON(http.StatusOK, ConvertResponse{
            Markdown: mdOut,
            Meta:     responseMeta,
        })
    })

    // Start the HTTP server.  The port defaults to 8080 but can be
    // overridden via the PORT environment variable.  Listen errors are
    // fatal.
    addr := fmt.Sprintf(":%s", envOr("PORT", "8080"))
    log.Printf("listening on %s", addr)
    if err := r.Run(addr); err != nil && !errors.Is(err, http.ErrServerClosed) {
        log.Fatalf("server error: %v", err)
    }
}

// rodLauncher returns a control URL for a new Rod launcher instance.
// Placed in a helper to separate side effects from the main function.
func rodLauncher() string {
    // Build a new launcher.  Headless is enabled implicitly and the
    // sandbox can be disabled via the DISABLE_SANDBOX environment
    // variable when running inside certain container environments.  The
    // caller of this function can control that variable externally.
    l := launcher.New()
    // Use leakless mode to avoid orphaned Chromium processes.
    l.Leakless(true)
    // Honour the DISABLE_SANDBOX environment variable.  The launcher
    // toggles sandboxing automatically when this variable is set to 1.
    if os.Getenv("DISABLE_SANDBOX") == "1" {
        l.NoSandbox(true)
    }
    // Launch the browser and return its WebSocket endpoint.  MustLaunch
    // panics on failure which will bring down the server during
    // startup; this is acceptable for a fatal configuration error.
    return l.MustLaunch()
}

// applyPagePreferences configures a page prior to navigation to emulate a
// real user.  Device emulation, HTTP headers, timezone and colour scheme
// preferences are applied here.  It also removes the webdriver flag that
// some sites use to detect automation.
func applyPagePreferences(page *rod.Page, req ConvertRequest) error {
    // Device emulation: choose between a desktop and a mobile profile.  We
    // select a custom desktop profile with a high DPI for crisp screen
    // captures and reasonable viewport size.
    if strings.EqualFold(req.Device, "mobile") {
        _ = page.Emulate(devices.IPhone12)
    } else {
        // Compose our own desktop profile by copying the MacbookPro16 and
        // overriding the size.  This avoids unnatural aspect ratios.
        desktop := devices.MacbookPro16
        desktop.Screen.DevicePixelRatio = 2
        desktop.Screen.Horizontal.Width = 1440
        desktop.Screen.Horizontal.Height = 900
        _ = page.Emulate(desktop)
    }
    // Extra HTTP headers.  Accept-Language influences localisation and
    // cookie gates.  DNT expresses a Do Not Track preference.
    _ = page.SetExtraHeaders([]string{
        "Accept-Language", req.Locale,
        "DNT", "1",
        "Upgrade-Insecure-Requests", "1",
    })
    // Timezone override if provided.  Without this the browser uses the
    // host timezone which may leak server location; the default is left
    // unchanged when empty.
    if req.Timezone != "" {
        _ = proto.EmulationSetTimezoneOverride{TimezoneID: req.Timezone}.Call(page)
    }
    // Emulate media features such as prefers-colour-scheme.  This helps
    // websites that serve dark mode specific CSS.
    _ = proto.EmulationSetEmulatedMedia{
        Media: proto.EmulationSetEmulatedMediaMediaScreen,
        Features: []proto.EmulationMediaFeature{
            {Name: "prefers-color-scheme", Value: ternary(req.DarkMode, "dark", "light")},
        },
    }.Call(page)
    // Remove the navigator.webdriver hint to reduce bot detection.  See
    // https://developer.mozilla.org/en-US/docs/Web/API/NavigatorID/webdriver
    _, _ = page.Evaluate(`() => { try { Object.defineProperty(navigator, 'webdriver', { get: () => undefined }); } catch (_) {} }`)
    return nil
}

// smartNavigateAndRender visits a URL in a fresh incognito context, waits
// until the page is fully rendered, optionally follows canonical links and
// expands lazily loaded content.  It returns the outer HTML of the
// <html> element and the final URL after redirects.  If rendering fails
// (for example due to network errors or missing body tags) an error is
// returned.
func smartNavigateAndRender(ctx context.Context, browser *rod.Browser, urlStr string, idleWindow time.Duration, req ConvertRequest) (string, string, error) {
    page := browser.MustIncognito().MustPage()
    defer func() { _ = page.Close() }()
    // Apply a timeout to all subsequent calls on this page via a
    // temporary context.  When the context expires, Rod aborts the
    // underlying protocol commands.
    page = page.Timeout(deadlineFromCtx(ctx))
    if err := applyPagePreferences(page, req); err != nil {
        return "", "", err
    }
    // Step 1: Navigate to the target URL and wait for the load event.
    page.MustNavigate(urlStr).MustWaitLoad()
    // Step 2: If requested, follow canonical when landing on an AMP or
    // similar wrapper page.  Many news sites serve AMP pages with a
    // canonical link pointing to the main article.  We only hop once.
    if req.PreferCanonical {
        if canon := mustGetCanonical(page); canon != "" && isLikelyAMP(page) {
            page.MustNavigate(canon).MustWaitLoad()
        }
    }
    // Step 3: Optionally remove cookie banners and overlays that block
    // access to the content.  The heuristics click common accept buttons
    // and remove large fixed overlays.
    if req.BustConsent {
        _ = bustConsentAndOverlays(page)
    }
    // Step 4: Expand hidden content.  This includes clicking "read more"
    // links, opening details elements and performing a number of scrolls
    // to trigger lazy loading.  Each of these helpers is best effort.
    if req.ClickReadMore {
        _ = expandAccordionsAndReadMores(page)
    }
    _ = openAllDetails(page)
    _ = autoScroll(page, req.AutoScrollSteps)
    // Step 5: Wait for network to be idle for a continuous window and
    // subsequently wait for DOM mutations to cease for the same window.
    waitNet := page.WaitRequestIdle(idleWindow, nil, nil)
    waitNet()
    _ = waitDOMQuiet(page, idleWindow)
    // Step 6: Repeat scroll + wait cycle once more to capture content
    // that appeared while scrolling.  This optional second pass helps
    // with pages that load paragraphs as you scroll back to the top.
    _ = autoScroll(page, 2)
    waitNet()
    _ = waitDOMQuiet(page, idleWindow)
    // Ensure a body exists after all operations.  Without a body the
    // page likely failed to load or rendered nothing meaningful.
    if _, err := page.Element("body"); err != nil {
        return "", "", fmt.Errorf("no body after load: %w", err)
    }
    // Extract the outer HTML of the document.  Rod returns the HTML
    // string including the <html> tag and children.  The final URL is
    // derived from the page info (useful for detection of canonical hops
    // and redirects).
    html, err := page.Element("html").HTML()
    if err != nil {
        return "", "", err
    }
    final := page.MustInfo().URL
    return html, final, nil
}

// mustGetCanonical returns the value of the first <link rel="canonical">
// encountered in the document.  If no canonical link is present or the
// href cannot be parsed as an absolute http(s) URL an empty string is
// returned.
func mustGetCanonical(page *rod.Page) string {
    val, _ := page.Evaluate(`() => {
        const el = document.querySelector('link[rel="canonical"]');
        return el ? el.href : '';
    }`)
    if val == nil {
        return ""
    }
    s := val.String()
    if u, err := url.Parse(s); err == nil && (u.Scheme == "http" || u.Scheme == "https") {
        return s
    }
    return ""
}

// isLikelyAMP attempts to detect whether the current page is an AMP
// derivative.  It checks for AMP attributes on the <html> element or
// references to the AMP runtime script.  This is a heuristic and may
// produce false positives or negatives but avoids fetching the canonical
// version unnecessarily.
func isLikelyAMP(page *rod.Page) bool {
    val, _ := page.Evaluate(`() => {
        const html = document.documentElement;
        if (html.hasAttribute('amp') || html.hasAttribute('⚡')) return true;
        return !!document.querySelector('script[src*="ampproject.org"]');
    }`)
    return val != nil && val.Bool()
}

// bustConsentAndOverlays clicks common consent/accept buttons and removes
// fixed overlays that occupy a significant portion of the viewport.  The
// script is intentionally conservative to avoid removing legitimate
// content.  It returns nil regardless of the outcome.
func bustConsentAndOverlays(page *rod.Page) error {
    script := `() => {
        const texts = ['accept all','agree','i agree','ok','got it','continue','reject non-essential','continue without'];
        const sel = ['[aria-label*="accept"]','[aria-label*="agree"]','button','a','[role="button"]','input[type="button"]'].join(',');
        const candidates = Array.from(document.querySelectorAll(sel));
        for (const el of candidates) {
            const t = (el.innerText || el.value || '').toLowerCase().trim();
            if (texts.some(x => t.includes(x))) { try { el.click(); } catch(_) {} }
        }
        // Remove large fixed or sticky overlays with high z-index.  We
        // ignore small elements to avoid stripping headers or navs.
        for (const el of Array.from(document.querySelectorAll('*'))) {
            const style = getComputedStyle(el);
            const rect = el.getBoundingClientRect();
            const big = rect.height > window.innerHeight * 0.25 && rect.width > window.innerWidth * 0.25;
            if (big && (style.position === 'fixed' || style.position === 'sticky') && parseInt(style.zIndex || '0', 10) > 10) {
                el.remove();
            }
        }
    }`
    _, _ = page.Evaluate(script)
    return nil
}

// expandAccordionsAndReadMores clicks on buttons, links and summary elements
// that reveal hidden content.  It searches for text like "read more",
// "show more", "continue reading", etc., and for <summary> elements and
// toggles them.  Errors are ignored to avoid aborting the run.
func expandAccordionsAndReadMores(page *rod.Page) error {
    js := `() => {
        const tx = ['read more','show more','load more','continue reading','expand','see more'];
        const q = ['button','a','[role="button"]','summary','[aria-expanded="false"]'].join(',');
        for (const el of Array.from(document.querySelectorAll(q))) {
            const t = (el.innerText || '').toLowerCase();
            if (el.tagName === 'SUMMARY' || tx.some(x => t.includes(x))) { try { el.click(); } catch(_) {} }
        }
    }`
    _, _ = page.Evaluate(js)
    return nil
}

// openAllDetails ensures all <details> elements are marked open so that
// their content appears in the HTML extracted later.  Without this,
// <details> may be collapsed leaving important text hidden.  The call
// never fails.
func openAllDetails(page *rod.Page) error {
    _, _ = page.Evaluate(`() => { document.querySelectorAll('details').forEach(d => { d.open = true; }); }`)
    return nil
}

// autoScroll scrolls the page downwards in steps to trigger lazy
// loading of content.  It scrolls by either 600px or 80% of the viewport
// height whichever is greater.  Between scrolls it pauses briefly to
// allow content to load.  Finally it scrolls back to the top.  If
// steps <= 0 the function returns immediately.
func autoScroll(page *rod.Page, steps int) error {
    if steps <= 0 {
        return nil
    }
    script := fmt.Sprintf(`async () => {
        const delay = ms => new Promise(r => setTimeout(r, ms));
        let last = 0;
        for (let i = 0; i < %d; i++) {
            window.scrollBy(0, Math.max(600, window.innerHeight * 0.8));
            await delay(200);
            const h = document.body.scrollHeight;
            if (h === last) break;
            last = h;
        }
        window.scrollTo(0, 0);
    }`, steps)
    _, _ = page.Evaluate(script)
    return nil
}

// waitDOMQuiet resolves after a period of inactivity in DOM mutations.  It
// uses a MutationObserver to detect changes; when no new mutations
// occur for at least the specified duration, the promise resolves.
func waitDOMQuiet(page *rod.Page, quiet time.Duration) error {
    ms := quiet.Milliseconds()
    script := fmt.Sprintf(`() => new Promise(resolve => {
        let timer;
        const obs = new MutationObserver(() => {
            clearTimeout(timer);
            timer = setTimeout(() => { obs.disconnect(); resolve(); }, %d);
        });
        timer = setTimeout(() => { obs.disconnect(); resolve(); }, %d);
        obs.observe(document, {subtree: true, childList: true, attributes: true});
    })`, ms, ms)
    _, err := page.Evaluate(script)
    return err
}

// chooseContent returns the HTML fragment that should be converted to
// Markdown.  In "article" mode it attempts to use go-readability to
// extract the main content; if readability fails it falls back to the
// full <body> HTML.  In "full" mode it always returns the <body>
// HTML.  It also returns a map of metadata extracted from readability
// such as title, byline, site name and published time.
func chooseContent(fullHTML, pageURL, mode string) (string, map[string]string) {
    // Setup a baseline meta map with empty strings.  The map will be
    // populated by readability if extraction succeeds.
    meta := map[string]string{
        "title":         "",
        "byline":        "",
        "site":          "",
        "published":     "",
        "readability_ok": "false",
    }
    // Parse the full HTML to pick up the document title as a fallback.
    if doc, err := goquery.NewDocumentFromReader(strings.NewReader(fullHTML)); err == nil {
        if t := strings.TrimSpace(doc.Find("title").First().Text()); t != "" {
            meta["title"] = t
        }
    }
    // Only attempt readability extraction in article mode.
    if strings.EqualFold(mode, "article") {
        parsedURL, _ := url.Parse(pageURL)
        article, err := readability.FromReader(strings.NewReader(fullHTML), parsedURL)
        if err == nil && strings.TrimSpace(article.Content) != "" {
            // Fill meta with readability information.  Use firstNonEmpty
            // to preserve fallback values when readability leaves fields
            // blank.
            meta["title"] = firstNonEmpty(article.Title, meta["title"])
            meta["byline"] = article.Byline
            meta["site"] = article.SiteName
            if article.PublishedTime != nil {
                meta["published"] = article.PublishedTime.UTC().Format(time.RFC3339)
            }
            meta["readability_ok"] = "true"
            return article.Content, meta
        }
    }
    // Fallback: return <body> inner HTML when readability fails or mode
    // is "full".  We still return the baseline meta (document title).
    doc, _ := goquery.NewDocumentFromReader(strings.NewReader(fullHTML))
    bodyHTML, _ := doc.Find("body").First().Html()
    return bodyHTML, meta
}

// normalizeHTMLForMarkdown applies a series of transformations to a HTML
// fragment to improve the fidelity of subsequent Markdown conversion.
// The transformations upgrade lazy images, simplify code fences, extract
// math into inline/block TeX, mark figure captions, normalise footnote
// references, and ensure <details> elements are open.  The returned
// string contains the modified HTML fragment.
func normalizeHTMLForMarkdown(htmlFrag, pageURL string) string {
    // Wrap the fragment in a root element so goquery returns the full
    // markup even when the fragment begins with a text node.  The id
    // ensures we can unwrap it later.
    wrapped := "<div id='__root__'>" + htmlFrag + "</div>"
    doc, err := goquery.NewDocumentFromReader(strings.NewReader(wrapped))
    if err != nil {
        return htmlFrag
    }
    // Upgrade lazy loaded images by promoting data-* attributes to src.
    doc.Find("img,source").Each(func(_ int, s *goquery.Selection) {
        upgrade := func(from, to string) {
            if val, ok := s.Attr(from); ok && strings.TrimSpace(val) != "" {
                s.SetAttr(to, val)
                s.RemoveAttr(from)
            }
        }
        for _, a := range []string{"data-src", "data-original", "data-lazy-src", "data-ks-lazyload", "data-echo"} {
            upgrade(a, "src")
        }
        for _, a := range []string{"data-srcset", "data-lazy-srcset"} {
            upgrade(a, "srcset")
        }
    })
    // Prefer the highest resolution from srcset.  The srcset attribute
    // contains comma-separated URLs with width descriptors (e.g. 320w).
    doc.Find("img[srcset]").Each(func(_ int, s *goquery.Selection) {
        if best := pickBestFromSrcset(attr(s, "srcset")); best != "" {
            s.SetAttr("src", best)
        }
    })
    // Remove anchor link icons that often clutter headings when viewed
    // outside of a document context.  Many static site generators insert
    // anchors with aria-hidden or .header-anchor classes.
    doc.Find("h1,h2,h3,h4,h5,h6").Each(func(_ int, h *goquery.Selection) {
        h.Find("a[aria-hidden='true'], a.anchor, .header-anchor").Remove()
    })
    // Normalise code language classes.  Many libraries use different
    // prefixes (language-*, lang-*, brush:*) to denote the language of
    // code blocks.  We normalise them to language-xxx for the
    // converter to pick up.
    doc.Find("pre code").Each(func(_ int, c *goquery.Selection) {
        cls := strings.ToLower(attr(c, "class"))
        lang := ""
        for _, token := range strings.Fields(cls) {
            switch {
            case strings.HasPrefix(token, "language-"):
                lang = strings.TrimPrefix(token, "language-")
            case strings.HasPrefix(token, "lang-"):
                lang = strings.TrimPrefix(token, "lang-")
            case strings.HasPrefix(token, "brush:"):
                lang = strings.TrimPrefix(token, "brush:")
            case strings.HasPrefix(token, "language_"):
                lang = strings.TrimPrefix(token, "language_")
            }
            if lang != "" {
                break
            }
        }
        if lang != "" {
            c.SetAttr("class", "language-"+lang)
        }
    })
    // Convert MathJax/KaTeX inline and block expressions to TeX delimiters.
    // Inline math often appears as <span class="math..."> or <mjx-
    // container display="inline">; block math as <div class="..."> or
    // <script type='math/tex'>.  We replace these elements with the
    // appropriate $...$ or $$...$$ wrappers.
    // Inline math
    doc.Find("span.math.inline, span.MathJax, mjx-container[display='inline']").Each(func(_ int, s *goquery.Selection) {
        tex := strings.TrimSpace(s.Text())
        if tex != "" {
            _ = s.ReplaceWithHtml("$" + escapeTeX(tex) + "$")
        }
    })
    // Block math
    doc.Find("div.math.display, mjx-container[display='true'], div.katex-display").Each(func(_ int, s *goquery.Selection) {
        tex := strings.TrimSpace(s.Text())
        if tex != "" {
            _ = s.ReplaceWithHtml("\n$$\n" + escapeTeX(tex) + "\n$$\n")
        }
    })
    // Script tags specifying math/tex or math/tex; mode=display
    doc.Find("script[type='math/tex'], script[type='math/tex; mode=display']").Each(func(_ int, s *goquery.Selection) {
        tex := strings.TrimSpace(s.Text())
        ttype := strings.ToLower(attr(s, "type"))
        if strings.Contains(ttype, "display") {
            _ = s.ReplaceWithHtml("\n$$\n" + escapeTeX(tex) + "\n$$\n")
        } else {
            _ = s.ReplaceWithHtml("$" + escapeTeX(tex) + "$")
        }
    })
    // Mark figure captions via a data attribute.  The converter rule
    // picks up this attribute and attaches the caption to the image.
    doc.Find("figure").Each(func(_ int, f *goquery.Selection) {
        if fc := f.Find("figcaption"); fc.Length() > 0 {
            fc.SetAttr("data-caption", "1")
        }
    })
    // Normalise footnote references to use data-fn-ref attributes for our
    // converter rule.  This retains original numbering while exposing
    // ids to the conversion function.
    doc.Find("sup").Each(func(_ int, s *goquery.Selection) {
        href, ok := s.Find("a[href^='#']").Attr("href")
        if ok {
            id := strings.TrimPrefix(href, "#")
            if id != "" {
                s.SetAttr("data-fn-ref", id)
            }
        }
    })
    // Ensure all <details> remain open so their content is visible.
    doc.Find("details").Each(func(_ int, d *goquery.Selection) { d.SetAttr("open", "true") })
    // Unwrap the root element and return the inner HTML.
    out, err := doc.Find("#__root__").First().Html()
    if err != nil || out == "" {
        return htmlFrag
    }
    return out
}

// toGFM converts an HTML fragment into GitHub‑Flavoured Markdown using
// the html-to-markdown library.  Custom rules are added to handle
// figures with captions, embeds (YouTube/Vimeo/Tweet) and footnotes.  A
// single converter is created per call to avoid shared state between
// requests.  If keepImages is false, the converter removes <img> tags.
func toGFM(htmlFrag, pageURL string, keepImages bool) (string, error) {
    conv := md.NewConverter(md.DomainFromURL(pageURL), true, nil)
    // Use built-in GitHub Flavoured plugin for tables, task lists and
    // other GFM features.
    conv.Use(plugin.GitHubFlavored())
    if !keepImages {
        conv.Remove("img")
    }
    // Rule: convert <figure> with caption into a Markdown image with an
    // italicised caption line.  The first <img> within the figure is
    // used; if none exists the figure contents are passed through.
    conv.AddRules(md.Rule{
        Filter: []string{"figure"},
        Replacement: func(content string, s *goquery.Selection, opt *md.Options) *string {
            img := s.Find("img").First()
            if img.Length() == 0 {
                return md.String(strings.TrimSpace(content))
            }
            src := img.AttrOr("src", "")
            alt := img.AttrOr("alt", "")
            line := fmt.Sprintf("![%s](%s)", strings.TrimSpace(alt), src)
            capSel := s.Find("figcaption,[data-caption='1']").First()
            if capSel.Length() > 0 {
                capText := strings.TrimSpace(capSel.Text())
                if capText != "" {
                    line += "\n*" + capText + "*"
                }
            }
            // Append a blank line to separate from subsequent text.
            line += "\n\n"
            return md.String(line)
        },
    })
    // Rule: convert <iframe> embeds to plain links.  Recognises
    // YouTube and Vimeo embed URLs and maps them to canonical watch URLs.
    conv.AddRules(md.Rule{
        Filter: []string{"iframe"},
        Replacement: func(content string, s *goquery.Selection, _ *md.Options) *string {
            src := s.AttrOr("src", "")
            if src == "" {
                return md.String("")
            }
            // YouTube embeds are served under /embed/VIDEO or /v/VIDEO.
            if strings.Contains(src, "youtube.com") || strings.Contains(src, "youtu.be") {
                // Extract the video ID via regex
                if m := regexp.MustCompile(`/(embed|v)/([A-Za-z0-9_-]+)`).FindStringSubmatch(src); len(m) == 3 {
                    src = "https://youtu.be/" + m[2]
                }
            }
            // Vimeo embeds: player.vimeo.com/video/ID
            if strings.Contains(src, "player.vimeo.com/video/") {
                if m := regexp.MustCompile(`/video/(\d+)`).FindStringSubmatch(src); len(m) == 2 {
                    src = "https://vimeo.com/" + m[1]
                }
            }
            // Tweets: present as platform.twitter.com/embed
            if strings.Contains(src, "twitter.com") {
                // Try to extract the tweet ID
                if m := regexp.MustCompile(`/status/(\d+)`).FindStringSubmatch(src); len(m) == 2 {
                    src = "https://twitter.com/i/web/status/" + m[1]
                }
            }
            return md.String("\n" + src + "\n\n")
        },
    })
    // Prepare a map of footnote definitions.  The converter rule for
    // <sup> references will insert the marker and we append the
    // definitions after conversion.
    footDefs := collectFootnoteDefs(htmlFrag)
    conv.AddRules(md.Rule{
        Filter: []string{"sup"},
        Replacement: func(content string, s *goquery.Selection, _ *md.Options) *string {
            id := s.AttrOr("data-fn-ref", "")
            if id == "" {
                // Fallback: try to pick up anchor href
                href := s.Find("a[href^='#']").AttrOr("href", "")
                id = strings.TrimPrefix(href, "#")
            }
            if id == "" {
                return md.String(content)
            }
            n := normalizeFootID(id)
            return md.String("[^" + n + "]")
        },
    })
    // Perform the conversion.  ConvertString returns Markdown without
    // footnote definitions appended; we append them manually below.
    out, err := conv.ConvertString(htmlFrag)
    if err != nil {
        return "", err
    }
    // Append footnote definitions in numeric order.  For each
    // definition, convert its HTML to Markdown separately for best
    // quality.  Duplicate ids are ignored.  We sort keys using a
    // numeric aware comparator (see sortedKeys).
    if len(footDefs) > 0 {
        out = strings.TrimRight(out, "\n") + "\n\n"
        for _, key := range sortedKeys(footDefs) {
            defMD, _ := conv.ConvertString(footDefs[key])
            out += "[^" + key + "]: " + strings.TrimSpace(defMD) + "\n"
        }
    }
    return out, nil
}

// collectFootnoteDefs scans the HTML fragment for footnote definitions and
// returns a map keyed by the footnote label (without prefix).  The
// values contain the raw HTML of the definition sans back‑references.
func collectFootnoteDefs(htmlFrag string) map[string]string {
    res := make(map[string]string)
    doc, err := goquery.NewDocumentFromReader(strings.NewReader(htmlFrag))
    if err != nil {
        return res
    }
    // Many static site generators wrap footnote definitions in a
    // <section class="footnotes"><ol><li id="fn1">...</li></ol></section> or
    // similar.  We select list items with ids starting with fn or fn:.
    doc.Find(".footnotes ol li, ol[role='doc-endnotes'] li, li[id^='fn'], li[id^='fn:']").Each(func(_ int, li *goquery.Selection) {
        id := normalizeFootID(li.AttrOr("id", ""))
        if id == "" {
            return
        }
        tmp := li.Clone()
        // Remove backreference links (e.g. <a href="#fnref1">↩</a>)
        tmp.Find("a[href^='#fnref']").Remove()
        html, _ := tmp.Html()
        res[id] = html
    })
    return res
}

// normalizeFootID strips common prefixes from footnote identifiers and
// normalises separators.  For example, "fn:3" and "fn-3" both
// become "3".
func normalizeFootID(id string) string {
    id = strings.TrimPrefix(id, "fn:")
    id = strings.TrimPrefix(id, "fn")
    id = strings.Trim(id, "-:_ ")
    return id
}

// sortedKeys returns the keys of a map sorted in lexicographic order,
// with numeric strings compared numerically when possible.  It uses
// generics to accept a map with string keys and arbitrary values.
func sortedKeys[V any](m map[string]V) []string {
    keys := make([]string, 0, len(m))
    for k := range m {
        keys = append(keys, k)
    }
    sort.Slice(keys, func(i, j int) bool {
        ai, ae := strconv.Atoi(keys[i])
        aj, be := strconv.Atoi(keys[j])
        if ae == nil && be == nil {
            return ai < aj
        }
        return keys[i] < keys[j]
    })
    return keys
}

// escapeTeX escapes characters that have special meaning in TeX so that
// math is rendered verbatim.  It escapes a handful of characters; this
// list is intentionally minimal to avoid interfering with TeX syntax.
func escapeTeX(s string) string {
    repl := []struct{ from, to string }{
        {"\\", "\\\\"}, {"{", "\\{"}, {"}", "\\}"},
        {"$", "\\$"}, {"#", "\\#"}, {"%", "\\%"},
        {"&", "\\&"}, {"_", "\\_"},
    }
    for _, r := range repl {
        s = strings.ReplaceAll(s, r.from, r.to)
    }
    return s
}

// attr returns the value of an attribute from a goquery selection.
func attr(s *goquery.Selection, name string) string {
    v, _ := s.Attr(name)
    return v
}

// pickBestFromSrcset chooses the URL with the largest width descriptor
// from a srcset attribute.  If widths are missing or equal, the last
// entry wins.
func pickBestFromSrcset(srcset string) string {
    bestURL := ""
    bestW := 0
    for _, part := range strings.Split(srcset, ",") {
        fields := strings.Fields(strings.TrimSpace(part))
        if len(fields) == 0 {
            continue
        }
        url := fields[0]
        w := 0
        if len(fields) > 1 && strings.HasSuffix(fields[1], "w") {
            if n, err := strconv.Atoi(strings.TrimSuffix(fields[1], "w")); err == nil {
                w = n
            }
        }
        if w >= bestW {
            bestW = w
            bestURL = url
        }
    }
    return bestURL
}

// stripTrackingParams removes common tracking query parameters from all
// hyperlinks in the provided HTML fragment.  It iterates over <a>
// elements with an href, parses the URL, deletes known tracking keys and
// writes back the cleaned URL.  Unknown schemes are ignored.
func stripTrackingParams(htmlFrag string) string {
    wrapped := "<div id='__root__'>" + htmlFrag + "</div>"
    doc, err := goquery.NewDocumentFromReader(strings.NewReader(wrapped))
    if err != nil {
        return htmlFrag
    }
    doc.Find("a[href]").Each(func(_ int, s *goquery.Selection) {
        href, _ := s.Attr("href")
        u, err := url.Parse(href)
        if err != nil || u == nil {
            return
        }
        q := u.Query()
        for key := range q {
            lk := strings.ToLower(key)
            if strings.HasPrefix(lk, "utm_") || lk == "fbclid" || lk == "gclid" || lk == "mc_cid" || lk == "mc_eid" {
                q.Del(key)
            }
        }
        u.RawQuery = q.Encode()
        s.SetAttr("href", u.String())
    })
    out, err := doc.Find("#__root__").First().Html()
    if err != nil || out == "" {
        return htmlFrag
    }
    return out
}

// cleanURLsInText removes tracking parameters from URLs that appear in
// plain text (outside of HTML anchors) within a Markdown document.  It
// uses a regular expression to find URLs with query strings and strips
// known tracking parameters.  This operates on a best effort basis and
// leaves unrelated query parameters intact.
func cleanURLsInText(markdown string) string {
    re := regexp.MustCompile(`https?://[^\s)]+`)
    return re.ReplaceAllStringFunc(markdown, func(match string) string {
        u, err := url.Parse(match)
        if err != nil {
            return match
        }
        q := u.Query()
        for key := range q {
            lk := strings.ToLower(key)
            if strings.HasPrefix(lk, "utm_") || lk == "fbclid" || lk == "gclid" || lk == "mc_cid" || lk == "mc_eid" {
                q.Del(key)
            }
        }
        u.RawQuery = q.Encode()
        return u.String()
    })
}

// withFrontMatter formats a Markdown document with a YAML front matter
// header.  It serialises selected metadata fields and writes the
// original Markdown after the header.  Fields that are empty are
// skipped, except for title which always appears (even if empty).
func withFrontMatter(markdown string, meta map[string]string) string {
    var b strings.Builder
    b.WriteString("---\n")
    // Always include title.  Quote strings to avoid YAML surprises.
    b.WriteString(fmt.Sprintf("title: %q\n", meta["title"]))
    for _, key := range []string{"byline", "site", "published", "canonical", "description", "language"} {
        if val := strings.TrimSpace(meta[key]); val != "" {
            b.WriteString(fmt.Sprintf("%s: %q\n", key, val))
        }
    }
    // The retrieval timestamp, source URL and mode are always included.
    b.WriteString(fmt.Sprintf("retrieved: %q\n", meta["retrieved"]))
    b.WriteString(fmt.Sprintf("source_url: %q\n", meta["source_url"]))
    b.WriteString(fmt.Sprintf("mode: %q\n", meta["mode"]))
    // Word count and reading time if present.
    if wc := strings.TrimSpace(meta["word_count"]); wc != "" {
        b.WriteString(fmt.Sprintf("word_count: %s\n", wc))
    }
    if rt := strings.TrimSpace(meta["reading_time"]); rt != "" {
        b.WriteString(fmt.Sprintf("reading_time: %s\n", rt))
    }
    b.WriteString("---\n\n")
    b.WriteString(markdown)
    return b.String()
}

// countWords returns the approximate number of words in the HTML
// fragment.  It strips tags using goquery and counts space‑separated
// tokens in the resulting text.  It falls back to counting fields in
// the raw string when parsing fails.  Word count is used to
// approximate reading time and may differ slightly from more
// sophisticated estimators that handle punctuation and languages.
func countWords(htmlFrag string) int {
    doc, err := goquery.NewDocumentFromReader(strings.NewReader(htmlFrag))
    if err == nil {
        text := doc.Text()
        // fields splits on white space, ignoring extra spaces.
        return len(strings.Fields(text))
    }
    // Fallback: treat the input as plain text.
    return len(strings.Fields(htmlFrag))
}

// enrichMetaFromHead parses the <head> of the full document and
// populates metadata fields where available.  It supplements meta
// information collected by go-readability.  The second argument can be
// passed nil if no initial meta exists; a new map is created.
func enrichMetaFromHead(fullHTML string, meta map[string]string) map[string]string {
    if meta == nil {
        meta = make(map[string]string)
    }
    doc, err := goquery.NewDocumentFromReader(strings.NewReader(fullHTML))
    if err != nil {
        return meta
    }
    set := func(k, v string) {
        if strings.TrimSpace(v) != "" {
            meta[k] = strings.TrimSpace(v)
        }
    }
    // Canonical URL
    set("canonical", doc.Find("link[rel='canonical']").AttrOr("href", ""))
    // Description via meta tags
    set("description", firstNonEmpty(
        doc.Find("meta[name='description']").AttrOr("content", ""),
        doc.Find("meta[property='og:description']").AttrOr("content", ""),
    ))
    // Site name (override readability’s site if not present)
    set("site", firstNonEmpty(meta["site"], doc.Find("meta[property='og:site_name']").AttrOr("content", "")))
    // Language (HTML lang or meta)
    set("language", firstNonEmpty(
        doc.Find("html").AttrOr("lang", ""),
        doc.Find("meta[name='language']").AttrOr("content", ""),
    ))
    // Author/byline meta tags
    set("byline", firstNonEmpty(
        meta["byline"],
        doc.Find("meta[name='author']").AttrOr("content", ""),
        doc.Find("meta[property='article:author']").AttrOr("content", ""),
    ))
    return meta
}

// validHTTPURL returns true when the provided string is a valid
// http(s) URL with a host.  It rejects other schemes or missing
// components.
func validHTTPURL(raw string) bool {
    u, err := url.Parse(raw)
    return err == nil && (u.Scheme == "http" || u.Scheme == "https") && u.Host != ""
}

// deadlineFromCtx extracts the remaining duration from a context’s
// deadline.  When no deadline is set it returns a conservative default
// timeout of 45 seconds.  This helper is used to propagate timeouts to
// Rod page operations.
func deadlineFromCtx(ctx context.Context) time.Duration {
    deadline, ok := ctx.Deadline()
    if !ok {
        return 45 * time.Second
    }
    return time.Until(deadline)
}

// fieldWasProvided inspects the raw JSON body attached to the Gin
// context and returns true if the specified key exists.  This is
// necessary to differentiate between omitted boolean fields and fields
// explicitly set to false in the request payload.
func fieldWasProvided(c *gin.Context, key string) bool {
    var m map[string]json.RawMessage
    if err := c.ShouldBindJSON(&m); err != nil {
        return false
    }
    _, ok := m[key]
    return ok
}

// firstNonEmpty returns the first non-empty string from its arguments.
// It is used to preserve fallback values and avoid overwriting metadata
// with empty fields.
func firstNonEmpty(values ...string) string {
    for _, s := range values {
        if strings.TrimSpace(s) != "" {
            return s
        }
    }
    return ""
}

// envOr returns the value of an environment variable or a default if
// the variable is not defined.  It is used for configurable ports and
// other configuration.
func envOr(k, def string) string {
    if v := os.Getenv(k); v != "" {
        return v
    }
    return def
}

// ternary returns a if cond is true, otherwise b.  It uses generics
// (available since Go 1.18) and thus can operate on any type.
func ternary[T any](cond bool, a, b T) T {
    if cond {
        return a
    }
    return b
}
