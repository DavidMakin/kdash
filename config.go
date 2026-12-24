package main

import (
	"encoding/json"
	"errors"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"slices"
	"sort"
	"strings"
)

const (
	defaultHideNamespaces = `(^|-)(test|dev|staging|sandbox)$`
	defaultDash0          = "https://app.dash0.com/goto/logs?dataset=default"
)

type config struct {
	Theme string   `json:"theme,omitempty"`
	Muted []string `json:"muted,omitempty"`
	// HideTest hides the namespaces that match HideNamespaces, a regular expression.
	HideTest       bool   `json:"hide_test,omitempty"`
	HideNamespaces string `json:"hide_namespaces,omitempty"`
	Notify         bool   `json:"notify,omitempty"`
	Tool           string `json:"tool,omitempty"`
	Dash0          string `json:"dash0,omitempty"`
}

func configPath() string {
	dir, err := os.UserConfigDir()
	if err != nil {
		return ""
	}
	return filepath.Join(dir, "kdash", "config.json")
}

// A file that does not parse is an error, so a later save cannot overwrite mutes it failed to read.
func loadConfig(path string) (config, error) {
	var c config
	raw, err := os.ReadFile(path)
	if errors.Is(err, fs.ErrNotExist) {
		return c, nil
	}
	if err != nil {
		return c, err
	}
	return c, json.Unmarshal(raw, &c)
}

func (c config) save(path string) error {
	raw, err := json.MarshalIndent(c, "", "  ")
	if err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return err
	}
	// Written beside the target and renamed, so a crash cannot leave half a file.
	temp := path + ".tmp"
	if err := os.WriteFile(temp, append(raw, '\n'), 0o644); err != nil {
		return err
	}
	return os.Rename(temp, path)
}

// muteKey ignores the problem text, which changes while an issue persists.
func muteKey(i issue) string {
	return i.cluster + "|" + i.kind + "|" + i.namespace + "|" + i.name
}

// muteMatches reports whether a rule covers an issue. A rule is a muteKey whose fields may be shell globs.
func muteMatches(rule string, i issue) bool {
	if rule == muteKey(i) {
		return true
	}
	// path.Match stops a * at a slash, and an EKS context can be named by ARN.
	slash := strings.NewReplacer("/", "\x01")
	rule = slash.Replace(rule)
	i.cluster, i.namespace, i.name = slash.Replace(i.cluster), slash.Replace(i.namespace), slash.Replace(i.name)
	fields := strings.SplitN(rule, "|", 4)
	if len(fields) != 4 {
		return false
	}
	for n, value := range []string{i.cluster, i.kind, i.namespace, i.name} {
		if ok, err := path.Match(fields[n], value); err != nil || !ok {
			return false
		}
	}
	return true
}

func mutedBy(rules []string, i issue) []string {
	var matching []string
	for _, rule := range rules {
		if muteMatches(rule, i) {
			matching = append(matching, rule)
		}
	}
	return matching
}

func addRule(rules []string, rule string) []string {
	if !slices.Contains(rules, rule) {
		rules = append(rules, rule)
	}
	sort.Strings(rules)
	return rules
}
