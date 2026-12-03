package server

import (
	"context"
	"errors"
	"fmt"
	"log"
	"time"

	"github.com/riggleg/mosso/internal/vercel"
)

// A workspace's sandbox session lives as long as it is used, and no longer:
//
//   - It starts with a timeout of defaultIdleTimeout, and so does every
//     session the sandbox resumes into.
//   - Whatever needs the sandbox (a message, a publish, opening an
//     attachment upload; see connect) pushes the end of the session to
//     idleTimeout from then, and keepAliveLoop keeps it there while Claude
//     works, the workspace is set up, a publish runs or messages are queued.
//   - An idle sandbox is left alone: Vercel stops it idleTimeout after it
//     was last used, snapshots it, and the next message resumes it.
//   - No session is extended past maxSession from its start, the longest
//     the provider lets a session live. A session that reaches it ends even
//     while Claude works; that is handled as before (see sessionEnded).
//
// Mosso only ever extends: it never stops a sandbox for being idle, so a
// stopped Mosso cannot leave one running past its timeout.
const (
	// defaultIdleTimeout is how long a workspace's sandbox keeps running
	// after it was last used.
	defaultIdleTimeout = 30 * time.Minute
	// extendSlack is how far the end of a session may fall behind
	// idleTimeout from now before it is extended again, so that a busy
	// workspace costs a request every few minutes, not every tick.
	extendSlack = 5 * time.Minute
	// minExtension is the least worth asking Vercel for.
	minExtension = 30 * time.Second
	// keepAliveInterval is how often keepAliveLoop looks at the workspaces.
	keepAliveInterval = time.Minute
)

// SetMaxSession sets the longest a sandbox session may live, for Vercel
// plans that allow more than vercel.MaxTimeout (the Hobby plan's limit and
// the default). Call it before serving.
func (s *Server) SetMaxSession(d time.Duration) error {
	if d < vercel.MaxTimeout || d > vercel.MaxPlanTimeout {
		return fmt.Errorf("the longest sandbox session must be between %s and %s", vercel.MaxTimeout, vercel.MaxPlanTimeout)
	}
	s.mu.Lock()
	s.maxSession = d
	s.mu.Unlock()
	return nil
}

// sandboxDownLocked says the workspace's sandbox has no running session, as
// far as Mosso knows: it stopped, or its timeout has passed. Using it
// resumes it first. Call with s.mu held.
func sandboxDownLocked(ws *workspace) bool {
	expired := !ws.ExpiresAt.IsZero() && time.Now().After(ws.ExpiresAt)
	return ws.sandboxState == sandboxStopped || (ws.sandboxState == sandboxRunning && expired)
}

// lockSandbox lets one caller at a time resume a workspace's sandbox or
// extend its session, so that concurrent requests resume it once and
// extend it once. It returns the function that unlocks.
func (s *Server) lockSandbox(ctx context.Context, ws *workspace) (func(), error) {
	s.mu.Lock()
	if ws.sandboxSem == nil {
		ws.sandboxSem = make(chan struct{}, 1)
	}
	sem := ws.sandboxSem
	s.mu.Unlock()
	select {
	case sem <- struct{}{}:
		return func() { <-sem }, nil
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}

// ensureRunning gives the workspace a running sandbox session with time
// left: it resumes the sandbox if its session ended, and otherwise extends
// the session (see extend). Callers wait for one another, so a sandbox that
// several requests need at once is resumed once.
func (s *Server) ensureRunning(ctx context.Context, ws *workspace) error {
	unlock, err := s.lockSandbox(ctx, ws)
	if err != nil {
		return err
	}
	defer unlock()
	s.mu.Lock()
	state, down := ws.sandboxState, sandboxDownLocked(ws)
	s.mu.Unlock()
	if msg := noSandbox(state); msg != "" {
		return errors.New(msg)
	}
	if !down {
		// A session that cannot be extended is used as it is; one that has
		// ended behind Mosso's back is resumed.
		if err := s.extend(ctx, ws); !vercel.SessionOver(err) {
			return nil
		}
		s.mu.Lock()
		state = ws.sandboxState
		s.mu.Unlock()
		if msg := noSandbox(state); msg != "" {
			return errors.New(msg)
		}
	}
	s.mu.Lock()
	ws.resuming = true
	ws.chat.notify()
	s.mu.Unlock()
	defer func() {
		s.mu.Lock()
		ws.resuming = false
		ws.chat.notify()
		s.mu.Unlock()
	}()
	return s.resume(ctx, ws)
}

// extend pushes the end of the workspace's running sandbox session to
// idleTimeout from now, but never past maxSession from its start. It does
// nothing while the session has (nearly) that long left, or when Vercel
// refused to extend this session before. Call with the sandbox locked (see
// lockSandbox). A failure leaves the session as it was, which is not fatal
// to what the caller is doing, except that vercel.SessionOver says the
// session has ended (and is recorded as such).
func (s *Server) extend(ctx context.Context, ws *workspace) error {
	s.mu.Lock()
	sb, expires := ws.Sandbox, ws.ExpiresAt
	now := time.Now()
	target := now.Add(s.idleTimeout)
	if limit := sb.StartedAt.Add(s.maxSession); target.After(limit) {
		target = limit
	}
	skip := ws.sandboxState != sandboxRunning || expires.IsZero() || sb.StartedAt.IsZero() ||
		ws.extendRefused == sb.SessionID || !expires.Before(now.Add(s.idleTimeout-extendSlack)) ||
		target.Sub(expires) < minExtension
	s.mu.Unlock()
	if skip {
		return nil
	}
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	// Vercel's own idea of the timeout is what the extension adds to.
	sb.Timeout = expires.Sub(sb.StartedAt)
	extended, err := s.vercel.ExtendTimeout(ctx, sb, target.Sub(expires))
	switch {
	case vercel.SessionOver(err):
		s.sessionEnded(ws, sb.SessionID)
		return err
	case err != nil && (vercel.Transient(err) || ctx.Err() != nil):
		log.Printf("workspace %s: %v (the session still ends %s; trying again later)", ws.Name, err, expires.Format(time.RFC3339))
		return err
	case err != nil:
		// Vercel will not have it: the plan's limit is lower than Mosso was
		// told, most likely. Asking again for this session is pointless.
		log.Printf("workspace %s: %v (the session ends %s and is not extended again)", ws.Name, err, expires.Format(time.RFC3339))
		s.mu.Lock()
		ws.extendRefused = sb.SessionID
		s.mu.Unlock()
		return err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if ws.Sandbox.SessionID != sb.SessionID || ws.sandboxState != sandboxRunning {
		return nil // ended, resumed or terminated meanwhile
	}
	ws.Sandbox.Timeout, ws.Sandbox.StartedAt = extended.Timeout, extended.StartedAt
	if at := extended.ExpiresAt(); !at.IsZero() {
		ws.ExpiresAt = at
	}
	s.sandboxes[ws.Name] = ws.Sandbox
	log.Printf("workspace %s: sandbox session extended to %s", ws.Name, ws.ExpiresAt.Format(time.RFC3339))
	ws.chat.notify()
	s.persistLocked(ws)
	return nil
}

// keepAlive extends the workspace's sandbox session if it is running; it
// never resumes one. Failures are logged by extend.
func (s *Server) keepAlive(ws *workspace) {
	ctx, cancel := context.WithTimeout(s.ctx, time.Minute)
	defer cancel()
	unlock, err := s.lockSandbox(ctx, ws)
	if err != nil {
		return
	}
	defer unlock()
	_ = s.extend(ctx, ws)
}

// activeLocked says the workspace's sandbox is in use and must not time
// out: Claude is working, the workspace is being set up, a publish runs,
// or messages are queued and not paused. An idle workspace is not kept
// alive. Call with s.mu held.
func (s *Server) activeLocked(ws *workspace) bool {
	return ws.sandboxState == sandboxRunning &&
		(ws.taskRunning || s.busy[ws.Name] || queueWaitingLocked(ws))
}

// keepAliveAll extends the sandbox sessions of the workspaces in use.
func (s *Server) keepAliveAll() {
	s.mu.Lock()
	var active []*workspace
	for _, ws := range s.workspaces {
		if s.activeLocked(ws) {
			active = append(active, ws)
		}
	}
	s.mu.Unlock()
	for _, ws := range active {
		s.keepAlive(ws)
	}
}

// keepAliveLoop runs keepAliveAll until the server shuts down. Workspaces
// in use then keep the timeout they have, at least idleTimeout less a few
// minutes, for Claude to finish in.
func (s *Server) keepAliveLoop() {
	t := time.NewTicker(keepAliveInterval)
	defer t.Stop()
	for {
		select {
		case <-s.ctx.Done():
			return
		case <-t.C:
			s.keepAliveAll()
		}
	}
}
