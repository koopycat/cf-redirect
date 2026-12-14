package tui

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	tea "charm.land/bubbletea/v2"
	"github.com/charmbracelet/x/ansi"
	"github.com/koopycat/cf-redirect/internal/cloudflare"
)

type modelProbe struct{ reply chan model }
type lockedOutput struct {
	sync.Mutex
	bytes.Buffer
}

func (b *lockedOutput) Write(p []byte) (int, error) {
	b.Lock()
	defer b.Unlock()
	return b.Buffer.Write(p)
}
func (b *lockedOutput) snapshot() []byte { b.Lock(); defer b.Unlock(); return bytes.Clone(b.Bytes()) }

type programHarness struct {
	t      *testing.T
	p      *tea.Program
	done   chan struct{}
	err    error
	events chan struct{}
	output *lockedOutput
}

func startProgram(t *testing.T, ctx context.Context, client API) *programHarness {
	t.Helper()
	h := &programHarness{t: t, done: make(chan struct{}), events: make(chan struct{}, 1), output: &lockedOutput{}}
	started := make(chan struct{})
	var ready sync.Once
	options := []tea.ProgramOption{func(p *tea.Program) {
		h.p = p
	}, tea.WithInput(nil), tea.WithOutput(h.output), tea.WithWindowSize(80, 24), tea.WithoutSignalHandler(), tea.WithFilter(func(m tea.Model, msg tea.Msg) tea.Msg {
		// Program options run before NewProgram finishes initializing. Publish
		// the handle only once the real event loop can safely receive Send.
		ready.Do(func() { close(started) })
		if v, ok := msg.(modelProbe); ok {
			v.reply <- m.(model)
			return nil
		}
		switch msg.(type) {
		case pageMsg, filterMsg, appliedMsg:
			// A wakeup asks await to probe again; that probe runs after this
			// message's Update. Coalesce notifications so an idle waiter can
			// never block the program's event loop.
			select {
			case h.events <- struct{}{}:
			default:
			}
		}
		return msg
	})}
	go func() {
		h.err = run(ctx, client, "account", "list", options...)
		close(h.done)
	}()
	waitBarrier(t, started)
	t.Cleanup(func() {
		h.p.Kill()
		select {
		case <-h.done:
		case <-time.After(10 * time.Second):
			t.Error("Bubble Tea did not stop")
		}
	})
	return h
}

func (h *programHarness) probe() model {
	h.t.Helper()
	reply := make(chan model, 1)
	h.p.Send(modelProbe{reply})
	select {
	case m := <-reply:
		return m
	case <-time.After(10 * time.Second):
		h.t.Fatal("model probe timed out")
		return model{}
	}
}
func (h *programHarness) await(predicate func(model) bool) model {
	h.t.Helper()
	for {
		m := h.probe()
		if predicate(m) {
			return m
		}
		select {
		case <-h.events:
		case <-time.After(10 * time.Second):
			h.t.Fatalf("model condition timed out: %s", ansi.Strip(m.content()))
		}
	}
}
func waitBarrier(t *testing.T, ch <-chan struct{}) {
	t.Helper()
	select {
	case <-ch:
	case <-time.After(10 * time.Second):
		t.Fatal("HTTP/event barrier timed out")
	}
}
func capture(t *testing.T, name string, content []byte) {
	t.Helper()
	dir := os.Getenv("CF_REDIRECT_TUI_CAPTURE_DIR")
	if dir == "" {
		return
	}
	if err := os.MkdirAll(dir, 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, name), content, 0600); err != nil {
		t.Fatal(err)
	}
}
func assertViewFits(t *testing.T, m model) {
	t.Helper()
	plain := ansi.Strip(m.View().Content)
	if lines := strings.Split(plain, "\n"); len(lines) > m.height {
		t.Fatalf("view height %d > %d:\n%s", len(lines), m.height, plain)
	}
	for _, line := range strings.Split(plain, "\n") {
		if width := ansi.StringWidth(line); width > m.width {
			t.Fatalf("view width %d > %d:\n%s", width, m.width, plain)
		}
	}
}

func TestProgramHarnessAsyncNotifications(t *testing.T) {
	entered := make(chan struct{})
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		close(entered)
		<-r.Context().Done()
	}))
	defer server.Close()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	h := startProgram(t, ctx, &cloudflare.Client{BaseURL: server.URL, HTTPClient: server.Client()})
	waitBarrier(t, entered)

	// Deliver the apply result only after await has inspected the old model.
	// The gated startup read cannot supply a page notification to mask a
	// missing apply notification, regardless of event-loop scheduling.
	h.await(func(m model) bool {
		if !m.interrupted {
			h.p.Send(appliedMsg{generation: m.applyGeneration, err: context.Canceled})
		}
		return m.interrupted
	})

	// Wait notifications are coalesced hints, not a queue of results. Leave
	// them unread through a burst larger than the old 256-entry buffer and
	// require the program to reach a probe barrier without blocking.
	messages := []tea.Msg{
		pageMsg{generation: ^uint64(0)},
		filterMsg{data: ^uint64(0)},
		appliedMsg{generation: ^uint64(0)},
	}
	for _, msg := range messages {
		done := make(chan struct{})
		go func() {
			for range 300 {
				h.p.Send(msg)
			}
			reply := make(chan model, 1)
			h.p.Send(modelProbe{reply: reply})
			<-reply
			close(done)
		}()
		// If blocking notification sends regress, drain them on failure so
		// the sender and program can still shut down cleanly.
		defer func() {
			for {
				select {
				case <-h.events:
				case <-done:
					return
				}
			}
		}()
		waitBarrier(t, done)
		select {
		case <-h.events:
		default:
			t.Fatalf("%T did not notify asynchronous waiters", msg)
		}
		select {
		case <-h.events:
			t.Fatalf("%T notifications were not coalesced", msg)
		default:
		}
	}
}

func TestProgressiveTwentyPagesActualProgram(t *testing.T) {
	first, second, last := make(chan struct{}), make(chan struct{}), make(chan struct{})
	atFirst, atSecond, atLast := make(chan struct{}), make(chan struct{}), make(chan struct{})
	var requests atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests.Add(1)
		if r.URL.Query().Get("per_page") != "500" {
			t.Error("missing per_page=500")
		}
		page := 1
		if cursor := r.URL.Query().Get("cursor"); cursor != "" {
			page, _ = strconv.Atoi(cursor)
		}
		var gate <-chan struct{}
		switch page {
		case 1:
			close(atFirst)
			gate = first
		case 2:
			close(atSecond)
			gate = second
		case 20:
			close(atLast)
			gate = last
		}
		if gate != nil {
			select {
			case <-gate:
			case <-r.Context().Done():
				return
			}
		}
		items := make([]cloudflare.RedirectItem, 500)
		for i := range items {
			n := (page-1)*500 + i
			source := fmt.Sprintf("https://source.example/%05d", n)
			if n == 9999 {
				source = "https://zzneedle.example/last"
			}
			items[i] = cloudflare.RedirectItem{ID: fmt.Sprint(n), Redirect: cloudflare.RedirectItemOptions{SourceURL: source, TargetURL: "https://target.example", StatusCode: 301}}
		}
		next := ""
		if page < 20 {
			next = strconv.Itoa(page + 1)
		}
		if err := json.NewEncoder(w).Encode(map[string]any{"success": true, "result": items, "result_info": map[string]any{"cursors": map[string]string{"after": next}}}); err != nil {
			t.Error(err)
		}
	}))
	defer server.Close()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	h := startProgram(t, ctx, &cloudflare.Client{BaseURL: server.URL, HTTPClient: server.Client()})
	waitBarrier(t, atFirst)
	if m := h.probe(); len(m.items) != 0 || m.ready {
		t.Fatal("unreleased first page exposed data or authority")
	}
	close(first)
	waitBarrier(t, atSecond)
	initial := h.probe()
	if len(initial.items) != 500 || !initial.loading || initial.ready {
		t.Fatalf("page one not browseable/read-only: rows=%d loading=%v ready=%v", len(initial.items), initial.loading, initial.ready)
	}
	for _, want := range []string{"500 loaded", "read-only", "Search covers loaded rows only", "refresh"} {
		if !strings.Contains(ansi.Strip(initial.content()), want) {
			t.Fatalf("missing %q", want)
		}
	}
	wantPagination := fmt.Sprintf("%d/%d", initial.redirects.Paginator.Page+1, initial.redirects.Paginator.TotalPages)
	if !strings.Contains(ansi.Strip(initial.content()), wantPagination) {
		t.Errorf("large-list pagination should render bounded page numbers, want %q", wantPagination)
	}
	capture(t, "tui-first-page.txt", []byte(ansi.Strip(initial.content())))
	h.p.Send(keyPress('j'))
	if m := h.probe(); m.redirects.Index() != 1 {
		t.Fatal("navigation blocked during loading")
	}
	for _, r := range "aed" {
		h.p.Send(keyPress(r))
		if m := h.probe(); m.mode != listMode || m.applying {
			t.Fatal("partial data opened mutation action")
		}
	}
	h.p.Send(keyPress('/'))
	h.p.Send(tea.PasteMsg{Content: "zzneedle"})
	m := h.await(func(m model) bool {
		return m.redirects.FilterValue() == "zzneedle" && len(m.redirects.VisibleItems()) == 0
	})
	if !m.redirects.SettingFilter() {
		t.Fatal("paste lost filter focus")
	}
	h.p.Send(tea.KeyPressMsg{Code: tea.KeyEnter})
	if m = h.probe(); m.redirects.FilterValue() != "zzneedle" || !m.redirects.IsFiltered() {
		t.Fatal("Enter erased a zero-result partial query")
	}
	close(second)
	waitBarrier(t, atLast)
	partial := h.probe()
	if len(partial.items) != 9500 || !partial.loading || partial.ready || partial.redirects.FilterValue() != "zzneedle" {
		t.Fatalf("bad final-page barrier state: rows=%d loading=%v query=%q", len(partial.items), partial.loading, partial.redirects.FilterValue())
	}
	capture(t, "tui-partial-search.txt", []byte(ansi.Strip(partial.content())))
	close(last)
	complete := h.await(func(m model) bool { return !m.loading && len(m.redirects.VisibleItems()) == 1 })
	if !complete.canMutate() || complete.redirects.FilterValue() != "zzneedle" || complete.redirects.SelectedItem().(redirectItem).redirect.ID != "9999" {
		t.Fatal("final matching page or authority missing")
	}
	if requests.Load() != 20 {
		t.Fatalf("startup requests=%d", requests.Load())
	}
	capture(t, "tui-complete-search.txt", []byte(ansi.Strip(complete.content())))
	for _, size := range [][2]int{{50, 12}, {35, 8}, {35, 7}, {50, 16}, {80, 24}} {
		h.p.Send(tea.WindowSizeMsg{Width: size[0], Height: size[1]})
		m = h.probe()
		assertViewFits(t, m)
		capture(t, fmt.Sprintf("tui-%dx%d.txt", size[0], size[1]), []byte(ansi.Strip(m.content())))
		h.p.Send(keyPress('?'))
		m = h.probe()
		assertViewFits(t, m)
		capture(t, fmt.Sprintf("tui-help-%dx%d.txt", size[0], size[1]), []byte(ansi.Strip(m.content())))
		if m.redirects.Help.ShowAll {
			h.p.Send(keyPress('?'))
		}
	}
	h.p.Send(tea.KeyPressMsg{Code: tea.KeyEscape})
	h.p.Send(tea.WindowSizeMsg{Width: 50, Height: 16})
	h.p.Send(keyPress('?'))
	m = h.probe()
	assertViewFits(t, m)
	capture(t, "tui-help-many-50x16.txt", []byte(ansi.Strip(m.content())))
	// Let the renderer publish the current view before collecting its output;
	// Bubble Tea's final flush happens during shutdown, not on a sleep timer.
	h.p.Send(keyPress('q'))
	select {
	case <-h.done:
		if h.err != nil {
			t.Fatal(h.err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("quit timed out")
	}
	capture(t, "tui-terminal-output.ansi", h.output.snapshot())
	t.Log("20 requests, first page browsed and pasted/searched before page 2; 9,500 rows/zero-match query before final page; later match retained")
}
