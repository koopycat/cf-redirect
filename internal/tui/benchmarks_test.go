package tui

import (
	"fmt"
	"testing"

	"charm.land/bubbles/v2/list"
	tea "charm.land/bubbletea/v2"
	"github.com/koopycat/cf-redirect/internal/domain"
)

func benchmarkRedirects(n int) []domain.Redirect {
	items := make([]domain.Redirect, n)
	for i := range items {
		items[i] = domain.Redirect{ID: fmt.Sprint(i), Source: fmt.Sprintf("https://source.example/path/%05d", i), Target: fmt.Sprintf("https://target.example/%05d", i), Comment: "synthetic benchmark", StatusCode: 301}
	}
	return items
}

func BenchmarkRedirectItems10000(b *testing.B) {
	items := benchmarkRedirects(10000)
	b.ReportAllocs()
	b.ResetTimer()
	for b.Loop() {
		_ = redirectItems(items)
	}
}

func BenchmarkFilterUnsorted10000(b *testing.B) {
	items := redirectItems(benchmarkRedirects(10000))
	b.ReportAllocs()
	b.ResetTimer()
	for b.Loop() {
		targets := make([]string, len(items))
		for i, item := range items {
			targets[i] = item.FilterValue()
		}
		_ = list.UnsortedFilter("srce999", targets)
	}
}

// Drain finite commands exactly as Bubble Tea does; cursor blink timers are not
// part of this benchmark. The filter command itself and nested batches are.
func drainFilterCommands(m model, cmd tea.Cmd) model {
	if cmd == nil {
		return m
	}
	msg := cmd()
	if batch, ok := msg.(tea.BatchMsg); ok {
		for _, c := range batch {
			m = drainFilterCommands(m, c)
		}
		return m
	}
	switch msg.(type) {
	case filterMsg, list.FilterMatchesMsg:
		next, cmd := m.Update(msg)
		return drainFilterCommands(next.(model), cmd)
	default:
		return m
	}
}

// BenchmarkFilterSetup10000 retains the original synchronous Bubbles setup
// benchmark for comparison; production never calls SetFilterText on delivery.
func BenchmarkFilterSetup10000(b *testing.B) {
	items := redirectItems(benchmarkRedirects(10000))
	b.ReportAllocs()
	b.ResetTimer()
	for b.Loop() {
		l := list.New(items, redirectDelegate{}, 80, 21)
		l.Filter = list.UnsortedFilter
		l.SetFilterText("srce999")
	}
}

func BenchmarkListResize10000(b *testing.B) {
	m := newModel(nil, "account", "list")
	defer m.cancel()
	m.loading = false
	m.ready = true
	m.width, m.height = 80, 24
	m.items = benchmarkRedirects(10000)
	m.redirects.SetItems(redirectItems(m.items))
	m.configureHelp()
	m.resizeList()
	b.ReportAllocs()
	b.ResetTimer()
	for b.Loop() {
		m.width, m.height = 50, 12
		m.resizeList()
	}
}

// Exercise the real TUI input -> tagged command/batch -> accepted result path,
// including the pagination/help recalculation, but not HTTP or terminal I/O.
func BenchmarkFilterEventFlow10000(b *testing.B) {
	template := newModel(nil, "account", "list")
	defer template.cancel()
	template.loading = false
	template.ready = true
	template.width, template.height = 80, 24
	template.items = benchmarkRedirects(10000)
	template.redirects.SetItems(redirectItems(template.items))
	template.redirects.SetFilterState(list.Filtering)
	// Cursor timers are intentional half-second sleeps, not filtering work.
	// Keep the real virtual cursor but make it static for this CPU benchmark.
	styles := template.redirects.FilterInput.Styles()
	styles.Cursor.Blink = false
	template.redirects.FilterInput.SetStyles(styles)
	template.configureHelp()
	template.resizeList()
	b.ReportAllocs()
	b.ResetTimer()
	for b.Loop() {
		next, cmd := template.Update(tea.PasteMsg{Content: "srce999"})
		_ = drainFilterCommands(next.(model), cmd)
	}
}
