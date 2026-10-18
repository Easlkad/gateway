// Package web is the gateway's live traffic page: the numbers of every
// route as the obs package keeps them, a rate limit to try out and a canary
// to break. The gateway serves it as a route of its own, so the page is
// rate limited and counted like everything else.
package web

import (
	"crypto/sha256"
	"embed"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"html/template"
	"io/fs"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/Easlkad/gateway/internal/canary"
	"github.com/Easlkad/gateway/internal/config"
	"github.com/Easlkad/gateway/internal/limit"
	"github.com/Easlkad/gateway/internal/obs"
)

//go:embed templates/page.html
var pageHTML string

//go:embed static
var staticFS embed.FS

// Options are what the page shows and acts on.
type Options struct {
	Panel    *config.Panel
	Observer *obs.Observer
	Canary   *canary.Canary
	// Home is the showcase site, linked from the page; empty for none.
	Home string
	// NotFound answers paths the page does not have.
	NotFound http.HandlerFunc
}

type server struct {
	opts Options
	page *template.Template
	data pageData
}

type pageData struct {
	Home, Echo, CanaryLimit     string
	BreakFor, Cooldown, OpenFor string
	HealthInterval, MaxOpenFor  string
	MinRequests, HealthFailures int
	FailurePercent              int
}

// New returns the page's handler.
func New(opts Options) http.Handler {
	if opts.NotFound == nil {
		opts.NotFound = http.NotFound
	}
	p := opts.Panel
	b := p.Canary.Breaker
	s := &server{opts: opts, data: pageData{
		Home:           strings.TrimSuffix(opts.Home, "/"),
		Echo:           Describe(*p.EchoLimit),
		CanaryLimit:    Describe(*p.Canary.RateLimit),
		BreakFor:       seconds(p.Canary.BreakFor.D()),
		Cooldown:       seconds(p.Canary.Cooldown.D()),
		OpenFor:        seconds(b.OpenFor.D()),
		MaxOpenFor:     seconds(b.MaxOpenFor.D()),
		HealthInterval: seconds(b.HealthInterval.D()),
		MinRequests:    b.MinRequests,
		HealthFailures: b.HealthFailures,
		FailurePercent: int(b.FailureRatio*100 + 0.5),
	}}

	static, _ := fs.Sub(staticFS, "static")
	versions := map[string]string{}
	_ = fs.WalkDir(static, ".", func(p string, d fs.DirEntry, err error) error {
		if err == nil && !d.IsDir() {
			b, _ := fs.ReadFile(static, p)
			sum := sha256.Sum256(b)
			versions[p] = hex.EncodeToString(sum[:4])
		}
		return nil
	})
	s.page = template.Must(template.New("page").Funcs(template.FuncMap{
		"asset": func(name string) string { return "/static/" + name + "?v=" + versions[name] },
	}).Parse(pageHTML))

	mux := http.NewServeMux()
	files := http.StripPrefix("/static/", http.FileServerFS(static))
	mux.Handle("GET /static/{file}", http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if _, ok := versions[r.PathValue("file")]; !ok {
			opts.NotFound(w, r)
			return
		}
		w.Header().Set("Cache-Control", "public, max-age=86400")
		files.ServeHTTP(w, r)
	}))
	mux.HandleFunc("GET /{$}", s.index)
	mux.HandleFunc("GET /api/stats", s.stats)
	mux.HandleFunc("POST /demo/canary/break", s.breakCanary)
	mux.HandleFunc("/", opts.NotFound)
	return secure(mux)
}

// secure sets a strict Content-Security-Policy and refuses cross-origin
// posts: browsers send Sec-Fetch-Site, and Origin on every POST.
func secure(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		h := w.Header()
		h.Set("Content-Security-Policy", "default-src 'none'; script-src 'self'; style-src 'self'; img-src 'self'; "+
			"connect-src 'self'; form-action 'self'; base-uri 'none'; frame-ancestors 'none'")
		h.Set("X-Content-Type-Options", "nosniff")
		h.Set("Referrer-Policy", "no-referrer")
		if r.Method == http.MethodPost && !sameOrigin(r) {
			writeJSON(w, http.StatusForbidden, map[string]string{"error": "Cross-origin requests are refused."})
			return
		}
		next.ServeHTTP(w, r)
	})
}

func sameOrigin(r *http.Request) bool {
	switch r.Header.Get("Sec-Fetch-Site") {
	case "", "same-origin", "none":
	default:
		return false
	}
	o := r.Header.Get("Origin")
	if o == "" {
		return true // not a browser: nothing to forge on its behalf
	}
	u, err := url.Parse(o)
	return err == nil && u.Host == r.Host
}

func writeJSON(w http.ResponseWriter, code int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(code)
	_ = json.NewEncoder(w).Encode(v)
}

func (s *server) index(w http.ResponseWriter, _ *http.Request) {
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	_ = s.page.Execute(w, s.data)
}

// stats is what the page polls: every route's numbers after the second in
// since, and the canary.
type stats struct {
	obs.Snapshot
	Canary canary.State `json:"canary"`
}

func (s *server) stats(w http.ResponseWriter, r *http.Request) {
	since, _ := strconv.ParseInt(r.URL.Query().Get("since"), 10, 64)
	writeJSON(w, http.StatusOK, stats{s.opts.Observer.Snapshot(since), s.opts.Canary.State()})
}

func (s *server) breakCanary(w http.ResponseWriter, _ *http.Request) {
	retry, ok := s.opts.Canary.Break()
	if !ok {
		w.Header().Set("Retry-After", limit.Seconds(retry))
		writeJSON(w, http.StatusTooManyRequests, map[string]any{
			"error":  "Someone broke the canary a moment ago. It can be broken again in " + limit.Seconds(retry) + " s.",
			"canary": s.opts.Canary.State(),
		})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"canary": s.opts.Canary.State()})
}

// Describe puts a rate limit in words, such as "5 at once, then 1 per
// second".
func Describe(l config.Limit) string {
	rate := fmt.Sprintf("%d per %s", l.Rate, per(l.Per.D()))
	switch l.Algorithm {
	case "token_bucket":
		return fmt.Sprintf("%d at once, then %s", l.Burst, rate)
	case "leaky_bucket":
		return fmt.Sprintf("%s, queueing up to %d", rate, l.Burst)
	}
	return rate + " (" + strings.ReplaceAll(l.Algorithm, "_", " ") + ")"
}

func per(d time.Duration) string {
	switch d {
	case time.Second:
		return "second"
	case time.Minute:
		return "minute"
	case time.Hour:
		return "hour"
	}
	return seconds(d)
}

// seconds writes d as "20 s", or as Go does when it is not whole seconds.
func seconds(d time.Duration) string {
	if d%time.Second == 0 {
		return strconv.FormatInt(int64(d/time.Second), 10) + " s"
	}
	return d.String()
}
