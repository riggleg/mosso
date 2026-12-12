package server

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
)

const testDockerVersion = "Docker version 25.0.14, build 0bab007\n"

func isDocker(cmd map[string]any) bool { return isDockerArgs(argsOf(cmd)) }
func isDockerArgs(args []string) bool  { return len(args) > 1 && args[1] == dockerScript }

// dockerRuns returns the positions of the Docker setup among the sandbox
// commands so far.
func dockerRuns(f *fakeVercel) []int {
	var at []int
	for i, c := range f.commands() {
		if isDocker(c) {
			at = append(at, i)
		}
	}
	return at
}

// dockerSandbox scripts a workspace sandbox in which the Docker setup
// succeeds, or fails while *fail is set.
func dockerSandbox(f *fakeVercel, fail *atomic.Bool) {
	repo := setupSandbox()
	f.stdoutFor = func(cmd map[string]any) string {
		switch {
		case !isDocker(cmd):
			return repo(cmd)
		case fail != nil && fail.Load():
			return "Starting the Docker daemon…\n" + strings.Repeat("noise\n", 1000) + "failed to start daemon: no iptables\n"
		}
		return "Installing Docker Engine…\n" + testDockerVersion
	}
	f.exitFor = func(cmd map[string]any) int {
		if isDocker(cmd) && fail != nil && fail.Load() {
			return 1
		}
		return 0
	}
}

type testDockerWorkspace struct {
	testWorkspace
	Docker bool   `json:"docker"`
	Error  string `json:"error"`
}

func getDockerWorkspace(t *testing.T, h http.Handler, name string) testDockerWorkspace {
	t.Helper()
	var ws testDockerWorkspace
	_ = json.Unmarshal(do(t, h, http.MethodGet, "/workspaces/"+name, "").Body.Bytes(), &ws)
	return ws
}

// TestWorkspaceWithoutDocker: Docker is off unless asked for.
func TestWorkspaceWithoutDocker(t *testing.T) {
	srv, fake := newTestServer(t)
	withGitHub(t, srv, &fakeGitHubAPI{})
	dockerSandbox(fake, nil)
	for _, body := range []string{`{"repo":"octo/widgets"}`, `{"repo":"octo/widgets","docker":false}`} {
		ws := createEnvWorkspace(t, srv.Handler(), body)
		if got := getDockerWorkspace(t, srv.Handler(), ws.Name); got.Docker {
			t.Fatalf("%s: docker is enabled", body)
		}
	}
	if runs := dockerRuns(fake); len(runs) != 0 {
		t.Fatalf("Docker was set up %d times without being enabled", len(runs))
	}
}

// TestWorkspaceWithDocker: with Docker enabled, it is set up when the
// workspace is created (after the clone, before the setup script and the
// worker), again in each new sandbox session before the worker starts,
// and not again within a session. The choice survives a restart.
func TestWorkspaceWithDocker(t *testing.T) {
	fake, api := newFakeVercel(t)
	dockerSandbox(fake, nil)
	dir := t.TempDir()
	start := func() (*Server, *httptest.Server) {
		srv := newServerOver(t, fake, api, dir, func(srv *Server) {
			withToken(srv, testClaudeToken, nil)
			withGitHub(t, srv, &fakeGitHubAPI{})
		})
		ts := httptest.NewServer(srv.Handler())
		t.Cleanup(ts.Close)
		t.Cleanup(srv.CloseStreams)
		return srv, ts
	}
	// lastWorkerStart is the position of the latest worker start.
	lastWorkerStart := func() int {
		last := -1
		for i, c := range fake.commands() {
			if isWorkerStart(argsOf(c)) {
				last = i
			}
		}
		return last
	}
	srv, ts := start()
	ws := createEnvWorkspace(t, srv.Handler(), `{"repo":"octo/widgets","docker":true,"setup_script":"docker pull postgres"}`)
	if got := getDockerWorkspace(t, srv.Handler(), ws.Name); !got.Docker {
		t.Fatal("the workspace does not say Docker is enabled")
	}
	cmds := fake.commands()
	clone, docker, setup, worker := commandIndex(cmds, isClone), commandIndex(cmds, isDockerArgs), commandIndex(cmds, isSetupArgs), commandIndex(cmds, isWorkerStart)
	if !(clone >= 0 && clone < docker && docker < setup && setup < worker) {
		t.Fatalf("order: clone %d, docker %d, setup %d, worker %d", clone, docker, setup, worker)
	}
	var ready bool
	for _, e := range chatOf(srv, ws.Name) {
		ready = ready || e.Type == "notice" && e.Text == "Docker is ready."
	}
	if !ready {
		t.Fatalf("the chat does not say Docker is ready: %+v", chatOf(srv, ws.Name))
	}

	// Within the session, connecting again does not set Docker up again.
	if rec := do(t, srv.Handler(), http.MethodPost, "/workspaces/"+ws.Name+"/connect", ""); rec.Code != http.StatusOK {
		t.Fatalf("connect status = %d: %s", rec.Code, rec.Body)
	}
	if runs := dockerRuns(fake); len(runs) != 1 {
		t.Fatalf("Docker setups in the first session = %d, want 1", len(runs))
	}

	// The session ends; the next message resumes the sandbox, and Docker
	// is started before the worker, and so before Claude.
	fake.timeout(ws.Name)
	waitFor(t, func() bool { return getWorkspace(t, srv.Handler(), ws.Name).Status == "stopped" })
	if resp := postJSON(t, ts.URL+"/workspaces/"+ws.Name+"/chat", `{"prompt":"docker ps"}`); resp.StatusCode != http.StatusAccepted {
		t.Fatalf("chat status = %d", resp.StatusCode)
	}
	waitFor(t, func() bool {
		return fake.claude.count() == 1 && getWorkspace(t, srv.Handler(), ws.Name).Status == "ready"
	})
	runs := dockerRuns(fake)
	if len(runs) != 2 || runs[1] > lastWorkerStart() {
		t.Fatalf("Docker setups = %v, last worker start = %d: want a second one before the worker", runs, lastWorkerStart())
	}

	// Mosso restarts: the workspace still has Docker, and connecting makes
	// sure of it again.
	srv.CloseStreams()
	srv.cancel()
	srv.store.close()
	ts.Close()
	fake.timeout(ws.Name)
	srv, _ = start()
	if got := getDockerWorkspace(t, srv.Handler(), ws.Name); !got.Docker {
		t.Fatal("the restored workspace lost Docker")
	}
	waitFor(t, func() bool {
		st := getWorkspace(t, srv.Handler(), ws.Name).Status
		return st == "stopped" || st == "ready"
	})
	if rec := do(t, srv.Handler(), http.MethodPost, "/workspaces/"+ws.Name+"/connect", ""); rec.Code != http.StatusOK {
		t.Fatalf("connect status = %d: %s", rec.Code, rec.Body)
	}
	if runs := dockerRuns(fake); len(runs) < 3 {
		t.Fatalf("Docker setups after a restart = %d, want at least 3", len(runs))
	}
	if n := countSetups(fake); n != 1 {
		t.Fatalf("setup script runs = %d, want 1", n)
	}
}

// TestWorkspaceDockerFailureOnCreate: a Docker setup that fails stops the
// creation with the end of its output, and the sandbox is destroyed.
func TestWorkspaceDockerFailureOnCreate(t *testing.T) {
	srv, fake := newTestServer(t)
	withToken(srv, testClaudeToken, nil)
	withGitHub(t, srv, &fakeGitHubAPI{})
	var fail atomic.Bool
	fail.Store(true)
	dockerSandbox(fake, &fail)
	h := srv.Handler()
	rec := do(t, h, http.MethodPost, "/workspaces", `{"repo":"octo/widgets","docker":true,"setup_script":"echo hi","prompt":"hi"}`)
	var resp struct {
		Error string `json:"error"`
	}
	_ = json.Unmarshal(rec.Body.Bytes(), &resp)
	if rec.Code != http.StatusUnprocessableEntity || !strings.Contains(resp.Error, "Docker could not be set up") ||
		!strings.Contains(resp.Error, "failed to start daemon: no iptables") || strings.Contains(resp.Error, "Starting the Docker daemon") ||
		!strings.Contains(resp.Error, "sandbox is destroyed") {
		t.Fatalf("status = %d: %s", rec.Code, resp.Error)
	}
	if len(resp.Error) > setupTailBytes+300 {
		t.Fatalf("error is %d bytes long", len(resp.Error))
	}
	if len(fake.created) != 1 || len(fake.deleted) != 1 || fake.deleted[0] != fake.created[0] {
		t.Fatalf("created=%v deleted=%v, want the sandbox destroyed", fake.created, fake.deleted)
	}
	cmds := fake.commands()
	if countSetups(fake) != 0 || commandIndex(cmds, isWorkerStart) >= 0 || fake.claude.count() != 0 {
		t.Fatal("the setup script, the worker or Claude ran after Docker failed")
	}
	if records, err := srv.store.load(); err != nil || len(records) != 0 {
		t.Fatalf("saved after a failed Docker setup: %+v, %v", records, err)
	}
}

// TestWorkspaceDockerFailureOnResume: if Docker cannot be started in a
// resumed sandbox, the message fails with the reason, Claude does not
// run, and the next message tries again.
func TestWorkspaceDockerFailureOnResume(t *testing.T) {
	srv, fake := newTestServer(t)
	withToken(srv, testClaudeToken, nil)
	withGitHub(t, srv, &fakeGitHubAPI{})
	var fail atomic.Bool
	dockerSandbox(fake, &fail)
	h := srv.Handler()
	ts := httptest.NewServer(h)
	t.Cleanup(ts.Close)
	t.Cleanup(srv.CloseStreams)
	ws := createEnvWorkspace(t, h, `{"repo":"octo/widgets","docker":true}`)

	fake.timeout(ws.Name)
	waitFor(t, func() bool { return getWorkspace(t, h, ws.Name).Status == "stopped" })
	fail.Store(true)
	if resp := postJSON(t, ts.URL+"/workspaces/"+ws.Name+"/chat", `{"prompt":"docker ps"}`); resp.StatusCode != http.StatusAccepted {
		t.Fatalf("chat status = %d", resp.StatusCode)
	}
	waitFor(t, func() bool { return getDockerWorkspace(t, h, ws.Name).Status == "error" })
	got := getDockerWorkspace(t, h, ws.Name)
	if !strings.Contains(got.Error, "Docker could not be set up") || !strings.Contains(got.Error, "failed to start daemon: no iptables") {
		t.Fatalf("error = %q", got.Error)
	}
	if fake.claude.count() != 0 {
		t.Fatal("Claude ran without Docker")
	}

	fail.Store(false)
	if resp := postJSON(t, ts.URL+"/workspaces/"+ws.Name+"/chat", `{"prompt":"docker ps"}`); resp.StatusCode != http.StatusAccepted {
		t.Fatalf("second chat status = %d", resp.StatusCode)
	}
	waitFor(t, func() bool { return fake.claude.count() == 1 && getWorkspace(t, h, ws.Name).Status == "ready" })
}
