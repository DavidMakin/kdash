// kdash shows a read-only health overview of every cluster in the kubeconfig.
package main

import (
	"cmp"
	"flag"
	"fmt"
	"io"
	"os"
	"os/exec"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"charm.land/bubbles/v2/key"
	"charm.land/bubbles/v2/spinner"
	"charm.land/bubbles/v2/textinput"
	"charm.land/bubbles/v2/viewport"
	tea "charm.land/bubbletea/v2"
	"charm.land/lipgloss/v2"
	"github.com/charmbracelet/x/ansi"
	"k8s.io/klog/v2"
)

const (
	historyLength = 20
	// Version, certificates and volume usage change slowly, so only every slowEvery-th refresh fetches them.
	slowEvery = 10
	// An issue counts as new for this many refreshes after it first appears.
	newFor = 3
)

// loadLimit is how long a refresh waits for one cluster before reporting it as timed out.
var loadLimit = 90 * time.Second

// version is stamped by the release build.
var version = "dev"

const (
	about      = "Read-only Kubernetes dashboard"
	repository = "https://github.com/DavidMakin/kdash"
)

func bind(shown, does string, keys ...string) key.Binding {
	return key.NewBinding(key.WithKeys(keys...), key.WithHelp(shown, does))
}

var (
	keyUp          = bind("↑/k", "up", "up", "k")
	keyDown        = bind("↓/j", "down", "down", "j")
	keyPageUp      = bind("pgup", "page up", "pgup")
	keyPageDown    = bind("pgdn/space", "page down", "pgdown", "space")
	keyTop         = bind("g/home", "first issue", "home", "g")
	keyBottom      = bind("G/end", "last issue", "end", "G")
	keyOpen        = bind("enter", "open", "enter")
	keySearch      = bind("/", "filter", "/")
	keyCluster     = bind("tab", "cluster", "tab")
	keyPrevCluster = bind("shift+tab", "previous cluster", "shift+tab")
	keyErrorsOnly  = bind("e", "errors only", "e")
	keyMute        = bind("m", "mute", "m")
	keyShowMuted   = bind("M", "show muted", "M")
	keyHideTest    = bind("P", "hide test namespaces", "P")
	keyEvents      = bind("w", "events panel", "w")
	keyGroup       = bind("v", "group events", "v")
	keyNotify      = bind("N", "notifications", "N")
	keyTheme       = bind("t", "theme", "t")
	keyRefresh     = bind("r", "refresh", "r")
	keyCopy        = bind("y", "copy kubectl command", "y")
	keyPickTool    = bind("T", "choose k9s or sofka", "T")
	keyTool        = bind("K", "open in k9s or sofka", "K")
	keyFollow      = bind("f", "follow logs", "f")
	keyNext        = bind("n", "next match", "n")
	keyPrev        = bind("N", "previous match", "N")
	keyHelp        = bind("?", "help", "?")
	keyQuit        = bind("q", "quit", "q", "ctrl+c")
	keyBack        = bind("esc", "back", "esc", "q", "enter", "backspace")

	// Shown in help only, never matched. They carry keys because help hides a binding that has none.
	keyMove    = bind("↑↓", "select", "up", "down")
	keyScroll  = bind("↑↓", "scroll", "up", "down")
	keyPan     = bind("←→", "pan", "left", "right")
	keyClear   = bind("esc", "clear filter, then quit", "esc")
	keyFind    = bind("/", "search", "/")
	keyUnfind  = bind("esc", "clear search, then back", "esc")
	listKeys   = []key.Binding{keyMove, keyOpen, keySearch, keyCluster, keyMute, keyHideTest, keyTool, keyHelp, keyQuit}
	paneKeys   = []key.Binding{keyScroll, keyFind, keyFollow, keyTool, keyCopy, keyBack, keyHelp}
	menuKeys   = []key.Binding{keyMove, keyOpen, keyBack}
	searchKeys = []key.Binding{keyOpen, keyUnfind}
)

func allKeys() [][]key.Binding {
	pane := []key.Binding{keyOpen}
	for _, view := range views {
		pane = append(pane, bind(view[:1], view, view[:1]))
	}
	return [][]key.Binding{
		{keyUp, keyDown, keyPageUp, keyPageDown, keyTop, keyBottom, keyRefresh, keyHelp, keyQuit},
		{keySearch, keyCluster, keyPrevCluster, keyErrorsOnly, keyMute, keyShowMuted, keyHideTest, keyClear},
		append(pane, keyFollow, keyFind, keyNext, keyPrev, keyPan, keyUnfind),
		{keyEvents, keyGroup, keyNotify, keyTheme, keyCopy, keyTool, keyPickTool},
	}
}

type resultMsg struct {
	cluster string
	state   clusterState
}

type inspectMsg struct {
	of         issue
	view, text string
}

type streamMsg struct {
	generation int
	lines      []string
	done       bool
}

type (
	startMsg struct{}
	tickMsg  struct{}
	toolMsg  struct{ err error }
)

// menu is a list the user picks one of. values holds what each item stands for.
type menu struct {
	kind, title   string
	items, values []string
	cursor        int
}

type model struct {
	contexts      []string
	clusters      map[string]clusterState
	history       map[string][]int
	loads         map[string]int  // successful loads per cluster
	firstSeen     map[string]int  // the load on which an issue, by seenKey, first appeared
	alerted       map[string]bool // objects, by muteKey, already seen with an error
	pending       int
	refreshes     int
	interval      time.Duration
	updated       time.Time
	width, height int
	cursor        int
	selected      issue
	spin          spinner.Model
	spinning      bool
	search        textinput.Model
	flash         string
	loading       bool
	showHelp      bool
	showEvents    bool
	groupEvents   bool
	showMuted     bool
	errorsOnly    bool
	filter        int // 0 shows every cluster, n shows contexts[n-1]
	theme         int
	themeBefore   int
	menu          *menu
	cfg           config
	cfgPath       string
	hide          *regexp.Regexp
	tool          string
	detail        *issue
	view          string
	pane          viewport.Model
	paneText      string
	paneSearch    textinput.Model
	hits          int
	stream        *logStream
	streamGen     int
	logLines      []string
}

func (m *model) startRefresh() tea.Cmd {
	slow := m.refreshes%slowEvery == 0
	m.refreshes++
	m.pending = len(m.contexts)
	cmds := make([]tea.Cmd, len(m.contexts))
	for i, cluster := range m.contexts {
		prev := m.clusters[cluster]
		// A cluster that has never loaded fully gets a full load now, not on the next slow refresh.
		full := slow || !prev.full
		cmds[i] = func() tea.Msg { return resultMsg{cluster, loadWithin(loadLimit, cluster, prev, full)} }
	}
	return tea.Batch(cmds...)
}

func (m model) tick() tea.Cmd {
	return tea.Tick(m.interval, func(time.Time) tea.Msg { return tickMsg{} })
}

func (m model) Init() tea.Cmd {
	return tea.Batch(func() tea.Msg { return startMsg{} }, m.tick())
}

// busy reports whether anything on screen is in progress and so shows the spinner.
func (m model) busy() bool { return m.pending > 0 || m.loading || m.stream != nil }

func (m model) hidden(namespace string) bool {
	return namespace != "" && m.hide.MatchString(namespace)
}

func (m model) isMuted(i issue) bool { return len(mutedBy(m.cfg.Muted, i)) > 0 }

// seenKey includes the severity, so a warning that turns into an error counts as a new issue.
func seenKey(i issue) string { return muteKey(i) + "|" + strconv.Itoa(i.sev) }

func (m model) isNew(i issue) bool {
	first := m.firstSeen[seenKey(i)]
	return first > 1 && m.loads[i.cluster]-first < newFor
}

func (m model) clusterIssues(cluster string, withMuted bool) []issue {
	state := m.clusters[cluster]
	var all []issue
	if state.err != nil {
		all = append(all, issue{sev: sevErr, cluster: cluster, kind: "Cluster", problem: state.err.Error()})
	}
	// Appending to a nil or full slice copies, so the filter below cannot disturb the stored issues.
	all = append(all, state.issues...)
	return slices.DeleteFunc(all, func(i issue) bool {
		return m.cfg.HideTest && m.hidden(i.namespace) || !withMuted && m.isMuted(i)
	})
}

func (m model) shownClusters() []string {
	if m.filter == 0 {
		return m.contexts
	}
	return m.contexts[m.filter-1 : m.filter]
}

func (m model) matches(fields ...string) bool {
	return strings.Contains(strings.ToLower(strings.Join(fields, " ")), strings.ToLower(m.search.Value()))
}

func (m model) issues() []issue {
	var all []issue
	for _, cluster := range m.shownClusters() {
		for _, found := range m.clusterIssues(cluster, m.showMuted) {
			if (!m.errorsOnly || found.sev == sevErr) && m.matches(found.cluster, found.kind, found.namespace, found.name, found.problem) {
				all = append(all, found)
			}
		}
	}
	sortIssues(all)
	return all
}

func (m model) events() []event {
	var all []event
	for _, cluster := range m.shownClusters() {
		for _, e := range m.clusters[cluster].events {
			if !(m.cfg.HideTest && m.hidden(e.namespace)) && m.matches(e.cluster, e.namespace, e.kind, e.name, e.reason, e.message) {
				all = append(all, e)
			}
		}
	}
	sortEvents(all)
	return all
}

func (m model) mutedCount() int {
	n := 0
	for _, cluster := range m.shownClusters() {
		n += len(m.clusterIssues(cluster, true)) - len(m.clusterIssues(cluster, false))
	}
	return n
}

func (m model) authHint() string {
	var errs []error
	for _, cluster := range m.contexts {
		if state := m.clusters[cluster]; state.loaded {
			errs = append(errs, state.err)
		}
	}
	if len(errs) < len(m.contexts) {
		return ""
	}
	return authHint(errs)
}

// record stores a cluster's refresh and returns the notification for errors that are new with it.
func (m *model) record(cluster string, state clusterState) tea.Cmd {
	before := m.clusters[cluster]
	m.clusters[cluster] = state
	m.pending--
	m.updated = time.Now()
	var fresh []issue
	if state.err == nil {
		m.loads[cluster]++
		current, objects := map[string]bool{}, map[string]bool{}
		for _, i := range state.issues {
			id, object := seenKey(i), muteKey(i)
			current[id], objects[object] = true, true
			if _, seen := m.firstSeen[id]; !seen {
				m.firstSeen[id] = m.loads[cluster]
			}
			if i.sev == sevErr && !m.alerted[object] {
				m.alerted[object] = true
				// What the first load finds was already there, so it is not news.
				if m.loads[cluster] > 1 && !m.hidden(i.namespace) && !m.isMuted(i) {
					fresh = append(fresh, i)
				}
			}
		}
		for id := range m.firstSeen {
			if strings.HasPrefix(id, cluster+"|") && !current[id] {
				delete(m.firstSeen, id)
			}
		}
		// An object stays alerted while it has any issue, so one flapping between warning and error notifies once.
		for object := range m.alerted {
			if strings.HasPrefix(object, cluster+"|") && !objects[object] {
				delete(m.alerted, object)
			}
		}
	}
	samples := append(m.history[cluster], len(m.clusterIssues(cluster, false)))
	m.history[cluster] = samples[max(len(samples)-historyLength, 0):]
	down := issue{sev: sevErr, cluster: cluster, kind: "Cluster", problem: fmt.Sprint(state.err)}
	if state.err != nil && before.loaded && before.err == nil && !m.isMuted(down) {
		fresh = append(fresh, down)
	}
	if !m.cfg.Notify || len(fresh) == 0 {
		return nil
	}
	return notify(cluster, fresh)
}

func notify(cluster string, fresh []issue) tea.Cmd {
	lines := make([]string, 0, 4)
	for _, i := range fresh[:min(len(fresh), 3)] {
		lines = append(lines, strings.Join(strings.Fields(i.kind+" "+i.namespace+" "+i.name), " ")+": "+i.problem)
	}
	if len(fresh) > 3 {
		lines = append(lines, fmt.Sprintf("and %d more", len(fresh)-3))
	}
	title := fmt.Sprintf("kdash: %d new error(s) on %s", len(fresh), cluster)
	return func() tea.Msg {
		// Best effort: a desktop without notify-send just gets no notification.
		_ = exec.Command("notify-send", "--app-name=kdash", "--urgency=critical", title, strings.Join(lines, "\n")).Run()
		return nil
	}
}

func (m *model) saveConfig() {
	if err := m.cfg.save(m.cfgPath); err != nil {
		m.flash = "config not saved: " + err.Error()
	}
}

func (m *model) openMuteMenu(i issue) {
	if rules := mutedBy(m.cfg.Muted, i); len(rules) > 0 {
		m.cfg.Muted = slices.DeleteFunc(m.cfg.Muted, func(rule string) bool { return slices.Contains(rules, rule) })
		m.flash = "unmuted: " + strings.Join(rules, ", ")
		m.saveConfig()
		return
	}
	choice := &menu{kind: "mute", title: "mute"}
	add := func(item string, fields ...string) {
		choice.items, choice.values = append(choice.items, item), append(choice.values, strings.Join(fields, "|"))
	}
	add("this issue", i.cluster, i.kind, i.namespace, i.name)
	if i.kind != "Cluster" {
		if i.namespace != "" {
			add(fmt.Sprintf("every %s in namespace %s", i.kind, i.namespace), i.cluster, i.kind, i.namespace, "*")
			add("everything in namespace "+i.namespace, i.cluster, "*", i.namespace, "*")
		}
		add(fmt.Sprintf("every %s in this cluster", i.kind), i.cluster, i.kind, "*", "*")
	}
	m.menu = choice
}

func (m *model) openThemeMenu() {
	m.themeBefore = m.theme
	m.menu = &menu{kind: "theme", title: "theme", cursor: m.theme}
	for _, t := range themes {
		m.menu.items, m.menu.values = append(m.menu.items, t.name), append(m.menu.values, t.name)
	}
}

func (m *model) openToolMenu() {
	m.menu = &menu{kind: "tool", title: "tool for K", items: []string{"automatic: the first one installed"}, values: []string{""}}
	for _, tool := range tools {
		item := tool
		if !installed(tool) {
			item += " (not installed)"
		}
		m.menu.items, m.menu.values = append(m.menu.items, item), append(m.menu.values, tool)
	}
	m.menu.cursor = slices.Index(m.menu.values, m.cfg.Tool)
}

func (m *model) copyCommand(i issue, view string) tea.Cmd {
	args := command(i, view)
	if args == nil {
		m.flash = "nothing to copy"
		return nil
	}
	text := "kubectl " + strings.Join(args, " ")
	m.flash = "copied: " + text
	return tea.SetClipboard(text)
}

var installed = func(name string) bool { _, err := exec.LookPath(name); return err == nil }

func (m *model) openTool(i issue) tea.Cmd {
	tool, err := pickTool(cmp.Or(m.tool, m.cfg.Tool), installed)
	if err != nil {
		m.flash = err.Error()
		return nil
	}
	args := toolCommand(tool, i)
	return tea.ExecProcess(exec.Command(args[0], args[1:]...), func(err error) tea.Msg { return toolMsg{err} })
}

func (m *model) setPaneText(text string) {
	// Colour codes would be searched as text and counted as matches.
	text = ansi.Strip(text)
	m.paneText = text
	m.pane.SetContent(text)
	m.applySearch()
}

func (m *model) applySearch() {
	m.pane.ClearHighlights()
	m.hits = 0
	if query := m.paneSearch.Value(); query != "" {
		found := regexp.MustCompile("(?i)"+regexp.QuoteMeta(query)).FindAllStringIndex(m.paneText, -1)
		m.hits = len(found)
		m.pane.SetHighlights(found)
	}
}

func (m *model) stopFollow() {
	if m.stream != nil {
		m.stream.stop()
		m.stream = nil
	}
	m.streamGen++
}

func (m model) waitForLogs() tea.Cmd {
	stream, generation := m.stream, m.streamGen
	return func() tea.Msg {
		lines, done := stream.next()
		return streamMsg{generation, lines, done}
	}
}

func (m *model) toggleFollow() tea.Cmd {
	if m.stream != nil {
		m.stopFollow()
		return nil
	}
	if m.view != "logs" {
		m.flash = "follow works in the logs view"
		return nil
	}
	stream, err := followLogs(*m.detail)
	if err != nil {
		m.flash = "cannot follow: " + err.Error()
		return nil
	}
	m.streamGen++
	// The stream replays the tail the view already shows, so the text starts again from it.
	m.stream, m.logLines, m.loading = stream, nil, false
	return m.waitForLogs()
}

func (m *model) inspect(view string) tea.Cmd {
	selected := *m.detail
	m.stopFollow()
	m.view = view
	m.pane = viewport.New(viewport.WithWidth(m.width-3), viewport.WithHeight(m.height-2))
	m.pane.HighlightStyle, m.pane.SelectedHighlightStyle = yellow.Reverse(true), accent.Reverse(true).Bold(true)
	if selected.kind == "Cluster" {
		m.setPaneText(selected.problem)
		return nil
	}
	m.setPaneText("")
	m.loading = true
	return func() tea.Msg { return inspectMsg{selected, view, inspect(selected, view)} }
}

func (m *model) closePane() {
	m.stopFollow()
	m.detail, m.loading = nil, false
	m.paneSearch.Reset()
	m.paneSearch.Blur()
}

func (m model) clustersHeight() int { return len(m.contexts) + 3 }

func (m model) panelHeights() (issues, events int) {
	rest := m.height - m.clustersHeight()
	if m.showEvents && rest >= 14 {
		events = max(rest/3, 6)
	}
	return rest - events, events
}

// The issues box spends three rows on its frame and column header.
func (m model) visibleRows() int {
	issues, _ := m.panelHeights()
	return max(issues-3, 1)
}

// typeInto feeds a key to a focused text input. enter keeps the text, esc discards it.
func typeInto(input *textinput.Model, msg tea.KeyPressMsg) tea.Cmd {
	switch msg.String() {
	case "esc":
		input.Reset()
		input.Blur()
	case "enter":
		input.Blur()
	default:
		var cmd tea.Cmd
		*input, cmd = input.Update(msg)
		return cmd
	}
	return nil
}

func (m *model) menuKey(msg tea.KeyPressMsg) {
	choice := m.menu
	switch {
	case key.Matches(msg, keyUp):
		choice.cursor = (choice.cursor + len(choice.items) - 1) % len(choice.items)
	case key.Matches(msg, keyDown):
		choice.cursor = (choice.cursor + 1) % len(choice.items)
	case key.Matches(msg, keyOpen):
		m.menu = nil
		switch choice.kind {
		case "tool":
			m.cfg.Tool = choice.values[choice.cursor]
			m.flash = "K opens " + cmp.Or(m.cfg.Tool, "the first of "+strings.Join(tools, ", ")+" that is installed")
			if m.tool != "" {
				m.flash = "saved, but -tool " + m.tool + " takes precedence in this run"
			}
		case "mute":
			m.cfg.Muted = addRule(m.cfg.Muted, choice.values[choice.cursor])
			m.flash = "muted: " + choice.values[choice.cursor]
		default:
			m.cfg.Theme = choice.values[choice.cursor]
		}
		m.saveConfig()
	case key.Matches(msg, keyBack):
		m.menu = nil
		if choice.kind == "theme" {
			choice.cursor = m.themeBefore
		}
	}
	if choice.kind == "theme" {
		m.theme = choice.cursor
		setTheme(themes[m.theme])
	}
}

func (m *model) paneKey(msg tea.KeyPressMsg) tea.Cmd {
	switch {
	case msg.String() == "esc" && m.paneSearch.Value() != "":
		m.paneSearch.Reset()
		m.applySearch()
	case key.Matches(msg, keyHelp):
		m.showHelp = true
	case key.Matches(msg, keyBack):
		m.closePane()
	case key.Matches(msg, keyFind):
		return m.paneSearch.Focus()
	case key.Matches(msg, keyNext):
		m.pane.HighlightNext()
	case key.Matches(msg, keyPrev):
		m.pane.HighlightPrevious()
	case key.Matches(msg, keyCopy):
		return m.copyCommand(*m.detail, m.view)
	case key.Matches(msg, keyTool):
		return m.openTool(*m.detail)
	case key.Matches(msg, keyFollow):
		return m.toggleFollow()
	default:
		for _, view := range views {
			if view[:1] == msg.String() {
				if view == m.view {
					return nil
				}
				return m.inspect(view)
			}
		}
		var cmd tea.Cmd
		m.pane, cmd = m.pane.Update(msg)
		return cmd
	}
	return nil
}

func (m *model) listKey(msg tea.KeyPressMsg) tea.Cmd {
	issues := m.issues()
	var selected *issue
	if len(issues) > 0 {
		selected = &issues[m.cursor]
	}
	switch {
	case msg.String() == "esc" && m.search.Value() != "":
		m.search.Reset()
	case msg.String() == "esc", key.Matches(msg, keyQuit):
		return tea.Quit
	case key.Matches(msg, keyHelp):
		m.showHelp = true
	case key.Matches(msg, keySearch):
		return m.search.Focus()
	case key.Matches(msg, keyShowMuted):
		m.showMuted = !m.showMuted
	case key.Matches(msg, keyHideTest):
		m.cfg.HideTest = !m.cfg.HideTest
		m.saveConfig()
	case key.Matches(msg, keyNotify):
		m.cfg.Notify = !m.cfg.Notify
		m.flash = "notifications off"
		if m.cfg.Notify {
			m.flash = "notifications on for new errors outside test namespaces"
			if !installed("notify-send") {
				m.flash = "notifications on, but notify-send is not installed"
			}
		}
		m.saveConfig()
	case key.Matches(msg, keyEvents):
		m.showEvents = !m.showEvents
	case key.Matches(msg, keyGroup):
		m.groupEvents = !m.groupEvents
	case key.Matches(msg, keyTheme):
		m.openThemeMenu()
	case key.Matches(msg, keyPickTool):
		m.openToolMenu()
	case key.Matches(msg, keyRefresh):
		if m.pending == 0 {
			return m.startRefresh()
		}
	case key.Matches(msg, keyErrorsOnly):
		m.errorsOnly = !m.errorsOnly
	case key.Matches(msg, keyCluster):
		m.filter = (m.filter + 1) % (len(m.contexts) + 1)
	case key.Matches(msg, keyPrevCluster):
		m.filter = (m.filter + len(m.contexts)) % (len(m.contexts) + 1)
	case key.Matches(msg, keyUp):
		m.cursor--
	case key.Matches(msg, keyDown):
		m.cursor++
	case key.Matches(msg, keyPageUp):
		m.cursor -= m.visibleRows()
	case key.Matches(msg, keyPageDown):
		m.cursor += m.visibleRows()
	case key.Matches(msg, keyTop):
		m.cursor = 0
	case key.Matches(msg, keyBottom):
		m.cursor = len(issues)
	case selected == nil:
	case key.Matches(msg, keyOpen):
		m.detail = selected
		return m.inspect(views[0])
	case key.Matches(msg, keyMute):
		m.openMuteMenu(*selected)
	case key.Matches(msg, keyCopy):
		return m.copyCommand(*selected, views[0])
	case key.Matches(msg, keyTool):
		return m.openTool(*selected)
	}
	return nil
}

func (m *model) keyPress(msg tea.KeyPressMsg) tea.Cmd {
	m.flash = ""
	if msg.String() == "ctrl+c" {
		m.stopFollow()
		return tea.Quit
	}
	switch {
	case m.showHelp:
		m.showHelp = false
	case m.menu != nil:
		m.menuKey(msg)
	case m.search.Focused():
		return typeInto(&m.search, msg)
	case m.paneSearch.Focused():
		cmd := typeInto(&m.paneSearch, msg)
		m.applySearch()
		return cmd
	case m.detail != nil:
		return m.paneKey(msg)
	default:
		return m.listKey(msg)
	}
	return nil
}

func (m model) Update(msg tea.Msg) (tea.Model, tea.Cmd) {
	var cmd tea.Cmd
	before := m.cursor
	switch msg := msg.(type) {
	case spinner.TickMsg:
		// The spinner stops ticking when nothing is in progress, so an idle screen is not redrawn.
		if m.spinning = m.busy(); m.spinning {
			m.spin, cmd = m.spin.Update(msg)
		}
	case tea.WindowSizeMsg:
		m.width, m.height = msg.Width, msg.Height
		m.pane.SetWidth(m.width - 3)
		m.pane.SetHeight(m.height - 2)
	case startMsg:
		cmd = m.startRefresh()
	case resultMsg:
		cmd = m.record(msg.cluster, msg.state)
	case inspectMsg:
		if m.detail != nil && *m.detail == msg.of && m.view == msg.view && m.loading {
			m.loading = false
			m.setPaneText(msg.text)
			if msg.view == "logs" || msg.view == "previous" {
				m.pane.GotoBottom()
			}
		}
	case streamMsg:
		if msg.generation == m.streamGen && m.stream != nil {
			stick := m.pane.AtBottom() || len(m.logLines) == 0
			m.logLines = append(m.logLines, msg.lines...)
			m.logLines = m.logLines[max(len(m.logLines)-maxLogLines, 0):]
			// Setting highlights jumps to a match, which must not pull a reader away from where they scrolled.
			at := m.pane.YOffset()
			m.setPaneText(strings.Join(m.logLines, "\n"))
			if m.pane.SetYOffset(at); stick {
				m.pane.GotoBottom()
			}
			if cmd = m.waitForLogs(); msg.done {
				m.stopFollow()
				m.flash, cmd = "log stream ended", nil
			}
		}
	case toolMsg:
		if msg.err != nil {
			m.flash = "tool failed: " + msg.err.Error()
		}
	case tickMsg:
		cmd = m.tick()
		if m.pending == 0 {
			cmd = tea.Batch(cmd, m.startRefresh())
		}
	case tea.KeyPressMsg:
		cmd = m.keyPress(msg)
	}
	if m.busy() && !m.spinning {
		m.spinning = true
		cmd = tea.Batch(cmd, m.spin.Tick)
	}
	issues := m.issues()
	// A cursor resting on the first row stays there, so new errors sorting to the top are not scrolled away.
	if m.cursor == before && before > 0 {
		m.cursor = locate(issues, m.selected, m.cursor)
	}
	m.cursor = max(min(m.cursor, len(issues)-1), 0)
	if len(issues) > 0 {
		m.selected = issues[m.cursor]
	}
	return m, cmd
}

func fail(code int, format string, args ...any) {
	fmt.Fprintf(os.Stderr, "kdash: "+format+"\n", args...)
	os.Exit(code)
}

func main() {
	interval := flag.Duration("n", time.Minute, "refresh interval")
	once := flag.Bool("once", false, "print the full report once and exit")
	showVersion := flag.Bool("version", false, "print the version and exit")
	flag.BoolVar(showVersion, "v", false, "print the version and exit")
	var names []string
	for _, t := range themes {
		names = append(names, t.name)
	}
	themeFlag := flag.String("theme", "", "colour theme: "+strings.Join(names, ", ")+" (then env KDASH_THEME, then the saved choice)")
	tool := flag.String("tool", "", "tool the K key opens: "+strings.Join(tools, " or ")+" (then the config, then the first one installed)")
	flag.Usage = func() {
		fmt.Fprintln(os.Stderr, "usage: kdash [-n 1m] [-once] [-theme NAME] [-tool NAME] [-version] [CONTEXT...]\ndefault: one context per cluster in the kubeconfig")
		flag.PrintDefaults()
	}
	flag.Parse()
	if *showVersion {
		fmt.Println("kdash", version)
		return
	}
	if *interval < 5*time.Second {
		fail(2, "-n must be at least 5s")
	}
	if *tool != "" && !slices.Contains(tools, *tool) {
		fail(2, "unknown tool %q, want one of: %s", *tool, strings.Join(tools, ", "))
	}

	contexts, err := kubeContexts()
	if flag.NArg() > 0 {
		contexts = flag.Args()
	}
	if len(contexts) == 0 {
		fail(1, "no kube contexts found: %v", err)
	}
	m := model{contexts: contexts, clusters: map[string]clusterState{}, history: map[string][]int{},
		loads: map[string]int{}, firstSeen: map[string]int{}, alerted: map[string]bool{}, interval: *interval, showEvents: true, groupEvents: true,
		cfgPath: configPath(), tool: *tool}
	if m.cfg, err = loadConfig(m.cfgPath); err != nil {
		fail(1, "%s is not valid: %v\nFix or remove it; kdash will not overwrite it.", m.cfgPath, err)
	}
	if m.cfg.Tool != "" && !slices.Contains(tools, m.cfg.Tool) {
		fail(1, "tool in %s is %q, want one of: %s", m.cfgPath, m.cfg.Tool, strings.Join(tools, ", "))
	}
	if m.hide, err = regexp.Compile(cmp.Or(m.cfg.HideNamespaces, defaultHideNamespaces)); err != nil {
		fail(1, "hide_namespaces in %s is not a valid regular expression: %v", m.cfgPath, err)
	}
	themeName := cmp.Or(*themeFlag, os.Getenv("KDASH_THEME"), m.cfg.Theme, themes[0].name)
	if m.theme = slices.Index(names, themeName); m.theme < 0 {
		fail(2, "unknown theme %q, want one of: %s", themeName, strings.Join(names, ", "))
	}
	setTheme(themes[m.theme])
	m.spin = spinner.New(spinner.WithSpinner(spinner.MiniDot))
	m.search, m.paneSearch = textinput.New(), textinput.New()
	m.search.Prompt, m.paneSearch.Prompt = "/", "/"
	m.search.SetWidth(24)
	m.paneSearch.SetWidth(24)

	if *once {
		var wg sync.WaitGroup
		var mu sync.Mutex
		for _, cluster := range contexts {
			wg.Go(func() {
				state := loadWithin(loadLimit, cluster, clusterState{}, true)
				mu.Lock()
				m.clusters[cluster] = state
				mu.Unlock()
			})
		}
		wg.Wait()
		m.updated = time.Now()
		// lipgloss drops the colour codes when the output is not a terminal.
		lipgloss.Println(m.clustersBox(0, 0))
		lipgloss.Println(m.issuesBox(m.issues(), 0, 0, -1))
		lipgloss.Println(m.eventsBox(0, 0))
		return
	}
	// Anything a credential helper or client-go's logger printed would land on top of the screen.
	if null, err := os.OpenFile(os.DevNull, os.O_WRONLY, 0); err == nil {
		helperStderr = null
	}
	klog.LogToStderr(false)
	klog.SetOutput(io.Discard)
	final, err := tea.NewProgram(m).Run()
	if last, ok := final.(model); ok {
		// A signal ends the program without passing through the quit key.
		last.stopFollow()
	}
	if err != nil {
		fail(1, "%v", err)
	}
}
