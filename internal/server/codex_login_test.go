package server

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/riggleg/mosso/internal/codex"
	"github.com/riggleg/mosso/internal/integration"
)

// fakeCodexLogin puts a fake `codex` on the PATH that does what `codex
// login --device-auth` does: it prints the URL and code, then waits until
// the test creates dir/entered, and saves dir/login as auth.json. If
// dir/fail exists, it fails at once instead. Each run adds a line to
// dir/runs.
func fakeCodexLogin(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	script := "#!/bin/sh\n" +
		"echo run >> " + dir + "/runs\n" +
		`[ "$*" = '-c cli_auth_credentials_store="file" login --device-auth' ] || { echo "Error: arguments: $*"; exit 2; }` + "\n" +
		"[ -f " + dir + "/fail ] && { echo 'Error: device code login is not enabled'; exit 1; }\n" +
		`printf '\n1. Open this link in your browser and sign in to your account\n   \033[94mhttps://auth.openai.com/codex/device\033[0m\n\n2. Enter this one-time code \033[90m(expires in 15 minutes)\033[0m\n   \033[94mABCD-EFGH1\033[0m\n\n'` + "\n" +
		"while [ ! -f " + dir + "/entered ]; do sleep 0.02; done\n" +
		`cp ` + dir + `/login "$CODEX_HOME/auth.json"` + "\n"
	if err := os.WriteFile(filepath.Join(dir, "codex"), []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
	return dir
}

type codexAuthStatus struct {
	Configured bool `json:"configured"`
	Login      *struct {
		State string `json:"state"`
		URL   string `json:"url"`
		Code  string `json:"code"`
		Error string `json:"error"`
	} `json:"login"`
}

func getCodexAuth(t *testing.T, h http.Handler, method, path string) codexAuthStatus {
	t.Helper()
	rec := do(t, h, method, path, "")
	if rec.Code != http.StatusOK {
		t.Fatalf("%s %s = %d: %s", method, path, rec.Code, rec.Body)
	}
	if strings.Contains(rec.Body.String(), "access-token") {
		t.Fatalf("%s %s returned the login: %s", method, path, rec.Body)
	}
	var st codexAuthStatus
	if method == http.MethodPost {
		// POST answers with the sign-in only.
		st.Login = &struct {
			State string `json:"state"`
			URL   string `json:"url"`
			Code  string `json:"code"`
			Error string `json:"error"`
		}{}
		if err := json.Unmarshal(rec.Body.Bytes(), st.Login); err != nil {
			t.Fatal(err)
		}
		return st
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &st); err != nil {
		t.Fatal(err)
	}
	return st
}

func runs(t *testing.T, dir string) int {
	b, _ := os.ReadFile(filepath.Join(dir, "runs"))
	return strings.Count(string(b), "run")
}

// TestCodexSignInFromSettings: Settings signs in with Codex's device code
// flow, shows the URL and code, stores the login once the code is entered,
// signs in again in place of the stored login, can be cancelled, reports
// Codex's failures, and disconnects.
func TestCodexSignInFromSettings(t *testing.T) {
	dir := fakeCodexLogin(t)
	srv, _, secrets, _ := newCodexServer(t, "")
	h := srv.Handler()

	if st := getCodexAuth(t, h, http.MethodGet, "/codex/auth"); st.Configured || st.Login != nil {
		t.Fatalf("before signing in: %+v", st)
	}
	st := getCodexAuth(t, h, http.MethodPost, "/codex/auth/login")
	if st.Login.State != "waiting" || st.Login.URL != "https://auth.openai.com/codex/device" || st.Login.Code != "ABCD-EFGH1" {
		t.Fatalf("start = %+v", st.Login)
	}
	// Starting again while it waits shows the same sign-in.
	if again := getCodexAuth(t, h, http.MethodPost, "/codex/auth/login"); again.Login.Code != "ABCD-EFGH1" || runs(t, dir) != 1 {
		t.Fatalf("second start = %+v, %d runs", again.Login, runs(t, dir))
	}
	if st := getCodexAuth(t, h, http.MethodGet, "/codex/auth"); st.Configured || st.Login == nil || st.Login.Code != "ABCD-EFGH1" {
		t.Fatalf("while waiting: %+v", st)
	}

	// The user enters the code: the login is stored, and the status says so.
	enter := func(login string) {
		t.Helper()
		if err := os.WriteFile(filepath.Join(dir, "login"), []byte(login), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, "entered"), nil, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	enter(codexLogin)
	waitFor(t, func() bool {
		st := getCodexAuth(t, h, http.MethodGet, "/codex/auth")
		return st.Configured && st.Login == nil
	})
	if got := storedCodexAuth(t, secrets); got != codexLogin {
		t.Fatal("the login was not stored")
	}

	// Signing in again replaces it, even with an older refresh time.
	os.Remove(filepath.Join(dir, "entered"))
	if st := getCodexAuth(t, h, http.MethodPost, "/codex/auth/login"); st.Login.State != "waiting" {
		t.Fatalf("sign in again = %+v", st.Login)
	}
	enter(codexOlder)
	waitFor(t, func() bool { return storedCodexAuth(t, secrets) == codexOlder })
	waitFor(t, func() bool { return getCodexAuth(t, h, http.MethodGet, "/codex/auth").Login == nil })

	// Cancelled, it stores nothing.
	os.Remove(filepath.Join(dir, "entered"))
	getCodexAuth(t, h, http.MethodPost, "/codex/auth/login")
	if rec := do(t, h, http.MethodDelete, "/codex/auth/login", ""); rec.Code != http.StatusNoContent {
		t.Fatalf("cancel = %d", rec.Code)
	}
	enter(codexRefreshed)
	if st := getCodexAuth(t, h, http.MethodGet, "/codex/auth"); !st.Configured || st.Login != nil {
		t.Fatalf("after cancelling: %+v", st)
	}
	if got := storedCodexAuth(t, secrets); got != codexOlder {
		t.Fatal("a cancelled sign-in stored a login")
	}

	// Codex's error is shown, until the next attempt or cancel.
	if err := os.WriteFile(filepath.Join(dir, "fail"), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	if st := getCodexAuth(t, h, http.MethodPost, "/codex/auth/login"); st.Login.State != "failed" || !strings.Contains(st.Login.Error, "device code login is not enabled") {
		t.Fatalf("failed sign-in = %+v", st.Login)
	}
	if st := getCodexAuth(t, h, http.MethodGet, "/codex/auth"); st.Login == nil || st.Login.State != "failed" {
		t.Fatalf("status after a failure = %+v", st)
	}
	do(t, h, http.MethodDelete, "/codex/auth/login", "")
	if st := getCodexAuth(t, h, http.MethodGet, "/codex/auth"); st.Login != nil {
		t.Fatalf("a dismissed failure is still reported: %+v", st.Login)
	}

	// Disconnect deletes the login.
	if rec := do(t, h, http.MethodDelete, "/codex/auth", ""); rec.Code != http.StatusNoContent {
		t.Fatalf("disconnect = %d: %s", rec.Code, rec.Body)
	}
	if _, err := secrets.Get(context.Background(), codex.SecretName); !errors.Is(err, integration.ErrNoSecret) {
		t.Fatalf("after disconnecting: %v", err)
	}
	if st := getCodexAuth(t, h, http.MethodGet, "/codex/auth"); st.Configured {
		t.Fatal("still configured after disconnecting")
	}
}

// TestCodexSignInWithoutCLI: without the Codex CLI on this machine, the
// sign-in fails with what to install.
func TestCodexSignInWithoutCLI(t *testing.T) {
	t.Setenv("PATH", t.TempDir())
	srv, _, _, _ := newCodexServer(t, "")
	st := getCodexAuth(t, srv.Handler(), http.MethodPost, "/codex/auth/login")
	if st.Login.State != "failed" || !strings.Contains(st.Login.Error, "not installed") {
		t.Fatalf("sign-in without codex = %+v", st.Login)
	}
}

// TestCodexDisconnectDropsRefreshedLogin: after Disconnect, a login a
// running sandbox refreshed is not stored again, and the worker forgets it.
func TestCodexDisconnectDropsRefreshedLogin(t *testing.T) {
	srv, fake, secrets, _ := newCodexServer(t, codexLogin)
	h := srv.Handler()
	ws := createWorkspaceModel(t, h, `{"repo":"octo/widgets","agent":"codex"}`)
	fw := fake.worker(ws.Name)
	authFile := filepath.Join(t.TempDir(), "codex-auth.json")
	fw.mu.Lock()
	fw.w.SetCodexAuthFile(authFile)
	fw.mu.Unlock()
	if err := os.WriteFile(authFile, []byte(codexRefreshed), 0o600); err != nil {
		t.Fatal(err)
	}
	if rec := do(t, h, http.MethodDelete, "/codex/auth", ""); rec.Code != http.StatusNoContent {
		t.Fatalf("disconnect = %d", rec.Code)
	}
	srv.collectCodexAuth(context.Background(), ws.Name, fake.session(ws.Name))
	if _, err := secrets.Get(context.Background(), codex.SecretName); !errors.Is(err, integration.ErrNoSecret) {
		t.Fatal("a refreshed login was stored after disconnecting")
	}
	if _, err := os.Stat(authFile); !os.IsNotExist(err) {
		t.Fatal("the worker kept the refreshed login after disconnecting")
	}
}
