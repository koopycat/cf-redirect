package tui

import (
	"charm.land/bubbles/v2/key"
	"charm.land/bubbles/v2/list"
	tea "charm.land/bubbletea/v2"

	"github.com/koopycat/cf-redirect/internal/domain"
)

type filterMsg struct {
	data, query uint64
	matches     list.FilterMatchesMsg
}

type selection struct {
	id, source        string
	index             int
	navigation, query uint64
}

// tagFilterCommand wraps the commands themselves, not just their immediate
// messages: list.Update may return a BatchMsg containing the actual filter cmd.
func tagFilterCommand(cmd tea.Cmd, data, query uint64) tea.Cmd {
	if cmd == nil {
		return nil
	}
	return func() tea.Msg {
		switch msg := cmd().(type) {
		case list.FilterMatchesMsg:
			return filterMsg{data: data, query: query, matches: msg}
		case tea.BatchMsg:
			batch := make(tea.BatchMsg, len(msg))
			for i, child := range msg {
				batch[i] = tagFilterCommand(child, data, query)
			}
			return batch
		default:
			return msg
		}
	}
}

func (m model) selection() selection {
	s := selection{index: m.redirects.Index(), navigation: m.navigationRevision, query: m.queryRevision}
	if item, ok := m.current(); ok {
		s.id, s.source = item.ID, item.Source
	}
	return s
}

func (m *model) restoreSelection(s selection) {
	items := m.redirects.VisibleItems()
	// Stable ID first, exact source second: Cloudflare may change the ID during
	// an upsert. Do not select an unrelated item at the previous numeric index.
	for index, item := range items {
		if item.(redirectItem).redirect.ID == s.id && s.id != "" {
			m.redirects.Select(index)
			return
		}
	}
	for index, item := range items {
		if item.(redirectItem).redirect.Source == s.source && s.source != "" {
			m.redirects.Select(index)
			return
		}
	}
	m.redirects.Select(min(max(0, s.index), max(0, len(items)-1)))
}

func (m *model) setDisplay(items []domain.Redirect, adapters []list.Item) tea.Cmd {
	anchor := m.selection()
	if anchor.id == "" && m.filterRestore != nil && m.filterRestore.navigation == m.navigationRevision && m.filterRestore.query == m.queryRevision {
		anchor = *m.filterRestore
	}
	m.items = items
	m.dataRevision++
	cmd := m.redirects.SetItems(adapters)
	m.resizeList()
	if cmd == nil {
		m.filterRestore = nil
		m.restoreSelection(anchor)
	} else {
		m.filterRestore = &anchor
	}
	return tagFilterCommand(cmd, m.dataRevision, m.queryRevision)
}

func (m *model) acceptFilter(msg filterMsg) {
	if msg.data != m.dataRevision || msg.query != m.queryRevision {
		return
	}
	anchor := m.selection()
	if m.filterRestore != nil && m.filterRestore.navigation == m.navigationRevision && m.filterRestore.query == m.queryRevision {
		anchor = *m.filterRestore
	}
	m.redirects, _ = m.redirects.Update(msg.matches)
	// Bubbles does not update pagination upon receiving FilterMatchesMsg.
	m.resizeList()
	m.restoreSelection(anchor)
	m.filterRestore = nil
}

func (m *model) updateList(msg tea.Msg) tea.Cmd {
	oldQuery := m.redirects.FilterValue()
	if keyMsg, ok := msg.(tea.KeyPressMsg); ok && !m.redirects.SettingFilter() {
		km := m.redirects.KeyMap
		if key.Matches(keyMsg, km.CursorUp, km.CursorDown, km.NextPage, km.PrevPage, km.GoToStart, km.GoToEnd) {
			m.navigationRevision++
		}
	}
	var cmd tea.Cmd
	m.redirects, cmd = m.redirects.Update(msg)
	if oldQuery != m.redirects.FilterValue() {
		m.queryRevision++
		m.filterRestore = nil
	}
	m.resizeList()
	return tagFilterCommand(cmd, m.dataRevision, m.queryRevision)
}
