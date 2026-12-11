package server

import (
	"crypto/sha256"
	"encoding/hex"
	"io"
	"net/http"
	"os"
	"strconv"
	"sync"
	"time"
)

// buildHeader carries buildID on every response. The web UI compares it
// with the build written into the index.html it loaded (see webUI) and
// reloads when they differ, so a rebuilt server (for example after git pull
// and make run) serves fresh UI code without a manual refresh.
const buildHeader = "X-Mosso-Build"

// buildID identifies the running binary: a hash of the executable, which
// embeds the web UI, so it changes with any code or asset change and stays
// the same across restarts of the same build. If the executable cannot be
// read, it falls back to the start time (a reload on every restart).
var buildID = sync.OnceValue(func() string {
	if id, err := hashExecutable(); err == nil {
		return id
	}
	return "start-" + strconv.FormatInt(time.Now().UnixNano(), 36)
})

func hashExecutable() (string, error) {
	path, err := os.Executable()
	if err != nil {
		return "", err
	}
	f, err := os.Open(path)
	if err != nil {
		return "", err
	}
	defer f.Close()
	h := sha256.New()
	if _, err := io.Copy(h, f); err != nil {
		return "", err
	}
	return hex.EncodeToString(h.Sum(nil))[:16], nil
}

// withBuildID sets buildHeader on every response.
func withBuildID(next http.Handler) http.Handler {
	id := buildID()
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set(buildHeader, id)
		next.ServeHTTP(w, r)
	})
}
