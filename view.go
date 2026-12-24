package main

import (
	"cmp"
	"fmt"
	"image/color"
	"strings"
	"time"

	"charm.land/bubbles/v2/help"
	"charm.land/bubbles/v2/key"
	"charm.land/bubbles/v2/progress"
	tea "charm.land/bubbletea/v2"
	"charm.land/lipgloss/v2"
	"charm.land/lipgloss/v2/table"
	"github.com/charmbracelet/x/ansi"
)

type theme struct{ name, err, warn, ok, accent, frame string }

var themes = []theme{
	{"terminal", "9", "11", "10", "14", "8"},
	{"dracula", "#ff5555", "#f1fa8c", "#50fa7b", "#bd93f9", "#6272a4"},
	{"nord", "#bf616a", "#ebcb8b", "#a3be8c", "#88c0d0", "#4c566a"},
	{"gruvbox", "#fb4934", "#fabd2f", "#b8bb26", "#83a598", "#928374"},
}

var (
	red, yellow, green, accent, dim lipgloss.Style
	bold                            = lipgloss.NewStyle().Bold(true)
	cell                            = lipgloss.NewStyle().Padding(0, 1)
)

// A terminal narrower than this gets shorter meters and sparklines.
const wide = 160

var shortKinds = map[string]string{"HorizontalPodAutoscaler": "HPA", "PersistentVolumeClaim": "PVC"}

func fg(colour string) lipgloss.Style {
	return lipgloss.NewStyle().Foreground(lipgloss.Color(colour))
}

func setTheme(t theme) {
	red, yellow, green, accent, dim = fg(t.err), fg(t.warn), fg(t.ok), fg(t.accent), fg(t.frame)
}

func sevStyle(sev int) lipgloss.Style {
	if sev == sevErr {
		return red
	}
	return yellow
}

func helper(width int) help.Model {
	h := help.New()
	h.SetWidth(width)
	h.ShortSeparator = " │ "
	h.Styles = help.Styles{Ellipsis: dim, ShortKey: accent, ShortSeparator: dim, FullKey: accent, FullSeparator: dim}
	return h
}

func label(text string) string { return " " + bold.Render(text) + " " }

func joinLabels(labels ...string) string {
	return strings.Join(labels, dim.Render("─"))
}

func edge(left, right, start, end string, inner int) string {
	start = ansi.Truncate(start, max(inner-2-lipgloss.Width(end), 0), "")
	fill := max(inner-2-lipgloss.Width(start)-lipgloss.Width(end), 0)
	return dim.Render(left+"─") + start + dim.Render(strings.Repeat("─", fill)) + end + dim.Render("─"+right)
}

// box frames body with labels set into the borders: title and note on top, keys and count below.
// A zero width or height fits the content.
func box(title, note, keys, count, body string, width, height int) string {
	lines := strings.Split(body, "\n")
	if width == 0 {
		width = max(lipgloss.Width(title)+lipgloss.Width(note), lipgloss.Width(keys)+lipgloss.Width(count)) + 4
		for _, line := range lines {
			width = max(width, lipgloss.Width(line)+2)
		}
	}
	if height > 0 {
		for len(lines) < height-2 {
			lines = append(lines, "")
		}
		lines = lines[:max(height-2, 0)]
	}
	inner := width - 2
	side := dim.Render("│")
	out := []string{edge("╭", "╮", title, note, inner)}
	for _, line := range lines {
		line = ansi.Truncate(line, inner, "…")
		out = append(out, side+line+strings.Repeat(" ", inner-lipgloss.Width(line))+side)
	}
	return strings.Join(append(out, edge("╰", "╯", keys, count, inner)), "\n")
}

func overlay(base, top string, width, height int) string {
	x, y := max((width-lipgloss.Width(top))/2, 0), max((height-lipgloss.Height(top))/2, 0)
	return lipgloss.NewCompositor(lipgloss.NewLayer(base), lipgloss.NewLayer(top).X(x).Y(y).Z(1)).Render()
}

func meter(ok, total, cells int) string {
	filled, colours := 0, []color.Color{accent.GetForeground(), green.GetForeground()}
	if total > 0 {
		// Rounding down keeps one cell empty while anything is unhealthy.
		filled = ok * cells / total
	}
	if ok < total {
		colours = []color.Color{yellow.GetForeground()}
	}
	if ok*10 < total*9 {
		colours = []color.Color{red.GetForeground()}
	}
	bar := progress.New(progress.WithWidth(cells), progress.WithoutPercentage(),
		progress.WithFillCharacters('■', '■'), progress.WithColors(colours...))
	bar.EmptyColor = dim.GetForeground()
	// The quarter cell keeps a whole number of cells whether the bar rounds or truncates.
	return bar.ViewAs(min((float64(filled)+0.25)/float64(cells), 1)) + fmt.Sprintf(" %d/%d", ok, total)
}

func percent(n int) string {
	switch {
	case n < 0:
		return dim.Render("-")
	case n > busyPercent:
		return red.Render(fmt.Sprintf("%d%%", n))
	case n > 70:
		return yellow.Render(fmt.Sprintf("%d%%", n))
	}
	return fmt.Sprintf("%d%%", n)
}

// churn shows the nodes added and removed in the last hour, in the warning colour when a quarter of the cluster turned over.
func churn(st stats) string {
	if st.added+st.removed == 0 {
		return dim.Render("-")
	}
	text := fmt.Sprintf("+%d −%d", st.added, st.removed)
	if (st.added+st.removed)*4 >= max(st.nodes, 1)*2 {
		return yellow.Render(text)
	}
	return text
}

func age(d time.Duration) string {
	switch {
	case d < time.Minute:
		return fmt.Sprintf("%ds", max(int(d.Seconds()), 0))
	case d < time.Hour:
		return fmt.Sprintf("%dm", int(d.Minutes()))
	case d < 48*time.Hour:
		return fmt.Sprintf("%dh", int(d.Hours()))
	}
	return fmt.Sprintf("%dd", int(d.Hours()/24))
}

func newTable(headers ...string) *table.Table {
	return table.New().Headers(headers...).Wrap(false).
		BorderTop(false).BorderBottom(false).BorderLeft(false).BorderRight(false).BorderColumn(false).BorderHeader(false)
}

// fitted renders a table at its natural width, and squeezes it only when that is wider than the space.
// Given a width outright, the table would spread short columns across it.
func fitted(t *table.Table, width int) string {
	out := t.Render()
	if width > 0 && lipgloss.Width(out) > width {
		out = t.Width(width).Render()
	}
	return out
}

func headerOr(style func(row, col int) lipgloss.Style) table.StyleFunc {
	return func(row, col int) lipgloss.Style {
		if row == table.HeaderRow {
			return cell.Inherit(dim).Bold(true)
		}
		return style(row, col)
	}
}

func count(n int, style lipgloss.Style) string {
	if n == 0 {
		return dim.Render("0")
	}
	return style.Bold(true).Render(fmt.Sprint(n))
}

func (m model) summary(width int) string {
	samples, cells := historyLength, 10
	if width > 0 && width < wide {
		samples, cells = historyLength/2, 6
	}
	newest := -1
	for _, state := range m.clusters {
		newest = max(newest, minor(state.version))
	}
	t := newTable("", "Cluster", "Ver", "Nodes", "Pods", "CPU", "Mem", "Churn", "Err", "Warn", "History")
	for i, cluster := range m.contexts {
		state := m.clusters[cluster]
		name := cluster
		if m.filter == i+1 {
			name = accent.Bold(true).Render("▸ " + name)
		}
		tally := map[int]int{}
		for _, found := range m.clusterIssues(cluster, false) {
			tally[found.sev]++
		}
		mood := dim
		if tally[sevErr] > 0 {
			mood = red
		} else if tally[sevWarn] > 0 {
			mood = yellow
		}
		recent := m.history[cluster]
		trend := mood.Render(sparkline(recent[max(len(recent)-samples, 0):]))
		version := dim.Render("-")
		if v := minor(state.version); v >= 0 {
			version = fmt.Sprintf("1.%d", v)
			if v < newest {
				version = yellow.Render(version)
			}
		}
		switch {
		case !state.loaded:
			t.Row(m.spin.View(), name, "", "", "", "", "", "", "", "", "")
		case state.err != nil:
			status := "ERROR"
			if unreachable(state.err) {
				status = "DOWN"
			}
			t.Row(red.Render("●"), name, version, red.Bold(true).Render(status), "", "", "", "", count(tally[sevErr], red), "", trend)
		default:
			dot := mood
			if tally[sevErr]+tally[sevWarn] == 0 {
				dot = green
			}
			st := state.stats
			t.Row(dot.Render("●"), name, version, meter(st.nodesOK, st.nodes, cells), meter(st.podsOK, st.pods, cells),
				percent(st.cpu), percent(st.mem), churn(st), count(tally[sevErr], red), count(tally[sevWarn], yellow), trend)
		}
	}
	return fitted(t.StyleFunc(headerOr(func(int, int) lipgloss.Style { return cell })), width)
}

// issueTable renders issues[first:first+rows]; selected is an index into issues, or -1 for none.
func (m model) issueTable(issues []issue, width, first, rows, selected int) string {
	shown := issues[first:min(first+rows, len(issues))]
	t := newTable("", "Cluster", "Kind", "Namespace", "Name", "Problem")
	for _, found := range shown {
		marker := ""
		if m.isNew(found) {
			marker = "new"
		}
		t.Row(marker, found.cluster, cmp.Or(shortKinds[found.kind], found.kind), found.namespace, found.name, found.problem)
	}
	return fitted(t.StyleFunc(headerOr(func(row, col int) lipgloss.Style {
		style := sevStyle(shown[row].sev)
		switch {
		case m.isMuted(shown[row]):
			style = dim.Strikethrough(true)
		case col == 0:
			style = accent.Bold(true)
		}
		return cell.Inherit(style).Reverse(first+row == selected)
	})), width)
}

func (m model) clustersBox(width, height int) string {
	note := "updated " + m.updated.Format("15:04:05")
	if m.pending > 0 {
		note = fmt.Sprintf("%s refreshing %d/%d", m.spin.View(), len(m.contexts)-m.pending, len(m.contexts))
	}
	labels := []string{label(note), label(m.interval.String()), label(themes[m.theme].name)}
	if m.cfg.Notify {
		labels = append(labels, label("notify"))
	}
	var hint string
	if text := m.authHint(); text != "" {
		hint = " " + red.Bold(true).Render(text) + " "
	}
	return box(label("clusters"), joinLabels(labels...), hint, "", m.summary(max(width-2, 0)), width, height)
}

// filterLabels names the filters that apply to both the issues and the events panel.
func (m model) filterLabels() []string {
	var labels []string
	if m.filter != 0 {
		labels = append(labels, label(m.contexts[m.filter-1]))
	}
	if m.search.Focused() {
		labels = append(labels, " "+m.search.View()+" ")
	} else if m.search.Value() != "" {
		labels = append(labels, " "+accent.Render("/")+bold.Render(m.search.Value())+" ")
	}
	if m.cfg.HideTest {
		labels = append(labels, label("test hidden"))
	}
	return labels
}

func (m model) flashLabel(width int) string {
	if m.flash == "" {
		return ""
	}
	return " " + accent.Render(ansi.Truncate(m.flash, max(width/2, 10), "…")) + " "
}

func (m model) issuesBox(issues []issue, width, height, selected int) string {
	labels := []string{label("issues")}
	if m.errorsOnly {
		labels = append(labels, label("errors only"))
	}
	labels = append(labels, m.filterLabels()...)
	if muted := m.mutedCount(); muted > 0 {
		state := "muted"
		if m.showMuted {
			state = "muted shown"
		}
		labels = append(labels, label(fmt.Sprintf("%d %s", muted, state)))
	}
	rows := len(issues)
	if height > 0 {
		rows = m.visibleRows()
	}
	first := max(min(selected-rows/2, len(issues)-rows), 0)
	var body, keys string
	switch {
	case len(issues) > 0:
		body = m.issueTable(issues, max(width-2, 0), first, rows, selected)
	case m.pending == 0:
		body = " " + green.Render("No errors or concerns.")
	}
	position := fmt.Sprint(len(issues))
	if selected >= 0 && len(issues) > 0 {
		position = fmt.Sprintf("%d/%d", selected+1, len(issues))
	}
	if height > 0 {
		keys = " " + helper(width-lipgloss.Width(position)-8).ShortHelpView(listKeys) + " "
	}
	return box(joinLabels(labels...), m.flashLabel(width), keys, label(position), body, width, height)
}

// eventsBox lists warning events newest first. A zero height shows the first 15.
func (m model) eventsBox(width, height int) string {
	rows := 15
	if height > 0 {
		rows = max(height-3, 0)
	}
	events := m.events()
	now := time.Now()
	dimmed, total := 5, len(events)
	var t *table.Table
	if m.groupEvents {
		groups := groupEvents(events)
		dimmed, total = 6, len(groups)
		t = newTable("Age", "Cluster", "Namespace", "Kind", "Reason", "Objects", "×", "Message")
		for _, g := range groups[:min(len(groups), rows)] {
			t.Row(age(now.Sub(g.last)), g.cluster, g.namespace, g.kind, g.reason, fmt.Sprint(g.objects), fmt.Sprint(g.count), ansi.Truncate(g.message, 100, "…"))
		}
	} else {
		t = newTable("Age", "Cluster", "Namespace", "Object", "Reason", "×", "Message")
		for _, e := range events[:min(len(events), rows)] {
			t.Row(age(now.Sub(e.last)), e.cluster, e.namespace, e.kind+"/"+e.name, e.reason, fmt.Sprint(e.count), ansi.Truncate(e.message, 100, "…"))
		}
	}
	body := fitted(t.StyleFunc(headerOr(func(_, col int) lipgloss.Style {
		switch col {
		case 0, dimmed:
			return cell.Inherit(dim)
		case 4:
			return cell.Inherit(yellow)
		}
		return cell
	})), max(width-2, 0))
	var failed []string
	for _, cluster := range m.shownClusters() {
		if m.clusters[cluster].eventsErr != nil {
			failed = append(failed, cluster)
		}
	}
	var note string
	if len(failed) > 0 {
		text := fmt.Sprintf("events not listed for %d: %s", len(failed), strings.Join(failed, ", "))
		if width > 0 {
			// edge shortens the title to fit but not this note.
			text = ansi.Truncate(text, max(width-24, 0), "…")
		}
		note = " " + red.Render(text) + " "
	}
	if total == 0 {
		body = ""
		if len(failed) == 0 && m.pending == 0 {
			body = " " + green.Render("No warning events.")
		}
	}
	labels := []string{label("events")}
	if m.groupEvents {
		labels = append(labels, label("grouped"))
	}
	return box(joinLabels(append(labels, m.filterLabels()...)...), note, "", label(fmt.Sprint(total)), body, width, height)
}

func (m model) detailBox() string {
	d := m.detail
	name := d.name
	if d.target != "" {
		name = d.target
	}
	title := label(strings.Join(strings.Fields(strings.ToLower(d.kind)+" "+d.namespace+" "+name), " "))
	if d.kind != "Cluster" {
		for i := len(views) - 1; i >= 0; i-- {
			tab := " " + accent.Render(views[i][:1]) + dim.Render(views[i][1:]) + " "
			if views[i] == m.view {
				tab = label(accent.Underline(true).Render(views[i]))
			}
			title = joinLabels(tab, title)
		}
	}
	note := label(d.cluster)
	if m.flash != "" {
		note = m.flashLabel(m.width)
	}
	status := []string{label(fmt.Sprintf("%.0f%%", m.pane.ScrollPercent()*100))}
	if m.stream != nil {
		status = append([]string{label(m.spin.View() + " following")}, status...)
	}
	keys := paneKeys
	switch {
	case m.paneSearch.Focused():
		keys = searchKeys
		status = append([]string{" " + m.paneSearch.View() + " "}, status...)
	case m.paneSearch.Value() != "":
		found := fmt.Sprintf("%d found, n/N to move", m.hits)
		status = append([]string{" " + accent.Render("/") + bold.Render(m.paneSearch.Value()) + " " + dim.Render(found) + " "}, status...)
	}
	position := joinLabels(status...)
	body := " " + strings.ReplaceAll(m.pane.View(), "\n", "\n ")
	if m.loading {
		body = " " + m.spin.View() + " loading " + m.view
	}
	shortKeys := " " + helper(m.width-lipgloss.Width(position)-8).ShortHelpView(keys) + " "
	return box(title, note, shortKeys, position, body, m.width, m.height)
}

func (m model) menuBox() string {
	var lines []string
	for i, item := range m.menu.items {
		marker, name := "  ", item
		if m.menu.kind == "theme" {
			name = fmt.Sprintf("%-10s", item)
		}
		if i == m.menu.cursor {
			marker, name = accent.Render("▸ "), bold.Render(name)
		}
		line := " " + marker + name + " "
		if m.menu.kind == "theme" {
			t := themes[i]
			line += fg(t.err).Render("●") + " " + fg(t.warn).Render("●") + " " + fg(t.ok).Render("●") + " " + fg(t.accent).Render("■■■") + fg(t.frame).Render("■■■") + " "
		}
		lines = append(lines, line)
	}
	keys := " " + helper(40).ShortHelpView(menuKeys) + " "
	return box(label(m.menu.title), "", keys, "", strings.Join(lines, "\n"), 0, 0)
}

func (m model) helpBox() string {
	h, groups := helper(0), allKeys()
	keys := h.FullHelpView(groups)
	if lipgloss.Width(keys) > m.width-6 {
		// Help drops the columns that do not fit, so a narrow terminal gets two rows of two instead.
		keys = h.FullHelpView(groups[:2]) + "\n\n" + h.FullHelpView(groups[2:])
	}
	if lipgloss.Width(keys) > m.width-6 {
		keys = ""
		for _, group := range groups {
			keys += h.FullHelpView([][]key.Binding{group}) + "\n"
		}
		keys = strings.TrimSuffix(keys, "\n")
	}
	keys += "\n\n" + dim.Bold(true).Render("about") + "\n" + bold.Render("kdash "+version) + "\n" + about + "\n" + accent.Render(repository)
	return box(label("keys"), "", "", label("any key closes"), " "+strings.ReplaceAll(keys, "\n", " \n ")+" ", 0, 0)
}

func (m model) View() tea.View {
	var content string
	small := m.width < 40 || m.height < m.clustersHeight()+5
	switch {
	case small:
		content = "terminal too small"
	case m.detail != nil:
		content = m.detailBox()
	default:
		issuesHeight, eventsHeight := m.panelHeights()
		content = m.clustersBox(m.width, m.clustersHeight()) + "\n" + m.issuesBox(m.issues(), m.width, issuesHeight, m.cursor)
		if eventsHeight > 0 {
			content += "\n" + m.eventsBox(m.width, eventsHeight)
		}
	}
	switch {
	case small:
	case m.showHelp:
		content = overlay(content, m.helpBox(), m.width, m.height)
	case m.menu != nil:
		content = overlay(content, m.menuBox(), m.width, m.height)
	}
	view := tea.NewView(content)
	view.AltScreen = true
	return view
}
