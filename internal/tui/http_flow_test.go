package tui

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	tea "charm.land/bubbletea/v2"
	"github.com/koopycat/cf-redirect/internal/cloudflare"
)

func servePage(t *testing.T, w http.ResponseWriter, id, next string) {
	t.Helper()
	items := []cloudflare.RedirectItem{}
	if id != "" {
		items = append(items, cloudflare.RedirectItem{ID: id, Redirect: cloudflare.RedirectItemOptions{SourceURL: "https://" + id + ".example", TargetURL: "https://target.example", StatusCode: 301}})
	}
	if err := json.NewEncoder(w).Encode(map[string]any{"success": true, "result": items, "result_info": map[string]any{"cursors": map[string]string{"after": next}}}); err != nil {
		t.Error(err)
	}
}

func TestActualProgramLaterPageFailureAndRetry(t *testing.T) {
	for _, refresh := range []bool{false, true} {
		for _, failure := range []string{"protocol", "permission", "request"} {
			t.Run(fmt.Sprintf("refresh=%v/%s", refresh, failure), func(t *testing.T) {
				atFailure, releaseFailure := make(chan struct{}), make(chan struct{})
				var requests atomic.Int32
				failRequest := int32(2)
				if refresh {
					failRequest = 3
				}
				server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					n := requests.Add(1)
					if refresh && n == 1 {
						servePage(t, w, "previous", "")
						return
					}
					if n > failRequest {
						servePage(t, w, "recovered", "")
						return
					}
					if n < failRequest {
						servePage(t, w, "partial", "A")
						return
					}
					close(atFailure)
					select {
					case <-releaseFailure:
					case <-r.Context().Done():
						return
					}
					switch failure {
					case "protocol":
						fmt.Fprint(w, `{"success":true,"result":null}`)
					case "permission":
						w.WriteHeader(http.StatusForbidden)
						fmt.Fprint(w, `{"success":false,"errors":[{"code":10000,"message":"authentication denied"}]}`)
					default:
						w.WriteHeader(http.StatusBadRequest)
						fmt.Fprint(w, `{"success":false,"errors":[{"message":"later request failed"}]}`)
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
				waitBarrier(t, atFailure)
				partial := h.probe()
				expected := "partial"
				if refresh {
					expected = "previous"
				}
				if len(partial.items) != 1 || partial.items[0].ID != expected || partial.canMutate() {
					t.Fatal("wrong in-flight display/provenance")
				}
				// Search/paste remain available on the previous snapshot, not incoming.
				h.p.Send(keyPress('/'))
				h.p.Send(tea.PasteMsg{Content: expected})
				h.await(func(m model) bool {
					return m.redirects.FilterValue() == expected && len(m.redirects.VisibleItems()) == 1
				})
				h.p.Send(tea.KeyPressMsg{Code: tea.KeyEnter})
				close(releaseFailure)
				failed := h.await(func(m model) bool { return !m.loading && m.err != nil })
				if failed.canMutate() || !failed.incomplete {
					t.Fatal("failed scan has mutation authority")
				}
				if failure == "permission" {
					if len(failed.items) != 0 || len(failed.redirects.Items()) != 0 || !failed.blocked {
						t.Fatal("permission denial retained remote rows")
					}
				} else if len(failed.items) != 1 || failed.items[0].ID != expected {
					t.Fatal("later failure discarded useful read-only rows")
				}
				capture(t, fmt.Sprintf("tui-failure-%v-%s.txt", refresh, failure), []byte(failed.content()))
				h.p.Send(keyPress(' '))
				if dismissed := h.probe(); dismissed.canMutate() || dismissed.err != nil {
					t.Fatal("error dismissal changed authority")
				}
				h.p.Send(keyPress('r'))
				recovered := h.await(func(m model) bool { return m.canMutate() })
				if len(recovered.items) != 1 || recovered.items[0].ID != "recovered" {
					t.Fatal("retry failed to replace stale snapshot")
				}
			})
		}
	}
}

func TestActualProgramQuitCancelsInitialAndRefreshHTTP(t *testing.T) {
	for _, refresh := range []bool{false, true} {
		t.Run(fmt.Sprintf("refresh=%v", refresh), func(t *testing.T) {
			entered, cancelled := make(chan struct{}), make(chan struct{})
			var requests atomic.Int32
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if requests.Add(1) == 1 && refresh {
					servePage(t, w, "previous", "")
					return
				}
				close(entered)
				<-r.Context().Done()
				close(cancelled)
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
			h.p.Send(keyPress('q'))
			waitBarrier(t, cancelled)
			waitBarrier(t, h.done)
			if h.err != nil {
				t.Fatal(h.err)
			}
		})
	}
}

func TestRunQuitCancelsHTTPWithoutKilledError(t *testing.T) {
	entered, cancelled := make(chan struct{}), make(chan struct{})
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		close(entered)
		<-r.Context().Done()
		close(cancelled)
	}))
	defer server.Close()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	reader, writer := io.Pipe()
	defer reader.Close()
	defer writer.Close()
	done := make(chan error, 1)
	go func() {
		done <- run(ctx, &cloudflare.Client{BaseURL: server.URL, HTTPClient: server.Client()}, "account", "list", tea.WithInput(reader), tea.WithOutput(io.Discard), tea.WithWindowSize(50, 12), tea.WithoutSignalHandler())
	}()
	waitBarrier(t, entered)
	if _, err := writer.Write([]byte("q")); err != nil {
		t.Fatal(err)
	}
	waitBarrier(t, cancelled)
	if err := <-done; err != nil {
		t.Fatalf("normal quit returned an error: %v", err)
	}
}

func TestRunParentCancellationCancelsHTTP(t *testing.T) {
	entered, cancelled := make(chan struct{}), make(chan struct{})
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { close(entered); <-r.Context().Done(); close(cancelled) }))
	defer server.Close()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	output := &lockedOutput{}
	done := make(chan error, 1)
	go func() {
		done <- run(ctx, &cloudflare.Client{BaseURL: server.URL, HTTPClient: server.Client()}, "account", "list", tea.WithInput(nil), tea.WithOutput(output), tea.WithWindowSize(50, 12), tea.WithoutSignalHandler())
	}()
	waitBarrier(t, entered)
	cancel()
	waitBarrier(t, cancelled)
	if err := <-done; !errors.Is(err, tea.ErrProgramKilled) {
		t.Fatalf("parent cancellation error=%v", err)
	}
}

func TestActualProgramSupersedingRefreshCancelsOldHTTP(t *testing.T) {
	entered, cancelled := make(chan struct{}), make(chan struct{})
	var requests atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch requests.Add(1) {
		case 1:
			servePage(t, w, "previous", "")
		case 2:
			close(entered)
			<-r.Context().Done()
			close(cancelled)
		default:
			servePage(t, w, "current", "")
		}
	}))
	defer server.Close()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	h := startProgram(t, ctx, &cloudflare.Client{BaseURL: server.URL, HTTPClient: server.Client()})
	h.await(func(m model) bool { return m.canMutate() })
	h.p.Send(keyPress('r'))
	waitBarrier(t, entered)
	h.p.Send(keyPress('r'))
	waitBarrier(t, cancelled)
	fresh := h.await(func(m model) bool { return m.canMutate() })
	if fresh.items[0].ID != "current" || fresh.err != nil {
		t.Fatal("cancelled superseded load affected replacement")
	}
}

func TestActualProgramApplyRevalidationAndFullReload(t *testing.T) {
	for _, outcome := range []string{"success", "poll-denial", "revalidation"} {
		t.Run(outcome, func(t *testing.T) {
			polling, finishOperation := make(chan struct{}), make(chan struct{})
			atFinal, finishReload := make(chan struct{}), make(chan struct{})
			var reads, submissions, polls atomic.Int32
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				switch {
				case r.Method == http.MethodPost:
					submissions.Add(1)
					fmt.Fprint(w, `{"success":true,"result":{"operation_id":"op-1"}}`)
				case strings.Contains(r.URL.Path, "bulk_operations"):
					polls.Add(1)
					if outcome == "poll-denial" {
						w.WriteHeader(http.StatusForbidden)
						fmt.Fprint(w, `{"success":false,"errors":[{"message":"poll access denied after submission"}]}`)
						return
					}
					close(polling)
					select {
					case <-finishOperation:
					case <-r.Context().Done():
						return
					}
					fmt.Fprint(w, `{"success":true,"result":{"id":"op-1","status":"completed"}}`)
				default:
					n := reads.Add(1)
					switch n {
					case 1:
						servePage(t, w, "previous", "")
					case 2:
						if outcome == "revalidation" {
							servePage(t, w, "new", "")
						} else {
							servePage(t, w, "previous", "")
						}
					case 3:
						servePage(t, w, "previous", "A")
					case 4:
						close(atFinal)
						select {
						case <-finishReload:
						case <-r.Context().Done():
							return
						}
						id := "new"
						if outcome == "poll-denial" {
							id = ""
						}
						servePage(t, w, id, "")
					default:
						t.Errorf("unexpected read %d", n)
					}
				}
			}))
			defer server.Close()
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			h := startProgram(t, ctx, &cloudflare.Client{BaseURL: server.URL, HTTPClient: server.Client()})
			h.await(func(m model) bool { return m.canMutate() })
			h.p.Send(keyPress('a'))
			h.p.Send(tea.PasteMsg{Content: "https://new.example"})
			h.p.Send(tea.KeyPressMsg{Code: tea.KeyEnter})
			h.p.Send(tea.PasteMsg{Content: "https://target.example"})
			h.p.Send(tea.KeyPressMsg{Code: tea.KeyEnter})
			if preview := h.probe(); preview.mode != planMode || preview.plan.Empty() {
				t.Fatal("form did not produce reviewed plan")
			}
			h.p.Send(keyPress('y'))
			if outcome == "success" {
				waitBarrier(t, polling)
				if pending := h.probe(); !pending.applying || pending.canMutate() || reads.Load() != 2 {
					t.Fatal("mutation bypassed fresh revalidation or unlocked before completion")
				}
				close(finishOperation)
			}
			waitBarrier(t, atFinal)
			refresh := h.probe()
			if refresh.applying || !refresh.loading || refresh.canMutate() || len(refresh.items) != 1 || refresh.items[0].ID != "previous" || len(refresh.incoming) != 1 {
				t.Fatal("post-apply reload did not retain previous read-only snapshot")
			}
			close(finishReload)
			final := h.await(func(m model) bool { return !m.loading })
			if reads.Load() != 4 {
				t.Fatalf("initial/revalidate/two-page reload reads=%d", reads.Load())
			}
			if outcome == "revalidation" {
				if submissions.Load() != 0 || len(final.lastReport.Phases) != 0 || final.err == nil {
					t.Fatal("stale plan was submitted or report/error lost")
				}
			} else if submissions.Load() != 1 || polls.Load() != 1 || len(final.lastReport.Phases) != 1 {
				t.Fatal("executor report or mutation request count incorrect")
			}
			if outcome != "success" {
				h.p.Send(keyPress(' '))
				final = h.probe()
			}
			if final.canMutate() != (outcome != "poll-denial") || final.unresolved != (outcome == "poll-denial") {
				t.Fatal("full reload incorrectly resolved potentially pending operation")
			}
			if outcome == "success" && (!final.lastReport.Phases[0].Completed || len(final.items) != 2) {
				t.Fatal("successful apply/reload report incomplete")
			}
			if current, ok := final.current(); !ok || current.ID != "previous" {
				t.Fatal("post-apply reload lost selected identity")
			}
			capture(t, "tui-after-apply-"+outcome+".txt", []byte(final.content()))
		})
	}
}

func TestActualProgramEmptyPagesContinueAndCursorCycleRejectsRows(t *testing.T) {
	var requests atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests.Add(1)
		switch r.URL.Query().Get("cursor") {
		case "":
			servePage(t, w, "", "A")
		case "A":
			servePage(t, w, "accepted", "B")
		case "B":
			servePage(t, w, "rejected", "A")
		default:
			t.Error("unexpected cursor")
		}
	}))
	defer server.Close()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	h := startProgram(t, ctx, &cloudflare.Client{BaseURL: server.URL, HTTPClient: server.Client()})
	m := h.await(func(m model) bool { return !m.loading && m.err != nil })
	if len(m.items) != 1 || m.items[0].ID != "accepted" || !strings.Contains(m.err.Error(), "reused") || requests.Load() != 3 || m.canMutate() {
		t.Fatal("empty-page continuation/cursor validation contract broken")
	}
}
