package server

import (
	"net/http"
	"net/http/httptest"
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
