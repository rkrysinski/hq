package cli

import (
	"bytes"
	"errors"
	"io"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/rkrysinski/hq/internal/dialog"
	"github.com/rkrysinski/hq/internal/prefs"
	"github.com/rkrysinski/hq/internal/proc"
	"github.com/rkrysinski/hq/internal/sbx"
	"github.com/rkrysinski/hq/internal/tmux"
)

func (f *fakes) run(args ...string) (int, string, string) {
	var out, errOut bytes.Buffer
	code := mainWith(args, Env{Stdin: strings.NewReader(f.stdin), Stdout: &out, Stderr: &errOut}, f.deps())
	return code, out.String(), errOut.String()
}

func TestParseNewSecondArgumentIsDirWhenItIsADirectory(t *testing.T) {
	isDir := func(p string) bool { return p == "/w/lib" }
	n, err := parseNew([]string{"a", "/w/lib", "hi"}, isDir, "/w/app")
	if err != nil || n.dir != "/w/lib" || n.prompt != "hi" {
		t.Fatalf("%+v %v", n, err)
	}
	n, err = parseNew([]string{"42", "work on issue #42"}, isDir, "/w/app")
	if err != nil || n.dir != "/w/app" || n.prompt != "work on issue #42" {
		t.Fatalf("%+v %v", n, err)
	}
}

func TestParseNewRejectsBadInput(t *testing.T) {
	isDir := func(string) bool { return false }
	for _, args := range [][]string{{}, {"bad name"}, {"a/b"}, {"a:b"}, {"a", "p1", "p2"}, {"a", "-x"}} {
		if _, err := parseNew(args, isDir, "/w"); err == nil || err.(*Error).Code != ExitUsage {
			t.Errorf("%q: got %v, want usage error", args, err)
		}
	}
}

func TestNewNamesWhatIsWrongWithTheName(t *testing.T) {
	long := strings.Repeat("a", 33)
	for name, want := range map[string]string{
		strings.Repeat("a", 32): "",
		long:                    "hq: name '" + long + "' is too long: at most 32 characters\n",
		"bad name":              "hq: invalid name 'bad name': use letters, digits, '-', '_' and '.'\n",
		long + "/b":             "hq: invalid name '" + long + "/b': use letters, digits, '-', '_' and '.'\n",
		"..":                    "hq: invalid name '..': it needs a letter or a digit\n",
		"_._":                   "hq: invalid name '_._': it needs a letter or a digit\n",
	} {
		_, err := parseNew([]string{name}, func(string) bool { return false }, "/w")
		if want == "" {
			if err != nil {
				t.Errorf("%s: %v", name, err)
			}
			continue
		}
		f := newFakes()
		f.sbx.sandboxes = sandboxesFor("/w/app")
		code, _, errOut := f.run("new", name)
		if code != ExitUsage || errOut != want || len(f.tmux.windows) != 0 {
			t.Errorf("%s: exit %d, stderr %q, %d windows", name, code, errOut, len(f.tmux.windows))
		}
	}
}

func TestNewStartsAgentInRepositorysSandbox(t *testing.T) {
	f := newFakes()
	f.sbx.sandboxes = sandboxesFor("/w/app")
	code, out, errOut := f.run("new", "a", "say hi")
	if code != 0 {
		t.Fatalf("exit %d: %s", code, errOut)
	}
	if out != "started a in app (sandbox claude-app); enter it with: hq go a\n" {
		t.Fatalf("stdout %q", out)
	}
	w := f.tmux.windows[len(f.tmux.windows)-1]
	if w.Name != "a" || w.Options["repo"] != "/w/app" || w.Options["sandbox"] != "claude-app" || w.Options["id"] == "" {
		t.Fatalf("window %+v", w)
	}
	argv := f.tmux.argv[w.ID]
	if strings.Join(argv[:5], " ") != "sbx run --name claude-app --" || argv[len(argv)-1] != "say hi" {
		t.Fatalf("argv %q", argv)
	}
	// The window carries the agent's settings by reference: hq __session
	// writes them out as the session starts, so the hook script takes no
	// room from the prompt in the window's command (#40).
	if argv[5] != "--settings" || argv[6] != "hq-settings:a:"+w.Options["id"] {
		t.Fatalf("settings %q", argv[5:7])
	}
	if !f.tmux.started[w.ID] {
		t.Fatal("window not started")
	}
	if w.Options["inbox"] != generation {
		t.Fatalf("hooks that deliver messages, tell a supervised turn and hold for an answer not marked: %v", w.Options)
	}
	// hq new from a shell is the user's: its prompt is not announced as
	// the supervisor's (spec §5).
	if len(f.announced) != 0 {
		t.Fatalf("announced %v", f.announced)
	}
	if w.Options["new"] == "" {
		t.Fatal("not marked new (S2)")
	}
	if len(f.sbx.created) != 0 {
		t.Fatal("created a sandbox although one existed")
	}
}

func TestNewFromWorktreeUsesMainRepositorysSandbox(t *testing.T) {
	f := newFakes()
	f.sbx.sandboxes = sandboxesFor("/w/app")
	f.cwd = "/w/app/.claude/worktrees/x"
	if code, _, errOut := f.run("new", "a"); code != 0 {
		t.Fatalf("exit %d: %s", code, errOut)
	}
	if w := f.tmux.windows[len(f.tmux.windows)-1]; w.Options["sandbox"] != "claude-app" {
		t.Fatalf("window %+v", w)
	}
}

func TestNewCreatesSandboxWhenRepositoryHasNone(t *testing.T) {
	f := newFakes()
	code, out, _ := f.run("new", "a", "/w/lib")
	if code != 0 || len(f.sbx.created) != 1 || f.sbx.created[0] != "/w/lib" {
		t.Fatalf("exit %d, created %v", code, f.sbx.created)
	}
	if !strings.Contains(out, "creating a sandbox for lib") {
		t.Fatalf("stdout %q", out)
	}
}

// Without settings hq creates the sandbox with sbx's defaults; with them,
// the template, its pull policy and the MCP servers of the preferences
// file, each overridden by its environment variable (#58, #372).
func TestNewCreatesSandboxWithTheSandboxSettings(t *testing.T) {
	for _, c := range []struct {
		name  string
		prefs prefs.Sandbox
		env   map[string]string
		want  sbx.Options
	}{
		{"none", prefs.Sandbox{}, nil, sbx.Options{}},
		{"from the file", prefs.Sandbox{Template: "sbx-image:local", StaticMCP: []string{"pencil", " ", "docs "}}, nil,
			sbx.Options{Template: "sbx-image:local", StaticMCP: []string{"pencil", "docs"}}},
		{"the environment wins", prefs.Sandbox{Template: "sbx-image:local", Pull: "never", StaticMCP: []string{"pencil"}},
			map[string]string{"HQ_SBX_TEMPLATE": "ghcr.io/o/i:latest", "HQ_SBX_PULL": " missing ", "HQ_SBX_STATIC_MCP": "a, b,"},
			sbx.Options{Template: "ghcr.io/o/i:latest", Pull: "missing", StaticMCP: []string{"a", "b"}}},
		{"an empty variable is unset", prefs.Sandbox{Pull: "never", StaticMCP: []string{"pencil"}},
			map[string]string{"HQ_SBX_TEMPLATE": " ", "HQ_SBX_PULL": " ", "HQ_SBX_STATIC_MCP": ","},
			sbx.Options{Pull: "never", StaticMCP: []string{"pencil"}}},
		{"an image named with its registry is pulled", prefs.Sandbox{Template: "ghcr.io/o/i:latest"}, nil,
			sbx.Options{Template: "ghcr.io/o/i:latest", Pull: "always"}},
		{"a local tag is left to sbx", prefs.Sandbox{Template: " sbx-image:local "}, nil,
			sbx.Options{Template: "sbx-image:local"}},
		{"a local tag for one command", prefs.Sandbox{Template: "ghcr.io/o/i:latest"},
			map[string]string{"HQ_SBX_TEMPLATE": "sbx-image:local"},
			sbx.Options{Template: "sbx-image:local"}},
		{"the file's pull policy wins over the default", prefs.Sandbox{Template: "ghcr.io/o/i:latest", Pull: " missing "}, nil,
			sbx.Options{Template: "ghcr.io/o/i:latest", Pull: "missing"}},
		{"the file's pull policy for a local tag", prefs.Sandbox{Template: "sbx-image:local", Pull: "never"}, nil,
			sbx.Options{Template: "sbx-image:local", Pull: "never"}},
		{"an empty pull policy variable leaves the default", prefs.Sandbox{Template: "ghcr.io/o/i:latest"},
			map[string]string{"HQ_SBX_PULL": " "},
			sbx.Options{Template: "ghcr.io/o/i:latest", Pull: "always"}},
	} {
		f := newFakes()
		f.prefs.Sandbox = c.prefs
		for k, v := range c.env {
			f.env[k] = v
		}
		if code, _, errOut := f.run("new", "a", "/w/lib"); code != 0 {
			t.Fatalf("%s: exit %d %q", c.name, code, errOut)
		}
		if len(f.sbx.createdWith) != 1 || !reflect.DeepEqual(f.sbx.createdWith[0], c.want) {
			t.Errorf("%s: created with %+v", c.name, f.sbx.createdWith)
		}
	}
}

// A sandbox that exists is used as it is, whatever the settings.
func TestNewReusesSandboxWhateverTheSandboxSettings(t *testing.T) {
	f := newFakes()
	f.sbx.sandboxes = sandboxesFor("/w/app")
	f.prefs.Sandbox = prefs.Sandbox{Template: "sbx-image:local"}
	if code, _, _ := f.run("new", "a"); code != 0 || len(f.sbx.createdWith) != 0 {
		t.Fatalf("exit %d, created with %+v", code, f.sbx.createdWith)
	}
}

// sbx's error for a template or server it cannot find names the settings
// and where they were set (#58).
func TestNewCreationFailureNamesTheSandboxSettings(t *testing.T) {
	f := newFakes()
	f.env["HOME"] = "/home/u"
	f.env["HQ_SBX_TEMPLATE"] = "sbx-image:gone"
	f.prefs.Sandbox = prefs.Sandbox{StaticMCP: []string{"pencil"}}
	f.sbx.createErr = &proc.Error{Name: "sbx", Msg: "error: image not found"}
	code, _, errOut := f.run("new", "a")
	want := "hq: sbx: error: image not found; created with sandbox.template sbx-image:gone (HQ_SBX_TEMPLATE), sandbox.staticMcp pencil (/home/u/.config/hq/preferences.json)\n"
	if code != ExitEnvironment || errOut != want {
		t.Fatalf("exit %d %q", code, errOut)
	}
	// Settings from one place name it once.
	delete(f.env, "HQ_SBX_TEMPLATE")
	f.prefs.Sandbox.Template = "sbx-image:local"
	_, _, errOut = f.run("new", "a")
	if want := "hq: sbx: error: image not found; created with sandbox.template sbx-image:local, sandbox.staticMcp pencil (/home/u/.config/hq/preferences.json)\n"; errOut != want {
		t.Fatalf("%q", errOut)
	}
}

// sbx's error names the pull policy in effect and where it came from: hq's
// own for an image named with its registry, the file's or the variable's
// (#372).
func TestNewCreationFailureNamesThePullPolicy(t *testing.T) {
	const file = "/home/u/.config/hq/preferences.json"
	for _, c := range []struct {
		name  string
		prefs prefs.Sandbox
		env   map[string]string
		want  string
	}{
		{"hq's default", prefs.Sandbox{Template: "ghcr.io/o/i:latest", StaticMCP: []string{"pencil"}}, nil,
			"sandbox.template ghcr.io/o/i:latest, sandbox.staticMcp pencil (" + file + "), sandbox.pull always (hq's default for an image named with its registry)"},
		{"the file's", prefs.Sandbox{Template: "ghcr.io/o/i:latest", Pull: "missing", StaticMCP: []string{"pencil"}}, nil,
			"sandbox.template ghcr.io/o/i:latest, sandbox.staticMcp pencil, sandbox.pull missing (" + file + ")"},
		{"the variable's", prefs.Sandbox{Template: "ghcr.io/o/i:latest"}, map[string]string{"HQ_SBX_PULL": "sometimes"},
			"sandbox.template ghcr.io/o/i:latest (" + file + "), sandbox.pull sometimes (HQ_SBX_PULL)"},
		{"none for a local tag", prefs.Sandbox{Template: "sbx-image:local"}, nil,
			"sandbox.template sbx-image:local (" + file + ")"},
		{"the file named once around a variable", prefs.Sandbox{Template: "sbx-image:local", Pull: "never"}, map[string]string{"HQ_SBX_STATIC_MCP": "pencil"},
			"sandbox.template sbx-image:local, sandbox.pull never (" + file + "), sandbox.staticMcp pencil (HQ_SBX_STATIC_MCP)"},
	} {
		f := newFakes()
		f.env["HOME"] = "/home/u"
		for k, v := range c.env {
			f.env[k] = v
		}
		f.prefs.Sandbox = c.prefs
		f.sbx.createErr = &proc.Error{Name: "sbx", Msg: "error: pull failed"}
		code, _, errOut := f.run("new", "a")
		if want := "hq: sbx: error: pull failed; created with " + c.want + "\n"; code != ExitEnvironment || errOut != want {
			t.Errorf("%s: exit %d %q", c.name, code, errOut)
		}
	}
}

func TestNewRefusesDuplicateName(t *testing.T) {
	f := newFakes()
	f.sbx.sandboxes = sandboxesFor("/w/app")
	f.run("new", "a")
	before := len(f.tmux.windows)
	code, _, errOut := f.run("new", "a")
	if code != ExitUsage || errOut != "hq: agent 'a' already exists (see hq ls; hq kill a frees the name)\n" {
		t.Fatalf("exit %d stderr %q", code, errOut)
	}
	if len(f.tmux.windows) != before {
		t.Fatal("a window was created")
	}
}

func TestNewLosesRaceToEarlierWindowOfSameName(t *testing.T) {
	f := newFakes()
	f.sbx.sandboxes = sandboxesFor("/w/app")
	f.tmux.next = 10 // our window gets a higher id than @5
	// Between our duplicate check and our window, another hq new made "a" as @5.
	f.tmux.onNewWindow = func(ft *fakeTmux) {
		ft.windows = append(ft.windows, tmux.Window{ID: "@5", Name: "a", Options: map[string]string{"id": "other", "name": "a"}})
	}
	if code, _, _ := f.run("new", "a"); code != ExitUsage {
		t.Fatalf("exit %d, want %d", code, ExitUsage)
	}
	for _, w := range f.tmux.windows {
		if w.Name == "a" && w.ID != "@5" {
			t.Fatalf("losing window %s was not removed", w.ID)
		}
	}
	if len(f.tmux.started) != 0 {
		t.Fatal("losing window was started")
	}
}

func TestNewOutsideGitIsNotFound(t *testing.T) {
	f := newFakes()
	code, _, errOut := f.run("new", "a", "/w/plain")
	if code != ExitNotFound || errOut != "hq: /w/plain is not in a git repository\n" {
		t.Fatalf("exit %d stderr %q", code, errOut)
	}
}

func TestEnvironmentChecks(t *testing.T) {
	f := newFakes()
	f.tmux.version = "3.2a"
	if code, _, errOut := f.run("ls"); code != ExitEnvironment || !strings.Contains(errOut, "tmux 3.2a is too old, 3.4 or newer needed") {
		t.Fatalf("old tmux: exit %d %q", code, errOut)
	}
	f.tmux.missing = true
	if code, _, errOut := f.run("new", "a"); code != ExitEnvironment || !strings.Contains(errOut, "tmux not found") {
		t.Fatalf("no tmux: exit %d %q", code, errOut)
	}
	f = newFakes()
	f.sbx.err = sbxNotFound()
	if code, _, errOut := f.run("new", "a"); code != ExitEnvironment || errOut != "hq: sbx not found; install Docker Sandboxes\n" {
		t.Fatalf("no sbx: exit %d %q", code, errOut)
	}
}

func TestNewReportsSandboxCreationFailure(t *testing.T) {
	f := newFakes()
	f.sbx.createErr = &proc.Error{Name: "sbx", Msg: "daemon not running"}
	code, _, errOut := f.run("new", "a")
	if code != ExitEnvironment || errOut != "hq: sbx: daemon not running\n" {
		t.Fatalf("exit %d %q", code, errOut)
	}
	if len(f.tmux.windows) != 0 {
		t.Fatal("window created")
	}
}

func TestNewReportsTmuxFailure(t *testing.T) {
	f := newFakes()
	f.sbx.sandboxes = sandboxesFor("/w/app")
	f.tmux.newWindowErr = &proc.Error{Name: "tmux", Msg: "server exited"}
	if code, _, errOut := f.run("new", "a"); code != ExitEnvironment || errOut != "hq: tmux: server exited\n" {
		t.Fatalf("exit %d %q", code, errOut)
	}
}

// A prompt longer than tmux takes in the window's command is the user's to
// shorten, under the prompt in the dialog (#40).
func TestNewWithAPromptTooLongForTmuxSaysSo(t *testing.T) {
	f := newFakes()
	f.sbx.sandboxes = sandboxesFor("/w/app")
	f.tmux.newWindowErr = tmux.CommandTooLong{Over: 42}
	code, _, errOut := f.run("new", "a", "say hi")
	if code != ExitUsage || errOut != "hq: the prompt is 42 bytes too long for tmux; shorten it, or send the rest with hq send once the agent runs\n" {
		t.Fatalf("exit %d %q", code, errOut)
	}
	_, _, err := createAgent(io.Discard, f.deps(), newArgs{name: "a", dir: "/w/app", prompt: "say hi"})
	var fe dialog.FieldError
	if !errors.As(err, &fe) || fe.Field != dialog.Prompt {
		t.Fatalf("%v", err)
	}
}

// setupFakes is a repository app with its default sandbox and a local
// setup with a model in the preferences (#135).
func setupFakes() *fakes {
	f := newFakes()
	f.env["HOME"] = "/home/u"
	f.sbx.sandboxes = sandboxesFor("/w/app")
	f.prefs.Sandbox = prefs.Sandbox{Template: "img:claude"}
	f.prefs.Sandboxes = map[string]prefs.Sandbox{"local": {Template: "img:local", StaticMCP: []string{"docs"}, Model: "qwen-local", Provider: "lmstudio"}}
	return f
}

func TestParseNewTakesASetup(t *testing.T) {
	isDir := func(p string) bool { return p == "/w/lib" }
	for _, args := range [][]string{{"a", "/w/lib", "hi", "--setup", "local"}, {"--setup", "local", "a", "/w/lib", "hi"}, {"a", "--setup=local", "/w/lib", "hi"}} {
		n, err := parseNew(args, isDir, "/w/app")
		if err != nil || n.setup != "local" || n.dir != "/w/lib" || n.prompt != "hi" || n.name != "a" {
			t.Errorf("%q: %+v %v", args, n, err)
		}
	}
	if n, err := parseNew([]string{"a"}, isDir, "/w/app"); err != nil || n.setup != "default" {
		t.Errorf("without a setup: %+v %v", n, err)
	}
	for _, args := range [][]string{{"a", "--setup"}, {"a", "--setup="}, {"a", "--setup", ""}} {
		if _, err := parseNew(args, isDir, "/w/app"); err == nil || err.Error() != "--setup needs a setup's name (usage: hq new NAME [DIR] [PROMPT] [--setup NAME])" {
			t.Errorf("%q: %v", args, err)
		}
	}
}

// An agent of a setup runs in the repository's sandbox of that setup,
// created on first use under hq-<setup>-<dir> with the setup's settings;
// the default sandbox is left as it is, and agents without a setup keep
// running in it.
func TestNewWithASetupUsesTheSetupsSandbox(t *testing.T) {
	f := setupFakes()
	f.env["HQ_SBX_TEMPLATE"] = "img:env" // the default's only
	code, out, errOut := f.run("new", "43", "/w/app", "--setup", "local")
	if code != 0 {
		t.Fatalf("exit %d %q", code, errOut)
	}
	want := sbx.Options{Name: "hq-local-app", Template: "img:local", StaticMCP: []string{"docs"}, Model: "qwen-local", Provider: "lmstudio"}
	if len(f.sbx.createdWith) != 1 || !reflect.DeepEqual(f.sbx.createdWith[0], want) {
		t.Fatalf("created with %+v", f.sbx.createdWith)
	}
	if !strings.Contains(out, "creating the local sandbox hq-local-app for app") || !strings.HasSuffix(out, "started 43 in app (sandbox hq-local-app); enter it with: hq go 43\n") {
		t.Fatalf("stdout %q", out)
	}
	sandboxOf := func(name string) string {
		for _, w := range f.tmux.windows {
			if w.Name == name {
				return w.Options["sandbox"]
			}
		}
		return ""
	}
	if got := sandboxOf("43"); got != "hq-local-app" {
		t.Fatalf("43 in %q", got)
	}
	if code, _, errOut := f.run("new", "44", "--setup", "local"); code != 0 || sandboxOf("44") != "hq-local-app" || len(f.sbx.createdWith) != 1 {
		t.Fatalf("44: exit %d %q in %q, created %d", code, errOut, sandboxOf("44"), len(f.sbx.createdWith))
	}
	if code, _, errOut := f.run("new", "45"); code != 0 || sandboxOf("45") != "claude-app" || len(f.sbx.createdWith) != 1 {
		t.Fatalf("45: exit %d %q in %q, created %d", code, errOut, sandboxOf("45"), len(f.sbx.createdWith))
	}
	if len(f.sbx.calls) != 0 {
		t.Fatalf("a sandbox was touched: %q", f.sbx.calls)
	}
}

// A setup without a model is created as the default is, under its name.
func TestNewWithASetupWithoutAModel(t *testing.T) {
	f := setupFakes()
	f.prefs.Sandboxes["plain"] = prefs.Sandbox{}
	f.sbx.sandboxes = nil
	if code, _, errOut := f.run("new", "a", "/w/app", "--setup", "plain"); code != 0 {
		t.Fatalf("exit %d %q", code, errOut)
	}
	if want := (sbx.Options{Name: "hq-plain-app"}); len(f.sbx.createdWith) != 1 || !reflect.DeepEqual(f.sbx.createdWith[0], want) {
		t.Fatalf("created with %+v", f.sbx.createdWith)
	}
}

// An unknown setup, or "default" under "sandboxes", is refused before
// anything is created.
func TestNewRefusesAnUnknownSetup(t *testing.T) {
	f := setupFakes()
	code, _, errOut := f.run("new", "46", "/w/app", "--setup", "locl")
	if code != ExitUsage || errOut != "hq: unknown setup 'locl'; setups: default, local\n" {
		t.Fatalf("exit %d %q", code, errOut)
	}
	f.prefs.Sandboxes["default"] = prefs.Sandbox{Template: "img:x"}
	for _, args := range [][]string{{"new", "46"}, {"new", "46", "--setup", "local"}} {
		code, _, errOut = f.run(args...)
		if code != ExitUsage || errOut != `hq: /home/u/.config/hq/preferences.json: "default" under "sandboxes" is not a setup of its own: the default setup is the "sandbox" object; move its settings there or give it another name`+"\n" {
			t.Fatalf("%q: exit %d %q", args, code, errOut)
		}
	}
	if len(f.sbx.createdWith) != 0 || len(f.tmux.windows) != 0 {
		t.Fatalf("created %+v, %d windows", f.sbx.createdWith, len(f.tmux.windows))
	}
}

// Setups the preferences file holds in a form hq cannot read are refused
// as the file's fault, naming it, not as an unknown setup (#134).
func TestNewRefusesSetupsInTheWrongForm(t *testing.T) {
	f := setupFakes()
	file := filepath.Join(t.TempDir(), "preferences.json")
	if err := os.WriteFile(file, []byte(`{"sandboxes":{"local":"qwen-local"}}`), 0o644); err != nil {
		t.Fatal(err)
	}
	f.prefs = prefs.Load(file)
	for _, args := range [][]string{{"new", "46", "/w/app", "--setup", "local"}, {"new", "46", "/w/app"}} {
		code, _, errOut := f.run(args...)
		if code != ExitUsage || errOut != `hq: /home/u/.config/hq/preferences.json: "sandboxes.local" should be an object of settings, not a string`+"\n" {
			t.Fatalf("%q: exit %d %q", args, code, errOut)
		}
	}
	if len(f.sbx.createdWith) != 0 || len(f.tmux.windows) != 0 {
		t.Fatalf("created %+v, %d windows", f.sbx.createdWith, len(f.tmux.windows))
	}
}

// A setup's pull policy is its own: the file's, else the default for its
// image; HQ_SBX_PULL is the default setup's only (#372).
func TestNewWithASetupGivesItsOwnPullPolicy(t *testing.T) {
	for _, c := range []struct {
		name  string
		setup prefs.Sandbox
		want  string
	}{
		{"the file's", prefs.Sandbox{Template: "img:local", Pull: "never", Model: "qwen-local"}, "never"},
		{"an image named with its registry", prefs.Sandbox{Template: "ghcr.io/o/i:latest", Model: "qwen-local"}, "always"},
		{"a local tag", prefs.Sandbox{Template: "img:local", Model: "qwen-local"}, ""},
	} {
		f := setupFakes()
		f.env["HQ_SBX_PULL"] = "missing" // the default's only
		f.prefs.Sandboxes["local"] = c.setup
		if code, _, errOut := f.run("new", "43", "--setup", "local"); code != 0 {
			t.Fatalf("%s: exit %d %q", c.name, code, errOut)
		}
		if len(f.sbx.createdWith) != 1 || f.sbx.createdWith[0].Pull != c.want || f.sbx.createdWith[0].Model != "qwen-local" {
			t.Errorf("%s: created with %+v", c.name, f.sbx.createdWith)
		}
	}
}

// sbx's error for a setup names the setup's settings and the file.
func TestNewSetupCreationFailureNamesTheSetupsSettings(t *testing.T) {
	f := setupFakes()
	f.env["HQ_SBX_STATIC_MCP"] = "pencil" // the default's only
	f.sbx.createErr = &proc.Error{Name: "sbx", Msg: "error: the model feature is not enabled"}
	code, _, errOut := f.run("new", "a", "--setup", "local")
	want := "hq: sbx: error: the model feature is not enabled; created with sandboxes.local.template img:local, sandboxes.local.staticMcp docs, sandboxes.local.model qwen-local, sandboxes.local.provider lmstudio (/home/u/.config/hq/preferences.json)\n"
	if code != ExitEnvironment || errOut != want {
		t.Fatalf("exit %d %q", code, errOut)
	}
	// A setup's pull policy is named under its key.
	f.prefs.Sandboxes["local"] = prefs.Sandbox{Template: "ghcr.io/o/i:latest", Model: "qwen-local"}
	_, _, errOut = f.run("new", "a", "--setup", "local")
	if want := "hq: sbx: error: the model feature is not enabled; created with sandboxes.local.template ghcr.io/o/i:latest, sandboxes.local.model qwen-local (/home/u/.config/hq/preferences.json), sandboxes.local.pull always (hq's default for an image named with its registry)\n"; errOut != want {
		t.Fatalf("%q", errOut)
	}
}

// The sandbox of a setup no longer in the preferences is never the
// default: hq new without a setup creates the default's.
func TestNewWithoutASetupNeverUsesASetupsSandbox(t *testing.T) {
	f := setupFakes()
	f.sbx.sandboxes = []sbx.Sandbox{{Name: "hq-gone-app", Status: "running", Workspaces: []string{"/w/app"}}}
	if code, _, errOut := f.run("new", "a"); code != 0 {
		t.Fatalf("exit %d %q", code, errOut)
	}
	if len(f.sbx.created) != 1 || f.tmux.windows[len(f.tmux.windows)-1].Options["sandbox"] != "claude-app" {
		t.Fatalf("created %v, window %+v", f.sbx.created, f.tmux.windows[len(f.tmux.windows)-1].Options)
	}
}

// hq new with an sbx too old for hq says so in one line and exits 3, before
// it creates anything (#172).
func TestNewSaysAnSbxIsTooOld(t *testing.T) {
	f := newFakes()
	f.sbx.err = &sbx.TooOldError{}
	code, _, errOut := f.run("new", "a")
	if code != ExitEnvironment || errOut != "hq: sbx is too old, 0.48.0 or newer needed; update Docker Sandboxes\n" {
		t.Fatalf("exit %d %q", code, errOut)
	}
	if len(f.sbx.created) != 0 || len(f.tmux.windows) != 0 {
		t.Fatalf("created %q, windows %d", f.sbx.created, len(f.tmux.windows))
	}
}
