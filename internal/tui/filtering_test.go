package tui

import (
	"fmt"
	"testing"

	"charm.land/bubbles/v2/list"
	tea "charm.land/bubbletea/v2"
	"github.com/koopycat/cf-redirect/internal/domain"
)

func taggedFilter(m *model, query string) tea.Cmd {
	m.queryRevision++
	m.redirects.FilterInput.SetValue(query)
	return tagFilterCommand(m.redirects.SetItems(m.redirects.Items()), m.dataRevision, m.queryRevision)
}

func TestFilterRejectsStaleQueryDataAndUntaggedResults(t *testing.T) {
	m := readyModel(domain.Redirect{ID: "one", Source: "one.example"}, domain.Redirect{ID: "two", Source: "two.example"})
	m.redirects.SetFilterState(list.Filtering)
	oldQuery := taggedFilter(&m, "one")
	newQuery := taggedFilter(&m, "two")
	m = drainFilterCommands(m, newQuery)
	if current, ok := m.current(); !ok || current.ID != "two" {
		t.Fatal("current query did not match")
	}
	m = drainFilterCommands(m, oldQuery)
	if current, _ := m.current(); current.ID != "two" {
		t.Fatal("old query result replaced current result")
	}
	oldData := m.setDisplay([]domain.Redirect{{ID: "stale", Source: "two-stale.example"}}, redirectItems([]domain.Redirect{{ID: "stale", Source: "two-stale.example"}}))
	newRows := []domain.Redirect{{ID: "fresh", Source: "two-fresh.example"}}
	newData := m.setDisplay(newRows, redirectItems(newRows))
	m = drainFilterCommands(m, newData)
	m = drainFilterCommands(m, oldData)
	stale := oldQuery().(filterMsg)
	m = update(t, m, stale.matches)
	if current, ok := m.current(); !ok || current.ID != "fresh" {
		t.Fatalf("old dataset or untagged result accepted: %#v", current)
	}
}

func TestNestedBatchCommandsKeepOriginalFilterRevisions(t *testing.T) {
	m := readyModel(domain.Redirect{ID: "one", Source: "one.example"}, domain.Redirect{ID: "two", Source: "two.example"})
	m.redirects.SetFilterState(list.Filtering)
	m.redirects.FilterInput.SetValue("one")
	raw := m.redirects.SetItems(m.redirects.Items())
	nested := tea.Batch(func() tea.Msg { return tea.BatchMsg{tea.Batch(raw, func() tea.Msg { return nil })} })
	wrapped := tagFilterCommand(nested, m.dataRevision, m.queryRevision)
	// The outer batch executes now; its nested filter may run after a new query.
	batch := wrapped().(tea.BatchMsg)
	latest := taggedFilter(&m, "two")
	m = drainFilterCommands(m, latest)
	for _, cmd := range batch {
		m = drainFilterCommands(m, cmd)
	}
	if current, _ := m.current(); current.ID != "two" {
		t.Fatal("nested BatchMsg lost revision tagging")
	}
}

func TestPageAndRefreshKeepFilterFocusCaretAndPagination(t *testing.T) {
	for _, refresh := range []bool{false, true} {
		t.Run(fmt.Sprintf("refresh=%v", refresh), func(t *testing.T) {
			rows := benchmarkRedirects(500)
			m := readyModel(rows...)
			m.redirects.SetFilterText("source")
			m.redirects.SetFilterState(list.Filtering)
			m.redirects.FilterInput.SetCursor(3)
			m.redirects.Select(12)
			m.startLoad()
			if !refresh {
				m.refreshing = false
			}
			next := benchmarkRedirects(1000)
			m = update(t, m, completePage(m, next))
			if !m.redirects.SettingFilter() || !m.redirects.FilterInput.Focused() || m.redirects.FilterInput.Position() != 3 || m.redirects.FilterValue() != "source" {
				t.Fatalf("page changed filter editor: state=%v focus=%v caret=%d query=%q", m.redirects.FilterState(), m.redirects.FilterInput.Focused(), m.redirects.FilterInput.Position(), m.redirects.FilterValue())
			}
			if current, _ := m.current(); current.ID != "12" {
				t.Fatal("filter acceptance lost selection")
			}
			assertPagination(t, m, 1000)
			m = update(t, m, tea.WindowSizeMsg{Width: 50, Height: 12})
			assertPagination(t, m, 1000)
			if m.redirects.FilterInput.Position() != 3 || !m.redirects.FilterInput.Focused() {
				t.Fatal("resize lost caret/focus")
			}
		})
	}
}

func assertPagination(t *testing.T, m model, count int) {
	t.Helper()
	perPage := m.redirects.Paginator.PerPage
	expected := max(1, (count+perPage-1)/perPage)
	if m.redirects.Paginator.TotalPages != expected || perPage < 1 {
		t.Fatalf("pagination: count=%d perPage=%d total=%d expected=%d", count, perPage, m.redirects.Paginator.TotalPages, expected)
	}
	assertViewFits(t, m)
}

func TestFilterPaginationRecalculatedForSearchAndNewPages(t *testing.T) {
	initial := benchmarkRedirects(1000)
	initial[999].Source = "https://source.example/zzneedle"
	m := readyModel(initial...)
	m.redirects.SetFilterState(list.Filtering)
	cmd := taggedFilter(&m, "zzneedle")
	m = drainFilterCommands(m, cmd)
	assertPagination(t, m, 1)
	rows := benchmarkRedirects(2000)
	// Keep the fuzzy filter, not a substring approximation: srce matches source.
	cmd = taggedFilter(&m, "srce")
	m = drainFilterCommands(m, cmd)
	assertPagination(t, m, 1000)
	cmd = m.setDisplay(rows, redirectItems(rows))
	m = drainFilterCommands(m, cmd)
	assertPagination(t, m, 2000)
}

func TestUserNavigationWinsOverPendingFilterSelectionRestore(t *testing.T) {
	rows := benchmarkRedirects(100)
	m := readyModel(rows...)
	m.redirects.SetFilterText("source")
	m.redirects.Select(42)
	cmd := m.setDisplay(rows, redirectItems(rows))
	// A user navigation message after scheduling invalidates the old anchor,
	// even if the new filtered list is still empty when the key is received.
	m = update(t, m, keyPress('j'))
	m = drainFilterCommands(m, cmd)
	if current, _ := m.current(); current.ID == "42" {
		t.Fatal("late filter restored selection superseded by navigation")
	}
}

func TestFilterCommandsUseImmutableAdapterSnapshots(t *testing.T) {
	rows := []domain.Redirect{{ID: "first", Source: "one.example"}}
	m := readyModel(rows...)
	m.redirects.SetFilterState(list.Filtering)
	old := taggedFilter(&m, "one")
	// Replacing/appending a dataset must not mutate slices captured by old cmds.
	next := []domain.Redirect{{ID: "second", Source: "two.example"}}
	m.setDisplay(next, redirectItems(next))
	msg := old().(filterMsg)
	if len(msg.matches) != 1 {
		t.Fatal("old immutable snapshot was mutated")
	}
}
