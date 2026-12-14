package cloudflare

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/koopycat/cf-redirect/internal/domain"
)

// The final-page gate reproduces the startup bottleneck without asserting any
// wall-clock latency: a complete traversal cannot publish the first 500 rows.
func TestTenThousandTraversalRequiresFinalPage(t *testing.T) {
	client, calls, finalRequested, releaseFinal := gatedTenThousandClient(t)
	defer releaseFinal()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	type result struct {
		items []domain.Redirect
		err   error
	}
	completed := make(chan result, 1)
	go func() {
		items, err := client.ListItems(ctx, "account", "list")
		completed <- result{items, err}
	}()

	select {
	case <-finalRequested:
	case got := <-completed:
		t.Fatalf("traversal returned before final page: %d items, %v", len(got.items), got.err)
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
	select {
	case got := <-completed:
		t.Fatalf("blocked final page still published %d items, %v", len(got.items), got.err)
	default:
	}

	// A page reader can publish useful rows while the complete traversal is
	// still blocked; the server's final-page gate remains closed here.
	first, err := client.ListItemsPage(ctx, "account", "list", "")
	if err != nil {
		t.Fatal(err)
	}
	if len(first.Items) != 500 || first.NextCursor != "2" || calls.Load() != 21 {
		t.Fatalf("first page = %d rows, next %q, total requests %d", len(first.Items), first.NextCursor, calls.Load())
	}
	t.Log("while traversal request 20 is gated, an independent first-page request returns 500 rows")

	releaseFinal()
	select {
	case got := <-completed:
		if got.err != nil || len(got.items) != 10_000 {
			t.Fatalf("complete traversal = %d rows, %v", len(got.items), got.err)
		}
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
	t.Log("complete traversal publishes all 10,000 rows only after releasing page 20")
}

func TestCursorHistory(t *testing.T) {
	for _, tc := range []struct {
		name    string
		cursors []string
		wantErr string
	}{
		{name: "empty completes", cursors: []string{""}},
		{name: "opaque cursors complete", cursors: []string{"A &?", "B /%", ""}},
		{name: "immediate repeat", cursors: []string{"A", "A"}, wantErr: "repeated pagination cursor"},
		{name: "nonconsecutive cycle", cursors: []string{"A", "B", "A"}, wantErr: "reused pagination cursor"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var history CursorHistory
			current := ""
			for i, next := range tc.cursors {
				err := history.Check(current, next)
				if i == len(tc.cursors)-1 && tc.wantErr != "" {
					if err == nil || !strings.Contains(err.Error(), tc.wantErr) {
						t.Fatalf("Check(%q, %q) = %v, want %q", current, next, err, tc.wantErr)
					}
				} else if err != nil {
					t.Fatalf("Check(%q, %q) = %v", current, next, err)
				}
				current = next
			}
		})
	}
	var history CursorHistory
	if err := history.Check("already-current", "already-current"); err == nil {
		t.Fatal("an immediate repeat must fail even before a cursor has been recorded")
	}
}

func TestListItemsPageScopesRequestAndSanitizesItems(t *testing.T) {
	var calls atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		if r.Method != http.MethodGet || r.URL.EscapedPath() != "/accounts/account%20%2Fone/rules/lists/list%20%2Ftwo/items" {
			t.Errorf("unexpected scoped request: %s %s", r.Method, r.URL.EscapedPath())
		}
		if r.Header.Get("Authorization") != "Bearer synthetic-page-token" || r.URL.Query().Get("cursor") != "opaque &?/% next" || r.URL.Query().Get("per_page") != "500" || r.URL.Query().Has("page") {
			t.Error("page request lost its authentication, opaque cursor, or maximum page size")
		}
		_ = json.NewEncoder(w).Encode(envelope[[]RedirectItem]{Success: true, Result: []RedirectItem{{
			ID: "one", Comment: "comment\x1b[2J\ntext", Redirect: RedirectItemOptions{
				SourceURL: "source\x1b[31m", TargetURL: "target\x07", StatusCode: 308,
				IncludeSubdomains: true, SubpathMatching: true, PreserveQueryString: false, PreservePathSuffix: true,
			},
		}}, ResultInfo: ResultInfo{Cursors: Cursors{After: "next opaque &?/%"}}})
	}))
	defer server.Close()
	client := Client{HTTPClient: server.Client(), BaseURL: server.URL, Token: "synthetic-page-token"}
	page, err := client.ListItemsPage(context.Background(), "account /one", "list /two", "opaque &?/% next")
	if err != nil {
		t.Fatal(err)
	}
	want := domain.Redirect{ID: "one", Source: "source[31m", Target: "target", Comment: "comment[2Jtext", StatusCode: 308,
		IncludeSubdomains: true, SubpathMatching: true, PreserveQueryString: false, PreservePathSuffix: true}
	if calls.Load() != 1 || len(page.Items) != 1 || page.Items[0] != want || page.NextCursor != "next opaque &?/%" {
		t.Fatalf("page = %#v, requests %d", page, calls.Load())
	}
}

func TestListItemsPageRequiresArrayResult(t *testing.T) {
	for _, tc := range []struct {
		name string
		body string
		ok   bool
	}{
		{name: "empty array", body: `{"success":true,"result":[]}`, ok: true},
		{name: "missing result", body: `{"success":true}`},
		{name: "null result", body: `{"success":true,"result":null}`},
		{name: "object result", body: `{"success":true,"result":{}}`},
		{name: "string result", body: `{"success":true,"result":"not items"}`},
		{name: "malformed JSON", body: `{"success":true,"result":[`},
		{name: "failed envelope", body: `{"success":false,"result":[],"errors":[{"code":1,"message":"denied"}]}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				_, _ = w.Write([]byte(tc.body))
			}))
			defer server.Close()
			client := Client{HTTPClient: server.Client(), BaseURL: server.URL}
			page, err := client.ListItemsPage(context.Background(), "account", "list", "")
			if tc.ok {
				if err != nil || page.Items == nil || len(page.Items) != 0 || page.NextCursor != "" {
					t.Fatalf("valid empty array = %#v, %v", page, err)
				}
			} else if err == nil || page.Items != nil || page.NextCursor != "" {
				t.Fatalf("invalid protocol returned data: %#v, %v", page, err)
			}
		})
	}
}

func TestListItemsPagePreservesResponseBound(t *testing.T) {
	body := `{"success":true,"result":[],"padding":"` + strings.Repeat("x", maxResponseBytes) + `"}`
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(body))
	}))
	defer server.Close()
	client := Client{HTTPClient: server.Client(), BaseURL: server.URL}
	page, err := client.ListItemsPage(context.Background(), "account", "list", "")
	if err == nil || !strings.Contains(err.Error(), "response exceeds") || page.Items != nil || page.NextCursor != "" {
		t.Fatalf("oversized response = %#v, %v", page, err)
	}
}

func TestVerifyListAccessReadsOnlyFirstPage(t *testing.T) {
	for _, empty := range []bool{false, true} {
		t.Run(fmt.Sprintf("empty=%t", empty), func(t *testing.T) {
			var calls atomic.Int32
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				calls.Add(1)
				if r.URL.Path != "/accounts/account/rules/lists/list/items" || r.URL.Query().Has("cursor") || r.URL.Query().Get("per_page") != "500" {
					t.Errorf("unexpected verification request: %s", r.URL)
				}
				items := []RedirectItem{}
				if !empty {
					items = append(items, RedirectItem{ID: "one"})
				}
				_ = json.NewEncoder(w).Encode(envelope[[]RedirectItem]{Success: true, Result: items, ResultInfo: ResultInfo{Cursors: Cursors{After: "must-not-follow"}}})
			}))
			defer server.Close()
			client := Client{HTTPClient: server.Client(), BaseURL: server.URL}
			if err := client.VerifyListAccess(context.Background(), "account", "list"); err != nil {
				t.Fatal(err)
			}
			if calls.Load() != 1 {
				t.Fatalf("verification requests = %d, want 1", calls.Load())
			}
		})
	}
}

func TestVerifyListAccessRejectsInvalidProtocolAndDeniedAccess(t *testing.T) {
	for _, tc := range []struct {
		name   string
		status int
		body   string
	}{
		{name: "missing result", status: http.StatusOK, body: `{"success":true}`},
		{name: "null result", status: http.StatusOK, body: `{"success":true,"result":null}`},
		{name: "denied access", status: http.StatusForbidden, body: `{"success":false,"errors":[{"message":"denied\u001b[31m"}]}`},
		{name: "HTTP error despite success envelope", status: http.StatusUnauthorized, body: `{"success":true,"result":[]}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var calls atomic.Int32
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				calls.Add(1)
				w.WriteHeader(tc.status)
				_, _ = w.Write([]byte(tc.body))
			}))
			defer server.Close()
			client := Client{HTTPClient: server.Client(), BaseURL: server.URL}
			err := client.VerifyListAccess(context.Background(), "account", "list")
			if err == nil || calls.Load() != 1 || strings.ContainsRune(err.Error(), '\x1b') {
				t.Fatalf("invalid verification = %v, requests %d", err, calls.Load())
			}
			if tc.status != http.StatusOK {
				var apiErr *APIError
				if !errors.As(err, &apiErr) || apiErr.StatusCode != tc.status {
					t.Fatalf("HTTP error metadata lost: %v", err)
				}
			}
		})
	}
}

func TestListItemsContinuesAfterShortAndEmptyPages(t *testing.T) {
	var calls atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		if r.URL.Path != "/accounts/account/rules/lists/list/items" || r.URL.Query().Get("per_page") != "500" {
			t.Errorf("unexpected traversal scope: %s", r.URL)
		}
		items := []RedirectItem{}
		next := ""
		switch r.URL.Query().Get("cursor") {
		case "":
			items = append(items, RedirectItem{ID: "one"})
			next = "A"
		case "A":
			next = "B"
		case "B":
			items = append(items, RedirectItem{ID: "two"})
		default:
			t.Errorf("unexpected cursor: %s", r.URL)
		}
		_ = json.NewEncoder(w).Encode(envelope[[]RedirectItem]{Success: true, Result: items, ResultInfo: ResultInfo{Cursors: Cursors{After: next}}})
	}))
	defer server.Close()
	client := Client{HTTPClient: server.Client(), BaseURL: server.URL}
	items, err := client.ListItems(context.Background(), "account", "list")
	if err != nil || len(items) != 2 || items[0].ID != "one" || items[1].ID != "two" || calls.Load() != 3 {
		t.Fatalf("short/empty page traversal = %#v, %v; requests %d", items, err, calls.Load())
	}
}

func TestListItemsNeverReturnsPartialData(t *testing.T) {
	for _, tc := range []struct {
		name    string
		cursors []string
		failure string
		wantErr string
	}{
		{name: "immediate repeat", cursors: []string{"A", "A"}, wantErr: "request 2: Cloudflare repeated pagination cursor"},
		{name: "nonconsecutive cycle", cursors: []string{"A", "B", "A"}, wantErr: "request 3: Cloudflare reused pagination cursor"},
		{name: "malformed late page", cursors: []string{"A"}, failure: `{"success":true,"result":[`, wantErr: "request 2:"},
		{name: "null late page", cursors: []string{"A"}, failure: `{"success":true,"result":null}`, wantErr: "request 2:"},
		{name: "missing late result", cursors: []string{"A"}, failure: `{"success":true}`, wantErr: "request 2:"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var calls atomic.Int32
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				i := int(calls.Add(1)) - 1
				if i >= len(tc.cursors) {
					_, _ = w.Write([]byte(tc.failure))
					return
				}
				_ = json.NewEncoder(w).Encode(envelope[[]RedirectItem]{Success: true, Result: []RedirectItem{{ID: fmt.Sprintf("id-%d", i)}}, ResultInfo: ResultInfo{Cursors: Cursors{After: tc.cursors[i]}}})
			}))
			defer server.Close()
			client := Client{HTTPClient: server.Client(), BaseURL: server.URL}
			items, err := client.ListItems(context.Background(), "account", "list")
			if err == nil || items != nil || !strings.Contains(err.Error(), tc.wantErr) {
				t.Fatalf("failed traversal returned %#v, %v; want %q", items, err, tc.wantErr)
			}
		})
	}
}

func TestItemReadsCancelInFlightHTTPRequest(t *testing.T) {
	for _, completeList := range []bool{false, true} {
		t.Run(fmt.Sprintf("complete-list=%t", completeList), func(t *testing.T) {
			watchdog, stop := context.WithTimeout(context.Background(), 10*time.Second)
			defer stop()
			ctx, cancel := context.WithCancel(watchdog)
			defer cancel()
			started := make(chan struct{})
			cancelled := make(chan struct{})
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if completeList && r.URL.Query().Get("cursor") == "" {
					_, _ = w.Write([]byte(`{"success":true,"result":[{"id":"one"}],"result_info":{"cursors":{"after":"blocked"}}}`))
					return
				}
				close(started)
				<-r.Context().Done()
				close(cancelled)
			}))
			defer server.Close()
			client := Client{HTTPClient: server.Client(), BaseURL: server.URL}
			completed := make(chan error, 1)
			go func() {
				if completeList {
					items, err := client.ListItems(ctx, "account", "list")
					if items != nil {
						t.Errorf("cancelled traversal returned partial data: %#v", items)
					}
					completed <- err
					return
				}
				page, err := client.ListItemsPage(ctx, "account", "list", "")
				if page.Items != nil || page.NextCursor != "" {
					t.Errorf("cancelled page returned data: %#v", page)
				}
				completed <- err
			}()
			select {
			case <-started:
			case <-watchdog.Done():
				t.Fatal(watchdog.Err())
			}
			cancel()
			select {
			case err := <-completed:
				if !errors.Is(err, context.Canceled) || (completeList && !strings.Contains(err.Error(), "request 2:")) {
					t.Fatalf("cancellation error = %v", err)
				}
			case <-watchdog.Done():
				t.Fatal(watchdog.Err())
			}
			select {
			case <-cancelled:
			case <-watchdog.Done():
				t.Fatal("HTTP handler did not observe cancellation")
			}
		})
	}
}

func gatedTenThousandClient(t *testing.T) (*Client, *atomic.Int32, <-chan struct{}, func()) {
	t.Helper()
	pages := make([][]byte, 20)
	for page := range pages {
		items := make([]RedirectItem, 500)
		for i := range items {
			n := page*500 + i
			items[i] = RedirectItem{ID: fmt.Sprintf("id-%05d", n), Redirect: RedirectItemOptions{
				SourceURL: fmt.Sprintf("https://source.example/%05d", n),
				TargetURL: fmt.Sprintf("https://target.example/%05d", n), StatusCode: 301,
			}}
		}
		next := ""
		if page < len(pages)-1 {
			next = strconv.Itoa(page + 2)
		}
		payload, err := json.Marshal(envelope[[]RedirectItem]{Success: true, Result: items, ResultInfo: ResultInfo{Cursors: Cursors{After: next}}})
		if err != nil {
			t.Fatal(err)
		}
		pages[page] = payload
	}

	var calls atomic.Int32
	finalRequested := make(chan struct{})
	release := make(chan struct{})
	var requestedOnce, releaseOnce sync.Once
	releaseFinal := func() { releaseOnce.Do(func() { close(release) }) }
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		if r.Method != http.MethodGet || r.URL.Path != "/accounts/account/rules/lists/list/items" || r.URL.Query().Get("per_page") != "500" {
			t.Errorf("unexpected request: %s %s", r.Method, r.URL)
			http.Error(w, "unexpected request", http.StatusBadRequest)
			return
		}
		page := 1
		if cursor := r.URL.Query().Get("cursor"); cursor != "" {
			var err error
			page, err = strconv.Atoi(cursor)
			if err != nil || page < 2 || page > len(pages) {
				http.Error(w, "invalid cursor", http.StatusBadRequest)
				return
			}
		}
		if page == len(pages) {
			requestedOnce.Do(func() { close(finalRequested) })
			select {
			case <-release:
			case <-r.Context().Done():
				return
			}
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write(pages[page-1])
	}))
	t.Cleanup(server.Close)
	t.Cleanup(releaseFinal)
	return &Client{HTTPClient: server.Client(), BaseURL: server.URL}, &calls, finalRequested, releaseFinal
}
