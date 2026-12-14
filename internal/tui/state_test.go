package tui

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"

	tea "charm.land/bubbletea/v2"
	"github.com/charmbracelet/x/ansi"
	"github.com/koopycat/cf-redirect/internal/app"
	"github.com/koopycat/cf-redirect/internal/cloudflare"
	"github.com/koopycat/cf-redirect/internal/domain"
	"github.com/koopycat/cf-redirect/internal/planner"
)

func TestMutationAuthorityGuardsEveryBoundary(t *testing.T) {
	row := domain.Redirect{ID: "one", Source: "one.example", Target: "https://target.example", StatusCode: 301}
	for _, state := range []string{"initial", "partial", "refreshing", "failed", "blocked", "unresolved", "superseded"} {
		t.Run(state, func(t *testing.T) {
			m := readyModel(row)
			switch state {
			case "initial":
				m = newModel(nil, "account", "list")
			case "partial":
				m.ready = false
				m.loading = true
			case "refreshing":
				m.startLoad()
			case "failed":
				m.ready = false
				m.incomplete = true
				m.err = errors.New("late page failed")
				m = update(t, m, keyPress(' '))
			case "blocked":
				m.ready = false
				m.blocked = true
			case "unresolved":
				m.ready = false
				m.unresolved = true
			case "superseded":
				m.startLoad()
				old := m.generation
				m.startLoad()
				m = update(t, m, pageMsg{generation: old, page: cloudflare.ItemsPage{Items: []domain.Redirect{row}}})
			}
			m.configureHelp()
			if m.canMutate() {
				t.Fatal("unsafe snapshot has authority")
			}
			for _, r := range "aed" {
				got := update(t, m, keyPress(r))
				if got.mode != listMode || got.applying {
					t.Fatalf("%c opened action", r)
				}
			}
			m.source.SetValue("new.example")
			m.target.SetValue("https://target.example")
			m.mode = formMode
			m.makeFormPlan()
			if m.mode != listMode || !m.plan.Empty() {
				t.Fatal("created a plan without authority")
			}
			m.openPlan(planner.Plan{Changes: []planner.Change{{Kind: planner.Add, After: &row}}}, nil)
			if m.mode != listMode || !m.plan.Empty() {
				t.Fatal("opened plan without authority")
			}
			m.mode = planMode
			m.plan = planner.Plan{Changes: []planner.Change{{Kind: planner.Add, After: &row}}}
			got, cmd := m.Update(keyPress('y'))
			m = got.(model)
			if m.applying || cmd != nil || m.mode != listMode || !m.plan.Empty() {
				t.Fatal("confirmation bypassed authority")
			}
			if view := ansi.Strip(m.content()); strings.Contains(view, "a add") || strings.Contains(view, "e edit") || strings.Contains(view, "d delete") {
				t.Fatal("read-only help advertised mutation actions")
			}
		})
	}
}

func TestRefreshRetainsPreviousRowsUntilCompleteAndPreservesCurrentSelection(t *testing.T) {
	m := readyModel(
		domain.Redirect{ID: "one", Source: "match-one.example", Target: "https://target.example"},
		domain.Redirect{ID: "two", Source: "match-two.example", Target: "https://target.example"},
	)
	m.redirects.SetFilterText("match")
	m.redirects.Select(0)
	m.startLoad()
	m = update(t, m, pageMsg{generation: m.generation, page: cloudflare.ItemsPage{Items: []domain.Redirect{{ID: "new-one", Source: "match-one.example"}}, NextCursor: "next"}})
	if len(m.items) != 2 || m.items[0].ID != "one" || len(m.incoming) != 1 || m.canMutate() {
		t.Fatal("refresh replaced previous rows with partial scan")
	}
	// Navigation while the refresh is in flight must win over its starting row.
	m = update(t, m, keyPress('j'))
	if current, _ := m.current(); current.ID != "two" {
		t.Fatal("refresh disabled navigation")
	}
	m = update(t, m, completePage(m, []domain.Redirect{{ID: "new-two", Source: "match-two.example", Target: "https://changed.example"}}))
	current, ok := m.current()
	if !m.canMutate() || !ok || current.ID != "new-two" || m.redirects.FilterValue() != "match" {
		t.Fatalf("refresh failed source fallback/current selection: %#v ready=%v", current, m.canMutate())
	}
	if m.width != 80 || m.height != 24 {
		t.Fatal("refresh lost terminal size")
	}
}

func TestStaleLoadAndApplyMessagesCannotChangeCurrentState(t *testing.T) {
	m := readyModel(domain.Redirect{ID: "one", Source: "one"})
	m.startLoad()
	old := m.generation
	m.startLoad()
	for _, msg := range []pageMsg{{generation: old, err: errors.New("stale denial")}, {generation: old, page: cloudflare.ItemsPage{Items: []domain.Redirect{{ID: "stale"}}}}} {
		m = update(t, m, msg)
		if m.err != nil || len(m.items) != 1 || m.items[0].ID != "one" || !m.loading || m.ready {
			t.Fatal("stale load affected current scan")
		}
	}
	m.applyGeneration = 2
	m = update(t, m, appliedMsg{generation: 1, err: errors.New("stale apply failure")})
	if m.err != nil || m.generation != old+1 {
		t.Fatal("stale apply message started a reload")
	}
}

func TestApplyReportAuthorityAndStickyErrors(t *testing.T) {
	timeout := errors.New("submission outcome unknown")
	for _, test := range []struct {
		name       string
		report     app.Report
		unresolved bool
	}{
		{name: "revalidation before submission"},
		{name: "4xx without submission provenance", report: app.Report{Revalidated: true, Phases: []app.PhaseResult{{Err: &cloudflare.APIError{StatusCode: 400}}}}, unresolved: true},
		{name: "poll denial after submitted ID was lost", report: app.Report{Revalidated: true, Phases: []app.PhaseResult{{Err: &cloudflare.APIError{StatusCode: 403}}}}, unresolved: true},
		{name: "terminal failed operation", report: app.Report{Revalidated: true, Phases: []app.PhaseResult{{Operation: cloudflare.BulkOperation{ID: "op", Status: "failed"}, Err: timeout}}}},
		{name: "unknown submission", report: app.Report{Revalidated: true, Phases: []app.PhaseResult{{Err: timeout}}}, unresolved: true},
		{name: "pending operation", report: app.Report{Revalidated: true, Phases: []app.PhaseResult{{Operation: cloudflare.BulkOperation{ID: "op", Status: "running"}, Err: timeout}}}, unresolved: true},
		{name: "server error may submit", report: app.Report{Revalidated: true, Phases: []app.PhaseResult{{Err: &cloudflare.APIError{StatusCode: 503}}}}, unresolved: true},
		{name: "request timeout may submit", report: app.Report{Revalidated: true, Phases: []app.PhaseResult{{Err: &cloudflare.APIError{StatusCode: 408}}}}, unresolved: true},
	} {
		t.Run(test.name, func(t *testing.T) {
			m := readyModel(domain.Redirect{ID: "old", Source: "old"})
			m = update(t, m, appliedMsg{report: test.report, err: timeout})
			if !m.loading || m.canMutate() || m.unresolved != test.unresolved || len(m.lastReport.Phases) != len(test.report.Phases) {
				t.Fatal("failed apply lost report or authority state")
			}
			m = update(t, m, completePage(m, []domain.Redirect{{ID: "fresh", Source: "fresh"}}))
			if m.err != timeout {
				t.Fatal("successful refresh erased unread apply error")
			}
			m = update(t, m, keyPress(' '))
			if m.canMutate() == test.unresolved {
				t.Fatalf("refresh authority: unresolved=%v ready=%v", test.unresolved, m.canMutate())
			}
			// Even another full scan cannot resolve a potentially in-flight operation.
			m.startLoad()
			m = update(t, m, completePage(m, []domain.Redirect{{ID: "fresh", Source: "fresh"}}))
			if m.canMutate() == test.unresolved {
				t.Fatal("second scan erased unresolved operation")
			}
		})
	}
}

func TestApplyErrorSurvivesFailedRefreshAndBothNeedAcknowledgement(t *testing.T) {
	applyErr, loadErr := errors.New("original apply failure"), errors.New("later reload failed")
	m := readyModel(domain.Redirect{ID: "old", Source: "old"})
	m = update(t, m, appliedMsg{err: applyErr})
	m = update(t, m, pageMsg{generation: m.generation, err: loadErr})
	if m.err != applyErr || m.nextErr != loadErr || !strings.Contains(m.content(), applyErr.Error()) {
		t.Fatal("failed refresh overwrote unread apply error")
	}
	m = update(t, m, keyPress(' '))
	if m.err != loadErr || !strings.Contains(m.content(), loadErr.Error()) {
		t.Fatal("reload failure was lost on acknowledgement")
	}
	m = update(t, m, keyPress(' '))
	if m.err != nil || m.canMutate() || len(m.items) != 1 {
		t.Fatal("dismissing errors granted authority or lost browseable rows")
	}
}

func TestCursorHistoryRejectsPageBeforePublication(t *testing.T) {
	for _, cycle := range [][]string{{"A", "A"}, {"A", "B", "A"}} {
		t.Run(fmt.Sprint(cycle), func(t *testing.T) {
			m := newModel(nil, "account", "list")
			for i, next := range cycle {
				m = update(t, m, pageMsg{generation: m.generation, cursor: m.cursor, page: cloudflare.ItemsPage{Items: []domain.Redirect{{ID: fmt.Sprint(i)}}, NextCursor: next}})
			}
			if m.loading || m.ready || !m.incomplete || m.err == nil || len(m.items) != len(cycle)-1 {
				t.Fatalf("cursor cycle published invalid page: rows=%d err=%v", len(m.items), m.err)
			}
		})
	}
}

func TestCancelledApplyDoesNotStartReloadOrRestoreAuthority(t *testing.T) {
	m := readyModel()
	m.applying = true
	m = update(t, m, appliedMsg{err: context.Canceled})
	if !m.interrupted || m.ready || m.loading || m.canMutate() {
		t.Fatal("cancelled apply resumed normal editor")
	}
	_, cmd := m.Update(tea.KeyPressMsg{Code: tea.KeyEscape})
	if cmd == nil {
		t.Fatal("escape did not exit interrupted state")
	}
}
