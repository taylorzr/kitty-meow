package main

import (
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"github.com/spf13/cobra"
	"github.com/spf13/viper"
)

func newProjectsCmd() *cobra.Command {
	var open, local, remote, set, history bool
	var mode string

	cmd := &cobra.Command{
		Use:   "projects",
		Short: "List projects from tabs, local dirs, and/or GitHub repos",
		RunE: func(cmd *cobra.Command, args []string) error {
			flags := cmd.Flags()
			var include []string
			for _, f := range []string{"open", "local", "remote", "set", "history"} {
				if v, _ := flags.GetBool(f); v {
					include = append(include, "--"+f)
				}
			}
			if len(include) == 0 {
				include = defaultSourceFlags()
			}
			items, err := runProjects(false, mode, include...)
			if err != nil {
				// Print to stdout so the message appears inside fzf when
				// this command is run as a reload subprocess (2>&1 only
				// helps when stderr is inherited; cobra writes to the
				// command's stderr which may not reach fzf's stdin).
				fmt.Fprintf(os.Stdout, "\033[31m⚠ %s\033[0m\n", err)
				return nil
			}
			if len(items) > 0 {
				fmt.Print(strings.Join(items, "\n") + "\n")
			}
			return nil
		},
	}
	cmd.Flags().BoolVar(&open, "open", false, "Include open tabs")
	cmd.Flags().BoolVar(&local, "local", false, "Include local projects")
	cmd.Flags().BoolVar(&remote, "remote", false, "Include remote projects")
	cmd.Flags().BoolVar(&set, "set", false, "Include configured sets")
	cmd.Flags().BoolVar(&history, "history", false, "Include recently visited projects from history")
	cmd.Flags().StringVar(&mode, "mode", "", "Prefix each item with this mode (open|close) for use with fzf --with-nth")

	return cmd
}

func runProjects(refresh bool, mode string, flags ...string) ([]string, error) {
	logf("runProjects: refresh=%v mode=%q sources=%v", refresh, mode, flags)
	var items []string

	prefix := ""
	if mode != "" {
		prefix = mode + "\t"
	}

	for _, flag := range flags {
		switch flag {
		case "--open":
			tabs, err := term.ListTabs()
			if err != nil {
				return nil, err
			}
			var lastViews map[string]time.Time
			var now time.Time
			if mode == "close" {
				lastViews = readLastViews()
				now = time.Now()
				sort.Slice(tabs, func(i, j int) bool {
					ti := lastViews[nameFor(tabs[i].Title)]
					tj := lastViews[nameFor(tabs[j].Title)]
					return ti.Before(tj)
				})
			}
			for _, t := range tabs {
				if t.Title != "" {
					name := nameFor(t.Title)
					var alias string
					if name != t.Title {
						alias = t.Title
					}
					var entry string
					if lastViews != nil {
						if last, ok := lastViews[name]; ok {
							rel := dim(relativeTime(now.Sub(last)))
							entry = prefix + aliasCol(alias) + "\t" + nameCol(name) + "\t" + rel
						}
					}
					if entry == "" {
						entry = prefix + aliasCol(alias) + "\t" + name
					}
					items = append(items, entry)
				}
			}
		case "--local":
			for _, dir := range viper.GetStringSlice("dirs") {
				if strings.HasSuffix(dir, "/") {
					dir = expandHome(dir)
					entries, err := os.ReadDir(dir)
					if err != nil {
						return nil, fmt.Errorf("could not read %s: %w", dir, err)
					}
					hideDot := viper.GetBool("hide_dot_dirs")
					for _, e := range entries {
						if e.IsDir() {
							name := e.Name()
							if hideDot && strings.HasPrefix(name, ".") {
								continue
							}
							path := collapseHome(filepath.Join(dir, name))
							alias := aliasFor(name)
							items = append(items, prefix+aliasCol(alias)+"\t"+path)
						}
					}
				} else {
					name := filepath.Base(expandHome(dir))
					path := collapseHome(expandHome(dir))
					alias := aliasFor(name)
					items = append(items, prefix+aliasCol(alias)+"\t"+path)
				}
			}
		case "--remote":
			for _, r := range viper.GetStringSlice("github") {
				repos, err := cachedListRepos(r, refresh)
				if err != nil {
					return nil, err
				}
				for _, repo := range repos {
					items = append(items, prefix+aliasCol("")+"\t"+nameCol(repo.Name)+"\t"+dim(repo.SSHUrl))
				}
			}
		case "--set":
			for _, b := range getSets() {
				items = append(items, prefix+aliasCol("")+"\t"+nameCol(b.Name)+"\t"+dim(strings.Join(b.Projects, ", ")))
			}
		case "--history":
			histItems, err := readHistory()
			if err != nil {
				return nil, err
			}
			for _, item := range histItems {
				items = append(items, prefix+item)
			}
		}
	}

	// The default view combines open tabs and local projects; list each
	// project once, ordered by most recently switched-to first.
	if mode != "close" && sameSourceSet(flags, defaultSourceFlags()) {
		items = dedupeOpenProjects(items)
		sortByLastViewed(items)
	}

	return items, nil
}

func sameSourceSet(a, b []string) bool {
	if len(a) != len(b) {
		return false
	}
	set := make(map[string]bool, len(a))
	for _, s := range a {
		set[s] = true
	}
	for _, s := range b {
		if !set[s] {
			return false
		}
	}
	return true
}

// dedupeOpenProjects drops local-directory entries for projects that are
// already present as open tabs, so the default view lists each project once.
func dedupeOpenProjects(items []string) []string {
	openNames := make(map[string]bool)
	for _, item := range items {
		if name, kind := itemProject(item); kind == "open" {
			openNames[name] = true
		}
	}
	if len(openNames) == 0 {
		return items
	}
	out := items[:0]
	for _, item := range items {
		if name, kind := itemProject(item); kind == "local" && openNames[name] {
			continue
		}
		out = append(out, item)
	}
	return out
}

// itemProject extracts the project name from an open-tab or local-dir item.
// kind is "local" for directory paths and "open" for tab names; other sources
// (remote, set, history) return empty kind.
func itemProject(item string) (name, kind string) {
	raw := ansiRe.ReplaceAllString(item, "")
	parts := strings.Split(raw, "\t")
	start := 0
	if len(parts) > 0 && (parts[0] == "open" || parts[0] == "close") {
		start = 1
	}
	// Open/local items have exactly two content columns (alias, identifier);
	// remote/set/history add a third column.
	if len(parts) != start+2 {
		return "", ""
	}
	identifier := strings.TrimSpace(parts[start+1])
	if identifier == "" {
		return "", ""
	}
	if path := expandHome(identifier); strings.HasPrefix(path, "/") {
		return filepath.Base(path), "local"
	}
	return nameFor(identifier), "open"
}

// sortByLastViewed orders items by their last-switched-to time from history,
// most recent first. Items with no history keep their existing order at the end.
func sortByLastViewed(items []string) {
	lastViews := readLastViews()
	if len(lastViews) == 0 {
		return
	}
	sort.SliceStable(items, func(i, j int) bool {
		ti, oki := lastViewedFor(items[i], lastViews)
		tj, okj := lastViewedFor(items[j], lastViews)
		if oki != okj {
			return oki
		}
		if !oki {
			return false
		}
		return ti.After(tj)
	})
}

func lastViewedFor(item string, lastViews map[string]time.Time) (time.Time, bool) {
	raw := ansiRe.ReplaceAllString(item, "")
	parts := strings.Split(raw, "\t")
	// Prefixed items have a leading mode column, so the identifier is the
	// third column (mode, aliasCol, identifier); otherwise it's the second.
	idx := 1
	if len(parts) > 0 && (parts[0] == "open" || parts[0] == "close") {
		idx = 2
	}
	if idx >= len(parts) {
		return time.Time{}, false
	}
	identifier := strings.TrimSpace(parts[idx])
	var name string
	if path := expandHome(identifier); strings.HasPrefix(path, "/") {
		name = filepath.Base(path)
	} else {
		name = nameFor(identifier)
	}
	t, ok := lastViews[name]
	return t, ok
}

type setConfig struct {
	Name     string   `mapstructure:"name"`
	Projects []string `mapstructure:"projects"`
}

func getSets() []setConfig {
	var sets []setConfig
	if err := viper.UnmarshalKey("sets", &sets); err != nil {
		logError("getSets: UnmarshalKey", err)
	}
	return sets
}

func aliasCol(alias string) string {
	w := viper.GetInt("spacing.alias")
	return dim(fmt.Sprintf("%-*s", w, alias))
}

func nameCol(name string) string {
	w := viper.GetInt("spacing.name")
	if len(name) >= w {
		return name + "  "
	}
	return fmt.Sprintf("%-*s", w, name)
}

func dim(s string) string {
	return fmt.Sprintf("\033[2m%s\033[0m", s)
}
