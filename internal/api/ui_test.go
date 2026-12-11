package api

import (
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"
	"testing/fstest"
)

// The dashboard's favicon set must exist in web/public (vite copies it into the embedded build, which uiHandlerFS
// serves from the root) and index.html must link every file.
func TestUIFaviconAssets(t *testing.T) {
	index, err := os.ReadFile("../../web/index.html")
	if err != nil {
		t.Fatal(err)
	}
	for _, f := range []string{"favicon.svg", "favicon-32.png", "icon-192.png", "apple-touch-icon.png", "manifest.webmanifest"} {
		if st, err := os.Stat("../../web/public/" + f); err != nil || st.Size() == 0 {
			t.Fatalf("web/public/%s missing or empty: %v", f, err)
		}
		if !strings.Contains(string(index), "/"+f) {
			t.Fatalf("web/index.html does not link /%s", f)
		}
	}
}

func TestUIHandler(t *testing.T) {
	get := func(h http.Handler, path string) *httptest.ResponseRecorder {
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, path, nil))
		return rec
	}
	// PL-UI-010: no built UI → a plain notice, never a 500; API paths still 404.
	missing := uiHandlerFS(nil)
	if r := get(missing, "/explorer"); r.Code != http.StatusOK || !strings.Contains(r.Body.String(), "was not built") || r.Header().Get("Cache-Control") != "no-store" {
		t.Fatalf("missing UI: %d %v %s", r.Code, r.Header(), r.Body)
	}
	if r := get(missing, "/api/nope"); r.Code != http.StatusNotFound {
		t.Fatalf("api path: %d", r.Code)
	}
	built := uiHandlerFS(fstest.MapFS{
		"index.html":           {Data: []byte("<html>app</html>")},
		"assets/app-1.js":      {Data: []byte("console.log(1)")},
		"favicon.svg":          {Data: []byte("<svg/>")},
		"favicon-32.png":       {Data: []byte("\x89PNG\r\n\x1a\n")},
		"manifest.webmanifest": {Data: []byte("{}")},
	})
	if r := get(built, "/alerts"); r.Code != http.StatusOK || !strings.Contains(r.Body.String(), "app") || r.Header().Get("Cache-Control") != "no-cache" {
		t.Fatalf("SPA fallback: %d %v", r.Code, r.Header())
	}
	if r := get(built, "/assets/app-1.js"); r.Code != http.StatusOK || !strings.Contains(r.Header().Get("Cache-Control"), "immutable") {
		t.Fatalf("asset: %d %v", r.Code, r.Header())
	}
	for path, ct := range map[string]string{"/favicon.svg": "image/svg+xml", "/favicon-32.png": "image/png", "/manifest.webmanifest": "application/manifest+json"} {
		r := get(built, path)
		if r.Code != http.StatusOK || !strings.HasPrefix(r.Header().Get("Content-Type"), ct) || r.Header().Get("Cache-Control") != "public, max-age=86400" {
			t.Fatalf("%s: %d %v", path, r.Code, r.Header())
		}
	}
	if r := get(built, "/api/admin/v1/unknown"); r.Code != http.StatusNotFound {
		t.Fatalf("api path through UI: %d", r.Code)
	}
}
