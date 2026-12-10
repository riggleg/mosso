package server

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestBuildHeader(t *testing.T) {
	h := NewHandler()
	var ids []string
	for _, path := range []string{"/healthz", "/", "/workspaces"} {
		req := httptest.NewRequest(http.MethodGet, "http://127.0.0.1:8080"+path, nil)
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		ids = append(ids, rec.Header().Get(buildHeader))
	}
	if ids[0] == "" {
		t.Fatalf("no %s header", buildHeader)
	}
	for _, id := range ids {
		if id != ids[0] {
			t.Fatalf("build IDs differ: %v", ids)
		}
	}
	if want, err := hashExecutable(); err != nil || ids[0] != want {
		t.Fatalf("build ID %q, want the executable's hash %q (%v)", ids[0], want, err)
	}
}

func TestIndexNamesBuild(t *testing.T) {
	req := httptest.NewRequest(http.MethodGet, "http://127.0.0.1:8080/", nil)
	rec := httptest.NewRecorder()
	NewHandler().ServeHTTP(rec, req)
	body := rec.Body.String()
	if rec.Code != http.StatusOK || !strings.Contains(rec.Header().Get("Content-Type"), "text/html") {
		t.Fatalf("GET / = %d %q", rec.Code, rec.Header().Get("Content-Type"))
	}
	if want := `<meta name="mosso-build" content="` + buildID() + `">`; !strings.Contains(body, want) {
		t.Fatalf("index.html does not contain %s", want)
	}
	if strings.Contains(body, "{{build}}") {
		t.Fatal("index.html still has the {{build}} placeholder")
	}
	if rec.Header().Get("Content-Security-Policy") == "" {
		t.Fatal("index.html served without the Content-Security-Policy")
	}
}
