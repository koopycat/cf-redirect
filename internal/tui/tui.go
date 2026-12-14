// Package tui implements the focused interactive redirect editor.
package tui

import (
	"context"
	"errors"
	"fmt"
	"image/color"
	"io"
	"strings"
	"sync"

	"charm.land/bubbles/v2/help"
	"charm.land/bubbles/v2/key"
	"charm.land/bubbles/v2/list"
	"charm.land/bubbles/v2/paginator"
	"charm.land/bubbles/v2/spinner"
	"charm.land/bubbles/v2/textinput"
	tea "charm.land/bubbletea/v2"
	"charm.land/lipgloss/v2"
	"github.com/charmbracelet/x/ansi"

	"github.com/koopycat/cf-redirect/internal/app"
	"github.com/koopycat/cf-redirect/internal/cloudflare"
	"github.com/koopycat/cf-redirect/internal/domain"
	"github.com/koopycat/cf-redirect/internal/planner"
	"github.com/koopycat/cf-redirect/internal/textsafe"
)

// styles depend on the terminal background, which Bubble Tea reports
// asynchronously; dark is assumed until the BackgroundColorMsg arrives.
type styles struct {
	isDark                   bool
	accent                   color.Color
	title, muted, selected   lipgloss.Style
	added, updated, deleted  lipgloss.Style
	errorTitle, errorMessage lipgloss.Style
}

func newStyles(isDark bool) styles {
	lightDark := lipgloss.LightDark(isDark)
	rose := lightDark(lipgloss.Color("#7f284f"), lipgloss.Color("#d4769d"))
	muted := lightDark(lipgloss.Color("#666666"), lipgloss.Color("#999999"))
	red := lightDark(lipgloss.Color("#a12a35"), lipgloss.Color("#f08089"))
	return styles{
		isDark:       isDark,
		accent:       rose,
		title:        lipgloss.NewStyle().Bold(true).Foreground(rose),
		muted:        lipgloss.NewStyle().Foreground(muted),
		selected:     lipgloss.NewStyle().Foreground(rose).Bold(true),
		added:        lipgloss.NewStyle().Foreground(lightDark(lipgloss.Color("#287a4b"), lipgloss.Color("#70c995"))),
		updated:      lipgloss.NewStyle().Foreground(lightDark(lipgloss.Color("#8a5b00"), lipgloss.Color("#e2b451"))),
		deleted:      lipgloss.NewStyle().Foreground(red),
		errorTitle:   lipgloss.NewStyle().Foreground(red).Bold(true),
		errorMessage: lipgloss.NewStyle().Foreground(red),
	}
}

// API adds progressive reads to the executor's deliberately narrow interface.
type API interface {
	app.RedirectAPI
	ListItemsPage(context.Context, string, string, string) (cloudflare.ItemsPage, error)
}

type appliedMsg struct {
	generation uint64
	report     app.Report
	err        error
}

type progressTracker struct {
	mu      sync.RWMutex
	message string
}

func (p *progressTracker) set(message string) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.message = message
}

func (p *progressTracker) get() string {
	p.mu.RLock()
	defer p.mu.RUnlock()
	return p.message
}

type mode int

const (
	listMode mode = iota
	formMode
	planMode
)

type keys struct {
	add, edit, delete, refresh, cancel, quit key.Binding
}

func newKeys() keys {
	return keys{
		add:     key.NewBinding(key.WithKeys("a"), key.WithHelp("a", "add")),
		edit:    key.NewBinding(key.WithKeys("e"), key.WithHelp("e", "edit")),
		delete:  key.NewBinding(key.WithKeys("d"), key.WithHelp("d", "delete")),
		refresh: key.NewBinding(key.WithKeys("r"), key.WithHelp("r", "refresh/retry")),
		cancel:  key.NewBinding(key.WithKeys("esc"), key.WithHelp("esc", "back")),
		quit:    key.NewBinding(key.WithKeys("q", "ctrl+c"), key.WithHelp("q", "quit")),
	}
}

// redirectItem is the small adapter between the domain model and bubbles/list.
type redirectItem struct {
	redirect domain.Redirect
	search   string
}

func (i redirectItem) FilterValue() string { return i.search }

type redirectDelegate struct {
	narrow bool
	styles styles
}

func (d redirectDelegate) Height() int {
	if d.narrow {
		return 2
	}
	return 1
}
func (redirectDelegate) Spacing() int { return 0 }
func (redirectDelegate) Update(tea.Msg, *list.Model) tea.Cmd {
	return nil
}

func (d redirectDelegate) Render(w io.Writer, m list.Model, index int, value list.Item) {
	item, ok := value.(redirectItem)
	if !ok || m.Width() <= 0 {
		return
	}

	width := max(1, m.Width()-2) // reserve the selection marker
	source := safeTerminalText(item.redirect.Source)
	target := safeTerminalText(item.redirect.Target)
	if comment := safeTerminalText(item.redirect.Comment); comment != "" {
		target += d.styles.muted.Render("  " + comment)
	}

	var line string
	if d.narrow {
		line = ansi.Truncate(source, width, "…") + "\n  " + d.styles.muted.Render("→ ") + ansi.Truncate(target, max(1, width-4), "…")
	} else {
		arrow := d.styles.muted.Render("  →  ")
		available := max(2, width-lipgloss.Width(arrow))
		sourceWidth := available / 2
		line = ansi.Truncate(source, sourceWidth, "…") + arrow + ansi.Truncate(target, available-sourceWidth, "…")
	}
	if index == m.Index() && !m.SettingFilter() {
		fmt.Fprint(w, d.styles.selected.Render("› "+line)) //nolint:errcheck
		return
	}
	fmt.Fprint(w, "  "+line) //nolint:errcheck
}

type model struct {
	api                API
	ctx                context.Context
	cancel             context.CancelFunc
	loadCtx            context.Context
	loadCancel         context.CancelFunc
	generation         uint64
	cursor             string
	cursors            cloudflare.CursorHistory
	incoming           []domain.Redirect
	incomingItems      []list.Item
	refreshing         bool
	ready              bool
	incomplete         bool
	blocked            bool
	unresolved         bool
	lastReport         app.Report
	nextErr            error
	dataRevision       uint64
	queryRevision      uint64
	navigationRevision uint64
	filterRestore      *selection
	accountID, listID  string
	items              []domain.Redirect
	redirects          list.Model
	mode               mode
	source, target     textinput.Model
	editing            bool
	plan               planner.Plan
	loading            bool
	applying           bool
	applyCancel        context.CancelFunc
	applyGeneration    uint64
	progress           *progressTracker
	interrupted        bool
	err                error
	status             string
	width, height      int
	spin               spinner.Model
	keys               keys
	styles             styles
}

// Run starts the full-screen terminal interface.
func Run(ctx context.Context, client API, accountID, listID string) error {
	return run(ctx, client, accountID, listID)
}

// run also allows the asynchronous lifecycle to be exercised without a real
// terminal. Every exit, including program errors, cancels arbitrary HTTP cmds.
func run(ctx context.Context, client API, accountID, listID string, options ...tea.ProgramOption) error {
	m := newModelContext(ctx, client, accountID, listID)
	defer m.cancel()
	// Normal quit cancels work immediately, but must let Bubble Tea shut down
	// gracefully. Only cancellation by the caller should kill the program.
	options = append(options, tea.WithContext(ctx))
	_, err := tea.NewProgram(m, options...).Run()
	return err
}

func newModel(client API, accountID, listID string) model {
	return newModelContext(context.Background(), client, accountID, listID)
}

func newModelContext(ctx context.Context, client API, accountID, listID string) model {
	keys := newKeys()
	redirects := list.New(nil, redirectDelegate{}, 0, 0)
	redirects.SetShowTitle(false)
	redirects.SetShowFilter(true)
	redirects.SetShowStatusBar(true)
	redirects.SetShowPagination(true)
	redirects.SetShowHelp(true)
	// Avoid constructing thousands of dots on every resize/update before
	// Bubbles decides they will not fit and falls back to numeric pagination.
	redirects.Paginator.Type = paginator.Arabic
	redirects.SetStatusBarItemName("redirect", "redirects")
	redirects.Filter = list.UnsortedFilter
	redirects.FilterInput.Prompt = "Search: "
	redirects.FilterInput.CharLimit = 500
	redirects.KeyMap.Filter = key.NewBinding(key.WithKeys("/"), key.WithHelp("/", "search"))
	redirects.KeyMap.NextPage = key.NewBinding(key.WithKeys("right", "l", "pgdown", "f"), key.WithHelp("→/l/pgdn", "next page"))
	redirects.KeyMap.Quit = keys.quit

	source := textinput.New()
	source.Prompt = "Source URL: "
	source.CharLimit = 2048
	target := textinput.New()
	target.Prompt = "Target URL: "
	target.CharLimit = 2048
	s := spinner.New()
	s.Spinner = spinner.Line
	m := model{
		api:       client,
		accountID: accountID,
		listID:    listID,
		redirects: redirects,
		source:    source,
		target:    target,
		spin:      s,
		keys:      keys,
		loading:   true,
		status:    "Loading redirects…",
		progress:  &progressTracker{},
	}
	m.ctx, m.cancel = context.WithCancel(ctx)
	m.startLoad()
	m.applyStyles(newStyles(true))
	return m
}

// applyStyles restyles the model and every embedded bubble for the terminal
// background.
func (m *model) applyStyles(s styles) {
	m.styles = s
	m.setDelegate()

	listStyles := list.DefaultStyles(s.isDark)
	listStyles.TitleBar = lipgloss.NewStyle()
	listStyles.StatusBar = s.muted
	listStyles.StatusEmpty = s.muted
	listStyles.StatusBarActiveFilter = lipgloss.NewStyle()
	listStyles.StatusBarFilterCount = s.muted
	listStyles.NoItems = s.muted
	listStyles.PaginationStyle = lipgloss.NewStyle()
	listStyles.HelpStyle = s.muted.PaddingTop(1)
	listStyles.ActivePaginationDot = s.selected.SetString("•")
	listStyles.InactivePaginationDot = s.muted.SetString("•")
	listStyles.ArabicPagination = s.muted
	listStyles.DividerDot = s.muted.SetString(" • ")
	m.redirects.Styles = listStyles
	// The list copies these styles into its children only at construction.
	m.redirects.Paginator.ActiveDot = listStyles.ActivePaginationDot.String()
	m.redirects.Paginator.InactiveDot = listStyles.InactivePaginationDot.String()
	m.redirects.Help.Styles = help.DefaultStyles(s.isDark)

	filterStyles := textinput.DefaultStyles(s.isDark)
	filterStyles.Focused.Prompt = s.title
	filterStyles.Blurred.Prompt = s.title
	filterStyles.Cursor.Color = s.accent
	m.redirects.FilterInput.SetStyles(filterStyles)

	inputStyles := textinput.DefaultStyles(s.isDark)
	m.source.SetStyles(inputStyles)
	m.target.SetStyles(inputStyles)
}

func (m *model) setDelegate() {
	m.redirects.SetDelegate(redirectDelegate{narrow: m.width < 75 && m.height >= 8, styles: m.styles})
}

func (m model) Init() tea.Cmd {
	return tea.Batch(tea.RequestBackgroundColor, m.spin.Tick, m.load())
}

func (m model) load() tea.Cmd {
	client, ctx := m.api, m.loadCtx
	accountID, listID, generation, cursor := m.accountID, m.listID, m.generation, m.cursor
	return func() tea.Msg {
		page, err := client.ListItemsPage(ctx, accountID, listID, cursor)
		return pageMsg{generation: generation, cursor: cursor, page: page, err: err}
	}
}

func (m model) apply(ctx context.Context) tea.Cmd {
	plan := m.plan
	progress := m.progress
	generation := m.applyGeneration
	return func() tea.Msg {
		executor := app.Executor{
			API:          m.api,
			AccountID:    m.accountID,
			ListID:       m.listID,
			PollInterval: cloudflare.DefaultBulkPollInterval,
			Progress:     progress.set,
			LiveProgress: true,
		}
		report, err := executor.Apply(ctx, plan)
		return appliedMsg{generation: generation, report: report, err: err}
	}
}

func (m *model) resizeList() {
	m.setDelegate()
	// Keep provenance and read-only state outside the list, even when search
	// hides the list's own status bar. Short terminals prioritize rows/help.
	m.redirects.SetShowStatusBar(m.height >= 12)
	m.redirects.SetShowPagination(m.height >= 10)
	m.redirects.SetShowHelp(false)
	m.redirects.Help.ShowAll = m.redirects.Help.ShowAll && m.height >= 16
	m.redirects.Help.SetWidth(max(1, m.width))
	helpHeight := 0
	if m.height >= 7 {
		helpHeight = lipgloss.Height(m.listHelp())
	}
	minimumListHeight := 2 // filter line and one wide row
	if m.width < 75 && m.height >= 8 {
		minimumListHeight++ // stacked source/target
	}
	if m.height >= 12 {
		minimumListHeight++ // list status
	}
	if m.height >= 10 {
		minimumListHeight += 2 // paginator and separator
	}
	if m.redirects.Help.ShowAll && 4+helpHeight+minimumListHeight > m.height {
		m.redirects.Help.ShowAll = false
		helpHeight = lipgloss.Height(m.listHelp())
	}
	m.redirects.SetSize(max(1, m.width), max(1, m.height-4-helpHeight))
	// Searching an empty/withdrawn dataset is still useful during a load.
	m.redirects.KeyMap.Filter.SetEnabled(!m.redirects.SettingFilter())
}

func redirectItems(items []domain.Redirect) []list.Item {
	result := make([]list.Item, len(items))
	for i, item := range items {
		result[i] = redirectItem{redirect: item, search: strings.Join([]string{item.Source, item.Target, item.Comment}, " ")}
	}
	return result
}

func (m model) Update(msg tea.Msg) (tea.Model, tea.Cmd) {
	var cmds []tea.Cmd
	switch v := msg.(type) {
	case tea.WindowSizeMsg:
		m.width, m.height = v.Width, v.Height
		m.source.SetWidth(max(1, v.Width-lipgloss.Width(m.source.Prompt)-1))
		m.target.SetWidth(max(1, v.Width-lipgloss.Width(m.target.Prompt)-1))
		m.resizeList()
	case tea.BackgroundColorMsg:
		m.applyStyles(newStyles(v.IsDark()))
	case spinner.TickMsg:
		if m.loading || m.applying {
			var cmd tea.Cmd
			m.spin, cmd = m.spin.Update(v)
			cmds = append(cmds, cmd)
		}
	case filterMsg:
		m.acceptFilter(v)
	case list.FilterMatchesMsg:
		// Untagged results cannot prove which query or immutable dataset they
		// belong to. Every list command is wrapped, including nested batches.
	case pageMsg:
		cmds = append(cmds, m.acceptPage(v))
	case appliedMsg:
		if v.generation != m.applyGeneration {
			break
		}
		m.applying = false
		m.ready = false
		m.lastReport = v.report
		if m.applyCancel != nil {
			m.applyCancel()
			m.applyCancel = nil
		}
		m.mode = listMode
		m.plan = planner.Plan{}
		if errors.Is(v.err, context.Canceled) {
			m.interrupted = true
			m.status = "Stopped waiting locally; a submitted Cloudflare operation may still finish. Press q/esc to exit, then reopen to verify."
			break
		}
		if v.err != nil {
			m.pushError(v.err)
			m.unresolved = m.unresolved || reportUnresolved(v.report)
			m.status = "Apply failed"
		} else {
			m.status = "Plan applied"
		}
		// A full read is mandatory even after failure. It is not proof that
		// an unknown/pending asynchronous mutation has finished.
		m.startLoad()
		cmds = append(cmds, m.spin.Tick, m.load())
	case tea.PasteMsg:
		if !m.applying && !m.interrupted && m.err == nil && (m.mode == formMode || m.redirects.SettingFilter()) {
			cmds = append(cmds, m.updateInput(v))
		}
	case tea.KeyPressMsg:
		if m.applying {
			if key.Matches(v, m.keys.quit) || key.Matches(v, m.keys.cancel) {
				if m.applyCancel != nil {
					m.applyCancel()
					m.applyCancel = nil
					m.status = "Stopping local wait; Cloudflare may still finish a submitted operation…"
				}
			}
			break
		}
		if m.interrupted {
			if key.Matches(v, m.keys.quit) || key.Matches(v, m.keys.cancel) {
				m.cancel()
				return m, tea.Quit
			}
			break
		}
		// Error acknowledgement never changes scan authority. A background
		// failure waits behind an unread apply error instead of replacing it.
		if m.err != nil {
			m.err, m.nextErr = m.nextErr, nil
			break
		}
		if m.mode == formMode {
			if !m.canMutate() || key.Matches(v, m.keys.cancel) {
				m.mode = listMode
				m.source.Blur()
				m.target.Blur()
				break
			}
			if v.Code == tea.KeyEnter {
				if m.source.Focused() {
					m.source.Blur()
					cmds = append(cmds, m.target.Focus())
				} else {
					m.makeFormPlan()
				}
				break
			}
			cmds = append(cmds, m.updateInput(v))
			break
		}
		if m.mode == planMode {
			if !m.canMutate() || key.Matches(v, m.keys.cancel) {
				m.mode = listMode
				m.plan = planner.Plan{}
				break
			}
			if strings.EqualFold(v.String(), "y") {
				ctx, cancel := context.WithCancel(m.ctx)
				m.ready = false
				m.applyGeneration++
				m.applying = true
				m.applyCancel = cancel
				m.progress = &progressTracker{}
				m.status = "Starting apply… · q/esc stops waiting locally"
				cmds = append(cmds, m.spin.Tick, m.apply(ctx))
			}
			break
		}
		if m.redirects.SettingFilter() {
			if key.Matches(v, m.redirects.KeyMap.AcceptWhileFiltering) && m.redirects.FilterValue() != "" {
				// Bubbles clears zero-result queries on every acceptance binding.
				// A match can arrive on a later page or from an in-flight filter.
				// Preserve the input/caret while leaving filter editing.
				input := m.redirects.FilterInput
				m.redirects.SetFilterState(list.FilterApplied)
				m.redirects.FilterInput = input
				m.redirects.FilterInput.Blur()
				m.resizeList()
			} else {
				cmds = append(cmds, m.updateInput(v))
			}
			break
		}
		switch {
		case key.Matches(v, m.keys.quit):
			m.cancel()
			return m, tea.Quit
		case key.Matches(v, m.keys.refresh):
			m.startLoad()
			cmds = append(cmds, m.spin.Tick, m.load())
		case key.Matches(v, m.keys.add) && m.canMutate():
			m.editing = false
			m.source.SetValue("")
			m.target.SetValue("")
			m.target.Blur()
			m.mode = formMode
			cmds = append(cmds, m.source.Focus())
		case key.Matches(v, m.keys.edit) && m.canMutate():
			if item, ok := m.current(); ok {
				m.editing = true
				m.source.SetValue(item.Source)
				m.target.SetValue(item.Target)
				m.target.Blur()
				m.mode = formMode
				cmds = append(cmds, m.source.Focus())
			}
		case key.Matches(v, m.keys.delete) && m.canMutate():
			if item, ok := m.current(); ok {
				p, err := planner.DeleteRedirect(m.items, item.ID)
				m.openPlan(p, err)
			}
		default:
			cmds = append(cmds, m.updateList(v))
		}
	default:
		// Route cursor/blink messages without coupling commands to a Program.
		if !m.applying && !m.interrupted && m.err == nil {
			cmds = append(cmds, m.updateInput(msg))
		}
	}
	m.configureHelp()
	m.resizeList()
	return m, tea.Batch(cmds...)
}

// updateInput sends typed or pasted text to the focused form field, or to the
// list while its search filter is being edited.
func (m *model) updateInput(msg tea.Msg) tea.Cmd {
	var cmd tea.Cmd
	switch {
	case m.mode != formMode:
		return m.updateList(msg)
	case m.source.Focused():
		m.source, cmd = m.source.Update(msg)
	default:
		m.target, cmd = m.target.Update(msg)
	}
	return cmd
}

func (m *model) makeFormPlan() {
	if !m.canMutate() {
		m.mode = listMode
		m.plan = planner.Plan{}
		return
	}
	var p planner.Plan
	var err error
	if m.editing {
		item, ok := m.current()
		if !ok {
			return
		}
		p, err = planner.EditRedirect(m.items, item.ID, m.source.Value(), m.target.Value())
	} else {
		p, err = planner.AddRedirect(m.items, domain.New(m.source.Value(), m.target.Value()))
	}
	m.openPlan(p, err)
}

func (m *model) openPlan(p planner.Plan, err error) {
	if !m.canMutate() {
		m.mode = listMode
		m.plan = planner.Plan{}
		return
	}
	if err != nil {
		m.err = err
		return
	}
	m.err = nil
	m.plan = p
	m.mode = planMode
}

func (m model) current() (domain.Redirect, bool) {
	item, ok := m.redirects.SelectedItem().(redirectItem)
	if !ok {
		return domain.Redirect{}, false
	}
	return item.redirect, true
}

func (m model) View() tea.View {
	v := tea.NewView(m.content())
	v.AltScreen = true
	return v
}

func (m model) content() string {
	if m.width == 0 {
		return "Loading…"
	}
	header := m.styles.title.Render("cf-redirect") + "  " + m.styles.muted.Render("list "+safeTerminalText(m.listID))
	header = ansi.Truncate(header, max(1, m.width), "…")
	var body string
	switch m.mode {
	case formMode:
		action := "Add redirect"
		if m.editing {
			action = "Edit redirect"
		}
		body = m.styles.title.Render(action) + "\n\n" + m.source.View() + "\n" + m.target.View() + "\n\n" + m.styles.muted.Render("Enter advances/reviews · Esc cancels")
	case planMode:
		body = m.planView()
	default:
		// Bubbles' empty/status labels describe this display. The scan scope
		// above them identifies loaded/previous rows; never rewrite rendered
		// labels globally, since comments and search input may contain them.
		body = m.redirects.View()
		if m.height >= 7 {
			body += "\n" + m.listHelp()
		}
	}
	state, scope := m.scanText()
	state, scope = safeTerminalText(state), safeTerminalText(scope)
	if m.applying && m.progress != nil {
		if progress := m.progress.get(); progress != "" {
			state = safeTerminalText(progress) + " · q/esc stops waiting locally"
		}
	}
	if m.loading || m.applying {
		state = m.spin.View() + " " + state
	}
	state = ansi.Truncate(state, max(1, m.width), "…")
	if m.err != nil {
		// Errors render as a dedicated block the user must acknowledge, so the
		// full message stays on screen instead of flashing past in the status.
		body = m.errorView()
	}
	scope = ansi.Truncate(scope, max(1, m.width), "…")
	content := header + "\n" + m.styles.muted.Render(state) + "\n" + m.styles.muted.Render(scope) + "\n\n" + body
	lines := strings.Split(content, "\n")
	for i := range lines {
		lines[i] = ansi.Truncate(lines[i], max(1, m.width), "…")
	}
	return strings.Join(lines, "\n")
}

// errorView renders an error the user can read at their own pace. It is shown
// until any key is pressed (see Update), so long Cloudflare messages no longer
// flash by.
func (m model) errorView() string {
	msg := ansi.Wrap(safeTerminalText(m.err.Error()), max(1, m.width-2), "")
	title := m.styles.errorTitle.Render("Error")
	block := m.styles.errorMessage.Render(msg)
	return title + "\n\n" + block + "\n\n" + m.styles.muted.Render("Press any key to dismiss")
}

func (m model) planView() string {
	a, u, d := m.plan.Counts()
	var b strings.Builder
	title := fmt.Sprintf("Review plan  %d add · %d update · %d delete", a, u, d)
	b.WriteString(m.styles.title.Render(ansi.Truncate(title, max(1, m.width), "…")) + "\n\n")
	for _, c := range m.plan.Changes {
		var line string
		var style lipgloss.Style
		switch c.Kind {
		case planner.Add:
			line = "+ " + c.After.Source + " → " + c.After.Target
			style = m.styles.added
		case planner.Update:
			line = "~ " + c.Before.Source + " → " + c.Before.Target + "  =>  " + c.After.Source + " → " + c.After.Target
			style = m.styles.updated
		case planner.Delete:
			line = "- " + c.Before.Source
			style = m.styles.deleted
		}
		line = ansi.Wrap(safeTerminalText(line), max(1, m.width), "/?&=._")
		b.WriteString(style.Render(line))
		b.WriteByte('\n')
	}
	b.WriteString("\n" + m.styles.muted.Render("Press y to apply this plan · Esc cancels"))
	return strings.TrimSuffix(b.String(), "\n")
}

func safeTerminalText(value string) string { return textsafe.StripControls(value) }
