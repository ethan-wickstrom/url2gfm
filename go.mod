module github.com/ethan-wickstrom/url2gfm

go 1.25

require (
	// Gin is the high performance HTTP server we use to expose the API. See
	// the documentation on pkg.go.dev for details on its middleware and
	// binding behaviour.
	github.com/gin-gonic/gin v1.11.0
	// CORS middleware for Gin. Version 1.7.6 (2025) introduces minor
	// enhancements and remains backwards compatible.
	github.com/gin-contrib/cors v1.7.6
	// Rod drives a headless Chromium instance via the Chrome DevTools
	// protocol. Version 0.116.2 (mid‑2024) is the latest stable release
	// available at time of writing. Rod auto
	// downloads its own Chromium binary when necessary.
	github.com/go-rod/rod v0.116.2
	// go-readability is a port of Mozilla’s readability.js that extracts
	// article‑like content from arbitrary HTML. There is no tagged
	// release yet; this pseudo version refers to the commit published on
	// 2025-02-17.
	github.com/go-shiori/go-readability v0.0.0-20250217
	// goquery provides a jQuery‑like API for traversing and manipulating
	// HTML documents. Version 1.10.3 (April 2025) requires Go 1.23 or
	// newer.
	github.com/PuerkitoBio/goquery v1.10.3
	// html-to-markdown converts HTML fragments into Markdown. We pin
	// v1.6.0 (May 2024) which remains the latest stable release.
	github.com/JohannesKaufmann/html-to-markdown v1.6.0
)
