package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/zalando/go-keyring"

	"github.com/koopycat/cf-redirect/internal/auth"
	"github.com/koopycat/cf-redirect/internal/config"
	"github.com/koopycat/cf-redirect/internal/domain"
	"github.com/koopycat/cf-redirect/internal/planner"
	"github.com/koopycat/cf-redirect/internal/textsafe"
	"github.com/koopycat/cf-redirect/internal/version"
	"github.com/spf13/cobra"
)

func TestRenderPlanIncludesDeterministicMarkersAndCounts(t *testing.T) {
	old := domain.Redirect{ID: "one", Source: "https://old.example", Target: "https://before.example", StatusCode: 301}
	updated := old
	updated.Target = "https://after.example"
	added := domain.New("https://add.example", "https://target.example")
	plan := planner.Plan{
		Changes: []planner.Change{
			{Kind: planner.Add, After: &added},
			{Kind: planner.Update, Before: &old, After: &updated},
			{Kind: planner.Delete, Before: &old},
		},
		SkippedExisting: 2,
	}
	var output bytes.Buffer
	if err := renderPlan(&output, plan); err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"Plan: 1 add, 1 update, 1 delete, 2 skipped existing", "+ https://add.example", "~ https://old.example -> https://before.example => https://old.example -> https://after.example", "- https://old.example"} {
		if !strings.Contains(output.String(), want) {
			t.Fatalf("plan output %q does not contain %q", output.String(), want)
		}
	}
}

func TestRenderPlanShowsPreserveQueryStringChange(t *testing.T) {
	before := domain.Redirect{ID: "one", Source: "https://source.example", Target: "https://target.example", StatusCode: 301}
	after := before
	after.PreserveQueryString = true
	plan := planner.Plan{Changes: []planner.Change{{Kind: planner.Update, Before: &before, After: &after}}}
	var output bytes.Buffer
	if err := renderPlan(&output, plan); err != nil {
		t.Fatal(err)
	}
	if want := "[preserve query string: false => true]"; !strings.Contains(output.String(), want) {
		t.Fatalf("plan output %q does not contain %q", output.String(), want)
	}
}

func TestRenderPlanShowsAllSkippedImport(t *testing.T) {
	plan := planner.Plan{SkippedExisting: 3}
	if !plan.Empty() {
		t.Fatal("reporting skipped rows must not make a plan actionable")
	}
	var output bytes.Buffer
	if err := renderPlan(&output, plan); err != nil {
		t.Fatal(err)
	}
	if got, want := output.String(), "Plan: 0 add, 0 update, 0 delete, 3 skipped existing\n"; got != want {
		t.Fatalf("output = %q, want %q", got, want)
	}
}

func TestRenderPlanOmitsSkippedCountWhenZero(t *testing.T) {
	var output bytes.Buffer
	if err := renderPlan(&output, planner.Plan{}); err != nil {
		t.Fatal(err)
	}
	if got, want := output.String(), "Plan: 0 add, 0 update, 0 delete\n"; got != want {
		t.Fatalf("output = %q, want %q", got, want)
	}
}

type failingWriter struct{}

func (failingWriter) Write([]byte) (int, error) { return 0, errors.New("write failed") }

// A failing output must never let a mutation proceed without a visible plan.
func TestRenderPlanFailsOnWriterError(t *testing.T) {
	added := domain.New("https://add.example", "https://target.example")
	plan := planner.Plan{Changes: []planner.Change{{Kind: planner.Add, After: &added}}}
	if err := renderPlan(failingWriter{}, plan); err == nil {
		t.Fatal("renderPlan must report a failing output writer")
	}
}

// Non-terminal stdin must trigger a clear error instead of a hidden prompt.
func TestReadPasswordInteractiveRequiresTTY(t *testing.T) {
	cmd := &cobra.Command{}
	cmd.SetIn(strings.NewReader("not-a-tty\n"))
	cmd.SetOut(io.Discard)
	cmd.SetErr(io.Discard)
	if _, err := readPasswordInteractive(cmd, "Cloudflare API token: "); err == nil {
		t.Fatal("readPasswordInteractive must fail when stdin is not a terminal")
	}
}

func TestFindSourceRequiresExactMatchAndID(t *testing.T) {
	items := []domain.Redirect{{ID: "id-1", Source: "https://example.com/a", Target: "https://target.example", StatusCode: 301}}
	item, err := findSource(items, "https://example.com/a")
	if err != nil || item.ID != "id-1" {
		t.Fatalf("findSource() = %#v, %v", item, err)
	}
	if _, err := findSource(items, "https://example.com"); err == nil {
		t.Fatal("partial source must not resolve")
	}
}

func TestRenderPlanSanitizesRemoteText(t *testing.T) {
	item := domain.New("source\x1b[2J", "target\x07")
	plan := planner.Plan{Changes: []planner.Change{{Kind: planner.Add, After: &item}}}
	var output bytes.Buffer
	if err := renderPlan(&output, plan); err != nil {
		t.Fatal(err)
	}
	if strings.ContainsRune(output.String(), '\x1b') || strings.ContainsRune(output.String(), '\x07') {
		t.Fatalf("plan output retained control characters: %q", output.String())
	}
}

func TestTerminalCommentSanitization(t *testing.T) {
	if got := textsafe.StripControls("normal\x1b[31mred\x07\nline"); got != "normal[31mredline" {
		t.Fatalf("StripControls() = %q", got)
	}
	items := []domain.Redirect{{Source: "example.com\x1b[2J", Target: "https://target.example\x07", StatusCode: 301, Comment: "unsafe\x1b[2Jcomment"}}
	for _, format := range []string{"table", "json", "csv"} {
		var output bytes.Buffer
		if err := renderRedirects(&output, items, format); err != nil {
			t.Fatal(err)
		}
		if strings.ContainsRune(output.String(), '\x1b') {
			t.Fatalf("%s output retained escape: %q", format, output.String())
		}
	}
}

func TestClearCommandRequiresNoArgumentsAndHasMutationGuards(t *testing.T) {
	root := NewRootCmd()
	clear, _, err := root.Find([]string{"clear"})
	if err != nil {
		t.Fatal(err)
	}
	if clear.Args == nil || clear.Args(clear, []string{"unexpected"}) == nil {
		t.Fatal("clear must reject positional arguments")
	}
	for _, name := range []string{"dry-run", "yes"} {
		if clear.Flags().Lookup(name) == nil {
			t.Fatalf("clear is missing --%s", name)
		}
	}
}

func TestEditAllCommandRequiresOptionAndHasMutationGuards(t *testing.T) {
	root := NewRootCmd()
	editAll, _, err := root.Find([]string{"edit-all"})
	if err != nil {
		t.Fatal(err)
	}
	if editAll.Args == nil || editAll.Args(editAll, []string{"unexpected"}) == nil {
		t.Fatal("edit-all must reject positional arguments")
	}
	for _, name := range []string{"preserve-query-string", "dry-run", "yes"} {
		if editAll.Flags().Lookup(name) == nil {
			t.Fatalf("edit-all is missing --%s", name)
		}
	}
	if err := editAll.RunE(editAll, nil); err == nil || !strings.Contains(err.Error(), "requires --preserve-query-string") {
		t.Fatalf("missing option error = %v", err)
	}
	if err := editAll.Flags().Set("preserve-query-string", "false"); err != nil {
		t.Fatal(err)
	}
	if !editAll.Flags().Changed("preserve-query-string") {
		t.Fatal("explicit false must count as a provided option")
	}
	if got, err := editAll.Flags().GetBool("preserve-query-string"); err != nil || got {
		t.Fatalf("preserve-query-string = %v, %v; want false", got, err)
	}
}

func TestLinuxKeyringHelpExplainsHeadlessSetupAndEnvironmentFallback(t *testing.T) {
	failure := fmt.Errorf("%w: Secret Service is not installed", auth.ErrKeyringUnavailable)
	got := keyringErrorHelpForOS(failure, "linux").Error()
	for _, want := range []string{
		"sudo apt install dbus-user-session gnome-keyring",
		"CLOUDFLARE_API_TOKEN",
		"docs/authentication.md#headless-linux-and-wsl",
	} {
		if !strings.Contains(got, want) {
			t.Fatalf("error %q does not contain %q", got, want)
		}
	}
}

func TestKeyringHelpLeavesNonKeyringErrorsUnchanged(t *testing.T) {
	failure := errors.New("token is too large")
	if got := keyringErrorHelpForOS(failure, "linux"); got != failure {
		t.Fatalf("keyringErrorHelpForOS() = %v, want original error", got)
	}
}

func TestConfigSetPersistsAccountWithoutListForRuntimeSelection(t *testing.T) {
	configHome := t.TempDir()
	t.Setenv("HOME", configHome)
	t.Setenv("XDG_CONFIG_HOME", configHome)
	t.Setenv(config.AccountIDEnv, "")
	t.Setenv(config.ListIDEnv, "")

	root := NewRootCmd()
	root.SetArgs([]string{"--account-id", " account-only ", "config", "set"})
	var output bytes.Buffer
	root.SetOut(&output)
	root.SetErr(&output)
	if err := root.Execute(); err != nil {
		t.Fatal(err)
	}

	path, err := config.Path()
	if err != nil {
		t.Fatal(err)
	}
	saved, err := config.Load(path)
	if err != nil {
		t.Fatal(err)
	}
	if saved != (config.Config{AccountID: "account-only"}) {
		t.Fatalf("saved config = %#v", saved)
	}

	resolved, err := config.Resolve("", " runtime-list ")
	if err != nil {
		t.Fatal(err)
	}
	if resolved != (config.Config{AccountID: "account-only", ListID: "runtime-list"}) {
		t.Fatalf("resolved config = %#v", resolved)
	}
	if _, err := config.Resolve("", ""); err == nil || !strings.Contains(err.Error(), "list ID is required") {
		t.Fatalf("missing runtime list error = %v", err)
	}
}

func TestConfigSetRequiresAccountAndAcceptsBothIDs(t *testing.T) {
	configHome := t.TempDir()
	t.Setenv("HOME", configHome)
	t.Setenv("XDG_CONFIG_HOME", configHome)

	missingAccount := NewRootCmd()
	missingAccount.SetArgs([]string{"--list-id", "list", "config", "set"})
	if err := missingAccount.Execute(); err == nil || !strings.Contains(err.Error(), "requires --account-id") {
		t.Fatalf("missing account error = %v", err)
	}

	root := NewRootCmd()
	root.SetArgs([]string{"--account-id", " account ", "--list-id", " list ", "config", "set"})
	if err := root.Execute(); err != nil {
		t.Fatal(err)
	}
	path, err := config.Path()
	if err != nil {
		t.Fatal(err)
	}
	saved, err := config.Load(path)
	if err != nil || saved != (config.Config{AccountID: "account", ListID: "list"}) {
		t.Fatalf("saved config = %#v, %v", saved, err)
	}
}

func TestLogoutUsesAccountFlagWithoutListIDOrPersistedConfig(t *testing.T) {
	t.Setenv("CLOUDFLARE_LIST_ID", "")
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	keyring.MockInit()
	if err := keyring.Set(auth.KeyringService, auth.KeyringUser+":review-account", "account-token"); err != nil {
		t.Fatal(err)
	}

	root := NewRootCmd()
	root.SetArgs([]string{"--account-id", "review-account", "logout"})
	var output bytes.Buffer
	root.SetOut(&output)
	root.SetErr(&output)
	if err := root.Execute(); err != nil {
		t.Fatal(err)
	}
	if got, err := keyring.Get(auth.KeyringService, auth.KeyringUser+":review-account"); !errors.Is(err, keyring.ErrNotFound) || got != "" {
		t.Fatalf("account token still exists: %q, %v", got, err)
	}
	if got, want := output.String(), "Stored API token removed.\n"; got != want {
		t.Fatalf("output = %q, want %q", got, want)
	}
}

func TestRootVersionFlag(t *testing.T) {
	root := NewRootCmd()
	root.SetArgs([]string{"--version"})
	var output bytes.Buffer
	root.SetOut(&output)
	root.SetErr(&output)
	if err := root.Execute(); err != nil {
		t.Fatal(err)
	}
	if got, want := output.String(), "cf-redirect version "+version.String()+"\n"; got != want {
		t.Fatalf("output = %q, want %q", got, want)
	}
}

func TestWriteCSVFileCreatesAndAtomicallyReplacesExport(t *testing.T) {
	path := filepath.Join(t.TempDir(), "redirects.csv")
	items := []domain.Redirect{domain.New("example.com/old/", "https://www.example.com/new/")}
	if err := writeCSVFile(path, items); err != nil {
		t.Fatal(err)
	}
	if got, err := os.ReadFile(path); err != nil {
		t.Fatal(err)
	} else if want := "source,target\nexample.com/old/,https://www.example.com/new/\n"; string(got) != want {
		t.Fatalf("file = %q, want %q", got, want)
	}

	replacement := []domain.Redirect{domain.New("example.com/next/", "https://www.example.com/final/")}
	if err := writeCSVFile(path, replacement); err != nil {
		t.Fatal(err)
	}
	if got, err := os.ReadFile(path); err != nil {
		t.Fatal(err)
	} else if strings.Contains(string(got), "old") || !strings.Contains(string(got), "next") {
		t.Fatalf("file was not replaced cleanly: %q", got)
	}
}

func TestProgressDisplayWritesStableUpdatesForNonTerminalOutput(t *testing.T) {
	var output bytes.Buffer
	progress := newProgressDisplay(&output, false, 0)
	progress.Start("Starting apply…")
	progress.Update("create phase: adding batch 4/10 (500 item(s))…")
	progress.Update("create phase: Cloudflare rate limit reached; retrying batch 5/10 in 30s…")
	progress.Stop()

	got := output.String()
	for _, want := range []string{"Starting apply…\n", "batch 4/10", "rate limit reached"} {
		if !strings.Contains(got, want) {
			t.Fatalf("progress output %q does not contain %q", got, want)
		}
	}
	if strings.Contains(got, "\r") || strings.Contains(got, "\x1b") {
		t.Fatalf("non-terminal progress contains control sequences: %q", got)
	}
}

func TestProgressDisplayAnimatesAndClearsInteractiveLine(t *testing.T) {
	var output bytes.Buffer
	progress := newProgressDisplay(&output, true, 80)
	progress.Start("create phase: adding batch 4/10 (500 item(s))…")
	progress.Update("create phase: waiting for operation op-123…")
	progress.Stop()

	got := output.String()
	if !strings.Contains(got, "\r\x1b[2K") || !strings.Contains(got, "waiting for operation") {
		t.Fatalf("interactive progress output = %q", got)
	}
}

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

// Route production command requests to a synthetic server, never Cloudflare.
func routeCloudflareRequests(t *testing.T, handler http.Handler) {
	t.Helper()
	server := httptest.NewServer(handler)
	t.Cleanup(server.Close)
	base, err := url.Parse(server.URL)
	if err != nil {
		t.Fatal(err)
	}
	transport := server.Client().Transport
	original := http.DefaultTransport
	http.DefaultTransport = roundTripFunc(func(r *http.Request) (*http.Response, error) {
		if r.URL.Host != "api.cloudflare.com" {
			return nil, fmt.Errorf("unexpected host %q", r.URL.Host)
		}
		cloned := r.Clone(r.Context())
		cloned.URL.Scheme = base.Scheme
		cloned.URL.Host = base.Host
		return transport.RoundTrip(cloned)
	})
	t.Cleanup(func() { http.DefaultTransport = original })
}

func TestLoginVerifiesOnlyFirstConfiguredListPageBeforeStoringToken(t *testing.T) {
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	keyring.MockInit()
	var requests atomic.Int32
	routeCloudflareRequests(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests.Add(1)
		if r.Method != http.MethodGet || r.URL.Path != "/client/v4/accounts/login-account/rules/lists/login-list/items" || r.URL.Query().Get("per_page") != "500" || r.Header.Get("Authorization") != "Bearer synthetic-login-token" {
			t.Errorf("unexpected login verification request: %s %s", r.Method, r.URL)
		}
		page := 1
		if cursor := r.URL.Query().Get("cursor"); cursor != "" {
			var err error
			page, err = strconv.Atoi(cursor)
			if err != nil || page < 2 || page > 20 {
				t.Errorf("unexpected cursor %q", cursor)
				http.Error(w, "invalid cursor", http.StatusBadRequest)
				return
			}
		}
		items := make([]map[string]any, 500)
		for i := range items {
			items[i] = map[string]any{"id": fmt.Sprintf("id-%d-%d", page, i), "redirect": map[string]any{
				"source_url": fmt.Sprintf("https://source.example/%d/%d", page, i), "target_url": "https://target.example", "status_code": 301,
			}}
		}
		next := ""
		if page < 20 {
			next = strconv.Itoa(page + 1)
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"success": true, "result": items, "result_info": map[string]any{"cursors": map[string]any{"after": next}}})
	}))

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	root := NewRootCmd()
	root.SetContext(ctx)
	root.SetArgs([]string{"--account-id", "login-account", "--list-id", "login-list", "login", "--token-stdin"})
	root.SetIn(strings.NewReader("synthetic-login-token\n"))
	var output bytes.Buffer
	root.SetOut(&output)
	root.SetErr(&output)
	if err := root.Execute(); err != nil {
		t.Fatal(err)
	}
	if requests.Load() != 1 {
		t.Fatalf("login verification requests = %d, want 1", requests.Load())
	}
	if got, err := keyring.Get(auth.KeyringService, auth.KeyringUser+":login-account"); err != nil || got != "synthetic-login-token" {
		t.Fatal("verified token was not stored in the account keychain entry")
	}
	if strings.Contains(output.String(), "synthetic-login-token") {
		t.Fatal("login printed the API token")
	}
	t.Logf("login verification fetched %d page of 500 items before storing the token, despite a next cursor", requests.Load())
}

func TestLoginAcceptsEmptyListButDoesNotStoreUnverifiedTokens(t *testing.T) {
	for _, tc := range []struct {
		name   string
		status int
		body   string
		ok     bool
	}{
		{name: "empty list", status: http.StatusOK, body: `{"success":true,"result":[]}`, ok: true},
		{name: "missing result", status: http.StatusOK, body: `{"success":true}`},
		{name: "null result", status: http.StatusOK, body: `{"success":true,"result":null}`},
		{name: "denied access", status: http.StatusForbidden, body: `{"success":false,"errors":[{"message":"denied"}]}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv("XDG_CONFIG_HOME", t.TempDir())
			keyring.MockInit()
			user := auth.KeyringUser + ":login-account"
			if err := keyring.Set(auth.KeyringService, user, "previous-synthetic-token"); err != nil {
				t.Fatal(err)
			}
			var requests atomic.Int32
			routeCloudflareRequests(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				requests.Add(1)
				if r.URL.Path != "/client/v4/accounts/login-account/rules/lists/login-list/items" || r.URL.Query().Has("cursor") {
					t.Errorf("unexpected login verification scope: %s", r.URL)
				}
				w.WriteHeader(tc.status)
				_, _ = io.WriteString(w, tc.body)
			}))
			root := NewRootCmd()
			root.SetArgs([]string{"--account-id", "login-account", "--list-id", "login-list", "auth", "login", "--token-stdin"})
			root.SetIn(strings.NewReader("new-synthetic-token\n"))
			var output bytes.Buffer
			root.SetOut(&output)
			root.SetErr(&output)
			err := root.Execute()
			if (err == nil) != tc.ok || requests.Load() != 1 {
				t.Fatalf("login error = %v, requests %d", err, requests.Load())
			}
			want := "previous-synthetic-token"
			if tc.ok {
				want = "new-synthetic-token"
			}
			if got, getErr := keyring.Get(auth.KeyringService, user); getErr != nil || got != want {
				t.Fatal("login overwrote the prior keychain token without successful verification")
			}
			if strings.Contains(output.String(), "synthetic-token") || (err != nil && strings.Contains(err.Error(), "synthetic-token")) {
				t.Fatal("login exposed an API token")
			}
		})
	}
}

func TestReadCommandsPublishNothingWhenLaterPageFails(t *testing.T) {
	for _, command := range []string{"list", "search", "export stdout", "export file"} {
		t.Run(command, func(t *testing.T) {
			t.Setenv("XDG_CONFIG_HOME", t.TempDir())
			t.Setenv(auth.TokenEnv, "synthetic-read-token")
			var requests atomic.Int32
			routeCloudflareRequests(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				requests.Add(1)
				if r.URL.Path != "/client/v4/accounts/read-account/rules/lists/read-list/items" {
					t.Errorf("unexpected read scope: %s", r.URL)
				}
				if r.URL.Query().Get("cursor") == "" {
					_, _ = io.WriteString(w, `{"success":true,"result":[{"id":"one","redirect":{"source_url":"https://source.example","target_url":"https://target.example","status_code":301}}],"result_info":{"cursors":{"after":"next"}}}`)
					return
				}
				_, _ = io.WriteString(w, `{"success":true,"result":null}`)
			}))
			path := filepath.Join(t.TempDir(), "existing.csv")
			const previous = "previous export must survive\n"
			if err := os.WriteFile(path, []byte(previous), 0o600); err != nil {
				t.Fatal(err)
			}
			args := []string{"--account-id", "read-account", "--list-id", "read-list"}
			switch command {
			case "list":
				args = append(args, "list", "--format", "json")
			case "search":
				args = append(args, "search", "source", "--format", "csv")
			case "export stdout":
				args = append(args, "export", "-")
			case "export file":
				args = append(args, "export", path)
			}
			root := NewRootCmd()
			root.SetArgs(args)
			var output bytes.Buffer
			root.SetOut(&output)
			root.SetErr(&output)
			err := root.Execute()
			if err == nil || !strings.Contains(err.Error(), "request 2:") || requests.Load() != 2 || output.Len() != 0 {
				t.Fatalf("failed read output %q, error %v, requests %d", output.String(), err, requests.Load())
			}
			if got, readErr := os.ReadFile(path); readErr != nil || string(got) != previous {
				t.Fatalf("failed read replaced an existing export: %q, %v", got, readErr)
			}
		})
	}
}

func TestRootIncludesRequiredCommands(t *testing.T) {
	root := NewRootCmd()
	for _, name := range []string{"list", "search", "export", "add", "edit", "edit-all", "delete", "clear", "import", "config", "auth", "login", "logout", "status", "tui"} {
		if _, _, err := root.Find([]string{name}); err != nil {
			t.Fatalf("command %q is missing: %v", name, err)
		}
	}
}
