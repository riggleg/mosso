package github

import (
	"context"
	"errors"
	"path/filepath"
	"strings"
	"sync"
	"testing"
)

// commitWork commits a change in the sandbox's checkout and returns it.
func (e *workspaceEnv) commitWork(t *testing.T, content string) string {
	t.Helper()
	writeFile(t, filepath.Join(e.opts.Dir, "README.md"), content)
	e.git(t, "commit", "--quiet", "-am", "work: "+strings.TrimSpace(content))
	return e.git(t, "rev-parse", "HEAD")
}

// TestBranchesOthersCreateAfterRenameAreNotOwned: a rename checks that the
// new name is free, but someone may create it, or a <name>-<suffix>
// branch, afterwards. Those branches are named like the workspace's, but
// pushing to them needs the user's approval, every time; Publish refuses
// the working branch; branches the workspace creates itself are its own.
func TestBranchesOthersCreateAfterRenameAreNotOwned(t *testing.T) {
	e := newWorkspace(t, false)
	ctx := context.Background()
	tok := Token(testGitHubToken)
	if err := e.mirror.Rename(ctx, "fix/a"); err != nil {
		t.Fatal(err)
	}
	theirs := e.addRemoteBranch(t, "fix/a", "theirs.txt", "theirs\n")
	theirsUAT := e.addRemoteBranch(t, "fix/a-uat", "theirs.txt", "theirs\n")
	if _, err := e.mirror.Fetch(ctx, tok, "fix/a", "fix/a-uat"); err != nil {
		t.Fatal(err)
	}
	// Fast-forwards of their branches, from local branches on top of
	// them.
	e.git(t, "switch", "--quiet", "-c", "on-a", "origin/fix/a")
	e.commitWork(t, "mine on top of fix/a\n")
	e.git(t, "switch", "--quiet", "-c", "on-uat", "origin/fix/a-uat")
	mine := e.commitWork(t, "mine on top of fix/a-uat\n")
	for branch, source := range map[string]string{"fix/a": "on-a", "fix/a-uat": "on-uat"} {
		_, err := e.push(t, branch, source)
		var need *ErrApprovalRequired
		if !errors.As(err, &need) || need.Request.Own || !need.Request.Unclaimed || need.Request.Forced {
			t.Fatalf("push to %s: err = %v, want a request for approval of an unclaimed branch", branch, err)
		}
	}
	if got := e.remote(t, "rev-parse", "refs/heads/fix/a"); got != theirs {
		t.Fatal("fix/a was pushed without approval")
	}
	if _, err := e.publish(t, "Mine"); !errors.Is(err, ErrBranchNotOwned) {
		t.Fatalf("publish: err = %v, want ErrBranchNotOwned", err)
	}

	// Once approved, the push happens, but the branch is still theirs:
	// the next push asks again.
	_, err := e.push(t, "fix/a-uat", "")
	var need *ErrApprovalRequired
	if !errors.As(err, &need) {
		t.Fatal(err)
	}
	p, err := e.pushWith(e.mirror, ctx, tok, PushOptions{Branch: "fix/a-uat", Approved: &need.Request})
	if err != nil || p.Created || p.Previous != theirsUAT || p.Commit != mine {
		t.Fatalf("approved push: %+v %v", p, err)
	}
	e.commitWork(t, "more\n")
	if _, err := e.push(t, "fix/a-uat", ""); !errors.As(err, &need) {
		t.Fatalf("second push to fix/a-uat: err = %v, want a request for approval", err)
	}

	// A new branch is created at once and is the workspace's from then
	// on: fast-forwards need no approval, a rewrite still does.
	p, err = e.push(t, "fix/a-v2", "")
	if err != nil || !p.Created {
		t.Fatalf("push to a new branch: %+v %v", p, err)
	}
	e.commitWork(t, "even more\n")
	if p, err := e.push(t, "fix/a-v2", ""); err != nil || p.Created || !p.Updated {
		t.Fatalf("fast-forward of an owned branch: %+v %v", p, err)
	}
	e.git(t, "commit", "--quiet", "--amend", "-m", "rewritten")
	_, err = e.pushWith(e.mirror, ctx, tok, PushOptions{Branch: "fix/a-v2", Force: true})
	if !errors.As(err, &need) || !need.Request.Own || !need.Request.Forced {
		t.Fatalf("forced push of an owned branch: err = %v, want a request for approval", err)
	}
}

// TestBranchCreatedJustBeforeThePushIsNotOverwritten: the push that creates
// a branch carries a lease that the branch does not exist, so a branch
// someone creates between Mosso's check and its push is refused by GitHub
// rather than taken over.
func TestBranchCreatedJustBeforeThePushIsNotOverwritten(t *testing.T) {
	e := newWorkspace(t, false)
	if err := e.mirror.Rename(context.Background(), "fix/race"); err != nil {
		t.Fatal(err)
	}
	e.commitWork(t, "mine\n")
	var theirs string
	realCount := countCommits
	t.Cleanup(func() { countCommits = realCount })
	// countCommits runs after Mosso saw that the branch does not exist
	// and before it pushes.
	countCommits = func(m *Mirror, ctx context.Context, commit string, not ...string) (int, error) {
		if theirs == "" {
			theirs = e.addRemoteBranch(t, "fix/race", "theirs.txt", "theirs\n")
		}
		return realCount(m, ctx, commit, not...)
	}
	p, err := e.push(t, "fix/race", "")
	if err == nil {
		t.Fatalf("push = %+v, want it refused", p)
	}
	if got := e.remote(t, "rev-parse", "refs/heads/fix/race"); got != theirs {
		t.Fatalf("fix/race = %s, want theirs %s", got, theirs)
	}
	if len(e.owned) != 0 {
		t.Fatalf("owned = %v", e.owned)
	}
	countCommits = realCount
	// Asking again finds their branch: not a fast-forward of it, and
	// replacing it needs approval like any branch that is not the
	// workspace's.
	if _, err := e.push(t, "fix/race", ""); !errors.Is(err, ErrNotFastForward) {
		t.Fatalf("push again: err = %v, want ErrNotFastForward", err)
	}
	var need *ErrApprovalRequired
	_, err = e.pushWith(e.mirror, context.Background(), Token(testGitHubToken), PushOptions{Branch: "fix/race", Force: true})
	if !errors.As(err, &need) || !need.Request.Unclaimed || need.Request.Own {
		t.Fatalf("forced push: err = %v, want a request for approval", err)
	}
}

// TestRenameNeverOverwritesALocalBranch: with local branches under both
// names, Rename changes nothing, in the sandbox or the Mirror.
func TestRenameNeverOverwritesALocalBranch(t *testing.T) {
	e := newWorkspace(t, false)
	ctx := context.Background()
	old := e.opts.Branch
	mine := e.commitWork(t, "mine\n")
	e.git(t, "branch", "fix/taken", e.base)
	e.git(t, "update-ref", "refs/remotes/origin/"+old, mine)

	err := e.mirror.Rename(ctx, "fix/taken")
	if !errors.Is(err, ErrLocalBranchExists) || !strings.Contains(err.Error(), "renamed nothing") {
		t.Fatalf("err = %v, want ErrLocalBranchExists", err)
	}
	if b := e.mirror.Options().Branch; b != old {
		t.Fatalf("working branch = %s, want %s", b, old)
	}
	if got := e.git(t, "branch", "--show-current"); got != old {
		t.Fatalf("checked out %s", got)
	}
	if got := e.git(t, "rev-parse", "refs/heads/"+old); got != mine {
		t.Fatal("the old branch moved")
	}
	if got := e.git(t, "rev-parse", "refs/heads/fix/taken"); got != e.base {
		t.Fatal("the existing branch was overwritten")
	}
	if got := e.git(t, "rev-parse", "refs/remotes/origin/"+old); got != mine {
		t.Fatal("a ref was deleted although the rename failed")
	}

	// If the agent already renamed the branch itself, there is nothing
	// to rename in the checkout, and the rename succeeds.
	e.git(t, "branch", "-m", old, "fix/mine")
	if err := e.mirror.Rename(ctx, "fix/mine"); err != nil {
		t.Fatal(err)
	}
	if got := e.git(t, "rev-parse", "refs/heads/fix/mine"); got != mine {
		t.Fatal("fix/mine moved")
	}
}

// TestConcurrentRenamePushAndFetch runs a rename alongside pushes, fetches
// and reads of the working branch (run with -race). Whatever the order,
// the outcome is consistent: either the push came first and the branch
// keeps its name, or the rename did and the push to the old name is
// refused; nothing is pushed under a name the workspace does not hold.
func TestConcurrentRenamePushAndFetch(t *testing.T) {
	for i := 0; i < 3; i++ {
		e := newWorkspace(t, false)
		ctx := context.Background()
		tok := Token(testGitHubToken)
		e.addRemoteBranch(t, "uat", "uat.txt", "uat\n")
		old := e.opts.Branch
		e.commitWork(t, "mine\n")

		var wg sync.WaitGroup
		var renameErr, pushErr, fetchErr error
		var mu sync.Mutex
		wg.Add(4)
		go func() {
			defer wg.Done()
			renameErr = e.mirror.Rename(ctx, "fix/concurrent")
		}()
		go func() {
			defer wg.Done()
			mu.Lock()
			opts := PushOptions{Branch: old, Owned: e.owned}
			mu.Unlock()
			_, pushErr = e.mirror.Push(ctx, tok, opts)
		}()
		go func() {
			defer wg.Done()
			_, fetchErr = e.mirror.Fetch(ctx, tok, "uat")
		}()
		go func() {
			defer wg.Done()
			for j := 0; j < 50; j++ {
				_ = e.mirror.Options().Branch
				_ = e.mirror.Branches()
			}
		}()
		wg.Wait()
		if fetchErr != nil {
			t.Fatal(fetchErr)
		}
		branch := e.mirror.Options().Branch
		pushedOld := e.remoteHas(t, old)
		switch {
		case renameErr == nil:
			// The rename came first: the old name is no longer the
			// workspace's, so the push was refused.
			if branch != "fix/concurrent" || pushErr == nil || pushedOld {
				t.Fatalf("rename first: branch %s, push err %v, pushed %t", branch, pushErr, pushedOld)
			}
		case errors.Is(renameErr, ErrBranchPublished):
			// The push came first: the branch keeps its name.
			if branch != old || pushErr != nil || !pushedOld {
				t.Fatalf("push first: branch %s, push err %v, pushed %t", branch, pushErr, pushedOld)
			}
		default:
			t.Fatalf("rename: %v", renameErr)
		}
	}
}

// remoteHas reports whether branch exists on the fake GitHub.
func (e *workspaceEnv) remoteHas(t *testing.T, branch string) bool {
	t.Helper()
	_, err := gitCmd(e.gh.bare, "", nil, "rev-parse", "--verify", "--quiet", "refs/heads/"+branch)
	return err == nil
}

// TestPublishThatCannotOpenThePullRequestKeepsTheBranch: the push creates
// the working branch, then GitHub fails to open the pull request. The
// result still says the branch was created, so the workspace owns it, and
// publishing again opens the pull request without pushing or asking.
func TestPublishThatCannotOpenThePullRequestKeepsTheBranch(t *testing.T) {
	e := newWorkspace(t, false)
	head := e.commitWork(t, "mine\n")
	e.gh.mu.Lock()
	e.gh.pullStatus = 502
	e.gh.mu.Unlock()
	pub, err := e.publish(t, "Mine")
	if err == nil || pub == nil || !pub.BranchCreated || pub.Commit != head || pub.Number != 0 {
		t.Fatalf("publish = %+v, %v; want the push reported with the error", pub, err)
	}
	if got := e.remote(t, "rev-parse", "refs/heads/"+e.opts.Branch); got != head {
		t.Fatalf("remote branch = %s, want %s", got, head)
	}
	if len(e.owned) != 1 || e.owned[0] != e.opts.Branch {
		t.Fatalf("owned = %v", e.owned)
	}

	e.gh.mu.Lock()
	e.gh.pullStatus = 0
	e.gh.mu.Unlock()
	pub, err = e.publish(t, "Mine")
	if err != nil || !pub.Created || pub.BranchCreated || pub.Number != 1 || pub.Commit != head {
		t.Fatalf("publish again = %+v, %v", pub, err)
	}
	// A failure before the push reports nothing.
	e.gh.mu.Lock()
	e.gh.pushStatus = 403
	e.gh.mu.Unlock()
	e.commitWork(t, "more\n")
	if pub, err := e.publish(t, "More"); err == nil || pub != nil {
		t.Fatalf("publish with a failing push = %+v, %v", pub, err)
	}
}

// TestRenameWithNeitherLocalBranchChangesNothing: if the checkout has no
// local branch under the old or the new name, Rename fails and leaves the
// checkout and the Mirror as they were.
func TestRenameWithNeitherLocalBranchChangesNothing(t *testing.T) {
	e := newWorkspace(t, false)
	old := e.opts.Branch
	mine := e.commitWork(t, "mine\n")
	e.git(t, "switch", "--quiet", "--detach")
	e.git(t, "branch", "--quiet", "-D", old)
	e.git(t, "update-ref", "refs/remotes/origin/"+old, mine)

	err := e.mirror.Rename(context.Background(), "fix/nowhere")
	if !errors.Is(err, ErrLocalBranchMissing) || !strings.Contains(err.Error(), "renamed nothing") {
		t.Fatalf("err = %v, want ErrLocalBranchMissing", err)
	}
	if b := e.mirror.Options().Branch; b != old {
		t.Fatalf("working branch = %s, want %s", b, old)
	}
	if got := e.git(t, "rev-parse", "refs/remotes/origin/"+old); got != mine {
		t.Fatal("a ref was deleted although the rename failed")
	}
	if out, _ := gitCmd(e.opts.Dir, "", nil, "branch", "--list", "fix/nowhere"); out != "" {
		t.Fatalf("fix/nowhere was created: %q", out)
	}
}
