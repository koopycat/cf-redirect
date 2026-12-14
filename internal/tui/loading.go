package tui

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"strings"

	"charm.land/bubbles/v2/key"
	"charm.land/bubbles/v2/list"
	tea "charm.land/bubbletea/v2"

	"github.com/koopycat/cf-redirect/internal/app"
	"github.com/koopycat/cf-redirect/internal/cloudflare"
	"github.com/koopycat/cf-redirect/internal/planner"
)

type pageMsg struct {
	generation uint64
	cursor     string
	page       cloudflare.ItemsPage
	err        error
}

// startLoad revokes authority before starting any request. Previous rows remain
// a separate, read-only snapshot until the whole replacement scan succeeds.
func (m *model) startLoad() {
	if m.loadCancel != nil {
		m.loadCancel()
	}
	m.generation++
	m.loadCtx, m.loadCancel = context.WithCancel(m.ctx)
	m.loading, m.ready, m.blocked = true, false, false
	m.refreshing = len(m.items) > 0
	m.incoming = nil
	m.incomingItems = nil
	m.cursor = ""
	m.cursors = cloudflare.CursorHistory{}
	m.mode = listMode
	m.plan = planner.Plan{}
	m.configureHelp()
}

func (m *model) acceptPage(msg pageMsg) tea.Cmd {
	if !m.loading || m.ctx.Err() != nil || msg.generation != m.generation || msg.cursor != m.cursor {
		// Root work cancellation means shutdown, not an incomplete live scan.
		// A cancelled HTTP cmd may return before Bubble Tea processes tea.Quit.
		return nil
	}
	err := msg.err
	if err == nil {
		err = m.cursors.Check(msg.cursor, msg.page.NextCursor)
	}
	if err != nil {
		m.loading, m.ready, m.incomplete = false, false, true
		m.loadCancel()
		var apiErr *cloudflare.APIError
		if errors.As(err, &apiErr) && (apiErr.StatusCode == http.StatusUnauthorized || apiErr.StatusCode == http.StatusForbidden) {
			// Explicit permission denial is not an offline/read-only success.
			m.blocked = true
			m.incoming = nil
			m.incomingItems = nil
			cmd := m.setDisplay(nil, nil)
			m.pushError(err)
			return cmd
		}
		m.pushError(err)
		return nil
	}
	// Publish immutable list.Item snapshots: in-flight filter commands hold the
	// previous slice. Adapt/search-text allocation happens only for the new page.
	m.incoming = append(m.incoming, msg.page.Items...)
	pageItems := redirectItems(msg.page.Items)
	nextItems := make([]list.Item, len(m.incomingItems)+len(pageItems))
	copy(nextItems, m.incomingItems)
	copy(nextItems[len(m.incomingItems):], pageItems)
	m.incomingItems = nextItems
	var cmd tea.Cmd
	if !m.refreshing {
		cmd = m.setDisplay(m.incoming, m.incomingItems)
	}
	m.cursor = msg.page.NextCursor
	if m.cursor != "" {
		return tea.Batch(cmd, m.load())
	}
	m.loading, m.incomplete = false, false
	m.loadCancel()
	if m.refreshing {
		cmd = m.setDisplay(m.incoming, m.incomingItems)
	}
	m.refreshing = false
	m.ready = !m.unresolved
	m.status = fmt.Sprintf("%d live redirects", len(m.items))
	return cmd
}

func (m model) canMutate() bool {
	return m.ready && !m.loading && !m.applying && !m.interrupted && !m.unresolved && !m.blocked && !m.incomplete
}

func (m *model) configureHelp() {
	enabled := m.canMutate()
	m.keys.add.SetEnabled(enabled)
	m.keys.edit.SetEnabled(enabled)
	m.keys.delete.SetEnabled(enabled)
	// Capture the CURRENT bindings, not the originals from construction.
	bindings := []key.Binding{m.keys.refresh, m.keys.add, m.keys.edit, m.keys.delete}
	m.redirects.AdditionalShortHelpKeys = func() []key.Binding { return bindings }
	m.redirects.AdditionalFullHelpKeys = m.redirects.AdditionalShortHelpKeys
}

func (m *model) pushError(err error) {
	if err == nil {
		return
	}
	if m.err == nil {
		m.err = err
		return
	}
	if m.nextErr == nil {
		m.nextErr = err
	} else {
		m.nextErr = errors.Join(m.nextErr, err)
	}
}

// A read is not a completion barrier for a possibly submitted async operation.
// Only a terminal operation makes a failed phase provably safe. Errors before
// submission have no phase entries and can regain authority after a fresh scan.
func reportUnresolved(report app.Report) bool {
	for _, phase := range report.Phases {
		if phase.Completed {
			continue
		}
		op := phase.Operation
		if op.Error != "" || op.ErrorCount > 0 {
			continue
		}
		switch strings.ToLower(op.Status) {
		case "completed", "complete", "success", "succeeded", "failed", "failure", "cancelled", "canceled":
			continue
		}
		// A phase's empty operation plus a 4xx does NOT prove submission was
		// rejected: the executor can receive that error while polling an
		// already submitted operation and lose the earlier ID. Without a
		// terminal result, remain conservative even for apparent rejections.
		return true
	}
	return false
}

// scanText keeps provenance visible independently of search state and errors.
func (m model) scanText() (state, scope string) {
	switch {
	case m.interrupted:
		return m.status, "Read-only · exit and reopen to verify"
	case m.applying:
		return m.status, "Read-only · waiting for Cloudflare"
	case m.blocked:
		return "Access denied · read-only", "Remote rows hidden · r retry"
	case m.loading && m.refreshing:
		state = fmt.Sprintf("Refreshing · %d incoming · read-only", len(m.incoming))
		scope = fmt.Sprintf("Browsing %d previous rows · r restart", len(m.items))
	case m.loading:
		state = fmt.Sprintf("Loading · %d loaded · read-only", len(m.items))
		scope = "Search covers loaded rows only · r restart"
	case m.incomplete && m.refreshing:
		state = fmt.Sprintf("Incomplete refresh · %d received · read-only", len(m.incoming))
		scope = fmt.Sprintf("Browsing %d previous rows · r retry", len(m.items))
	case m.incomplete:
		state = fmt.Sprintf("Incomplete · %d loaded · read-only", len(m.items))
		scope = "Search covers loaded rows only · r retry"
	default:
		state = m.status
		scope = "Live scan complete · r refresh"
	}
	if m.unresolved {
		scope = "Unresolved apply · read-only · exit & verify"
	}
	return state, scope
}
