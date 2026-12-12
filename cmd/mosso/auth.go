package main

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"

	"github.com/riggleg/mosso/internal/claude"
	"github.com/riggleg/mosso/internal/codex"
	"github.com/riggleg/mosso/internal/github"
	"github.com/riggleg/mosso/internal/integration"
	"github.com/riggleg/mosso/internal/keychain"
	"github.com/riggleg/mosso/internal/server"
	"golang.org/x/term"
)

const authUsage = "usage: mosso auth claude|codex [--device-auth]|github"

// runAuth implements `mosso auth claude`, `mosso auth codex` and
// `mosso auth github`.
func runAuth(ctx context.Context, args []string) error {
	switch {
	case len(args) == 1 && args[0] == "claude":
		return authClaude(ctx)
	case len(args) == 1 && args[0] == "github":
		return authGitHub(ctx)
	case len(args) >= 1 && args[0] == "codex":
		device := false
		for _, a := range args[1:] {
			if a != "--device-auth" {
				return errors.New(authUsage)
			}
			device = true
		}
		return authCodex(ctx, device)
	}
	return errors.New(authUsage)
}

// authCodex signs in to ChatGPT for Mosso with the official `codex login`
// flow and stores the login in Mosso's secret store (the macOS Keychain,
// or encrypted files under MOSSO_SECRETS_KEY elsewhere). Codex runs with a
// temporary CODEX_HOME, so the login is Mosso's own: it does not touch, or
// share refresh tokens with, the Codex login on this machine. The
// temporary copy is removed afterwards.
func authCodex(ctx context.Context, deviceAuth bool) error {
	path, err := exec.LookPath("codex")
	if err != nil {
		return errors.New("the Codex CLI is not installed on this machine: install it (`npm install -g @openai/codex` or `brew install --cask codex`), then run `mosso auth codex` again")
	}
	dbPath, err := server.DBPath()
	if err != nil {
		return err
	}
	secrets := integration.DefaultSecretStore(filepath.Dir(dbPath))
	if err := secrets.Ready(); err != nil {
		return fmt.Errorf("Mosso cannot store the Codex login: %w", err)
	}
	home, err := os.MkdirTemp("", "mosso-codex-login-")
	if err != nil {
		return err
	}
	defer os.RemoveAll(home)

	fmt.Println("Sign in with your ChatGPT account in the browser window Codex opens (Plus, Pro, Business, Edu or Enterprise).")
	// The override goes before the subcommand: it is one of codex's own
	// options. File storage makes the login readable to Mosso, never the
	// OS keyring.
	args := []string{"-c", `cli_auth_credentials_store="file"`, "login"}
	if deviceAuth {
		args = append(args, "--device-auth")
	}
	cmd := exec.CommandContext(ctx, path, args...)
	cmd.Env = append(os.Environ(), "CODEX_HOME="+home)
	cmd.Stdin, cmd.Stdout, cmd.Stderr = os.Stdin, os.Stdout, os.Stderr
	if err := cmd.Run(); err != nil {
		return fmt.Errorf("codex login: %w", err)
	}
	raw, err := os.ReadFile(filepath.Join(home, "auth.json"))
	if err != nil {
		return fmt.Errorf("codex login did not save a login: %w", err)
	}
	auth, err := codex.ParseAuth(string(raw))
	if err != nil {
		return err
	}
	if err := secrets.Set(ctx, codex.SecretName, integration.Credential(auth.Reveal())); err != nil {
		return fmt.Errorf("store the Codex login: %w", err)
	}
	fmt.Printf("Codex login stored in %s. Running Mosso servers use it from the next message; no restart needed.\n", secrets.Describe())
	return nil
}

// authClaude generates a Claude Code token with the official
// `claude setup-token` flow and stores it in the macOS Keychain. Mosso never
// sees the token on its command line or in its output.
func authClaude(ctx context.Context) error {
	if runtime.GOOS != "darwin" {
		return fmt.Errorf("the macOS Keychain is not available on %s: run `claude setup-token` and export %s in the environment that starts Mosso", runtime.GOOS, claude.EnvToken)
	}

	fmt.Println("Step 1/2: generate a long-lived token for your Claude subscription with `claude setup-token`.")
	if path, err := exec.LookPath("claude"); err != nil {
		fmt.Println("Claude Code is not installed on this Mac. Run `claude setup-token` wherever it is installed, then continue.")
	} else {
		cmd := exec.CommandContext(ctx, path, "setup-token")
		cmd.Stdin, cmd.Stdout, cmd.Stderr = os.Stdin, os.Stdout, os.Stderr
		if err := cmd.Run(); err != nil {
			return fmt.Errorf("claude setup-token: %w", err)
		}
	}

	fmt.Println()
	fmt.Printf("Step 2/2: paste the token at both prompts below (input is hidden). It is saved in your login Keychain as service %q, account %q.\n",
		claude.KeychainService, claude.KeychainAccount)
	if err := claude.StoreInKeychain(ctx, os.Stdin, os.Stdout, os.Stderr); err != nil {
		return err
	}
	if _, _, err := claude.LoadToken(ctx); err != nil {
		return fmt.Errorf("the stored token is not usable: %w", err)
	}
	fmt.Println("Token stored. Running Mosso servers pick it up on the next message; no restart needed.")
	fmt.Println("The token is still visible in this terminal's scrollback: clear it (Cmd-K in Terminal/iTerm).")
	return nil
}

// authGitHub reads a GitHub personal access token from the terminal,
// checks it with GitHub and only then stores it in the macOS Keychain, so a
// token GitHub rejects never replaces a working one.
func authGitHub(ctx context.Context) error {
	if runtime.GOOS != "darwin" {
		return fmt.Errorf("the macOS Keychain is not available on %s: export %s in the environment that starts Mosso", runtime.GOOS, github.EnvToken)
	}
	fmt.Println("Step 1/2: create a fine-grained personal access token. This link opens GitHub's form with")
	fmt.Println("Mosso's permissions preselected (Contents and Pull requests: Read and write; Metadata: Read)")
	fmt.Println("and a 90-day expiration:")
	fmt.Println("  " + github.NewTokenURL)
	fmt.Println("Under Repository access, choose only the repositories Mosso should work on, then generate the token.")
	fmt.Println("A fine-grained token reaches the repositories of one account or organization (its Resource owner).")
	fmt.Println("To work on repositories of several, create a classic token with only the repo scope instead:")
	fmt.Println("  " + github.NewClassicTokenURL)
	fmt.Println("(You can also paste the token into Connect GitHub in the Mosso web UI instead.)")
	fmt.Println()
	fmt.Printf("Step 2/2: paste the token below (input is hidden). Once GitHub accepts it, it is saved in your login Keychain as service %q, account %q.\n",
		keychain.Service, github.KeychainAccount)
	fmt.Print("Token: ")
	// The token is read without echo; it never reaches arguments or history.
	raw, err := term.ReadPassword(int(os.Stdin.Fd()))
	fmt.Println()
	if err != nil {
		return fmt.Errorf("read the token: %w", err)
	}
	user, err := saveCheckedGitHubToken(ctx, string(raw), github.NewClient, github.SaveToken)
	if err != nil {
		return err
	}
	fmt.Printf("Token stored for GitHub user %s. Running Mosso servers pick it up on the next request; no restart needed.\n", user.Login)
	return nil
}

// saveCheckedGitHubToken checks a pasted token with GitHub (it must
// authenticate, and a classic token must have the repo scope) and saves it
// only if it passes. On any failure the stored token is left as it was.
func saveCheckedGitHubToken(ctx context.Context, raw string, newClient func(github.Token) *github.Client,
	save func(context.Context, github.Token) error) (*github.User, error) {
	tok, err := github.ParseToken(raw)
	if err != nil {
		return nil, err
	}
	gh := newClient(tok)
	user, err := gh.User(ctx)
	if err != nil {
		return nil, fmt.Errorf("GitHub rejected the token, so it was not saved: %w", err)
	}
	if err := gh.CheckScopes(); err != nil {
		return nil, fmt.Errorf("the token was not saved: %w", err)
	}
	if err := save(ctx, tok); err != nil {
		return nil, fmt.Errorf("GitHub accepted the token, but it could not be saved: %w", err)
	}
	return user, nil
}
