package tui

import "charm.land/bubbles/v2/key"

type listHelp struct {
	short []key.Binding
	full  [][]key.Binding
}

func (h listHelp) ShortHelp() []key.Binding  { return h.short }
func (h listHelp) FullHelp() [][]key.Binding { return h.full }

func (m model) listHelp() string {
	var bindings []key.Binding
	if m.redirects.SettingFilter() {
		bindings = []key.Binding{key.NewBinding(key.WithKeys("enter"), key.WithHelp("enter", "keep search")), m.redirects.KeyMap.CancelWhileFiltering}
	} else {
		move := key.NewBinding(key.WithKeys("up", "down"), key.WithHelp("↑/↓", "move"))
		refresh := key.NewBinding(key.WithKeys("r"), key.WithHelp("r", "refresh"))
		bindings = []key.Binding{move, m.redirects.KeyMap.Filter, refresh}
		if m.width >= 75 {
			bindings = append(bindings, m.keys.add, m.keys.edit, m.keys.delete)
		}
		bindings = append(bindings, m.keys.quit)
		if m.width >= 55 {
			bindings = append(bindings, m.redirects.KeyMap.ShowFullHelp)
		}
		if m.width <= 40 {
			bindings = bindings[1:]
		}
	}
	// Keep quit/back with the actions instead of a third column that vanishes
	// entirely on narrow terminals. The redirect delegate adds no help group.
	full := m.redirects.FullHelp()
	full[1] = append(full[1], full[2]...)
	full = full[:2]
	return m.redirects.Help.View(listHelp{short: bindings, full: full})
}
