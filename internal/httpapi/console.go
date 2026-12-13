package httpapi

import (
	"embed"
	"net/http"
	"strconv"
)

// consoleFiles is the web console: one page, one style sheet, one script.
// Embedded in the binary: the image has no file besides it, and the page
// loads nothing from outside.
//
//go:embed console
var consoleFiles embed.FS

// consoleAssets maps a path to its file and its content type. A fixed
// list, not a file server: nothing else of the binary can be asked for.
var consoleAssets = []struct {
	pattern, file, contentType string
}{
	{"GET /{$}", "console/index.html", "text/html; charset=utf-8"},
	{"GET /console/app.css", "console/app.css", "text/css; charset=utf-8"},
	{"GET /console/app.js", "console/app.js", "text/javascript; charset=utf-8"},
}

// consolePolicy lets the page load its own files and call its own origin,
// nothing else: no inline script or style, no frame, no form sent away.
const consolePolicy = "default-src 'self'; base-uri 'none'; form-action 'self'; frame-ancestors 'none'; object-src 'none'"

// mountConsole serves the console on the guarded mux: the shared token,
// the identity and the rate limit apply to the page as to the API. The
// page holds no right of its own: it calls /v1 as the user it is served to.
func mountConsole(mux *http.ServeMux) {
	for _, a := range consoleAssets {
		body, err := consoleFiles.ReadFile(a.file)
		if err != nil {
			// A file missing from the binary is a build error.
			panic("httpapi: fichier de la console absent du binaire : " + a.file)
		}
		mux.HandleFunc(a.pattern, func(w http.ResponseWriter, _ *http.Request) {
			h := w.Header()
			h.Set("Content-Type", a.contentType)
			h.Set("Content-Length", strconv.Itoa(len(body)))
			h.Set("Content-Security-Policy", consolePolicy)
			h.Set("X-Content-Type-Options", "nosniff")
			h.Set("Referrer-Policy", "no-referrer")
			h.Set("X-Frame-Options", "DENY")
			// The files change with the binary: always revalidate.
			h.Set("Cache-Control", "no-cache")
			_, _ = w.Write(body)
		})
	}
}
