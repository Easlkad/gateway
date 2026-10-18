package proxy

import (
	"crypto/sha256"
	"encoding/base64"
	"fmt"
	"html/template"
	"net/http"
	"strings"
)

// pageCSS is the showcase theme, cut down to what an error page needs.
const pageCSS = `:root{--bg:#fbfbfa;--surface:#fff;--text:#1c1d1f;--muted:#6a6d73;--line:#e4e4e1;--accent:#007d9c;color-scheme:light dark}
@media (prefers-color-scheme:dark){:root{--bg:#111214;--surface:#1a1b1e;--text:#e6e6e3;--muted:#9a9ca1;--line:#2c2e33;--accent:#3cc3e6}}
*{box-sizing:border-box}
body{margin:0;background:var(--bg);color:var(--text);font:16px/1.6 system-ui,-apple-system,"Segoe UI",Roboto,sans-serif}
a{color:var(--accent);text-decoration:none}a:hover{text-decoration:underline}
main{max-width:560px;margin:12vh auto 0;padding:0 16px}
.brand{font-weight:700;color:var(--text);font-family:ui-monospace,"SFMono-Regular",Consolas,monospace}.brand span{color:var(--accent)}
.card{margin-top:20px;background:var(--surface);border:1px solid var(--line);border-radius:10px;padding:24px}
.code{font-family:ui-monospace,"SFMono-Regular",Consolas,monospace;color:var(--muted);font-size:.9rem}
h1{font-size:1.5rem;line-height:1.25;margin:4px 0 8px;letter-spacing:-.01em}
p{margin:0 0 8px}.muted{color:var(--muted);font-size:.9rem;margin:16px 0 0}`

var (
	pageTmpl = template.Must(template.New("page").Parse(`<!doctype html>
<html lang="en">
<head>
<meta charset="utf-8">
<meta name="viewport" content="width=device-width, initial-scale=1">
<meta name="robots" content="noindex">
<title>{{.Code}} {{.Status}}</title>
<style>` + pageCSS + `</style>
</head>
<body>
<main>
{{if .Home}}<a class="brand" href="{{.Home}}">easlkad<span>/lab</span></a>{{else}}<span class="brand">easlkad<span>/lab</span></span>{{end}}
<div class="card">
<div class="code">{{.Code}} {{.Status}}</div>
<h1>{{.Title}}</h1>
<p>{{.Message}}</p>
{{if .Retry}}<p>Please try again in {{.Retry}} seconds.</p>{{end}}
<p class="muted">Request ID: {{.RequestID}}</p>
</div>
</main>
</body>
</html>
`))
	pageCSP = func() string {
		sum := sha256.Sum256([]byte(pageCSS))
		return "default-src 'none'; style-src 'sha256-" + base64.StdEncoding.EncodeToString(sum[:]) +
			"'; base-uri 'none'; form-action 'none'; frame-ancestors 'none'"
	}()
)

// titles are what a visitor reads first; the status line is shown smaller.
var titles = map[int]string{
	http.StatusNotFound:              "Nothing here",
	http.StatusMethodNotAllowed:      "Not allowed",
	http.StatusRequestTimeout:        "Too slow",
	http.StatusRequestEntityTooLarge: "Too large",
	http.StatusTooManyRequests:       "Slow down a little",
	http.StatusBadGateway:            "Service unreachable",
	http.StatusServiceUnavailable:    "Taking a short break",
	http.StatusGatewayTimeout:        "No answer in time",
}

// fail answers with an error carrying the request ID: a themed page for
// browsers, a short plain text for everything else. A Retry-After already
// set on w is shown in it.
func (g *Gateway) fail(w http.ResponseWriter, r *http.Request, code int, msg string) {
	h := w.Header()
	h.Set("X-Content-Type-Options", "nosniff")
	h.Set("Cache-Control", "no-store")
	id := RequestID(r.Context())
	if !strings.Contains(r.Header.Get("Accept"), "text/html") {
		h.Set("Content-Type", "text/plain; charset=utf-8")
		w.WriteHeader(code)
		fmt.Fprintf(w, "%d %s\n%s\nRequest ID: %s\n", code, http.StatusText(code), msg, id)
		return
	}
	h.Set("Content-Type", "text/html; charset=utf-8")
	h.Set("Content-Security-Policy", pageCSP)
	h.Set("Referrer-Policy", "no-referrer")
	w.WriteHeader(code)
	title := titles[code]
	if title == "" {
		title = "Something went wrong"
	}
	_ = pageTmpl.Execute(w, struct {
		Code                                     int
		Status, Title, Message, Retry, RequestID string
		Home                                     string
	}{code, http.StatusText(code), title, msg, h.Get("Retry-After"), id, g.home})
}
