package main

import (
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"regexp"
	"strings"
	"sync"
	"testing"
	"time"

	"charm.land/bubbles/v2/spinner"
	"charm.land/bubbles/v2/textinput"
	"charm.land/bubbles/v2/viewport"
	tea "charm.land/bubbletea/v2"
	"charm.land/lipgloss/v2"
)

func press(text string) tea.KeyPressMsg {
	switch text {
	case "enter":
		return tea.KeyPressMsg{Code: tea.KeyEnter}
	case "esc":
		return tea.KeyPressMsg{Code: tea.KeyEscape}
	case "down":
		return tea.KeyPressMsg{Code: tea.KeyDown}
	}
	return tea.KeyPressMsg{Code: []rune(text)[0], Text: text}
}

func send(t *testing.T, m model, msgs ...tea.Msg) model {
	t.Helper()
	for _, msg := range msgs {
		next, _ := m.Update(msg)
		m = next.(model)
	}
	return m
}

func typed(t *testing.T, m model, keys ...string) model {
	t.Helper()
	for _, k := range keys {
		m = send(t, m, press(k))
	}
	return m
}

var (
	crash  = issue{sev: sevErr, cluster: "old", kind: "Pod", namespace: "shop-prod", name: "web", problem: "CrashLoopBackOff"}
	cordon = issue{sev: sevWarn, cluster: "old", kind: "Node", name: "n1", problem: "cordoned"}
	cert   = issue{sev: sevWarn, cluster: "old", kind: "Certificate", namespace: "shop-test", name: "tls", problem: "renewal overdue by 2h"}
)

func testModel(t *testing.T) model {
	t.Helper()
	setTheme(themes[1])
	m := model{contexts: []string{"old", "new"}, history: map[string][]int{},
		loads: map[string]int{}, firstSeen: map[string]int{}, alerted: map[string]bool{}, hide: regexp.MustCompile(defaultHideNamespaces),
		cfgPath: filepath.Join(t.TempDir(), "config.json"), width: 130, height: 30, showEvents: true, groupEvents: true}
	m.search, m.paneSearch = textinput.New(), textinput.New()
	// As if the spinner were already running, so commands under test are not batched with its tick.
	m.spinning = true
	m.clusters = map[string]clusterState{
		"old": {loaded: true, version: "v1.35.9", issues: []issue{crash, cert, cordon}, events: []event{
			{cluster: "old", namespace: "shop-prod", kind: "Pod", name: "web", reason: "BackOff", message: "restarting", count: 1},
			{cluster: "old", namespace: "shop-test", kind: "Pod", name: "web", reason: "Unhealthy", message: "probe", count: 1}}},
		"new": {loaded: true, version: "v1.36.5", events: []event{{cluster: "new", reason: "FailedMount", count: 1}}},
	}
	return m
}

func saved(t *testing.T, m model) config {
	t.Helper()
	cfg, err := loadConfig(m.cfgPath)
	if err != nil {
		t.Fatal(err)
	}
	return cfg
}

func TestMuteMenu(t *testing.T) {
	m := testModel(t)
	m = typed(t, m, "m")
	want := []string{"old|Pod|shop-prod|web", "old|Pod|shop-prod|*", "old|*|shop-prod|*", "old|Pod|*|*"}
	if m.menu == nil || !reflect.DeepEqual(m.menu.values, want) {
		t.Fatalf("mute menu: got %+v, want rules %v", m.menu, want)
	}
	m = typed(t, m, "down", "down", "enter")
	if m.menu != nil || !reflect.DeepEqual(saved(t, m).Muted, []string{"old|*|shop-prod|*"}) {
		t.Fatalf("after choosing the namespace: menu %v, saved %v", m.menu, saved(t, m).Muted)
	}
	if got := m.issues(); len(got) != 2 || m.mutedCount() != 1 || len(m.clusterIssues("old", false)) != 2 {
		t.Errorf("muted issue still listed or counted: %+v, muted %d", got, m.mutedCount())
	}

	m = typed(t, m, "M")
	if got := m.issues(); len(got) != 3 || got[0] != crash {
		t.Fatalf("show muted: got %+v", got)
	}
	m = typed(t, m, "m")
	if m.menu != nil || len(saved(t, m).Muted) != 0 || m.mutedCount() != 0 {
		t.Errorf("m on a muted issue should unmute it: menu %v, saved %v", m.menu, saved(t, m).Muted)
	}

	m = typed(t, m, "m", "esc")
	if m.menu != nil || len(saved(t, m).Muted) != 0 {
		t.Errorf("esc should close the menu without muting: saved %v", saved(t, m).Muted)
	}
}

func TestHandWrittenMuteRulesApply(t *testing.T) {
	m := testModel(t)
	m.cfg.Muted = []string{"*|Certificate|*-test|*", "old|Node||n1"}
	if got := m.issues(); len(got) != 1 || got[0] != crash {
		t.Errorf("got %+v, want only the crash", got)
	}
}

func TestHideTestNamespaces(t *testing.T) {
	m := testModel(t)
	m = typed(t, m, "P")
	if !saved(t, m).HideTest {
		t.Error("the choice was not saved")
	}
	if got := m.issues(); !reflect.DeepEqual(got, []issue{crash, cordon}) {
		t.Errorf("issues: got %+v, want the prod pod and the cluster-scoped node", got)
	}
	if got := m.events(); len(got) != 2 || got[0].namespace == "shop-test" || got[1].namespace == "shop-test" {
		t.Errorf("events: got %+v, want none from shop-test", got)
	}
	if strings.Contains(m.summary(0), "tls") || len(m.clusterIssues("old", true)) != 2 {
		t.Error("hidden issues still counted for the cluster")
	}
	m = typed(t, m, "P")
	if len(m.issues()) != 3 {
		t.Errorf("P again should show them: %+v", m.issues())
	}
	for namespace, want := range map[string]bool{"test": true, "api-test": true, "x-dev": true, "staging": true, "prod": false, "contest": false, "test-runner": false, "": false} {
		if got := m.hidden(namespace); got != want {
			t.Errorf("hidden(%q) = %v, want %v", namespace, got, want)
		}
	}
}

func TestFiltersApplyToIssuesAndEvents(t *testing.T) {
	m := testModel(t)
	m.filter = 2
	if len(m.issues()) != 0 || len(m.events()) != 1 || m.events()[0].cluster != "new" {
		t.Errorf("cluster filter: issues %+v events %+v", m.issues(), m.events())
	}
	m.filter = 0
	m.search.SetValue("BACKOFF")
	if len(m.issues()) != 1 || len(m.events()) != 1 || m.events()[0].reason != "BackOff" {
		t.Errorf("text filter: issues %+v events %+v", m.issues(), m.events())
	}
}

func TestSummaryMarksClusterBehindNewestVersion(t *testing.T) {
	out := testModel(t).summary(0)
	if !strings.Contains(out, yellow.Render("1.35")) {
		t.Errorf("1.35 is not in the warning colour:\n%s", out)
	}
	if strings.Contains(out, yellow.Render("1.36")) || !strings.Contains(out, "1.36") {
		t.Errorf("1.36 should be shown without the warning colour:\n%s", out)
	}
}

func TestSummaryShowsChurn(t *testing.T) {
	m := testModel(t)
	state := m.clusters["new"]
	state.stats = stats{nodes: 10, nodesOK: 10, added: 3, removed: 2}
	m.clusters["new"] = state
	if out := m.summary(0); !strings.Contains(out, "+3 −2") {
		t.Errorf("churn missing:\n%s", out)
	}
}

func TestNewIssuesAreMarkedForThreeRefreshes(t *testing.T) {
	m := testModel(t)
	first := clusterState{loaded: true, issues: []issue{cordon}}
	m = send(t, m, resultMsg{"old", first})
	if m.isNew(cordon) {
		t.Error("an issue found by the first load is not new")
	}
	second := clusterState{loaded: true, issues: []issue{crash, cordon}}
	m = send(t, m, resultMsg{"old", second})
	if !m.isNew(crash) || m.isNew(cordon) {
		t.Errorf("second load: crash new %v, cordon new %v", m.isNew(crash), m.isNew(cordon))
	}
	if out := m.issueTable(m.issues(), 0, 0, 10, -1); strings.Count(out, "new") != 1 {
		t.Errorf("want exactly one row marked new:\n%s", out)
	}
	m = send(t, m, resultMsg{"old", second}, resultMsg{"old", second})
	if !m.isNew(crash) {
		t.Error("still new two refreshes later")
	}
	m = send(t, m, resultMsg{"old", second})
	if m.isNew(crash) {
		t.Error("no longer new on the third refresh after it appeared")
	}

	// A failed refresh is not a reason to forget, or to call everything new afterwards.
	m = send(t, m, resultMsg{"old", clusterState{loaded: true, err: errors.New("context deadline exceeded")}}, resultMsg{"old", second})
	if m.isNew(crash) || m.isNew(cordon) {
		t.Error("issues were marked new again after a failed refresh")
	}
	m = send(t, m, resultMsg{"old", first}, resultMsg{"old", second})
	if !m.isNew(crash) {
		t.Error("an issue that went away and came back is new again")
	}
}

func TestNotifyOnNewProdErrors(t *testing.T) {
	dir := t.TempDir()
	log := filepath.Join(dir, "sent")
	script := "#!/bin/sh\nprintf '%s\\n' \"$@\" >> " + log + "\n"
	if err := os.WriteFile(filepath.Join(dir, "notify-send"), []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
	sent := func() string { raw, _ := os.ReadFile(log); return string(raw) }
	deliver := func(m model, state clusterState) model {
		next, cmd := m.Update(resultMsg{"old", state})
		if cmd != nil {
			cmd()
		}
		return next.(model)
	}
	testErr := issue{sev: sevErr, cluster: "old", kind: "Pod", namespace: "shop-test", name: "api", problem: "ImagePullBackOff"}
	muted := issue{sev: sevErr, cluster: "old", kind: "Job", namespace: "batch", name: "scan", problem: "failed"}

	m := testModel(t)
	m.cfg.Muted = []string{"old|Job|batch|*"}
	m = typed(t, m, "N")
	if !saved(t, m).Notify {
		t.Fatal("N did not turn notifications on")
	}
	m = deliver(m, clusterState{loaded: true, issues: []issue{crash}})
	if sent() != "" {
		t.Fatalf("the first load notified: %q", sent())
	}
	prodErr := issue{sev: sevErr, cluster: "old", kind: "Deployment", namespace: "shop-prod", name: "api", problem: "rollout stuck"}
	m = deliver(m, clusterState{loaded: true, issues: []issue{crash, prodErr, testErr, muted, cordon}})
	got := sent()
	if !strings.Contains(got, "kdash: 1 new error(s) on old") || !strings.Contains(got, "Deployment shop-prod api: rollout stuck") {
		t.Errorf("notification missing or wrong: %q", got)
	}
	for _, unwanted := range []string{"shop-test", "scan", "cordoned", "CrashLoopBackOff"} {
		if strings.Contains(got, unwanted) {
			t.Errorf("notified about %q: %q", unwanted, got)
		}
	}

	os.Remove(log)
	worse := cordon
	worse.sev, worse.problem = sevErr, "NotReady"
	m = deliver(m, clusterState{loaded: true, issues: []issue{crash, prodErr, cordon, worse}})
	if got := sent(); !strings.Contains(got, "Node n1: NotReady") {
		t.Errorf("a warning that became an error did not notify: %q", got)
	}
	if !m.isNew(worse) {
		t.Error("the error is not marked new")
	}
	// A crash loop alternates between restarted (warning) and backing off (error); it is one piece of news.
	os.Remove(log)
	flapping := issue{sev: sevErr, cluster: "old", kind: "Pod", namespace: "shop-prod", name: "cart", problem: "CrashLoopBackOff"}
	restarted := flapping
	restarted.sev, restarted.problem = sevWarn, "restarted: Error (x4)"
	for _, state := range [][]issue{{flapping}, {restarted}, {flapping}, {restarted}, {flapping}} {
		m = deliver(m, clusterState{loaded: true, issues: append([]issue{crash, prodErr, cordon, worse}, state...)})
	}
	if got := strings.Count(sent(), "Pod shop-prod cart"); got != 1 {
		t.Errorf("a flapping pod notified %d times, want 1", got)
	}
	os.Remove(log)
	down := clusterState{loaded: true, err: errors.New("context deadline exceeded")}
	m = deliver(m, down)
	if got := sent(); !strings.Contains(got, "Cluster: context deadline exceeded") {
		t.Errorf("a cluster that stopped answering did not notify: %q", got)
	}
	os.Remove(log)
	if m = deliver(m, down); sent() != "" {
		t.Errorf("a cluster still down notified again: %q", sent())
	}
	m.cfg.Muted = append(m.cfg.Muted, "old|Cluster||")
	m = deliver(m, clusterState{loaded: true})
	if m = deliver(m, down); sent() != "" {
		t.Errorf("a muted cluster going down notified: %q", sent())
	}

	m = typed(t, m, "N")
	os.Remove(log)
	another := issue{sev: sevErr, cluster: "old", kind: "Deployment", namespace: "shop-prod", name: "db", problem: "0/1 available"}
	deliver(m, clusterState{loaded: true, issues: []issue{crash, prodErr, another}})
	if sent() != "" {
		t.Errorf("notified with notifications off: %q", sent())
	}
}

func TestAuthHintNeedsEveryClusterToFail(t *testing.T) {
	m := testModel(t)
	expired := clusterState{loaded: true, err: errors.New("getting credentials: exec: executable aws failed with exit code 255")}
	m.clusters["old"] = expired
	if m.authHint() != "" {
		t.Error("hint shown while one cluster still answers")
	}
	m.clusters["new"] = expired
	if out := m.clustersBox(130, 5); !strings.Contains(out, "aws sso login") {
		t.Errorf("hint missing:\n%s", out)
	}
	delete(m.clusters, "new")
	if m.authHint() != "" {
		t.Error("hint shown before every cluster has reported")
	}
}

func TestCursorStaysOnTopWhenErrorsArrive(t *testing.T) {
	m := testModel(t)
	m = send(t, m, resultMsg{"old", clusterState{loaded: true, issues: []issue{cordon}}})
	other := issue{sev: sevErr, cluster: "new", kind: "Pod", namespace: "ns", name: "web", problem: "CrashLoopBackOff"}
	m = send(t, m, resultMsg{"new", clusterState{loaded: true, issues: []issue{other}}})
	if m.cursor != 0 || m.selected != other {
		t.Errorf("cursor %d on %+v, want 0 on the new error", m.cursor, m.selected)
	}

	// Once the user has moved down, the selection follows its issue instead.
	m = typed(t, m, "down")
	another := issue{sev: sevErr, cluster: "new", kind: "Pod", namespace: "ns", name: "api", problem: "ImagePullBackOff"}
	m = send(t, m, resultMsg{"new", clusterState{loaded: true, issues: []issue{another, other}}})
	if m.selected != cordon || m.cursor != 2 {
		t.Errorf("cursor %d on %+v, want 2 on the node issue", m.cursor, m.selected)
	}
}

func openPane(t *testing.T, m model, text string) model {
	t.Helper()
	fakeKubectl(t, "printf '%s' '"+text+"'")
	next, cmd := m.Update(press("enter"))
	return send(t, next.(model), cmd())
}

func TestPaneSearch(t *testing.T) {
	m := openPane(t, testModel(t), "Error one\nfine\nan ERROR again\nérror with an accent, then error\n")
	if m.detail == nil || !strings.Contains(m.paneText, "fine") {
		t.Fatalf("pane did not load: %q", m.paneText)
	}
	m = typed(t, m, "/", "e", "r", "r", "o", "r", "enter")
	if m.hits != 3 || m.paneSearch.Focused() {
		t.Fatalf("hits %d, focused %v; want 3 case-insensitive matches", m.hits, m.paneSearch.Focused())
	}
	if out := m.detailBox(); !strings.Contains(out, "3 found") {
		t.Errorf("match count not shown:\n%s", out)
	}
	m = typed(t, m, "n", "N")
	m = typed(t, m, "esc")
	if m.detail == nil || m.hits != 0 || m.paneSearch.Value() != "" {
		t.Fatalf("first esc should clear the search and keep the pane: detail %v, hits %d", m.detail != nil, m.hits)
	}
	m = typed(t, m, "esc")
	if m.detail != nil {
		t.Error("second esc should close the pane")
	}

	// Typing into the search must not trigger the pane's own keys, such as l for logs or q for back.
	m = openPane(t, m, "quick log line\n")
	m = typed(t, m, "/", "l", "q")
	if m.detail == nil || m.view != "describe" || m.paneSearch.Value() != "lq" {
		t.Errorf("search text leaked into pane keys: view %q, search %q", m.view, m.paneSearch.Value())
	}
}

func TestFollowAppendsStreamedLines(t *testing.T) {
	m := openPane(t, testModel(t), "old tail\n")
	fakeKubectl(t, `case "$*" in *" -f") echo one; echo two; exec sleep 30;; *) echo old tail;; esac`)
	m = typed(t, m, "f")
	if m.stream != nil || m.flash == "" {
		t.Fatal("follow outside the logs view should be refused")
	}
	next, cmd := m.Update(press("l"))
	m = send(t, next.(model), cmd())
	next, cmd = m.Update(press("f"))
	m = next.(model)
	if m.stream == nil || cmd == nil {
		t.Fatalf("follow did not start: %q", m.flash)
	}
	stream := m.stream
	defer stream.stop()
	for !strings.Contains(m.paneText, "two") {
		next, cmd = m.Update(cmd())
		if m = next.(model); cmd == nil {
			t.Fatalf("stream stopped being read; text %q, flash %q", m.paneText, m.flash)
		}
	}
	if m.paneText != "one\ntwo" {
		t.Errorf("text: got %q, want the streamed lines only", m.paneText)
	}
	if out := m.detailBox(); !strings.Contains(out, "following") {
		t.Error("no follow marker")
	}

	// A message from this stream that arrives after it was stopped must not restart the reading.
	stale := streamMsg{generation: m.streamGen, lines: []string{"late"}}
	m = typed(t, m, "f")
	if m.stream != nil {
		t.Fatal("f again should stop following")
	}
	if _, open := <-drain(stream.lines); open {
		t.Error("stopping did not end the kubectl stream")
	}
	next, cmd = m.Update(stale)
	if m = next.(model); cmd != nil || strings.Contains(m.paneText, "late") {
		t.Error("a stale stream message was applied")
	}
}

// drain discards buffered lines and returns the channel once it is closed or stays empty for a while.
func drain(lines chan string) chan string {
	deadline := time.After(5 * time.Second)
	for {
		select {
		case _, open := <-lines:
			if !open {
				return lines
			}
		case <-deadline:
			return lines
		}
	}
}

func TestFollowKeepsTheReadersPlace(t *testing.T) {
	m := testModel(t)
	m.detail, m.view, m.stream, m.streamGen = &crash, "logs", &logStream{lines: make(chan string), stop: func() {}}, 1
	m.pane = viewport.New(viewport.WithWidth(80), viewport.WithHeight(10))
	for n := range 300 {
		line := "plain"
		if n == 250 {
			line = "needle \x1b[31mm\x1b[0m"
		}
		m.logLines = append(m.logLines, line)
	}
	m.setPaneText(strings.Join(m.logLines, "\n"))
	m.paneSearch.SetValue("needle")
	m.applySearch()
	m.pane.SetYOffset(100)
	m = send(t, m, streamMsg{1, []string{"another line"}, false})
	if got := m.pane.YOffset(); got != 100 || m.hits != 1 {
		t.Errorf("a streamed line moved the view to line %d with %d hits; want line 100 and 1 hit", got, m.hits)
	}
	m.pane.GotoBottom()
	m = send(t, m, streamMsg{1, []string{"last"}, false})
	if !m.pane.AtBottom() {
		t.Error("a reader at the bottom should stay at the bottom")
	}

	m.paneSearch.SetValue("m")
	m.applySearch()
	// The one visible m is a hit; the m that ends each colour code is not.
	if m.hits != 1 || strings.Contains(m.paneText, "\x1b") {
		t.Errorf("colour codes were searched: %d hits for \"m\", want 1", m.hits)
	}
}

func TestStreamIsCapped(t *testing.T) {
	m := testModel(t)
	m.detail, m.view, m.stream, m.streamGen = &crash, "logs", &logStream{lines: make(chan string), stop: func() {}}, 1
	batch := make([]string, 3000)
	for i := range batch {
		batch[i] = "line"
	}
	m = send(t, m, streamMsg{1, batch, false}, streamMsg{1, batch, false})
	if len(m.logLines) != maxLogLines {
		t.Errorf("kept %d lines, want the cap of %d", len(m.logLines), maxLogLines)
	}
	m = send(t, m, streamMsg{1, nil, true})
	if m.stream != nil || m.flash != "log stream ended" {
		t.Errorf("end of stream: stream %v, flash %q", m.stream != nil, m.flash)
	}
}

func TestToolMenu(t *testing.T) {
	old := installed
	defer func() { installed = old }()
	installed = func(name string) bool { return name == "sofka" }
	m := testModel(t)

	m = typed(t, m, "T")
	if m.menu == nil || !reflect.DeepEqual(m.menu.values, []string{"", "k9s", "sofka"}) || m.menu.cursor != 0 {
		t.Fatalf("tool menu: %+v", m.menu)
	}
	if !strings.Contains(m.menuBox(), "k9s (not installed)") {
		t.Error("the menu does not say that k9s is missing")
	}
	m = typed(t, m, "down", "down", "esc")
	if m.menu != nil || m.cfg.Tool != "" || saved(t, m).Tool != "" {
		t.Errorf("esc changed the tool to %q", m.cfg.Tool)
	}
	m = typed(t, m, "T", "down", "enter")
	if saved(t, m).Tool != "k9s" {
		t.Fatalf("saved tool %q, want k9s", saved(t, m).Tool)
	}
	next, cmd := m.Update(press("K"))
	if m = next.(model); cmd != nil || m.flash != "k9s is not installed" {
		t.Errorf("K should use the chosen tool: cmd %v, flash %q", cmd != nil, m.flash)
	}
	m = typed(t, m, "T")
	if m.menu.cursor != 1 {
		t.Errorf("the menu should open on the saved choice, cursor %d", m.menu.cursor)
	}
	m = typed(t, m, "down", "enter")
	if _, cmd = m.Update(press("K")); cmd == nil || saved(t, m).Tool != "sofka" {
		t.Errorf("sofka chosen and installed: K should launch it; saved %q", saved(t, m).Tool)
	}
	m.tool = "k9s"
	next, cmd = m.Update(press("K"))
	if m = next.(model); cmd != nil || m.flash != "k9s is not installed" {
		t.Errorf("-tool should win over the config: cmd %v, flash %q", cmd != nil, m.flash)
	}
}

func TestDash0KeyIsGone(t *testing.T) {
	m := testModel(t)
	before := m
	next, cmd := m.Update(press("o"))
	if m = next.(model); cmd != nil || m.flash != "" || m.detail != before.detail || m.menu != nil {
		t.Error("o still does something in the list")
	}
	m = openPane(t, m, "text")
	next, cmd = m.Update(press("o"))
	if m = next.(model); cmd != nil || m.flash != "" || m.detail == nil {
		t.Error("o still does something in the pane")
	}
	m.width = 200
	if out := m.helpBox(); strings.Contains(strings.ToLower(out), "dash0") || !strings.Contains(out, "choose k9s or sofka") {
		t.Errorf("help overlay:\n%s", out)
	}
}
func TestToolKeyReportsAMissingTool(t *testing.T) {
	old := installed
	defer func() { installed = old }()
	installed = func(string) bool { return false }
	m := testModel(t)
	next, cmd := m.Update(press("K"))
	if m = next.(model); cmd != nil || !strings.Contains(m.flash, "installed") {
		t.Errorf("no tool installed: cmd %v, flash %q", cmd != nil, m.flash)
	}
	installed = func(name string) bool { return name == "sofka" }
	if _, cmd = m.Update(press("K")); cmd == nil {
		t.Error("sofka installed: K should launch it")
	}
	m.tool = "k9s"
	next, cmd = m.Update(press("K"))
	if m = next.(model); cmd != nil || m.flash != "k9s is not installed" {
		t.Errorf("-tool k9s without k9s: cmd %v, flash %q", cmd != nil, m.flash)
	}
}

func TestSpinnerOnlyTicksWhileBusy(t *testing.T) {
	m := testModel(t)
	m.spin = spinner.New()
	tick := m.spin.Tick()

	m.pending, m.spinning = 0, true
	next, cmd := m.Update(tick)
	if m = next.(model); cmd != nil || m.spinning {
		t.Fatal("an idle screen kept the spinner ticking")
	}
	if _, cmd = m.Update(tea.WindowSizeMsg{Width: 130, Height: 30}); cmd != nil {
		t.Error("an unrelated message restarted the spinner while idle")
	}

	m.pending = 1
	next, cmd = m.Update(tea.WindowSizeMsg{Width: 130, Height: 30})
	if m = next.(model); cmd == nil || !m.spinning {
		t.Fatal("work in progress did not start the spinner")
	}
	if _, cmd = m.Update(m.spin.Tick()); cmd == nil {
		t.Error("the spinner stopped while a refresh was pending")
	}
}

func TestThemeMenu(t *testing.T) {
	m := testModel(t)
	m.theme = 0
	m = typed(t, m, "t", "down")
	if m.theme != 1 || m.menu == nil {
		t.Fatalf("down should preview the next theme: theme %d", m.theme)
	}
	m = typed(t, m, "esc")
	if m.theme != 0 || m.menu != nil || saved(t, m).Theme != "" {
		t.Errorf("esc should restore the theme: theme %d, saved %q", m.theme, saved(t, m).Theme)
	}
	m = typed(t, m, "t", "down", "down", "enter")
	if m.theme != 2 || saved(t, m).Theme != themes[2].name {
		t.Errorf("enter should keep and save: theme %d, saved %q", m.theme, saved(t, m).Theme)
	}
}

func TestHelpShowsEveryKeyOnANarrowTerminal(t *testing.T) {
	m := testModel(t)
	for _, width := range []int{40, 80, 200} {
		m.width = width
		out := m.helpBox()
		for _, want := range []string{"theme", "events panel", "group events", "copy kubectl command", "follow logs", "show muted", "mute",
			"hide test namespaces", "notifications", "choose k9s or sofka", "open in k9s or sofka", "next match", "search"} {
			if !strings.Contains(out, want) {
				t.Errorf("width %d: help does not list %q", width, want)
			}
		}
		for _, want := range []string{"about", "kdash " + version, about, repository} {
			if !strings.Contains(out, want) {
				t.Errorf("width %d: the about section lacks %q", width, want)
			}
		}
		if got := lipgloss.Width(out); got > width {
			t.Errorf("width %d: help is %d wide", width, got)
		}
	}
}

func TestEventsPanel(t *testing.T) {
	m := testModel(t)
	if out := m.eventsBox(130, 8); !strings.Contains(out, "grouped") || !strings.Contains(out, "Objects") {
		t.Errorf("events should be grouped by default:\n%s", out)
	}
	m = typed(t, m, "v")
	if out := m.eventsBox(130, 8); strings.Contains(out, "grouped") || !strings.Contains(out, "Pod/web") {
		t.Errorf("v should list single events:\n%s", out)
	}

	state := m.clusters["new"]
	state.events, state.eventsErr = nil, errors.New("Forbidden")
	m.clusters["new"] = state
	m.filter = 2
	for _, width := range []int{40, 100} {
		out := m.eventsBox(width, 8)
		if !strings.Contains(out, "events not") || strings.Contains(out, "No warning events") {
			t.Errorf("width %d: a failed events fetch is shown as no events:\n%s", width, out)
		}
		if got := lipgloss.Width(out); got != width {
			t.Errorf("width %d: events box is %d wide", width, got)
		}
	}
}

func TestScreenFitsTheTerminal(t *testing.T) {
	m := testModel(t)
	m.contexts = []string{"old", "new", "a.context.with.a.very.long.name.that.needs-truncating"}
	m.clusters["old"] = clusterState{loaded: true, version: "v1.36.5", issues: m.clusters["old"].issues, events: m.clusters["old"].events,
		stats: stats{nodes: 38, nodesOK: 38, pods: 347, podsOK: 345, cpu: 6, mem: 36, added: 11, removed: 7}}
	m.history["old"] = []int{0, 1, 2, 3, 4, 5, 6, 7, 8, 9, 10, 11}
	for _, size := range [][2]int{{130, 30}, {100, 24}, {200, 50}} {
		m.width, m.height = size[0], size[1]
		lines := strings.Split(m.View().Content, "\n")
		if len(lines) != m.height {
			t.Errorf("%dx%d: %d lines", size[0], size[1], len(lines))
		}
		for n, line := range lines {
			if got := lipgloss.Width(line); got != m.width {
				t.Errorf("%dx%d: line %d is %d wide: %q", size[0], size[1], n, got, line)
				break
			}
		}
	}
}

// testServer serves canned API responses and records the method of every request.
type testServer struct {
	*httptest.Server
	mu      sync.Mutex
	bodies  map[string]string
	methods map[string]bool
	paths   []string
}

func serve(t *testing.T, cluster string, bodies map[string]string) *testServer {
	t.Helper()
	s := &testServer{bodies: bodies, methods: map[string]bool{}}
	s.Server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		s.mu.Lock()
		defer s.mu.Unlock()
		s.methods[r.Method] = true
		s.paths = append(s.paths, r.URL.Path)
		key := r.URL.Path
		if strings.Contains(r.URL.RawQuery, "RemovingNode") {
			key += "?removed"
		}
		body, ok := s.bodies[key]
		if !ok {
			w.WriteHeader(http.StatusForbidden)
			w.Write([]byte(`{"kind":"Status","reason":"Forbidden","message":"no access to ` + r.URL.Path + `"}`))
			return
		}
		w.Write([]byte(body))
	}))
	apisMu.Lock()
	apis[cluster] = &api{host: s.URL, http: s.Client()}
	apisMu.Unlock()
	t.Cleanup(func() {
		s.Close()
		apisMu.Lock()
		delete(apis, cluster)
		apisMu.Unlock()
	})
	return s
}

func (s *testServer) set(path, body string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if body == "" {
		delete(s.bodies, path)
		return
	}
	s.bodies[path] = body
}

func (s *testServer) requested(path string) int {
	s.mu.Lock()
	defer s.mu.Unlock()
	n := 0
	for _, p := range s.paths {
		if p == path {
			n++
		}
	}
	return n
}

func TestLoad(t *testing.T) {
	recent := time.Now().Add(-10 * time.Minute).UTC().Format(time.RFC3339)
	empty := `{"items":[]}`
	const stats, certs, hpas = "/api/v1/nodes/n1/proxy/stats/summary", "/apis/cert-manager.io/v1/certificates", "/apis/autoscaling/v2/horizontalpodautoscalers"
	server := serve(t, "c", map[string]string{
		"/api/v1/nodes": `{"items":[{"metadata":{"name":"n1","creationTimestamp":"` + recent + `"},
			"status":{"allocatable":{"cpu":"2","memory":"8Gi"},"conditions":[{"type":"Ready","status":"True"}]}}]}`,
		"/api/v1/pods": `{"items":[{"metadata":{"name":"db-0","namespace":"ns"},"spec":{"nodeName":"n1",
			"containers":[{"name":"db","resources":{"limits":{"memory":"1Gi"}}}],"volumes":[{"persistentVolumeClaim":{"claimName":"data"}}]},
			"status":{"phase":"Running"}}]}`,
		"/apis/apps/v1/deployments": empty, "/apis/apps/v1/statefulsets": empty, "/apis/apps/v1/daemonsets": empty,
		"/apis/batch/v1/jobs": empty, "/apis/batch/v1/cronjobs": empty,
		hpas: `{"items":[{"metadata":{"name":"app","namespace":"ns"},"spec":{"minReplicas":1,"maxReplicas":4},
			"status":{"currentReplicas":4,"conditions":[{"type":"ScalingLimited","status":"True","reason":"TooManyReplicas"}]}}]}`,
		"/api/v1/persistentvolumeclaims":     `{"items":[{"metadata":{"name":"data","namespace":"ns"},"status":{"phase":"Bound"}}]}`,
		"/api/v1/events":                     `{"items":[{"metadata":{"namespace":"ns"},"lastTimestamp":"` + recent + `","reason":"BackOff","message":"m","involvedObject":{"kind":"Pod","name":"p"}}]}`,
		"/api/v1/events?removed":             `{"items":[{"lastTimestamp":"` + recent + `","reason":"RemovingNode","involvedObject":{"kind":"Node","name":"gone"}}]}`,
		"/apis/metrics.k8s.io/v1beta1/nodes": `{"items":[{"metadata":{"name":"n1"},"usage":{"cpu":"500m","memory":"2Gi"}}]}`,
		"/apis/metrics.k8s.io/v1beta1/pods":  `{"items":[{"metadata":{"name":"db-0","namespace":"ns"},"containers":[{"name":"db","usage":{"memory":"1000Mi"}}]}]}`,
		"/version":                           `{"gitVersion":"v1.36.5"}`,
		certs:                                `{"items":[{"metadata":{"name":"tls","namespace":"ns"},"status":{"conditions":[{"type":"Ready","status":"False","reason":"Failed"}]}}]}`,
		stats:                                `{"pods":[{"volume":[{"usedBytes":95,"capacityBytes":100,"pvcRef":{"name":"data","namespace":"ns"}}]}]}`,
	})

	full := load("c", clusterState{}, true)
	if full.err != nil || full.eventsErr != nil {
		t.Fatalf("full load failed: %v, %v", full.err, full.eventsErr)
	}
	if want := (statsOf{nodes: 1, pods: 1, cpu: 25, mem: 25, added: 1, removed: 1}); summarize(full.stats) != want {
		t.Errorf("stats: got %+v, want %+v", full.stats, want)
	}
	problems := map[string]string{}
	for _, i := range full.issues {
		problems[i.kind] = i.problem
	}
	wantProblems := map[string]string{"Certificate": "not ready: Failed", "HorizontalPodAutoscaler": "at max replicas (4)",
		"PersistentVolumeClaim": "volume 95% full", "Pod": "memory over 90% of limit"}
	if !reflect.DeepEqual(problems, wantProblems) || full.version != "v1.36.5" || len(full.events) != 1 {
		t.Errorf("issues %v, want %v; version %q; events %d", problems, wantProblems, full.version, len(full.events))
	}

	// Every optional source failing must neither fail the cluster nor forget what the slow fetches found.
	for _, path := range []string{hpas, "/api/v1/persistentvolumeclaims", "/api/v1/events", "/api/v1/events?removed",
		"/apis/metrics.k8s.io/v1beta1/nodes", "/apis/metrics.k8s.io/v1beta1/pods", "/version", certs, stats} {
		server.set(path, "")
	}
	degraded := load("c", full, true)
	if degraded.err != nil {
		t.Fatalf("optional sources failing must not fail the cluster: %v", degraded.err)
	}
	if len(degraded.issues) != 1 || degraded.issues[0].kind != "Certificate" || degraded.version != "v1.36.5" || degraded.volumes["ns/data"] != 95 {
		t.Errorf("a failed slow fetch dropped known data: issues %+v, version %q, volumes %v", degraded.issues, degraded.version, degraded.volumes)
	}
	if degraded.stats.cpu != -1 || degraded.eventsErr == nil || len(degraded.events) != 0 {
		t.Errorf("want no usage and an events error: cpu %d, eventsErr %v, events %d", degraded.stats.cpu, degraded.eventsErr, len(degraded.events))
	}

	before := server.requested("/version") + server.requested(certs) + server.requested(stats)
	if quick := load("c", clusterState{}, false); quick.version != "" || quick.err != nil {
		t.Errorf("quick refresh: %+v", quick)
	}
	if after := server.requested("/version") + server.requested(certs) + server.requested(stats); after != before {
		t.Errorf("a quick refresh made %d slow requests", after-before)
	}

	server.set("/api/v1/pods", "")
	if down := load("c", full, false); down.err == nil || unreachable(down.err) || !strings.Contains(down.err.Error(), "Forbidden") {
		t.Errorf("a required list failing: err %v, want a Forbidden error that is not 'unreachable'", down.err)
	}

	server.mu.Lock()
	defer server.mu.Unlock()
	if !reflect.DeepEqual(server.methods, map[string]bool{"GET": true}) {
		t.Errorf("methods sent to the cluster: %v, want only GET", server.methods)
	}
}

func runAll(cmd tea.Cmd) (msgs []tea.Msg) {
	switch msg := cmd().(type) {
	case tea.BatchMsg:
		for _, each := range msg {
			msgs = append(msgs, runAll(each)...)
		}
	default:
		msgs = append(msgs, msg)
	}
	return msgs
}

func TestAClusterThatNeverLoadedGetsAFullLoad(t *testing.T) {
	empty := `{"items":[]}`
	server := serve(t, "c", map[string]string{"/api/v1/nodes": empty, "/api/v1/pods": empty,
		"/apis/apps/v1/deployments": empty, "/apis/apps/v1/statefulsets": empty, "/apis/apps/v1/daemonsets": empty,
		"/apis/batch/v1/jobs": empty, "/apis/batch/v1/cronjobs": empty, "/version": `{"gitVersion":"v1.36.5"}`})
	m := testModel(t)
	m.contexts = []string{"c"}
	// Refresh 4 of 10 is not a slow one, and the cluster failed every refresh before it.
	m.refreshes = 3
	m.clusters["c"] = clusterState{loaded: true, err: errors.New("getting credentials: exec: executable aws failed with exit code 255")}
	m = send(t, m, runAll(m.startRefresh())...)
	if state := m.clusters["c"]; state.err != nil || !state.full || state.version != "v1.36.5" {
		t.Fatalf("first successful load should be a full one: %+v", state)
	}
	m = send(t, m, runAll(m.startRefresh())...)
	if got := server.requested("/version"); got != 1 {
		t.Errorf("/version requested %d times; the second refresh should skip the slow data", got)
	}
}

func TestAFailingClusterGetsOneRequest(t *testing.T) {
	server := serve(t, "c", nil)
	if state := load("c", clusterState{}, true); state.err == nil {
		t.Fatal("want an error")
	}
	server.mu.Lock()
	defer server.mu.Unlock()
	if len(server.paths) != 1 {
		t.Errorf("%d requests to a cluster that rejects the first one: %v", len(server.paths), server.paths)
	}
}

func TestLoadGivesUpOnAHungCluster(t *testing.T) {
	release := make(chan bool)
	server := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { <-release }))
	defer server.Close()
	defer close(release)
	apisMu.Lock()
	apis["hung"] = &api{host: server.URL, http: server.Client()}
	apisMu.Unlock()
	prev := clusterState{loaded: true, issues: []issue{crash}, version: "v1.36.5", full: true}
	state := loadWithin(50*time.Millisecond, "hung", prev, false)
	if state.err == nil || !unreachable(state.err) || state.version != "v1.36.5" || !state.full || state.issues != nil {
		t.Errorf("got %+v; want a timeout that keeps the slow data and drops the old issues", state)
	}
}

// statsOf is stats without the health counts TestLoad does not set up.
type statsOf struct{ nodes, pods, cpu, mem, added, removed int }

func summarize(s stats) statsOf { return statsOf{s.nodes, s.pods, s.cpu, s.mem, s.added, s.removed} }

func TestLoadReportsAnUnreachableCluster(t *testing.T) {
	server := serve(t, "gone", nil)
	server.Close()
	state := load("gone", clusterState{}, true)
	if state.err == nil || !unreachable(state.err) || strings.Contains(state.err.Error(), "http://") {
		t.Errorf("err %v: want a connection error without the URL", state.err)
	}
}
