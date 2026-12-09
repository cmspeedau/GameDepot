// Package ludusavi reads the community save/launch database that Ludusavi maintains, so
// GameDepot can seed a game's save locations and launch command instead of asking an
// operator to look them up by hand.
//
// The database is one YAML mapping of ~25k titles (17.8 MB measured 2026-12-08 at
// https://raw.githubusercontent.com/mtkennerly/ludusavi-manifest/master/data/manifest.yaml),
// so it is fetched once and cached on disk rather than read per game.
//
// Two things about its shape drove the design here:
//
//   - Every save path for a Windows title is a Windows path. Ludusavi resolves those
//     inside a Wine prefix itself; the manifest text does not contain the prefix form, so
//     a Proton run needs the translation in Translate, not a copy of the string.
//   - A game's paths usually sit under one directory (Timberborn: Saves, ExperimentalSaves
//     and PlayerData all under <winDocuments>/Timberborn). Collapsing to that root is what
//     makes community mods collected too, because a manifest written before a mod existed
//     cannot list it.
package ludusavi

import (
	"context"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"os"
	"path"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"gopkg.in/yaml.v3"
)

// Manifest is the whole database, keyed by Ludusavi's title spelling.
type Manifest map[string]Entry

// Entry is one title. Only the fields GameDepot uses are decoded; the manifest also
// carries store ids, install directories and per-file ignore rules.
type Entry struct {
	Files    map[string]FileRule     `yaml:"files"`
	Registry map[string]any          `yaml:"registry"`
	Launch   map[string][]LaunchRule `yaml:"launch"`
}

// FileRule is one save location and the conditions it applies under.
type FileRule struct {
	Tags []string            `yaml:"tags"`
	When []map[string]string `yaml:"when"`
}

// LaunchRule is one way to start the game, with the arguments its store expects.
type LaunchRule struct {
	When      []map[string]string `yaml:"when"`
	Arguments argList             `yaml:"arguments"`
}

// argList accepts the two shapes the real database uses for launch arguments: a sequence
// of strings, and a bare string.
//
// Discovered only by parsing the actual file — a fixture transcribed from two entries says
// nothing about 25k of them. Declaring []string alone fails the whole document, which is
// the same class of mistake this project has now met on Epic four times: one unexpected
// field shape discards every title in the file.
type argList []string

func (a *argList) UnmarshalYAML(value *yaml.Node) error {
	if value.Kind == 0 || value.Tag == "!!null" {
		*a = nil
		return nil
	}
	if value.Kind == yaml.ScalarNode {
		var s string
		if err := value.Decode(&s); err != nil {
			return err
		}
		s = strings.TrimSpace(s)
		if s == "" {
			*a = nil
			return nil
		}
		// A scalar argument may itself carry spaces, which is one argument rather than
		// several: "-windowed" and "--in-progress foo" both arrive this way, and splitting
		// would invent options the game never declared.
		*a = argList{s}
		return nil
	}
	var list []string
	if err := value.Decode(&list); err != nil {
		return err
	}
	out := make(argList, 0, len(list))
	for _, s := range list {
		if s = strings.TrimSpace(s); s != "" {
			out = append(out, s)
		}
	}
	*a = out
	return nil
}

// Parse reads the manifest. A file that does not parse is an error with the byte count:
// the database is large enough that a truncated download looks like a syntax error, and
// the size is what tells the two apart.
func Parse(data []byte) (Manifest, error) {
	var raw map[string]Entry
	if err := yaml.Unmarshal(data, &raw); err != nil {
		return nil, fmt.Errorf("ludusavi: manifest does not parse (%d bytes): %w", len(data), err)
	}
	out := make(Manifest, len(raw))
	for k, v := range raw {
		out[k] = v
	}
	return out, nil
}

// normalize makes Ludusavi's spelling and ours comparable. Titles differ by case, by a
// leading punctuation marker Ludusavi uses for sorting, and by a store suffix.
func normalize(s string) string {
	s = strings.ToLower(strings.TrimSpace(s))
	return strings.Join(strings.Fields(s), " ")
}

// Lookup finds an entry by game name, preferring an exact match and falling back to a
// normalised one. It reports every close candidate on a miss so an operator can see what
// the database calls the title rather than guessing.
func (m Manifest) Lookup(title string) (string, Entry, []string) {
	if e, ok := m[title]; ok {
		return title, e, nil
	}
	want := normalize(title)
	var keys []string
	for k := range m {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	for _, k := range keys {
		if normalize(k) == want {
			return k, m[k], nil
		}
	}
	var near []string
	for _, k := range keys {
		// Containment in either direction: an operator searching "Timberborn 2" wants to
		// be told the database knows "Timberborn", and searching "Satisfactory" wants the
		// suffixed spellings a store name carries. Either half alone misses one of them.
		n := normalize(k)
		if strings.Contains(n, want) || strings.Contains(want, n) {
			if len(near) < 5 {
				near = append(near, k)
			}
		}
	}
	return "", Entry{}, near
}

// Platform selects which translation of a Ludusavi variable to emit. It is exported
// because the server asks for one platform's launch hint; the manifest's own vocabulary is
// "windows", "mac", "linux"/"proton"/"wine", and that mapping lives in accepts.
type Platform string

const (
	PlatformWindows Platform = "windows"
	PlatformLinux   Platform = "linux"
	PlatformMac     Platform = "macos"
)

// translate rewrites one Ludusavi path into a GameDepot template for one platform.
//
// The Windows forms are what the game writes when it runs on Windows. The Linux forms are
// the same paths inside a Wine prefix, because that is where a Proton-run game actually
// puts them: the manifest text has no Linux equivalent, and copying a Windows string into
// a Linux save path collects nothing at all. {prefix} is expanded by the desktop from the
// prefix it launched the game in.
func translate(p string, target Platform) (string, bool) {
	switch target {
	case PlatformWindows:
		p = replaceAll(p, map[string]string{
			"<winDocuments>":       "{home}/Documents",
			"<winLocalAppData>":    "{appdata}/Local",
			"<winAppData>":         "{appdata}/Roaming",
			"<winPublicDocuments>": "{home}/Public/Documents",
		})
		return p, !strings.Contains(p, "<")
	case PlatformLinux:
		// The prefix's drive_c user tree, then the same subdirectories. The tree is named by
		// login name, not home path: {user} is the home directory and would expand to a path
		// containing slashes here.
		p = replaceAll(p, map[string]string{
			"<winDocuments>":       "{prefix}/drive_c/users/{username}/Documents",
			"<winLocalAppData>":    "{prefix}/drive_c/users/{username}/AppData/Local",
			"<winAppData>":         "{prefix}/drive_c/users/{username}/AppData/Roaming",
			"<winPublicDocuments>": "{prefix}/drive_c/users/Public/Documents",
		})
		return p, !strings.Contains(p, "<")
	case PlatformMac:
		p = replaceAll(p, map[string]string{
			"<macHome>":         "{home}",
			"<macAppSupport>":   "{appdata}",
			"<macSavedApps>":    "{home}/Library/Saved Application State",
			"<winDocuments>":    "{home}/Documents",
			"<winLocalAppData>": "{appdata}/Local",
			"<winAppData>":      "{appdata}/Roaming",
		})
		return p, !strings.Contains(p, "<")
	}
	return p, false
}

func replaceAll(s string, m map[string]string) string {
	// Longest key first so <winAppData> is not eaten by a shorter prefix of itself.
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Slice(keys, func(i, j int) bool { return len(keys[i]) > len(keys[j]) })
	for _, k := range keys {
		s = strings.ReplaceAll(s, k, m[k])
	}
	return s
}

// SavePath is one collected location for one platform.
type SavePath struct {
	Platform  string
	Template  string
	Recursive bool
}

// SavePaths returns the collapsed save locations for an entry: one row per platform the
// title can run on, pointing at the deepest directory that contains every save path.
//
// Collapsing is the point. Timberborn's save entries share <winDocuments>/Timberborn, and
// the row for that directory collects mods the user installs later — which no manifest
// written before those mods existed can list. Registry keys are skipped, as this project
// collects files only.
//
// A path the manifest restricts to Windows is offered for Linux as well, in prefix form:
// running a Windows build under Proton is how that game reaches Linux at all, and refusing
// it would leave every Linux user with no save locations — the silent-zero failure this
// project keeps meeting. A mac-only path is not offered for Linux, because there is no
// prefix that makes it true.
func (e Entry) SavePaths() []SavePath {
	perOS := map[Platform][]string{PlatformWindows: nil, PlatformLinux: nil, PlatformMac: nil}
	for p, rule := range e.Files {
		// Only tagged saves are collected: config paths hold settings a restore would
		// overwrite unexpectedly, and an untagged path is not something Ludusavi
		// considers save data at all.
		if !hasTag(rule.Tags, "save") {
			continue
		}
		for target := range perOS {
			if !reachable(rule.When, target) {
				continue
			}
			if t, ok := translate(p, target); ok {
				perOS[target] = append(perOS[target], t)
			}
		}
	}
	out := make([]SavePath, 0, 3)
	for target, list := range perOS {
		root, ok := commonRoot(list)
		if !ok {
			continue
		}
		out = append(out, SavePath{Platform: string(target), Template: root, Recursive: true})
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Platform < out[j].Platform })
	return out
}

func hasTag(tags []string, want string) bool {
	for _, t := range tags {
		if strings.EqualFold(strings.TrimSpace(t), want) {
			return true
		}
	}
	return false
}

// reachable reports whether a path's `when` conditions describe this platform at all.
// An empty condition list means every platform, which is how the manifest marks an
// unrestricted path.
func reachable(when []map[string]string, target Platform) bool {
	if len(when) == 0 {
		return true
	}
	for _, cond := range when {
		if accepts(target, strings.ToLower(strings.TrimSpace(cond["os"]))) {
			return true
		}
	}
	return false
}

// accepts is the mapping a Windows game on Linux depends on: the manifest knows only the
// Windows layout, and Proton is how that layout is produced.
func accepts(target Platform, condOS string) bool {
	switch condOS {
	case "", "any":
		return true
	case "windows":
		// Linux runs the Windows build under a prefix; macOS runs it under CrossOver,
		// but there is no prefix path to promise it, so only Windows and Linux take it.
		return target == PlatformWindows || target == PlatformLinux
	case "linux", "proton", "wine":
		return target == PlatformLinux
	case "mac", "osx", "macos":
		return target == PlatformMac
	}
	return false
}

// commonRoot is the deepest directory that contains every path in the list.
//
// Ludusavi's file keys are the directories to collect, not files inside them, so they are
// compared as-is: taking the parent of each would lose a level and collect a game's whole
// tree when only its save folder changed. A single path therefore returns itself.
func commonRoot(list []string) (string, bool) {
	if len(list) == 0 {
		return "", false
	}
	dirs := make([]string, len(list))
	for i, p := range list {
		dirs[i] = filepathClean(p)
	}
	root := dirs[0]
	for {
		shared := true
		for _, d := range dirs {
			if !within(root, d) {
				shared = false
				break
			}
		}
		if shared {
			return root, true
		}
		parent := path.Dir(root)
		if parent == root || parent == "." || parent == "/" {
			// No common directory above the roots; the shallowest one is the best offer.
			shortest := dirs[0]
			for _, d := range dirs {
				if len(d) < len(shortest) {
					shortest = d
				}
			}
			return shortest, true
		}
		root = parent
	}
}

// filepathClean normalises separators so a Windows-style path in the manifest still splits
// on "/". Ludusavi writes forward slashes in the file keys.
func filepathClean(p string) string {
	p = strings.ReplaceAll(p, "\\", "/")
	return strings.Trim(path.Clean(p), "\"")
}

func within(parent, child string) bool {
	if parent == child {
		return true
	}
	if !strings.HasSuffix(parent, "/") {
		parent += "/"
	}
	return strings.HasPrefix(child, parent)
}

// ManifestURL is the community database. It is a raw file on purpose: the repository is
// the source of truth and Ludusavi itself ships no query API.
const ManifestURL = "https://raw.githubusercontent.com/mtkennerly/ludusavi-manifest/master/data/manifest.yaml"

// DefaultTTL is how long a cached copy is trusted. The database changes on community
// merges, not on a schedule, and a save location that moved is rare compared with the cost
// of fetching 17.8 MB every time an operator presses import.
const DefaultTTL = 7 * 24 * time.Hour

// Fetch returns the manifest, using the cached file when it is fresh and downloading
// otherwise.
//
// The cache path is created with its parent, and a download failure that leaves a stale
// file behind uses that file with a warning: an operator importing save locations offline
// is a normal thing to want, and refusing because GitHub is unreachable would make the
// feature depend on a third party for something it already knows.
func Fetch(ctx context.Context, cachePath string, client *http.Client, ttl time.Duration) (Manifest, string, error) {
	if ttl <= 0 {
		ttl = DefaultTTL
	}
	if fi, err := os.Stat(cachePath); err == nil && time.Since(fi.ModTime()) < ttl {
		data, err := os.ReadFile(cachePath)
		if err != nil {
			return nil, "", fmt.Errorf("ludusavi: cached manifest unreadable: %w", err)
		}
		m, err := Parse(data)
		if err != nil {
			return nil, "", err
		}
		return m, "cache", nil
	}

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, ManifestURL, nil)
	if err != nil {
		return nil, "", fmt.Errorf("ludusavi: request: %w", err)
	}
	resp, err := client.Do(req)
	if err != nil {
		if fi, serr := os.Stat(cachePath); serr == nil {
			if data, rerr := os.ReadFile(cachePath); rerr == nil {
				if m, perr := Parse(data); perr == nil {
					slog.WarnContext(ctx, "ludusavi: download failed, using the cached copy",
						"age", time.Since(fi.ModTime()).String(), "err", err)
					return m, "stale-cache", nil
				}
			}
		}
		return nil, "", fmt.Errorf("ludusavi: download: %w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, "", fmt.Errorf("ludusavi: download status %d", resp.StatusCode)
	}
	data, err := io.ReadAll(resp.Body)
	if err != nil {
		return nil, "", fmt.Errorf("ludusavi: download truncated: %w", err)
	}
	m, err := Parse(data)
	if err != nil {
		return nil, "", err
	}
	if err := os.MkdirAll(filepath.Dir(cachePath), 0o755); err == nil {
		if err := os.WriteFile(cachePath, data, 0o644); err != nil {
			slog.WarnContext(ctx, "ludusavi: manifest fetched but not cached", "err", err)
		}
	}
	return m, "network", nil
}

// LaunchHint is the executable and arguments for one platform, taken from the manifest's
// launch table. ok is false when the title has none, which is common and not an error.
func (e Entry) LaunchHint(target Platform) (exe string, args []string, ok bool) {
	names := make([]string, 0, len(e.Launch))
	for name := range e.Launch {
		names = append(names, name)
	}
	sort.Strings(names)
	for _, name := range names {
		for _, rule := range e.Launch[name] {
			if !reachable(rule.When, target) {
				continue
			}
			hint := strings.ReplaceAll(name, "<base>/", "")
			if hint == "" || strings.ContainsAny(hint, "<>") {
				continue
			}
			return hint, rule.Arguments, true
		}
	}
	return "", nil, false
}
