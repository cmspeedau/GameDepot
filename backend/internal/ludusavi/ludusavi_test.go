package ludusavi

import (
	"os"
	"strings"
	"testing"
)

// The fixture is the real shape of the two titles this instance holds, transcribed from
// data/manifest.yaml on 2026-12-08 — same keys, same tags, same `when` conditions.
const fixture = `
Timberborn:
  files:
    "<winDocuments>/Timberborn/ExperimentalSaves":
      tags:
        - save
      when:
        - os: windows
    "<winDocuments>/Timberborn/PlayerData":
      tags:
        - config
      when:
        - os: windows
    "<winDocuments>/Timberborn/Saves":
      tags:
        - save
      when:
        - os: windows
  id:
    gogExtra:
      - 1706191726
  launch:
    "<base>/Timberborn.exe":
      - when:
          - bit: 64
            os: windows
    "<base>/Timberborn.app":
      - when:
          - os: mac
            store: steam
  registry:
    Timberborn: {}
Satisfactory:
  files:
    "<winLocalAppData>/FactoryGame/Saved/Config/Windows":
      tags:
        - config
      when:
        - os: windows
    "<winLocalAppData>/FactoryGame/Saved/SaveGames":
      tags:
        - save
      when:
        - os: windows
  launch:
    "<base>/FactoryGameSteam.exe":
      - arguments:
          - "-NO_EOS_OVERLAY"
        when:
          - bit: 64
            os: windows
`

func mustManifest(t *testing.T) Manifest {
	t.Helper()
	m, err := Parse([]byte(fixture))
	if err != nil {
		t.Fatalf("parse: %v", err)
	}
	return m
}

func find(list []SavePath, platform string) (SavePath, bool) {
	for _, p := range list {
		if p.Platform == platform {
			return p, true
		}
	}
	return SavePath{}, false
}

// TestSavePathsCollapseToTheCommonRoot is the decision that makes community mods get
// collected. Timberborn's two save-tagged paths share <winDocuments>/Timberborn, and the
// import must offer that directory rather than two leaves — a mod the user installs next
// year is not in a manifest written this year, but it is inside that root.
func TestSavePathsCollapseToTheCommonRoot(t *testing.T) {
	m := mustManifest(t)
	_, entry, _ := m.Lookup("Timberborn")
	got := entry.SavePaths()

	win, ok := find(got, "windows")
	if !ok {
		t.Fatalf("no windows path offered: %+v", got)
	}
	if win.Template != "{home}/Documents/Timberborn" {
		t.Errorf("windows template = %q, want the common root {home}/Documents/Timberborn", win.Template)
	}
	if !win.Recursive {
		t.Error("a collapsed root must be walked recursively")
	}
	// Two rows, not one: the same Windows directory is offered for Linux in prefix form,
	// because Proton is how a Windows-only title runs here at all.
	if len(got) != 2 {
		t.Fatalf("paths = %+v, want a windows row and its prefix equivalent", got)
	}
	linux, ok := find(got, "linux")
	if !ok || linux.Template != "{prefix}/drive_c/users/{username}/Documents/Timberborn" {
		t.Errorf("linux row = %+v, want the prefix form of the same collapsed root", linux)
	}
}

// TestWindowsPathsBecomePrefixPathsOnLinux is the whole reason the translation exists.
// Ludusavi's file keys are Windows paths and its own code resolves them inside a Wine
// prefix; the manifest text carries no Linux form. Copying the Windows string into a linux
// row collects nothing at all, silently, which is the failure mode this project has hit
// repeatedly.
func TestWindowsPathsBecomePrefixPathsOnLinux(t *testing.T) {
	m := mustManifest(t)
	_, entry, _ := m.Lookup("Satisfactory")
	got := entry.SavePaths()

	// Satisfactory's single save path is one directory, so the root is that directory —
	// not its parent, which would sweep Config in with it.
	win, ok := find(got, "windows")
	if !ok {
		t.Fatalf("no windows path: %+v", got)
	}
	if win.Template != "{appdata}/Local/FactoryGame/Saved/SaveGames" {
		t.Errorf("windows template = %q", win.Template)
	}

	linux, ok := find(got, "linux")
	if !ok {
		t.Fatalf("no linux path offered: %+v — a Proton user would collect nothing", got)
	}
	want := "{prefix}/drive_c/users/{username}/AppData/Local/FactoryGame/Saved/SaveGames"
	if linux.Template != want {
		t.Errorf("linux template = %q, want %q", linux.Template, want)
	}
	for _, p := range got {
		if strings.Contains(p.Template, "<win") {
			t.Errorf("%s template still carries a Ludusavi variable: %q", p.Platform, p.Template)
		}
	}
}

// TestConfigPathsAreNotCollected keeps settings out of a save restore. Timberborn's
// PlayerData is tagged config; restoring it over a newer install would put the user's
// graphics settings back to a snapshot's, which is not what "my saves" means.
func TestConfigPathsAreNotCollected(t *testing.T) {
	m := mustManifest(t)
	_, entry, _ := m.Lookup("Timberborn")
	for _, p := range entry.SavePaths() {
		if strings.Contains(p.Template, "PlayerData") {
			t.Errorf("config-tagged path collected as a save: %+v", p)
		}
	}
}

// TestLookupNormalizesAndReportsNearMisses: Ludusavi keys titles by its own spelling, and
// a case difference must not read as "this game is unknown". A miss reports what the
// database does contain, because the operator is the one who has to decide whether the
// title is genuinely absent or merely spelled differently.
func TestLookupNormalizesAndReportsNearMisses(t *testing.T) {
	m := mustManifest(t)
	if key, _, _ := m.Lookup("satisfactory"); key != "Satisfactory" {
		t.Errorf("case-insensitive lookup returned %q, want Satisfactory", key)
	}
	if key, _, _ := m.Lookup("Timberborn"); key != "Timberborn" {
		t.Errorf("exact lookup returned %q", key)
	}
	key, _, near := m.Lookup("Timberborn 2")
	if key != "" {
		t.Errorf("an unheld sequel matched %q", key)
	}
	if len(near) == 0 {
		t.Error("a near miss should report what the database does call the franchise")
	}
}

// TestLaunchHintReadsArgumentsAndSkipsOtherPlatforms: Satisfactory's windows launch line
// carries -NO_EOS_OVERLAY, and Timberborn's mac entry must not be offered for windows.
func TestLaunchHintReadsArgumentsAndSkipsOtherPlatforms(t *testing.T) {
	m := mustManifest(t)
	_, sat, _ := m.Lookup("Satisfactory")
	exe, args, ok := sat.LaunchHint(PlatformWindows)
	if !ok || exe != "FactoryGameSteam.exe" {
		t.Fatalf("windows launch = %q %v %v", exe, args, ok)
	}
	if len(args) != 1 || args[0] != "-NO_EOS_OVERLAY" {
		t.Errorf("args = %v, want the manifest's -NO_EOS_OVERLAY", args)
	}

	_, tim, _ := m.Lookup("Timberborn")
	if exe, _, ok := tim.LaunchHint(PlatformLinux); ok && strings.Contains(exe, ".app") {
		t.Errorf("the mac bundle was offered for linux: %q", exe)
	}
	if exe, _, ok := tim.LaunchHint(PlatformWindows); !ok || exe != "Timberborn.exe" {
		t.Errorf("windows launch = %q ok=%v, want Timberborn.exe", exe, ok)
	}
}

// TestArgumentsAcceptBothShapes: the real database writes launch arguments as a sequence
// sometimes and as a bare string other times. Declaring []string alone fails the whole
// document — one unexpected field shape discarding all 53,636 titles, which is the same
// mistake this project has now met repeatedly on Epic.
func TestArgumentsAcceptBothShapes(t *testing.T) {
	m, err := Parse([]byte(`
ListGame:
  launch:
    "<base>/a.exe":
      - arguments:
          - "-one"
          - "-two"
        when:
          - os: windows
StringGame:
  launch:
    "<base>/b.exe":
      - arguments: "-windowed"
        when:
          - os: windows
SpacedGame:
  launch:
    "<base>/c.exe":
      - arguments: "--lang en_US"
        when:
          - os: windows
`))
	if err != nil {
		t.Fatalf("parse: %v", err)
	}
	_, e, _ := m.Lookup("ListGame")
	_, args, ok := e.LaunchHint(PlatformWindows)
	if !ok || len(args) != 2 {
		t.Errorf("sequence form = %v ok=%v, want two arguments", args, ok)
	}
	_, e, _ = m.Lookup("StringGame")
	_, args, ok = e.LaunchHint(PlatformWindows)
	if !ok || len(args) != 1 || args[0] != "-windowed" {
		t.Errorf("scalar form = %v ok=%v, want one argument -windowed", args, ok)
	}
	// A scalar with a space is ONE argument. Splitting it would invent an option the
	// database never declared.
	_, e, _ = m.Lookup("SpacedGame")
	_, args, ok = e.LaunchHint(PlatformWindows)
	if !ok || len(args) != 1 || args[0] != "--lang en_US" {
		t.Errorf("spaced scalar = %q ok=%v, want one argument \"--lang en_US\"", args, ok)
	}
}

// TestRealManifestParses is the only check that the decoding matches the actual database.
// The fixture above is transcribed by me, so a struct that agrees with my own transcription
// proves nothing about 53,636 real entries — which is how every Epic response in this
// project has already gone wrong once.
//
// Run with LUDUSAVI_MANIFEST=/path/to/manifest.yaml.
func TestRealManifestParses(t *testing.T) {
	path := os.Getenv("LUDUSAVI_MANIFEST")
	if path == "" {
		t.Skip("set LUDUSAVI_MANIFEST to a copy of data/manifest.yaml to check against the real database")
	}
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read: %v", err)
	}
	m, err := Parse(data)
	if err != nil {
		t.Fatal(err)
	}
	if len(m) < 10000 {
		t.Fatalf("only %d titles parsed from %d bytes; the database holds ~25k, so the struct is wrong",
			len(m), len(data))
	}
	t.Logf("parsed %d titles from %d bytes", len(m), len(data))

	for _, title := range []string{"Timberborn", "Satisfactory"} {
		key, entry, near := m.Lookup(title)
		if key == "" {
			t.Errorf("%q not found; close: %v", title, near)
			continue
		}
		paths := entry.SavePaths()
		if len(paths) == 0 {
			t.Errorf("%q yielded no save paths from a database that lists them", title)
			continue
		}
		for _, p := range paths {
			if strings.Contains(p.Template, "<") {
				t.Errorf("%s/%s template still carries a Ludusavi variable: %q",
					title, p.Platform, p.Template)
			}
			t.Logf("%s [%s] %s", title, p.Platform, p.Template)
		}
		if exe, args, ok := entry.LaunchHint(PlatformWindows); ok {
			t.Logf("%s launch (windows): %s %v", title, exe, args)
		} else {
			t.Logf("%s has no windows launch entry", title)
		}
	}
}
