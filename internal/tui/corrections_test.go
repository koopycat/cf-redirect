package tui

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	"charm.land/bubbles/v2/key"
	"charm.land/bubbles/v2/list"
	tea "charm.land/bubbletea/v2"
	"github.com/charmbracelet/x/ansi"
	"github.com/koopycat/cf-redirect/internal/cloudflare"
	"github.com/koopycat/cf-redirect/internal/domain"
)

func TestQuitIgnoresCancelledHTTPResult(t *testing.T) {
	m := newModel(nil, "account", "list")
	defer m.cancel()
	m = update(t, m, keyPress('q'))
	// The HTTP command can deliver its cancellation error before tea.Quit is
	// processed. It must not replace the last graceful frame with an error.
	m = update(t, m, pageMsg{generation: m.generation, cursor: m.cursor, err: context.Canceled})
	if m.err != nil || m.incomplete {
		t.Fatal("normal quit rendered a cancelled-HTTP error")
	}
}

func TestRunGracefulQuitLifecycle(t *testing.T) {
	for _, phase := range []string{"initial", "refresh", "complete", "interrupted-apply"} {
		t.Run(phase, func(t *testing.T) {
			entered, cancelled := make(chan struct{}), make(chan struct{})
			var reads atomic.Int32
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				switch {
				case r.Method == http.MethodPost:
					fmt.Fprint(w, `{"success":true,"result":{"operation_id":"op-1"}}`)
					return
				case strings.Contains(r.URL.Path, "bulk_operations"):
					// Exercise the real executor's interruptible poll.
				default:
					n := reads.Add(1)
					if phase != "initial" && (phase != "refresh" || n == 1) {
						servePage(t, w, "previous", "")
						return
					}
				}
				close(entered)
				<-r.Context().Done()
				close(cancelled)
			}))
			defer server.Close()
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			h := startProgram(t, ctx, &cloudflare.Client{BaseURL: server.URL, HTTPClient: server.Client()})
			switch phase {
			case "refresh", "complete", "interrupted-apply":
				h.await(func(m model) bool { return m.canMutate() })
			}
			switch phase {
			case "refresh":
				h.p.Send(keyPress('r'))
			case "interrupted-apply":
				h.p.Send(keyPress('a'))
				h.p.Send(tea.PasteMsg{Content: "https://new.example"})
				h.p.Send(tea.KeyPressMsg{Code: tea.KeyEnter})
				h.p.Send(tea.PasteMsg{Content: "https://target.example"})
				h.p.Send(tea.KeyPressMsg{Code: tea.KeyEnter})
				h.p.Send(keyPress('y'))
			}
			if phase != "complete" {
				waitBarrier(t, entered)
			}
			if phase == "interrupted-apply" {
				h.p.Send(keyPress('q'))
				waitBarrier(t, cancelled)
				h.await(func(m model) bool { return m.interrupted })
			}
			h.p.Send(keyPress('q'))
			if phase == "initial" || phase == "refresh" {
				waitBarrier(t, cancelled)
			}
			waitBarrier(t, h.done)
			if h.err != nil {
				t.Fatalf("normal q during %s returned %v", phase, h.err)
			}
		})
	}
}

func TestActualProgramPartialLiteralData(t *testing.T) {
	for _, refresh := range []bool{false, true} {
		t.Run(fmt.Sprintf("refresh=%v", refresh), func(t *testing.T) {
			entered, release := make(chan struct{}), make(chan struct{})
			var reads atomic.Int32
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				n := reads.Add(1)
				if n == 1 || refresh && n == 2 {
					next := "later"
					if refresh && n == 1 {
						next = ""
					}
					fmt.Fprintf(w, `{"success":true,"result":[{"id":"literal","comment":"Nothing matched / No redirects.","redirect":{"source_url":"https://s.example","target_url":"https://t.example","status_code":301}}],"result_info":{"cursors":{"after":%q}}}`, next)
					return
				}
				close(entered)
				select {
				case <-release:
					servePage(t, w, "", "")
				case <-r.Context().Done():
				}
			}))
			defer server.Close()
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			h := startProgram(t, ctx, &cloudflare.Client{BaseURL: server.URL, HTTPClient: server.Client()})
			if refresh {
				h.await(func(m model) bool { return m.canMutate() })
				h.p.Send(keyPress('r'))
			}
			waitBarrier(t, entered)
			h.p.Send(tea.WindowSizeMsg{Width: 180, Height: 24})
			assertLiteral := func(m model, query string) {
				t.Helper()
				view := ansi.Strip(m.content())
				if !strings.Contains(view, "Nothing matched / No redirects.") {
					t.Errorf("literal remote comment was rewritten:\n%s", view)
				}
				if query != "" && !strings.Contains(view, "Search: "+query) {
					t.Errorf("literal search input was rewritten:\n%s", view)
				}
			}
			assertLiteral(h.probe(), "")
			h.p.Send(keyPress('/'))
			query := "Nothing matched No redirects."
			h.p.Send(tea.PasteMsg{Content: query})
			m := h.await(func(m model) bool { return m.redirects.FilterValue() == query && len(m.redirects.VisibleItems()) == 1 })
			assertLiteral(m, query)
			// Genuine zero matches retain an explicit loaded/previous scope;
			// Bubbles' own status labels must not require rewriting user data.
			h.p.Send(tea.KeyPressMsg{Code: tea.KeyEscape})
			h.p.Send(keyPress('/'))
			h.p.Send(tea.PasteMsg{Content: "absent"})
			m = h.await(func(m model) bool {
				return m.redirects.FilterValue() == "absent" && len(m.redirects.VisibleItems()) == 0
			})
			view := ansi.Strip(m.content())
			scope := "Search covers loaded rows only"
			if refresh {
				scope = "Browsing 1 previous rows"
			}
			if !strings.Contains(view, scope) || !strings.Contains(view, "Nothing matched") {
				t.Errorf("partial no-match scope missing:\n%s", view)
			}
			close(release)
			h.await(func(m model) bool { return !m.loading })
		})
	}
}

func filterAcceptKeys() []struct {
	name string
	msg  tea.KeyPressMsg
} {
	return []struct {
		name string
		msg  tea.KeyPressMsg
	}{
		{"enter", tea.KeyPressMsg{Code: tea.KeyEnter}},
		{"tab", tea.KeyPressMsg{Code: tea.KeyTab}},
		{"shift+tab", tea.KeyPressMsg{Code: tea.KeyTab, Mod: tea.ModShift}},
		{"up", tea.KeyPressMsg{Code: tea.KeyUp}},
		{"down", tea.KeyPressMsg{Code: tea.KeyDown}},
		{"ctrl+k", tea.KeyPressMsg{Code: 'k', Mod: tea.ModCtrl}},
		{"ctrl+j", tea.KeyPressMsg{Code: 'j', Mod: tea.ModCtrl}},
	}
}

func TestAcceptKeysPreserveQueryDuringRecompute(t *testing.T) {
	for _, binding := range filterAcceptKeys() {
		t.Run(binding.name, func(t *testing.T) {
			rows := []domain.Redirect{{ID: "needle", Source: "https://needle.example"}}
			m := readyModel(rows...)
			defer m.cancel()
			m.redirects.SetFilterText("needle")
			m.redirects.SetFilterState(list.Filtering)
			m.redirects.FilterInput.SetCursor(3)
			cmd := m.setDisplay(rows, redirectItems(rows))
			if len(m.redirects.VisibleItems()) != 0 || cmd == nil {
				t.Fatal("fixture did not leave a pending filter with empty results")
			}
			m = update(t, m, binding.msg)
			if m.redirects.FilterValue() != "needle" || m.redirects.SettingFilter() || m.redirects.FilterInput.Focused() || m.redirects.FilterInput.Position() != 3 {
				t.Fatal("acceptance changed the pending query/caret or failed to blur")
			}
			m = drainFilterCommands(m, cmd)
			if current, ok := m.current(); !ok || current.ID != "needle" || !m.redirects.IsFiltered() {
				t.Fatal("in-flight recompute lost its query or selection")
			}
			assertPagination(t, m, 1)
		})
	}
}

func TestActualProgramLaterPageMatchAllAcceptKeys(t *testing.T) {
	for _, binding := range filterAcceptKeys() {
		t.Run(binding.name, func(t *testing.T) {
			entered, release := make(chan struct{}), make(chan struct{})
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Query().Get("cursor") == "" {
					servePage(t, w, "first", "later")
					return
				}
				close(entered)
				select {
				case <-release:
					servePage(t, w, "zzneedle", "")
				case <-r.Context().Done():
				}
			}))
			defer server.Close()
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			h := startProgram(t, ctx, &cloudflare.Client{BaseURL: server.URL, HTTPClient: server.Client()})
			waitBarrier(t, entered)
			h.p.Send(keyPress('/'))
			h.p.Send(tea.PasteMsg{Content: "zzneedle"})
			before := h.await(func(m model) bool {
				return m.redirects.FilterValue() == "zzneedle" && len(m.redirects.VisibleItems()) == 0
			})
			if !key.Matches(binding.msg, before.redirects.KeyMap.AcceptWhileFiltering) {
				t.Fatal("fixture key is not an enabled Bubbles acceptance binding")
			}
			if !before.redirects.FilterInput.Focused() || before.redirects.FilterInput.Position() != len("zzneedle") {
				t.Fatal("search lost focus/caret before acceptance")
			}
			h.p.Send(binding.msg)
			after := h.probe()
			if after.redirects.FilterValue() != "zzneedle" || !after.redirects.IsFiltered() || after.redirects.SettingFilter() || after.queryRevision != before.queryRevision {
				t.Fatalf("%s erased or changed zero-match partial query: query=%q state=%v", binding.name, after.redirects.FilterValue(), after.redirects.FilterState())
			}
			if after.redirects.FilterInput.Focused() || after.redirects.FilterInput.Position() != before.redirects.FilterInput.Position() {
				t.Fatal("acceptance failed to blur/preserve caret")
			}
			close(release)
			final := h.await(func(m model) bool { return !m.loading && len(m.redirects.VisibleItems()) == 1 })
			if current, ok := final.current(); !ok || current.ID != "zzneedle" || final.redirects.FilterValue() != "zzneedle" {
				t.Fatal("later matching page did not satisfy retained query")
			}
			assertPagination(t, final, 1)
		})
	}
}
