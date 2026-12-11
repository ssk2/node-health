package dash

import (
	"bytes"
	"context"
	"embed"
	"errors"
	"fmt"
	"html/template"
	"io/fs"
	"log/slog"
	"net/http"
	"net/url"
	"time"

	"github.com/ssk2/node-health/pkg/config"
	"github.com/ssk2/node-health/pkg/store"
)

//go:embed templates/*.html
var templateFS embed.FS

//go:embed static/*.js static/*.css
var staticFS embed.FS

// How often the browser re-fetches each fragment, in seconds.
const (
	RefreshSeconds        = 5
	SignalsRefreshSeconds = 15
)

// requestTimeout bounds the store reads for one request.
const requestTimeout = 15 * time.Second

// Options configures the dashboard handler. The zero value works.
type Options struct {
	// ControllerID is the ControllerState row the banner reads. Default
	// config.DefaultControllerID.
	ControllerID string
	// Now is the clock. Default time.Now.
	Now func() time.Time
	// Version is shown in the page header.
	Version string
	// Logger receives request errors. Default slog.Default().
	Logger *slog.Logger
}

// page is what every template is executed with.
type page struct {
	Title  string
	Active string // nav entry to highlight
	Banner Banner
	// RefreshURL is the fragment the content area re-fetches; empty for a
	// page that does not refresh.
	RefreshURL     string
	RefreshSeconds int
	BannerSeconds  int
	Version        string
	// Err is a store error to show in place of the content.
	Err string
	// Data is the page's view model.
	Data any
}

type server struct {
	load    loader
	now     func() time.Time
	version string
	log     *slog.Logger
	pages   map[string]*template.Template
}

// pageNames are the templates under templates/ that define "content".
var pageNames = []string{"fleet", "machine", "preflight", "signals", "cases", "notfound"}

// parseTemplates builds one template set per page: the shared layout plus
// that page's "content".
func parseTemplates() (map[string]*template.Template, error) {
	base, err := template.ParseFS(templateFS, "templates/layout.html")
	if err != nil {
		return nil, fmt.Errorf("dash: parse layout: %w", err)
	}
	pages := map[string]*template.Template{}
	for _, name := range pageNames {
		t, err := base.Clone()
		if err != nil {
			return nil, fmt.Errorf("dash: clone layout: %w", err)
		}
		if _, err := t.ParseFS(templateFS, "templates/"+name+".html"); err != nil {
			return nil, fmt.Errorf("dash: parse %s: %w", name, err)
		}
		if t.Lookup("content") == nil {
			return nil, fmt.Errorf("dash: templates/%s.html does not define \"content\"", name)
		}
		pages[name] = t
	}
	return pages, nil
}

// New returns the dashboard's HTTP handler: the pages, the fragments htmx
// polls, /healthz, /readyz and /static/. It only reads from r. Templates are
// parsed here, so a broken template fails at startup.
func New(r store.Reader, o Options) (http.Handler, error) {
	if r == nil {
		return nil, errors.New("dash: a store reader is required")
	}
	pages, err := parseTemplates()
	if err != nil {
		return nil, err
	}
	static, err := fs.Sub(staticFS, "static")
	if err != nil {
		return nil, err
	}
	s := &server{
		load:    loader{r: r, controllerID: o.ControllerID},
		now:     o.Now,
		version: o.Version,
		log:     o.Logger,
		pages:   pages,
	}
	if s.load.controllerID == "" {
		s.load.controllerID = config.DefaultControllerID
	}
	if s.now == nil {
		s.now = time.Now
	}
	if s.log == nil {
		s.log = slog.Default()
	}

	mux := http.NewServeMux()
	ok := func(w http.ResponseWriter, _ *http.Request) { fmt.Fprintln(w, "ok") }
	mux.HandleFunc("GET /healthz", ok)
	// Ready as soon as it serves: a store outage is shown on the page, which
	// is more use to the person looking than a dashboard taken out of rotation.
	mux.HandleFunc("GET /readyz", ok)

	staticFiles := http.StripPrefix("/static/", http.FileServerFS(static))
	mux.HandleFunc("GET /static/", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "public, max-age=300")
		staticFiles.ServeHTTP(w, r)
	})

	for _, rt := range []struct {
		path, fragment string
		load           view
	}{
		{"/{$}", "/fragments/fleet", s.fleet},
		{"/machines/{id}", "/fragments/machines/{id}", s.machine},
		{"/machines/{id}/preflight/{run}", "/fragments/machines/{id}/preflight/{run}", s.preflightRun},
		{"/signals", "/fragments/signals", s.signals},
		{"/cases", "/fragments/cases", s.cases},
	} {
		mux.HandleFunc("GET "+rt.path, s.serve(rt.load, false))
		mux.HandleFunc("GET "+rt.fragment, s.serve(rt.load, true))
	}
	mux.HandleFunc("GET /fragments/banner", s.bannerFragment)
	mux.HandleFunc("GET /", s.serve(func(context.Context, *http.Request, time.Time) (page, string, error) {
		return page{}, "", fmt.Errorf("no such page: %w", store.ErrNotFound)
	}, false))
	return mux, nil
}

// view loads one page: its view model, title and refresh URL, and the name
// of its template. An error wrapping store.ErrNotFound becomes a 404; any
// other error becomes the error banner.
type view func(ctx context.Context, r *http.Request, now time.Time) (p page, tmpl string, err error)

func (s *server) fleet(ctx context.Context, r *http.Request, now time.Time) (page, string, error) {
	sortBy := ParseSort(r.URL.Query().Get("sort"))
	p := page{
		Title:          "Fleet",
		Active:         "fleet",
		RefreshURL:     "/fragments/fleet?sort=" + url.QueryEscape(sortBy),
		RefreshSeconds: RefreshSeconds,
	}
	data, err := s.load.fleet(ctx, sortBy, now)
	p.Data = data
	return p, "fleet", err
}

func (s *server) machine(ctx context.Context, r *http.Request, now time.Time) (page, string, error) {
	id := r.PathValue("id")
	p := page{
		Title:          "Machine " + ShortID(id),
		Active:         "fleet",
		RefreshURL:     "/fragments/machines/" + url.PathEscape(id),
		RefreshSeconds: RefreshSeconds,
	}
	data, err := s.load.machine(ctx, id, now)
	if err == nil && data.Attached {
		p.Title = data.NodeName
	}
	p.Data = data
	return p, "machine", err
}

func (s *server) signals(ctx context.Context, r *http.Request, now time.Time) (page, string, error) {
	w := ParseWindow(r.URL.Query().Get("window"))
	p := page{
		Title:          "Signals",
		Active:         "signals",
		RefreshURL:     "/fragments/signals?window=" + url.QueryEscape(w.Key),
		RefreshSeconds: SignalsRefreshSeconds,
	}
	data, err := s.load.signals(ctx, w, now)
	p.Data = data
	return p, "signals", err
}

func (s *server) cases(ctx context.Context, _ *http.Request, now time.Time) (page, string, error) {
	p := page{Title: "CSP cases", Active: "cases", RefreshURL: "/fragments/cases", RefreshSeconds: RefreshSeconds}
	data, err := s.load.cases(ctx, now)
	p.Data = data
	return p, "cases", err
}

// serve turns a view into a handler. As a fragment it writes only the
// page's content, for htmx to swap in; otherwise the whole page with the
// banner.
func (s *server) serve(v view, fragment bool) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		ctx, cancel := context.WithTimeout(r.Context(), requestTimeout)
		defer cancel()
		now := s.now()

		p, tmpl, err := v(ctx, r, now)
		status := http.StatusOK
		switch {
		case errors.Is(err, store.ErrNotFound):
			status = http.StatusNotFound
			tmpl = "notfound"
			p = page{Title: "Not found", Active: p.Active, Data: notFoundMessage(r)}
		case err != nil:
			// The page keeps its refresh URL, so it recovers by itself when
			// the store comes back.
			s.log.Error("store read failed", "path", r.URL.Path, "err", err)
			status = http.StatusServiceUnavailable
			p.Err = err.Error()
			p.Data = nil
		}
		p.Version = s.version
		p.BannerSeconds = RefreshSeconds

		entry := "content"
		if !fragment {
			entry = "layout"
			p.Banner = s.load.banner(ctx, now)
		}
		s.write(w, r, status, s.pages[tmpl], entry, p)
	}
}

func notFoundMessage(r *http.Request) string {
	if id := r.PathValue("id"); id != "" {
		return fmt.Sprintf("There is no machine with ID %q. It may belong to another cluster's database.", id)
	}
	return fmt.Sprintf("There is no page at %s.", r.URL.Path)
}

func (s *server) bannerFragment(w http.ResponseWriter, r *http.Request) {
	ctx, cancel := context.WithTimeout(r.Context(), requestTimeout)
	defer cancel()
	b := s.load.banner(ctx, s.now())
	status := http.StatusOK
	if b.Err != "" {
		s.log.Error("controller state read failed", "err", b.Err)
		status = http.StatusServiceUnavailable
	}
	s.write(w, r, status, s.pages["fleet"], "banner", b)
}

// write executes a template into a buffer first, so a template error becomes
// a clean 500 and never half a page.
func (s *server) write(w http.ResponseWriter, r *http.Request, status int, t *template.Template, entry string, data any) {
	var buf bytes.Buffer
	if err := t.ExecuteTemplate(&buf, entry, data); err != nil {
		s.log.Error("template failed", "path", r.URL.Path, "template", entry, "err", err)
		http.Error(w, "internal error: could not render the page", http.StatusInternalServerError)
		return
	}
	h := w.Header()
	h.Set("Content-Type", "text/html; charset=utf-8")
	h.Set("Cache-Control", "no-store")
	h.Set("X-Content-Type-Options", "nosniff")
	w.WriteHeader(status)
	_, _ = w.Write(buf.Bytes())
}
