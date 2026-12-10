//go:build integration

package cli

import (
	"bytes"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/rkrysinski/hq/internal/agent"
	"github.com/rkrysinski/hq/internal/journal"
	"github.com/rkrysinski/hq/internal/kills"
	"github.com/rkrysinski/hq/internal/platform/platformtest"
	"github.com/rkrysinski/hq/internal/proc"
	"github.com/rkrysinski/hq/internal/repo"
	"github.com/rkrysinski/hq/internal/sbx"
	"github.com/rkrysinski/hq/internal/state"
	"github.com/rkrysinski/hq/internal/testutil"
	"github.com/rkrysinski/hq/internal/tmux"
	"github.com/rkrysinski/hq/internal/update"
	"github.com/rkrysinski/hq/internal/version"
)

type realHQ struct {
	t      *testing.T
	d      deps
	cwd    string
	socket string // the private tmux server
}

// newRealHQ wires hq to a private tmux server and the stub sbx.
// TestMain lets this test binary run as hq __session, which an agent's pane
// runs and which writes out the settings the window refers to (#40).
func TestMain(m *testing.M) {
	if len(os.Args) > 1 && os.Args[1] == sessionCommand {
		os.Exit(Main(os.Args[1:], Env{Stdin: os.Stdin, Stdout: os.Stdout, Stderr: os.Stderr}))
	}
	// Nothing a test runs reads or writes the user's own files: the
	// preferences file and the trace of kills live under a home of the
	// tests' own (CI runners set XDG_CONFIG_HOME, #146), and so do the
	// journals. A test that needs its own sets it again.
	home, err := os.MkdirTemp("", "hq-cli-home-")
	if err != nil {
		panic(err)
	}
	os.Setenv("HOME", home)
	os.Setenv("XDG_CONFIG_HOME", filepath.Join(home, ".config"))
	os.Setenv("XDG_STATE_HOME", filepath.Join(home, ".local", "state"))
	// testutil.Main removes the fake claude the tests built (#226).
	code := testutil.Main(m)
	os.RemoveAll(home)
	os.Exit(code)
}

func newRealHQ(t *testing.T) *realHQ {
	bin, _ := testutil.SbxStub(t)
	h := &realHQ{t: t, socket: testutil.TmuxSocket(t)}
	d := defaultDeps()
	self, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	d.tmux = tmux.Client{Run: proc.Exec{}, Socket: h.socket, Session: []string{self, sessionCommand}}
	d.sbx = sbx.Client{Run: proc.Exec{}, Platform: platformtest.Fake{Sbx: bin}}
	d.pollSandboxes = sbx.Client{Run: proc.Exec{Timeout: sbxPollTimeout}, Platform: platformtest.Fake{Sbx: bin}}.List
	d.getwd = func() (string, error) { return h.cwd, nil }
	// A trace of kills of each test's own.
	trace := filepath.Join(t.TempDir(), "kills.log")
	d.traceKill = func(k kills.Kill) error { return kills.Append(trace, k) }
	d.readKills = func() ([]kills.Kill, error) { return kills.Read(trace) }
	// Journals and a counter of each test's own.
	d.journal = journal.Files{Dir: filepath.Join(t.TempDir(), "hq")}
	h.d = d
	return h
}

func (h *realHQ) run(args ...string) (int, string, string) {
	var out, errOut bytes.Buffer
	code := mainWith(args, Env{Stdin: strings.NewReader(""), Stdout: &out, Stderr: &errOut}, h.d)
	return code, out.String(), errOut.String()
}

func (h *realHQ) ls() []lsRow {
	h.t.Helper()
	code, out, errOut := h.run("ls", "--json")
	var ls struct {
		Agents []lsRow `json:"agents"`
	}
	if code != 0 || json.Unmarshal([]byte(out), &ls) != nil {
		h.t.Fatalf("ls: exit %d %q %q", code, out, errOut)
	}
	return ls.Agents
}

// stubPids is the file where the stub sbx records the pid of each session it
// runs in sandbox, one a line.
func stubPids(sandbox string) string {
	return os.Getenv("SBX_STUB_DIR") + "/pids-" + sandbox
}

// waitSessions waits until the stub sbx has recorded n sessions in sandbox,
// which it does a moment after tmux shows them running; a stop before that
// would miss them.
func (h *realHQ) waitSessions(sandbox string, n int) {
	h.t.Helper()
	for i := 0; i < 50; i++ {
		b, _ := os.ReadFile(stubPids(sandbox))
		if strings.Count(string(b), "\n") >= n {
			return
		}
		time.Sleep(100 * time.Millisecond)
	}
	h.t.Fatalf("%s: the stub has not recorded %d sessions", sandbox, n)
}

// stateWait is how long waitState waits for a state: by the clock, not by
// a number of looks, so a quick hq ls does not shorten it. The slowest
// agent of these tests takes 6 s to end its first turn (a fake Claude that
// takes 3 s to start and 3 s for a turn), which fifty quick looks, 100 ms
// apart, ended just before (#50).
const stateWait = 15 * time.Second

func (h *realHQ) waitState(name, state string) lsRow {
	h.t.Helper()
	return h.waitRow(name, state, func(lsRow) bool { return true })
}

// waitRow waits until name shows state in a row that is as wanted: an agent
// just started is done before its first prompt, with no reply and in the
// repository's branch.
func (h *realHQ) waitRow(name, state string, wanted func(lsRow) bool) lsRow {
	h.t.Helper()
	for deadline := time.Now().Add(stateWait); time.Now().Before(deadline); time.Sleep(100 * time.Millisecond) {
		for _, r := range h.ls() {
			if r.Name == name && r.State == state && wanted(r) {
				return r
			}
		}
	}
	h.t.Fatalf("%s never became %s as wanted: %+v", name, state, h.ls())
	return lsRow{}
}

// waitReport waits until name shows state with last as its last message.
func (h *realHQ) waitReport(name, state, last string) {
	h.t.Helper()
	for i := 0; i < 50; i++ {
		if r := h.waitState(name, state); r.Last == last {
			return
		}
		time.Sleep(100 * time.Millisecond)
	}
	h.t.Fatalf("%s never showed %s with %q: %+v", name, state, last, h.ls())
}

// hookWait is how long waitHooksEnded waits, by the clock, for the
// agents' hooks to end: a hook reports an event before it ends and removes
// its copy of the payload only as it exits, and the question dialog's
// looks every 0.2 s whether its dialog has closed, so on a busy machine
// their files outlive the report a moment (#209). Half the ten seconds the
// question dialog's hook would hold for a dialog's report that never came.
const hookWait = 5 * time.Second

// waitHooksEnded waits until no hook of the repository's agents still
// runs: nothing of them is left beside the hook's notes.
func (h *realHQ) waitHooksEnded() {
	h.t.Helper()
	var left []string
	for deadline := time.Now().Add(hookWait); time.Now().Before(deadline); time.Sleep(100 * time.Millisecond) {
		if left, _ = filepath.Glob(filepath.Join(state.Dir(h.cwd), "*.[0-9]*")); len(left) == 0 {
			return
		}
	}
	h.t.Fatalf("left beside the hook's notes after %v: %v", hookWait, left)
}

// pane is what the agent's session has printed.
func (h *realHQ) pane(name string) string {
	h.t.Helper()
	ws, _ := h.d.tmux.Windows()
	a, ok := agent.Find(agent.FromWindows(ws), name)
	if !ok {
		h.t.Fatalf("no agent %s", name)
	}
	out, _ := exec.Command("tmux", "-u", "-L", h.socket, "capture-pane", "-p", "-t", a.Window).Output()
	return string(out)
}

// history is the agent's session with the lines scrolled off its screen.
func (h *realHQ) history(name string) string {
	h.t.Helper()
	ws, _ := h.d.tmux.Windows()
	a, ok := agent.Find(agent.FromWindows(ws), name)
	if !ok {
		h.t.Fatalf("no agent %s", name)
	}
	out, _ := exec.Command("tmux", "-u", "-L", h.socket, "capture-pane", "-p", "-S", "-", "-t", a.Window).Output()
	return string(out)
}

// waitPane waits until the agent's session has printed text.
func (h *realHQ) waitPane(name, text string) {
	h.t.Helper()
	for i := 0; i < 50; i++ {
		if strings.Contains(h.pane(name), text) {
			return
		}
		time.Sleep(100 * time.Millisecond)
	}
	h.t.Fatalf("%s never printed %q:\n%s", name, text, h.pane(name))
}

// typeIn types a line into the agent's session, as a person in hq go does.
func (h *realHQ) typeIn(name, line string) {
	h.t.Helper()
	ws, _ := h.d.tmux.Windows()
	a, ok := agent.Find(agent.FromWindows(ws), name)
	if !ok {
		h.t.Fatalf("no agent %s", name)
	}
	if out, err := exec.Command("tmux", "-u", "-L", h.socket, "send-keys", "-t", a.Window, line, "Enter").CombinedOutput(); err != nil {
		h.t.Fatalf("send-keys: %v %s", err, out)
	}
}

func TestNewStartsSessionInSandboxAndLsListsIt(t *testing.T) {
	h := newRealHQ(t)
	r := testutil.GitRepo(t, "app")
	h.cwd = r
	code, out, errOut := h.run("new", "a", "say hi")
	if code != 0 {
		t.Fatalf("exit %d: %s", code, errOut)
	}
	if !strings.Contains(out, "creating a sandbox for app") || !strings.Contains(out, "started a in app (sandbox claude-app)") {
		t.Fatalf("stdout %q", out)
	}
	h.waitState("a", "starting")
	// The window runs as soon as it is released; the stub logs its args a moment later.
	var log []byte
	for i := 0; i < 50 && !strings.Contains(string(log), "say hi"); i++ {
		time.Sleep(100 * time.Millisecond)
		log, _ = os.ReadFile(os.Getenv("SBX_STUB_DIR") + "/runs.log")
	}
	if !strings.Contains(string(log), `"HQ_AGENT":"a"`) || !strings.HasSuffix(strings.TrimSpace(string(log)), "say hi") {
		t.Fatalf("session args %q", log)
	}

	// A second agent from a worktree of the same repository shares the sandbox.
	wt := r + "/.claude/worktrees/x"
	testutil.Git(t, r, "worktree", "add", "-q", "-b", "x", wt)
	h.cwd = wt
	if code, out, errOut := h.run("new", "b"); code != 0 || !strings.Contains(out, "sandbox claude-app") || strings.Contains(out, "creating") {
		t.Fatalf("second agent: exit %d %q %q", code, out, errOut)
	}
	if rows := h.ls(); len(rows) != 2 || !repo.Same(rows[0].RepoPath, r) {
		t.Fatalf("rows %+v", rows)
	}
	if code, _, _ := h.run("new", "a"); code != ExitUsage {
		t.Fatalf("duplicate: exit %d", code)
	}
}

// hq new creates the sandbox with the preferences file's template and MCP
// servers, and names them when sbx refuses one (#58).
func TestNewCreatesSandboxWithTheSettingsOfThePreferencesFile(t *testing.T) {
	cfg := t.TempDir()
	t.Setenv("XDG_CONFIG_HOME", cfg)
	file := filepath.Join(cfg, "hq", "preferences.json")
	if err := os.MkdirAll(filepath.Dir(file), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(file, []byte(`{"sandbox":{"template":"sbx-image:local","staticMcp":["pencil"]}}`), 0o644); err != nil {
		t.Fatal(err)
	}
	h := newRealHQ(t)
	h.cwd = testutil.GitRepo(t, "app")
	if code, _, errOut := h.run("new", "a"); code != 0 {
		t.Fatalf("exit %d: %s", code, errOut)
	}
	log, _ := os.ReadFile(os.Getenv("SBX_STUB_DIR") + "/creates.log")
	if !strings.HasPrefix(string(log), "--no-progress --template sbx-image:local --static-mcp pencil claude F:") {
		t.Fatalf("created with %q", log)
	}

	h.cwd = testutil.GitRepo(t, "lib")
	t.Setenv("SBX_STUB_CREATE_ERR", "template sbx-image:local not found")
	code, _, errOut := h.run("new", "b")
	if want := "error: template sbx-image:local not found; created with sandbox.template sbx-image:local, sandbox.staticMcp pencil (" + file + ")\n"; code != ExitEnvironment || !strings.HasSuffix(errOut, want) {
		t.Fatalf("exit %d %q", code, errOut)
	}
}

// hq new gives sbx --pull always for an image named with its registry, on
// both ways of creating a sandbox, and nothing for a local tag, whose
// sandbox sbx creates by its own policy; sbx's error names the policy and
// where it came from (#372).
func TestNewPullsAnImageNamedWithItsRegistryOnBothPaths(t *testing.T) {
	cfg := t.TempDir()
	t.Setenv("XDG_CONFIG_HOME", cfg)
	file := filepath.Join(cfg, "hq", "preferences.json")
	if err := os.MkdirAll(filepath.Dir(file), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(file, []byte(`{"sandbox":{"template":"ghcr.io/o/i:latest"},"sandboxes":{"local":{"template":"ghcr.io/o/i:latest","model":"qwen-local"},"built":{"template":"sbx-image:local"}}}`), 0o644); err != nil {
		t.Fatal(err)
	}
	h := newRealHQ(t)
	h.cwd = testutil.GitRepo(t, "app")
	for _, args := range [][]string{{"new", "42"}, {"new", "43", "--setup", "local"}, {"new", "44", "--setup", "built"}} {
		if code, _, errOut := h.run(args...); code != 0 {
			t.Fatalf("%q: exit %d %s", args, code, errOut)
		}
	}
	log, _ := os.ReadFile(os.Getenv("SBX_STUB_DIR") + "/creates.log")
	lines := strings.Split(strings.TrimSpace(string(log)), "\n")
	if len(lines) != 3 || !strings.HasPrefix(lines[0], "--no-progress --template ghcr.io/o/i:latest --pull always claude F:") ||
		!strings.HasPrefix(lines[1], "run --detach --name hq-local-app --template ghcr.io/o/i:latest --pull always --model qwen-local claude F:") ||
		!strings.HasPrefix(lines[2], "--no-progress --name hq-built-app --template sbx-image:local claude F:") {
		t.Fatalf("created with %q", lines)
	}

	h.cwd = testutil.GitRepo(t, "lib")
	t.Setenv("HQ_SBX_PULL", "missing")
	t.Setenv("SBX_STUB_CREATE_ERR", "pull access denied")
	code, _, errOut := h.run("new", "b")
	if want := "error: pull access denied; created with sandbox.template ghcr.io/o/i:latest (" + file + "), sandbox.pull missing (HQ_SBX_PULL)\n"; code != ExitEnvironment || !strings.HasSuffix(errOut, want) {
		t.Fatalf("exit %d %q", code, errOut)
	}
}

// A repository has a sandbox per setup on one workspace: hq new with a
// setup creates and then reuses hq-<setup>-<dir>, with the setup's model
// through sbx run --detach, beside the default sandbox, which agents
// without a setup keep using; every row says its setup (#135).
func TestNewFindsEachSetupsSandboxOnOneWorkspace(t *testing.T) {
	cfg := t.TempDir()
	t.Setenv("XDG_CONFIG_HOME", cfg)
	file := filepath.Join(cfg, "hq", "preferences.json")
	if err := os.MkdirAll(filepath.Dir(file), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(file, []byte(`{"sandboxes":{"local":{"model":"qwen-local","provider":"lmstudio"}}}`), 0o644); err != nil {
		t.Fatal(err)
	}
	h := newRealHQ(t)
	h.cwd = testutil.GitRepo(t, "My_Repo x")
	for _, args := range [][]string{{"new", "42"}, {"new", "43", "--setup", "local"}, {"new", "44", "--setup", "local"}, {"new", "45"}} {
		if code, _, errOut := h.run(args...); code != 0 {
			t.Fatalf("%q: exit %d %s", args, code, errOut)
		}
	}
	log, _ := os.ReadFile(os.Getenv("SBX_STUB_DIR") + "/creates.log")
	lines := strings.Split(strings.TrimSpace(string(log)), "\n")
	if len(lines) != 2 || !strings.HasPrefix(lines[0], "--no-progress claude F:") || !strings.HasPrefix(lines[1], "run --detach --name hq-local-my-repo-x --model qwen-local --provider lmstudio claude F:") {
		t.Fatalf("created with %q", lines)
	}
	got := map[string]string{}
	for _, r := range h.ls() {
		got[r.Name] = r.Sandbox + " " + r.Setup
	}
	want := map[string]string{"42": "claude-my-repo-x default", "43": "hq-local-my-repo-x local", "44": "hq-local-my-repo-x local", "45": "claude-my-repo-x default"}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("rows %v", got)
	}
	if code, _, errOut := h.run("new", "46", "--setup", "locl"); code != ExitUsage || errOut != "hq: unknown setup 'locl'; setups: default, local\n" {
		t.Fatalf("exit %d %q", code, errOut)
	}
}

// The first prompt has nearly all of tmux's 16 KiB for itself, the hook
// script none of it; one longer than tmux takes is hq's error, which says by
// how much, and starts nothing (#40).
func TestNewTakesAPromptOfNearlyTmuxsWholeLimit(t *testing.T) {
	h := newRealHQ(t)
	h.cwd = testutil.GitRepo(t, "app")
	prompt := strings.Repeat("p", 15<<10) + " end"
	if code, _, errOut := h.run("new", "a", prompt); code != 0 {
		t.Fatalf("exit %d: %s", code, errOut)
	}
	var log []byte
	for i := 0; i < 50 && !strings.Contains(string(log), " end"); i++ {
		time.Sleep(100 * time.Millisecond)
		log, _ = os.ReadFile(os.Getenv("SBX_STUB_DIR") + "/runs.log")
	}
	if !strings.Contains(string(log), `"HQ_AGENT":"a"`) || !strings.HasSuffix(strings.TrimSpace(string(log)), prompt) {
		t.Fatalf("session args %d bytes, ending %q", len(log), log[max(0, len(log)-80):])
	}
	code, _, errOut := h.run("new", "b", strings.Repeat("p", 16<<10))
	if code != ExitUsage || !strings.HasPrefix(errOut, "hq: the prompt is ") || !strings.Contains(errOut, " bytes too long for tmux;") {
		t.Fatalf("exit %d %q", code, errOut)
	}
	if rows := h.ls(); len(rows) != 1 {
		t.Fatalf("rows %+v", rows)
	}
}

func TestStatesFollowTheSessionAndLeaveTheRepositoryClean(t *testing.T) {
	testutil.FakeClaude(t)
	t.Setenv("FAKE_CLAUDE_DELAY", "600ms")
	h := newRealHQ(t)
	r := testutil.GitRepo(t, "app")
	h.cwd = r
	if code, _, errOut := h.run("new", "a", "hello"); code != 0 {
		t.Fatalf("exit %d: %s", code, errOut)
	}
	h.waitState("a", "starting")
	h.waitState("a", "working")
	h.waitReport("a", "done", "Done: hello")

	h.typeIn("a", "a question")
	h.waitReport("a", "working", "Done: hello")
	h.waitReport("a", "question", "Shall I go on?")

	// A question dialog needs input, with its question, until it is answered
	// (S4) or cancelled; a cancelled one ends the turn with no hook, which hq
	// sees on the agent's screen (#71).
	h.typeIn("a", "needs input")
	h.waitReport("a", "needs input", "Which colour do you pick?")
	h.typeIn("a", "yes")
	h.waitReport("a", "done", "Done: needs input")
	h.typeIn("a", "more input")
	h.waitReport("a", "needs input", "Which colour do you pick?")
	h.typeIn("a", "esc")
	h.waitReport("a", "done", "User declined to answer questions")

	// An agent in a worktree reports to the repository, like its siblings.
	wt := filepath.Join(t.TempDir(), "x")
	testutil.Git(t, r, "worktree", "add", "-q", "-b", "x", wt)
	h.cwd = wt
	if code, _, errOut := h.run("new", "b", "hi"); code != 0 {
		t.Fatalf("new b: exit %d: %s", code, errOut)
	}
	h.waitReport("b", "done", "Done: hi")
	// A turn the user interrupts ends with no hook too, which hq sees on
	// the agent's screen (#72); a turn at work stays working meanwhile.
	h.typeIn("b", "slow work")
	h.waitReport("b", "working", "Done: hi")
	time.Sleep(time.Second)
	h.waitReport("b", "working", "Done: hi")
	h.typeIn("b", "esc")
	h.waitReport("b", "done", "Interrupted")
	// An early Esc may rewind the turn instead: no line, no hook, the
	// prompt back in the box; hq sees the screen stay at rest (#99).
	h.typeIn("b", "slow again")
	h.waitReport("b", "working", "Done: hi")
	h.typeIn("b", "rewind")
	h.waitReport("b", "done", "Interrupted")

	// A session that ends keeps its last message, and its screen stays
	// readable though Claude drew it in the alternate screen (S7, #38).
	h.typeIn("a", "/exit")
	h.waitReport("a", "ended", "Done: needs input")
	if out := h.pane("a"); !strings.Contains(out, "● Done: needs input") {
		t.Fatalf("a's screen after /exit:\n%s", out)
	}

	for _, dir := range []string{r, wt} {
		cmd := exec.Command("git", "status", "--porcelain")
		cmd.Dir = dir
		if out, err := cmd.Output(); err != nil || len(out) != 0 {
			t.Fatalf("%s is not clean: %q", dir, out)
		}
	}
}

func TestReadShowsWhatTheAgentAsksAndItsWholeReply(t *testing.T) {
	testutil.FakeClaude(t)
	h := newRealHQ(t)
	h.cwd = testutil.GitRepo(t, "app")
	if code, _, errOut := h.run("new", "a", "input lines question"); code != 0 {
		t.Fatalf("exit %d: %s", code, errOut)
	}
	// A question dialog is open: hq read has every question with its options.
	h.waitState("a", "needs input")
	code, out, _ := h.run("read", "a")
	if code != 0 || !regexp.MustCompile(`\nasks      dialog [0-9a-f]{6}\n  Colour: Which colour do you pick\?\n    1\. Red - Pick red\.\n    2\. Blue - Pick blue\.\n`).MatchString(out) {
		t.Fatalf("dialog:\n%s", out)
	}
	// Answered, the turn ends with a question: the reply in full, its lines
	// kept, and the question it ends with.
	h.typeIn("a", "red")
	h.waitState("a", "question")
	code, out, _ = h.run("read", "a")
	if code != 0 || !strings.HasSuffix(out, "\nasks\n  Shall I go on?\n\nreply\n  Done on several lines.\n\n  Shall I go on?\n") {
		t.Fatalf("question:\n%s", out)
	}
	code, out, _ = h.run("read", "a", "--json")
	var v readView
	if code != 0 || json.Unmarshal([]byte(out), &v) != nil || v.Reply != "Done on several lines.\n\nShall I go on?" || v.State != "question" || v.Asks == nil || v.Asks.Message != "Shall I go on?" {
		t.Fatalf("json: exit %d\n%s", code, out)
	}
	if code, _, errOut := h.run("read", "b"); code != ExitNotFound || errOut != "hq: no agent 'b' (see hq ls)\n" {
		t.Fatalf("unknown: exit %d %q", code, errOut)
	}
}

// A turn that ends with a reply of 82,000 characters, as in #64: the agent
// is done, hq read gives the reply in full over pages, and hq send types a
// message in as its next prompt.
func TestALongReplyIsDoneReadInPagesAndTakesAMessage(t *testing.T) {
	testutil.FakeClaude(t)
	h := newRealHQ(t)
	h.cwd = testutil.GitRepo(t, "app")
	if code, _, errOut := h.run("new", "a", "long"); code != 0 {
		t.Fatalf("exit %d: %s", code, errOut)
	}
	h.waitRow("a", "done", func(r lsRow) bool { return strings.HasPrefix(r.Last, "Line 0001 of the long reply") })
	var reply strings.Builder
	args := []string{"read", "a", "--json"}
	for pages := 1; ; pages++ {
		code, out, errOut := h.run(args...)
		var v readView
		if code != 0 || json.Unmarshal([]byte(out), &v) != nil {
			t.Fatalf("page %d: exit %d %q\n%.300s", pages, code, errOut, out)
		}
		reply.WriteString(v.Reply)
		if v.NextOffset == nil {
			if pages != 3 || reply.Len() != v.ReplySize || !strings.HasSuffix(reply.String(), "\nLine 1000 of the long reply, a recon report, pasted verbatim into the turn's end.\nEnd of the long reply.") {
				t.Fatalf("%d pages make %d bytes of %d", pages, reply.Len(), v.ReplySize)
			}
			break
		}
		args = []string{"read", "a", "--json", "--offset", strconv.Itoa(*v.NextOffset), "--since", v.NextSince}
	}
	h.waitAtRest("a")
	h.send("delivered: typed into a as its next prompt", "a", "thanks")
	h.waitReport("a", "done", "Done: thanks")
}

// Claude Code's own dialog at the first start in a sandbox, which no hook
// reports: the agent needs input until the user answers it (#29).
func TestAnAgentAtClaudesStartDialogNeedsInput(t *testing.T) {
	testutil.FakeClaude(t)
	t.Setenv("FAKE_CLAUDE_START_DIALOG", "1")
	h := newRealHQ(t)
	h.cwd = testutil.GitRepo(t, "app")
	if code, _, errOut := h.run("new", "a"); code != 0 {
		t.Fatalf("exit %d: %s", code, errOut)
	}
	h.waitReport("a", "needs input", "Make auto mode your default permission mode?")
	code, out, _ := h.run("read", "a")
	if code != 0 || !strings.Contains(out, "\n  Make auto mode your default permission mode?\n    1. Yes, set auto mode as my default permission mode\n    2. No, keep bypass permissions\n") {
		t.Fatalf("read:\n%s", out)
	}
	// A message sent meanwhile waits for the dialog.
	h.send("queued: a waits at a dialog of Claude's own; once it is answered there (hq go a), delivered with its next prompt", "a", "say hi")
	// The user answers it in the pane: Claude takes prompts, and the
	// message with its next one.
	h.typeIn("a", "")
	h.waitReport("a", "done", "")
	h.typeIn("a", "go on")
	h.waitPane("a", "say hi")
}

// A dialog Claude opens after a turn, as /effort does, fires no hook: the
// agent needs input until the user answers it, hq wait returns it, and a
// message waits for its next prompt (#66).
func TestAnAgentAtADialogClaudeOpensAfterItsTurnNeedsInput(t *testing.T) {
	testutil.FakeClaude(t)
	h := newRealHQ(t)
	h.cwd = testutil.GitRepo(t, "app")
	if code, _, errOut := h.run("new", "a", "hello"); code != 0 {
		t.Fatalf("exit %d: %s", code, errOut)
	}
	h.waitReport("a", "done", "Done: hello")
	before := time.Now().UTC().Format(time.RFC3339Nano)
	h.typeIn("a", "/effort max")
	h.waitReport("a", "needs input", "Change effort level?")
	// A supervisor waiting since before the dialog opened is told.
	if code, out, _ := h.run("wait", "a", "--since", before, "--timeout", "5s"); code != 0 || !strings.Contains(out, "needs input") || !strings.Contains(out, "Change effort level?") {
		t.Fatalf("wait: exit %d\n%s", code, out)
	}
	h.send("queued: a waits at a dialog of Claude's own; once it is answered there (hq go a), delivered with its next prompt", "a", "say hi")
	h.typeIn("a", "")
	h.waitReport("a", "done", "Done: hello")
	h.typeIn("a", "go on")
	h.waitPane("a", "say hi")
}

// An MCP elicitation is reported by its own hook as Claude draws the form
// (#100): the agent needs input with one notification, hq read --json
// shows the form's fields, and the answer given at the agent fires a hook
// of its own that leaves the agent working: hq wait does not return it,
// and a message waits for its turn's end as for any agent at work.
func TestAnElicitationShowsItsFieldsAndItsAnswerLeavesTheAgentWorking(t *testing.T) {
	record := filepath.Join(t.TempDir(), "notified")
	t.Setenv("FAKE_CLAUDE_NOTIFIED", record)
	testutil.FakeClaude(t)
	h := newRealHQ(t)
	h.cwd = testutil.GitRepo(t, "app")
	if code, _, errOut := h.run("new", "a", "elicit"); code != 0 {
		t.Fatalf("exit %d: %s", code, errOut)
	}
	h.waitReport("a", "needs input", "Which color should I use?")
	var v struct {
		Asks *state.Ask `json:"asks"`
	}
	want := &state.Ask{Server: "elicit", Message: "Which color should I use?", Fields: []state.AskField{
		{Name: "color", Title: "Color", Description: "Pick one", Type: "string", Required: true, Options: []state.AskFieldOption{{Value: "red"}, {Value: "blue"}}},
	}}
	if code, out, _ := h.run("read", "a", "--json"); code != 0 || json.Unmarshal([]byte(out), &v) != nil || !reflect.DeepEqual(v.Asks, want) {
		t.Fatalf("read: exit %d\n%s", code, out)
	}
	before := time.Now().UTC().Format(time.RFC3339Nano)
	h.typeIn("a", "red")
	h.waitReport("a", "working", "")
	if code, out, _ := h.run("wait", "a", "--since", before, "--timeout", "1s"); code != 0 || !strings.HasPrefix(out, "nothing yet\n") {
		t.Fatalf("wait returned it: exit %d\n%s", code, out)
	}
	h.send("queued: a is working, delivered when it stops", "a", "then commit")
	h.typeIn("a", "")
	h.waitPane("a", "then commit")
	// One notification for the form, none from Claude's own Notification
	// for it, which the fake sends seconds after it drew the form.
	if b, _ := os.ReadFile(record); strings.Count(string(b), "Needs input") != 1 {
		t.Fatalf("notified:\n%s", b)
	}
}

func TestAgentsInOneRepositoryAreToldApartByBranch(t *testing.T) {
	testutil.FakeClaude(t)
	h := newRealHQ(t)
	h.cwd = testutil.GitRepo(t, "app")
	for name, branch := range map[string]string{"a": "feat/42-x", "b": "fix/7-y"} {
		if code, _, errOut := h.run("new", name, "worktree "+branch); code != 0 {
			t.Fatalf("new %s: exit %d: %s", name, code, errOut)
		}
	}
	h.waitRow("a", "done", func(r lsRow) bool { return r.Branch == "feat/42-x" })
	h.waitRow("b", "done", func(r lsRow) bool { return r.Branch == "fix/7-y" })
	// A later turn in the worktree keeps its branch.
	h.typeIn("a", "hello")
	h.waitReport("a", "done", "Done: hello")
	if r := h.waitState("a", "done"); r.Branch != "feat/42-x" {
		t.Fatalf("a stays in its worktree: %+v", r)
	}
}

func TestAgentsOfASandboxStoppedOutsideHqAreEnded(t *testing.T) {
	testutil.FakeClaude(t)
	h := newRealHQ(t)
	for name, dir := range map[string]string{"a": testutil.GitRepo(t, "app"), "b": testutil.GitRepo(t, "lib")} {
		h.cwd = dir
		if code, _, errOut := h.run("new", name, "hello"); code != 0 {
			t.Fatalf("new %s: exit %d %s", name, code, errOut)
		}
		h.waitReport(name, "done", "Done: hello")
	}
	// sbx reports claude-lib stopped while b's pane has not caught up yet.
	f := filepath.Join(os.Getenv("SBX_STUB_DIR"), "sandboxes", "claude-lib")
	b, _ := os.ReadFile(f)
	if err := os.WriteFile(f+".new", []byte(strings.Replace(string(b), "running", "stopped", 1)), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(f+".new", f); err != nil {
		t.Fatal(err)
	}
	got := map[string]string{}
	for _, r := range h.ls() {
		got[r.Name] = r.State
	}
	if got["a"] != "done" || got["b"] != "ended" {
		t.Fatalf("states %v", got)
	}

	// With sbx failing, hq ls shows what the journals hold: b's end stands.
	h.d.pollSandboxes = sbx.Client{Run: proc.Exec{}, Platform: platformtest.Fake{Sbx: filepath.Join(t.TempDir(), "sbx")}}.List
	code, out, errOut := h.run("ls")
	if code != 0 || errOut != "" || strings.Count(out, " done ") != 1 || strings.Count(out, " ended ") != 1 {
		t.Fatalf("sbx failing: exit %d %q %q", code, out, errOut)
	}
}

func TestAgentWhoseSessionExitsIsEndedAndStaysListed(t *testing.T) {
	h := newRealHQ(t)
	h.cwd = testutil.GitRepo(t, "app")
	t.Setenv("SBX_STUB_EXIT", "1")
	booted := filepath.Join(t.TempDir(), "booted")
	t.Setenv("SBX_STUB_BOOT", booted)
	if code, _, errOut := h.run("new", "a"); code != 0 {
		t.Fatalf("exit %d: %s", code, errOut)
	}
	// While sbx run starts the new sandbox, the agent is starting, not ended
	// by the sandbox being stopped (S2, #94).
	if rows := h.ls(); len(rows) != 1 || rows[0].State != "starting" {
		t.Fatalf("while the sandbox starts: %+v", rows)
	}
	if err := os.WriteFile(booted, nil, 0o644); err != nil {
		t.Fatal(err)
	}
	h.waitState("a", "ended")
	code, out, _ := h.run("ls")
	if code != 0 || !strings.Contains(out, "ended") {
		t.Fatalf("ls: %d %q", code, out)
	}
}

func TestAnAgentKilledLongAfterItsLastReportCountsFromItsEnd(t *testing.T) {
	testutil.FakeClaude(t)
	h := newRealHQ(t)
	h.cwd = testutil.GitRepo(t, "app")
	if code, _, errOut := h.run("new", "a", "say hi"); code != 0 {
		t.Fatalf("exit %d: %s", code, errOut)
	}
	h.waitReport("a", "done", "Done: say hi")
	time.Sleep(3 * time.Second)
	// Claude crashes without a word, 3 s after its report: the fake
	// itself is killed, so no hook fires, and its session and pane end
	// with it. Killing the pane's program instead would only hang Claude
	// up, which ends it with a SessionEnd (#73).
	pids, err := os.ReadFile(stubPids("claude-app"))
	if err != nil || len(strings.Fields(string(pids))) != 1 {
		t.Fatalf("the stub's sessions: %q %v", pids, err)
	}
	crashed := time.Now()
	if out, err := exec.Command("kill", "-KILL", strings.TrimSpace(string(pids))).CombinedOutput(); err != nil {
		t.Fatalf("kill: %v %s", err, out)
	}
	// AGE counts from the crash, not from the report: from the second tmux
	// dates the pane's death to, or from when hq first saw the end. The
	// row's since is where it counts from, the same however late the test
	// looks; AGE is that wait plus up to a second tmux drops (#73).
	r := h.waitState("a", "ended")
	if r.Since.Before(crashed.Truncate(time.Second)) || r.Since.After(time.Now()) || r.Last != "Done: say hi" {
		t.Fatalf("crashed at %s, ended row %+v", crashed.UTC().Format(time.StampMilli), r)
	}
}

func TestKillEndsTheSessionAndFreesTheName(t *testing.T) {
	h := newRealHQ(t)
	h.cwd = testutil.GitRepo(t, "app")
	if code, _, errOut := h.run("new", "a"); code != 0 {
		t.Fatalf("exit %d: %s", code, errOut)
	}
	h.waitState("a", "starting")
	ws, _ := h.d.tmux.Windows()
	a, _ := agent.Find(agent.FromWindows(ws), "a")
	marker := `HQ_ID":"` + a.ID + `"`
	if exec.Command("pgrep", "-f", marker).Run() != nil {
		t.Fatal("the session is not running before the kill")
	}
	if code, out, errOut := h.run("kill", "a", "-y"); code != 0 || out != "killed a; the sandbox stays\n" {
		t.Fatalf("kill: exit %d %q %q", code, out, errOut)
	}
	if exec.Command("pgrep", "-f", marker).Run() == nil {
		t.Fatal("the session still runs after the kill")
	}
	if rows := h.ls(); len(rows) != 0 {
		t.Fatalf("rows %+v", rows)
	}
	if code, _, errOut := h.run("new", "a"); code != 0 {
		t.Fatalf("name not freed: exit %d %s", code, errOut)
	}
}

// A release's agents carry the version in their names (#119): the dots are
// no tmux target separators to hq, which targets the agent's window by its
// id, so the name works wherever one is used.
func TestADottedNameWorksWhereverANameIsUsed(t *testing.T) {
	testutil.FakeClaude(t)
	h := newRealHQ(t)
	h.cwd = testutil.GitRepo(t, "app")
	const name = "rel-1.10.5-213"
	if code, out, errOut := h.run("new", name, "input lines question"); code != 0 || !strings.Contains(out, "started "+name+" in app") {
		t.Fatalf("new: exit %d %q %q", code, out, errOut)
	}
	id := h.dialogOf(name)
	if rows := h.ls(); len(rows) != 1 || rows[0].Name != name {
		t.Fatalf("rows %+v", rows)
	}
	if out, err := exec.Command("tmux", "-u", "-L", h.socket, "list-windows", "-t", "hq", "-F", "#{window_name}").Output(); err != nil || !strings.Contains(string(out), name+"\n") {
		t.Fatalf("windows %q %v", out, err)
	}
	if code, out, _ := h.run("read", name); code != 0 || !strings.Contains(out, "dialog "+id) {
		t.Fatalf("read: exit %d\n%s", code, out)
	}
	waited := h.wait(name)
	if code, out, errOut := h.run("answer", name, "--dialog", id, "1"); code != 0 || out != "answered: "+name+" is working\n" {
		t.Fatalf("answer: exit %d %q %q", code, out, errOut)
	}
	h.only(h.waited(waited), name, "question", "Done on several lines. Shall I go on?")
	h.waitAtRest(name)
	h.send("delivered: typed into "+name+" as its next prompt", name, "hello")
	h.waitReport(name, "done", "Done: hello")
	if code, out, errOut := h.run("kill", name, "-y"); code != 0 || out != "killed "+name+"; the sandbox stays\n" {
		t.Fatalf("kill: exit %d %q %q", code, out, errOut)
	}
	if rows := h.ls(); len(rows) != 0 {
		t.Fatalf("rows after the kill %+v", rows)
	}
}

func TestKillEndsASessionThatOutlivedItsPane(t *testing.T) {
	h := newRealHQ(t)
	h.cwd = testutil.GitRepo(t, "app")
	if code, _, errOut := h.run("new", "a"); code != 0 {
		t.Fatalf("exit %d: %s", code, errOut)
	}
	h.waitState("a", "starting")
	ws, _ := h.d.tmux.Windows()
	a, _ := agent.Find(agent.FromWindows(ws), "a")
	// Claude runs on in the sandbox after its host-side sbx run ended
	// (#101): a process with the agent's id in its arguments, which on
	// SIGTERM writes beside the repository on the way out, as its hook does
	// at SessionEnd.
	file := filepath.Join(state.Dir(h.cwd), a.ID+".last")
	claude := exec.Command("sh", "-c", `trap 'echo "branch main" >"$0"; exit 0' TERM; while :; do sleep 0.1; done`, file, `HQ_ID":"`+a.ID+`"`)
	if err := claude.Start(); err != nil {
		t.Fatal(err)
	}
	exited := make(chan error, 1)
	go func() { exited <- claude.Wait() }()
	t.Cleanup(func() { _ = claude.Process.Kill() })
	pid, err := exec.Command("tmux", "-u", "-L", h.socket, "display-message", "-p", "-t", a.Window, "#{pane_pid}").Output()
	if err != nil {
		t.Fatal(err)
	}
	if out, err := exec.Command("kill", "-KILL", strings.TrimSpace(string(pid))).CombinedOutput(); err != nil {
		t.Fatalf("kill: %v %s", err, out)
	}
	h.waitState("a", "ended")

	if code, out, errOut := h.run("kill", "a", "-y"); code != 0 || out != "killed a; the sandbox stays\n" {
		t.Fatalf("kill: exit %d %q %q", code, out, errOut)
	}
	select {
	case <-exited:
	case <-time.After(2 * time.Second):
		t.Fatal("the session still runs after the kill")
	}
	if _, err := os.Stat(file); !os.IsNotExist(err) {
		t.Fatalf("the hook's note left behind: %v", err)
	}
	if rows := h.ls(); len(rows) != 0 {
		t.Fatalf("rows %+v", rows)
	}
}

func TestKillAndStopRemoveTheirAgentsFiles(t *testing.T) {
	testutil.FakeClaude(t)
	h := newRealHQ(t)
	h.cwd = testutil.GitRepo(t, "app")
	for _, name := range []string{"a", "b"} {
		if code, _, errOut := h.run("new", name, "hello"); code != 0 {
			t.Fatalf("new %s: exit %d %s", name, code, errOut)
		}
		h.waitReport(name, "done", "Done: hello")
	}
	ws, _ := h.d.tmux.Windows()
	id := map[string]string{}
	for _, a := range agent.FromWindows(ws) {
		id[a.Name] = a.ID
	}
	dir := state.Dir(h.cwd)
	// An agent of another tmux server reports to the same directory.
	other := filepath.Join(dir, "0123456789ab")
	os.WriteFile(other, []byte("branch x\n{}"), 0o644)
	files := func() string {
		es, _ := os.ReadDir(dir)
		var names []string
		for _, e := range es {
			names = append(names, e.Name())
		}
		return strings.Join(names, " ")
	}
	if got := files(); !strings.Contains(got, id["a"]+".last") || !strings.Contains(got, id["b"]+".last") {
		t.Fatalf("before: %q", got)
	}

	if code, _, errOut := h.run("kill", "a", "-y"); code != 0 {
		t.Fatalf("kill: exit %d %s", code, errOut)
	}
	if got := files(); strings.Contains(got, id["a"]) || !strings.Contains(got, id["b"]) {
		t.Fatalf("after kill a: %q", got)
	}
	// b keeps reporting.
	h.typeIn("b", "more")
	h.waitReport("b", "done", "Done: more")

	if code, _, errOut := h.run("stop", "-y"); code != 0 {
		t.Fatalf("stop: exit %d %s", code, errOut)
	}
	if got := files(); got != "0123456789ab" {
		t.Fatalf("after stop: %q", got)
	}
	// Each kill is in the trace, with what asked for it (#147).
	code, out, errOut := h.run("killed")
	lines := strings.Split(strings.TrimSuffix(out, "\n"), "\n")
	if code != 0 || len(lines) != 2 || !strings.HasSuffix(lines[0], "  a in app (sandbox claude-app), by hq kill") || !strings.HasSuffix(lines[1], "  b in app (sandbox claude-app), by hq stop") {
		t.Fatalf("killed: exit %d %q\n%s", code, errOut, out)
	}
}

func TestSandboxRestartRelaunchesAgentsAndRmRemovesTheSandbox(t *testing.T) {
	testutil.FakeClaude(t)
	// A start slow enough for both relaunched agents to be seen starting,
	// one after the other, where hq ls itself is slow (WSL 1).
	t.Setenv("FAKE_CLAUDE_DELAY", "3s")
	h := newRealHQ(t)
	h.cwd = testutil.GitRepo(t, "app")
	// a has a conversation to continue; b never reported.
	if code, _, errOut := h.run("new", "a", "hello"); code != 0 {
		t.Fatalf("new a: exit %d %s", code, errOut)
	}
	h.waitReport("a", "done", "Done: hello")
	if code, _, errOut := h.run("new", "b"); code != 0 {
		t.Fatalf("new b: exit %d %s", code, errOut)
	}
	h.waitState("b", "starting")
	h.waitSessions("claude-app", 2)
	ids := func() map[string]string {
		ws, _ := h.d.tmux.Windows()
		m := map[string]string{}
		for _, a := range agent.FromWindows(ws) {
			m[a.Name] = a.ID
		}
		return m
	}
	before := ids()
	session, ok := h.d.readState(h.cwd, before["a"])
	if !ok || session.SessionID == "" {
		t.Fatalf("a's session: %+v", session)
	}
	pidsFile := stubPids("claude-app")
	oldPids, _ := os.ReadFile(pidsFile)

	if code, out, errOut := h.run("sandbox", "restart", "app"); code != ExitUsage || !strings.Contains(errOut, "add -y") {
		t.Fatalf("restart without a terminal: exit %d %q %q", code, out, errOut)
	}
	if code, out, errOut := h.run("sandbox", "restart", "app", "-y"); code != 0 || out != "restarted the sandbox claude-app; relaunched a, b\n" {
		t.Fatalf("restart: exit %d %q %q", code, out, errOut)
	}
	// Relaunched under the same ids, each in a new session; a keeps what it
	// last said until it reports anew.
	if r := h.waitState("a", "starting"); r.Last != "Done: hello" {
		t.Fatalf("a after the restart: %+v", r)
	}
	h.waitState("b", "starting")
	if after := ids(); after["a"] != before["a"] || after["b"] != before["b"] {
		t.Fatalf("ids before %v, after %v", before, after)
	}
	for _, pid := range strings.Fields(string(oldPids)) {
		if exec.Command("kill", "-0", pid).Run() == nil {
			t.Fatalf("an old session (pid %s) still runs", pid)
		}
	}
	h.waitSessions("claude-app", 2)
	h.waitPane("a", "fake claude: resumed "+session.SessionID)
	if out := h.pane("b"); strings.Contains(out, "resumed") {
		t.Fatalf("b resumed:\n%s", out)
	}

	if code, _, errOut := h.run("sandbox", "rm", "app", "-y"); code != ExitUsage || !strings.Contains(errOut, "(a, b)") {
		t.Fatalf("rm with agents: exit %d %q", code, errOut)
	}
	if code, _, _ := h.run("stop", "-y"); code != 0 {
		t.Fatal("stop")
	}
	if code, out, errOut := h.run("sandbox", "rm", h.cwd, "-y"); code != 0 || out != "removed the sandbox claude-app\n" {
		t.Fatalf("rm: exit %d %q %q", code, out, errOut)
	}
	if code, _, _ := h.run("sandbox", "rm", "app", "-y"); code != ExitNotFound {
		t.Fatalf("rm again: exit %d", code)
	}
}

// An agent an older hq started has a journal but no record (#147):
// hq sandbox restart relaunches it all the same, continuing its
// conversation, keeps its files and gives it the record hq restore reads.
func TestSandboxRestartRelaunchesAnAgentWithoutARecordAndRecordsIt(t *testing.T) {
	testutil.FakeClaude(t)
	h := newRealHQ(t)
	t.Setenv("HQ_TMUX_SOCKET", h.socket)
	h.cwd = testutil.GitRepo(t, "app")
	if code, _, errOut := h.run("new", "coolify", "hello"); code != 0 {
		t.Fatalf("new: exit %d %s", code, errOut)
	}
	h.waitReport("coolify", "done", "Done: hello")
	h.waitSessions("claude-app", 1)
	ws, _ := h.d.tmux.Windows()
	id := agent.FromWindows(ws)[0].ID
	session, ok := h.d.readState(h.cwd, id)
	if !ok || session.SessionID == "" {
		t.Fatalf("session: %+v", session)
	}
	if err := os.Remove(filepath.Join(state.Dir(h.cwd), id+".hq")); err != nil {
		t.Fatal(err)
	}

	if code, out, errOut := h.run("sandbox", "restart", "app", "-y"); code != 0 || out != "restarted the sandbox claude-app; relaunched coolify\n" {
		t.Fatalf("restart: exit %d %q %q", code, out, errOut)
	}
	if r := h.waitState("coolify", "starting"); r.Last != "Done: hello" {
		t.Fatalf("after the restart: %+v", r)
	}
	h.waitPane("coolify", "fake claude: resumed "+session.SessionID)
	if _, ok := h.d.readState(h.cwd, id); !ok {
		t.Fatal("its journal went")
	}
	rs, _ := h.d.records(h.cwd)
	if len(rs) != 1 || rs[0].ID != id || rs[0].Name != "coolify" || rs[0].Sandbox != "claude-app" || rs[0].Server != h.socket {
		t.Fatalf("records %+v", rs)
	}
	if code, out, _ := h.run("killed"); code != 0 || out != "no kills in the trace\n" {
		t.Fatalf("killed: exit %d %q", code, out)
	}
}

// --all-setups restarts every sandbox of the repository, the default and a
// setup's, and relaunches each agent in its own sandbox, continuing its
// conversation; rm --all-setups waits for the agents to end, then removes
// them all (#136).
func TestSandboxAllSetupsRestartsAndRemovesEverySandboxOfTheRepository(t *testing.T) {
	testutil.FakeClaude(t)
	cfg := t.TempDir()
	t.Setenv("XDG_CONFIG_HOME", cfg)
	file := filepath.Join(cfg, "hq", "preferences.json")
	if err := os.MkdirAll(filepath.Dir(file), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(file, []byte(`{"sandboxes":{"local":{"model":"qwen-local","provider":"lmstudio"}}}`), 0o644); err != nil {
		t.Fatal(err)
	}
	h := newRealHQ(t)
	h.cwd = testutil.GitRepo(t, "app")
	for _, args := range [][]string{{"new", "a", "hello"}, {"new", "d", "hi", "--setup", "local"}} {
		if code, _, errOut := h.run(args...); code != 0 {
			t.Fatalf("%q: exit %d %s", args, code, errOut)
		}
	}
	h.waitReport("a", "done", "Done: hello")
	h.waitReport("d", "done", "Done: hi")
	h.waitSessions("claude-app", 1)
	h.waitSessions("hq-local-app", 1)
	sessions := map[string]string{}
	ws, _ := h.d.tmux.Windows()
	for _, a := range agent.FromWindows(ws) {
		r, ok := h.d.readState(h.cwd, a.ID)
		if !ok || r.SessionID == "" {
			t.Fatalf("%s's session: %+v", a.Name, r)
		}
		sessions[a.Name] = r.SessionID
	}

	if code, out, errOut := h.run("sandbox", "restart", "app", "--all-setups", "-y"); code != 0 || out != "restarted the sandboxes claude-app, hq-local-app; relaunched a, d\n" {
		t.Fatalf("restart: exit %d %q %q", code, out, errOut)
	}
	for _, name := range []string{"a", "d"} {
		h.waitPane(name, "fake claude: resumed "+sessions[name])
	}
	for _, r := range h.ls() {
		if r.Name == "d" && (r.Sandbox != "hq-local-app" || r.Setup != "local") || r.Name == "a" && r.Sandbox != "claude-app" {
			t.Fatalf("row %+v", r)
		}
	}

	if code, _, errOut := h.run("sandbox", "rm", "app", "--all-setups", "-y"); code != ExitUsage || errOut != "hq: agents of claude-app, hq-local-app are running (a, d); end them first with hq kill\n" {
		t.Fatalf("rm with agents: exit %d %q", code, errOut)
	}
	if code, _, _ := h.run("stop", "-y"); code != 0 {
		t.Fatal("stop")
	}
	if code, out, errOut := h.run("sandbox", "rm", h.cwd, "--all-setups", "-y"); code != 0 || out != "removed the sandboxes claude-app, hq-local-app\n" {
		t.Fatalf("rm: exit %d %q %q", code, out, errOut)
	}
	if code, _, _ := h.run("sandbox", "rm", "app", "--setup", "local", "-y"); code != ExitNotFound {
		t.Fatalf("rm again: exit %d", code)
	}
}

// The update check, as the detached hq runs it, reads the latest release
// over HTTP (HQ_RELEASES_URL here) and keeps it in the preferences file,
// where --version and the notice read it.
func TestUpdateCheckKeepsTheLatestReleaseInThePreferencesFile(t *testing.T) {
	base, dir := testutil.ReleaseServer(t)
	if err := os.WriteFile(dir+"/latest", []byte("v0.2.0\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	t.Setenv(update.BaseEnv, base)
	cfg := t.TempDir()
	t.Setenv("XDG_CONFIG_HOME", cfg)
	old := version.Version
	version.Version = "v0.1.0"
	defer func() { version.Version = old }()
	d := defaultDeps()
	d.detach = func([]string) error { return nil } // the built binary's test starts it for real
	var out bytes.Buffer
	env := Env{Stdin: strings.NewReader(""), Stdout: &out, Stderr: &out}
	if code := mainWith([]string{updateCheckCommand}, env, d); code != 0 || out.Len() != 0 {
		t.Fatalf("check: exit %d %q", code, out.String())
	}
	data, err := os.ReadFile(cfg + "/hq/preferences.json")
	if err != nil || !strings.Contains(string(data), `"latest_release": "v0.2.0"`) {
		t.Fatalf("%v %s", err, data)
	}
	if code := mainWith([]string{"--version"}, env, d); code != 0 || out.String() != "hq v0.1.0\nv0.2.0 available - hq update\n" {
		t.Fatalf("exit %d %q", code, out.String())
	}
	if exe, err := d.executable(); err != nil || !filepath.IsAbs(exe) {
		t.Fatalf("executable %q %v", exe, err)
	}
}

func TestAStoppedSandboxLeavesTheSessionReadable(t *testing.T) {
	testutil.FakeClaude(t)
	h := newRealHQ(t)
	h.cwd = testutil.GitRepo(t, "app")
	if code, _, errOut := h.run("new", "a", "hello"); code != 0 {
		t.Fatalf("new a: exit %d: %s", code, errOut)
	}
	h.waitReport("a", "done", "Done: hello")
	// Claude clears its screen when its sandbox stops; what it drew goes to
	// the pane's history rather than away (S7, #38).
	if err := h.d.sbx.Stop("claude-app"); err != nil {
		t.Fatal(err)
	}
	h.waitState("a", "ended")
	if out := h.history("a"); !strings.Contains(out, "● Done: hello") {
		t.Fatalf("a's history after the sandbox stopped:\n%s", out)
	}
	// Killing the ended agent does not start the sandbox again (#101).
	if code, _, errOut := h.run("kill", "a", "-y"); code != 0 {
		t.Fatalf("kill: exit %d %s", code, errOut)
	}
	if s, ok := findSandbox(h, "claude-app"); !ok || s.Running() || len(h.ls()) != 0 {
		t.Fatalf("after the kill: sandbox %+v, rows %+v", s, h.ls())
	}
}

func findSandbox(h *realHQ, name string) (sbx.Sandbox, bool) {
	all, err := h.d.sbx.List()
	if err != nil {
		h.t.Fatal(err)
	}
	for _, s := range all {
		if s.Name == name {
			return s, true
		}
	}
	return sbx.Sandbox{}, false
}

// waitAtRest waits until the agent's screen shows its empty prompt box: a
// turn's end is reported a moment before the box is drawn again.
func (h *realHQ) waitAtRest(name string) {
	h.t.Helper()
	for i := 0; i < 50; i++ {
		if ok, _ := state.AtRest(h.pane(name), ""); ok {
			return
		}
		time.Sleep(100 * time.Millisecond)
	}
	h.t.Fatalf("%s never waited at its empty prompt box:\n%s", name, h.pane(name))
}

// send runs hq send and wants its word on how the message goes.
func (h *realHQ) send(want string, args ...string) {
	h.t.Helper()
	if code, out, errOut := h.run(append([]string{"send"}, args...)...); code != 0 || out != want+"\n" {
		h.t.Fatalf("send %q: exit %d %q %q, want %q", args, code, out, errOut, want)
	}
}

func TestSendDeliversEachMessageWhenTheAgentIsReady(t *testing.T) {
	testutil.FakeClaude(t)
	t.Setenv("FAKE_CLAUDE_DELAY", "600ms")
	h := newRealHQ(t)
	r := testutil.GitRepo(t, "app")
	h.cwd = r
	if code, _, errOut := h.run("new", "a", "hello"); code != 0 {
		t.Fatalf("exit %d: %s", code, errOut)
	}
	h.waitReport("a", "done", "Done: hello")
	const label = state.MessageLabel

	// At its empty prompt: typed in as its next prompt, lines and all.
	h.waitAtRest("a")
	h.send("delivered: typed into a as its next prompt", "a", "first note\nsecond line")
	h.waitReport("a", "done", "Done: first note second line") // one line in hq ls

	// At work: Claude's stop is blocked with it, so the turn goes on; the
	// agent stays working meanwhile, and waits for no one.
	h.typeIn("a", "slow job")
	h.waitState("a", "working")
	h.send("queued: a is working, delivered when it stops", "a", "check the logs")
	if rows := h.ls(); rows[0].Pending != 1 {
		t.Fatalf("pending %+v", rows)
	}
	h.typeIn("a", "go on")
	h.waitReport("a", "done", "Answered: "+label+"check the logs")
	if rows := h.ls(); rows[0].Pending != 0 {
		t.Fatalf("pending %+v", rows)
	}

	// --now: with the result of its next tool call.
	h.typeIn("a", "slow tool job")
	h.waitState("a", "working")
	h.send("queued: a is working, delivered after its next tool call, or when it stops", "a", "--now", "use the staging db")
	h.typeIn("a", "go on")
	h.waitReport("a", "done", "Done: slow tool job | "+label+"use the staging db")

	// In a dialog: nothing touches it; the message goes once it is closed.
	h.typeIn("a", "needs input")
	h.waitState("a", "needs input")
	h.send("queued: a needs input, delivered once its dialog is closed, when it stops", "a", "then commit")
	time.Sleep(time.Second)
	h.waitState("a", "needs input")
	h.typeIn("a", "1")
	h.waitReport("a", "done", "Answered: "+label+"then commit")

	// The user typing in the box: it rides along with the prompt they send.
	h.typeIn("a", "draft")
	h.waitPane("a", "❯ a draft")
	h.send("queued: a has something in its prompt box, delivered with its next prompt", "a", "ride along")
	h.typeIn("a", "sent")
	h.waitReport("a", "done", "Done: sent | "+label+"ride along")

	// Left waiting at an empty box, as after a slash command, which fires no
	// hook: the next look types it in (#125).
	ws, _ := h.d.tmux.Windows()
	a, _ := agent.Find(agent.FromWindows(ws), "a")
	h.waitAtRest("a")
	if _, err := state.Post(r, a.ID, state.Message{Text: "left waiting"}, false, time.Now().Add(-time.Minute)); err != nil {
		t.Fatal(err)
	}
	if rows := h.ls(); rows[0].Pending != 0 {
		t.Fatalf("pending %+v", rows)
	}
	h.waitReport("a", "done", "Done: left waiting")

	// Killed with a message still waiting: the message goes with it.
	h.typeIn("a", "slow end")
	h.waitState("a", "working")
	h.send("queued: a is working, delivered when it stops", "a", "never read")
	if code, _, errOut := h.run("kill", "a", "-y"); code != 0 {
		t.Fatalf("kill: exit %d %s", code, errOut)
	}
	if _, err := os.Stat(state.InboxDir(r, a.ID)); !os.IsNotExist(err) {
		t.Fatalf("inbox left after the kill: %v", err)
	}
	if code, _, _ := h.run("send", "a", "hi"); code != ExitNotFound {
		t.Fatalf("send to a killed agent: exit %d", code)
	}
}

func TestSendRefusesAnEndedAgent(t *testing.T) {
	testutil.FakeClaude(t)
	h := newRealHQ(t)
	h.cwd = testutil.GitRepo(t, "app")
	if code, _, errOut := h.run("new", "a", "hello"); code != 0 {
		t.Fatalf("exit %d: %s", code, errOut)
	}
	h.waitReport("a", "done", "Done: hello")
	h.typeIn("a", "/exit")
	h.waitState("a", "ended")
	code, _, errOut := h.run("send", "a", "hi")
	if code != ExitUsage || !strings.Contains(errOut, "a has ended and cannot receive messages; relaunch it with hq sandbox restart app") {
		t.Fatalf("exit %d %q", code, errOut)
	}
}

func TestAnAgentWhoseTurnEndedWhileItsSubagentsRunStaysWorkingUntilTheClosingTurn(t *testing.T) {
	testutil.FakeClaude(t)
	h := newRealHQ(t)
	h.cwd = testutil.GitRepo(t, "app")
	if code, _, errOut := h.run("new", "a", "hello"); code != 0 {
		t.Fatalf("new: %s", errOut)
	}
	h.waitReport("a", "done", "Done: hello")
	h.waitAtRest("a")

	// The turn ends with two subagents running: working, since the prompt,
	// with the turn's message, and hq wait does not return, however long
	// the agent rests at its prompt.
	ch := h.wait("a")
	h.typeIn("a", "background and background checks")
	h.waitReport("a", "working", "Done: background and background checks")
	prompted := h.waitState("a", "working").Since
	h.waitAtRest("a")
	time.Sleep(agent.RestDelay + time.Second)
	h.waitReport("a", "working", "Done: background and background checks")
	h.stillWaiting(ch)

	// A subagent finishes: Claude wakes the agent for a turn, which ends
	// with the other still running. Only the last message changes.
	h.typeIn("a", "wake")
	h.waitReport("a", "working", "The background work is done, 1 still running.")
	if r := h.waitState("a", "working"); !r.Since.Equal(prompted) {
		t.Fatalf("working since %v, prompted %v", r.Since, prompted)
	}

	// hq send types its message in there: the agent sits at its prompt.
	h.waitAtRest("a")
	h.send("delivered: typed into a as its next prompt", "a", "also run the linter")
	h.waitReport("a", "working", "Done: also run the linter")
	if r := h.waitState("a", "working"); !r.Since.After(prompted) {
		t.Fatalf("the sent prompt did not restart the time: %v", r.Since)
	}
	h.stillWaiting(ch)

	// The closing turn, with nothing running: done, and hq wait returns.
	h.waitAtRest("a")
	h.typeIn("a", "wake")
	h.only(h.waited(ch), "a", "done", "The background work is done, 0 still running.")

	// Two subagents finish together: nothing runs at the end of the turn
	// Claude takes for the first, and the agent is done only at the end of
	// the turn for the second.
	ch = h.wait("a")
	h.typeIn("a", "background and background again")
	h.waitReport("a", "working", "Done: background and background again")
	h.waitAtRest("a")
	h.typeIn("a", "wake together")
	h.only(h.waited(ch), "a", "done", "The background work is done, 0 still running. (two)")

	// The same after a turn the user interrupted, which no Stop ended: the
	// subagents are known from their start.
	h.typeIn("a", "slow background and background work")
	h.waitState("a", "working")
	h.typeIn("a", "esc")
	h.waitReport("a", "done", "Interrupted")
	ch = h.wait("a")
	h.typeIn("a", "wake together")
	h.only(h.waited(ch), "a", "done", "The background work is done, 0 still running. (two)")

	// A subagent gone without Claude taking a turn for it: the agent Claude
	// owes that turn is done once its screen has stayed at rest.
	h.typeIn("a", "background and background once more")
	h.waitReport("a", "working", "Done: background and background once more")
	h.waitAtRest("a")
	ch = h.wait("a")
	h.typeIn("a", "lose")
	h.typeIn("a", "wake")
	woken := time.Now()
	r := h.waited(ch)
	h.only(r, "a", "done", "The background work is done, 0 still running.")
	if took := r.at.Sub(woken); took < agent.RestDelay {
		t.Fatalf("done %v after the wake-up, before its screen had rested", took)
	}
	// Once: a wait from there on returns nothing more.
	if code, out, _ := h.run("wait", "a", "--since", nextSince(r), "--timeout", "1s"); code != 0 || !strings.HasPrefix(out, "nothing yet") {
		t.Fatalf("the same end again: exit %d %q", code, out)
	}
}

func TestAnAgentWhoseSubagentWaitsOnItsOwnCommandStaysWorkingUntilTheClosingTurn(t *testing.T) {
	testutil.FakeClaude(t)
	h := newRealHQ(t)
	h.cwd = testutil.GitRepo(t, "app")
	if code, _, errOut := h.run("new", "a", "hello"); code != 0 {
		t.Fatalf("new: %s", errOut)
	}
	h.waitReport("a", "done", "Done: hello")
	h.waitAtRest("a")

	// The subagent starts a command in the background and reports (#60):
	// the agent works on with that report's message, however long it rests
	// at its prompt, and hq wait does not return.
	ch := h.wait("a")
	h.typeIn("a", "background checks")
	h.waitReport("a", "working", "Done: background checks")
	h.waitAtRest("a")
	h.typeIn("a", "detach sleep 180")
	h.waitReport("a", "working", "The subagent waits on sleep 180.")
	h.waitAtRest("a")
	time.Sleep(agent.RestDelay + time.Second)
	h.waitReport("a", "working", "The subagent waits on sleep 180.")
	h.stillWaiting(ch)

	// The command ends, the subagent reports again: done, once.
	h.typeIn("a", "wake")
	h.only(h.waited(ch), "a", "done", "The background work is done, 0 still running.")

	// A command the agent itself started does not count.
	h.typeIn("a", "start a server")
	h.waitReport("a", "done", "Done: start a server")
}

func TestAnAgentWhoseOwnWatchRunsIsDoneAtItsTurnEnd(t *testing.T) {
	testutil.FakeClaude(t)
	h := newRealHQ(t)
	h.cwd = testutil.GitRepo(t, "app")
	if code, _, errOut := h.run("new", "a", "hello"); code != 0 {
		t.Fatalf("new: %s", errOut)
	}
	h.waitReport("a", "done", "Done: hello")
	h.waitAtRest("a")

	// The agent publishes an artifact, and Claude arms a watch on it that
	// runs to the session's end (#62): the turn is its end, once, and the
	// turns after it end as ever while the watch runs.
	ch := h.wait("a")
	h.typeIn("a", "publish the report")
	r := h.waited(ch)
	h.only(r, "a", "done", "Done: publish the report")
	if code, out, _ := h.run("wait", "a", "--since", nextSince(r), "--timeout", "1s"); code != 0 || !strings.HasPrefix(out, "nothing yet") {
		t.Fatalf("the same end again: exit %d %q", code, out)
	}
	h.waitAtRest("a")
	h.typeIn("a", "a question")
	h.waitReport("a", "question", "Shall I go on?")
	h.waitAtRest("a")
	h.typeIn("a", "go on")
	h.waitReport("a", "done", "Done: go on")

	// A watch the agent keeps itself (the Monitor tool) is no work either.
	h.waitAtRest("a")
	h.typeIn("a", "watch the file")
	h.waitReport("a", "done", "Done: watch the file")

	// A watch a subagent keeps counts while it runs (#60): the agent works
	// on through the subagent's interim report, and is done once the
	// subagent has reported again.
	h.waitAtRest("a")
	ch = h.wait("a")
	h.typeIn("a", "background checks")
	h.waitReport("a", "working", "Done: background checks")
	h.waitAtRest("a")
	h.typeIn("a", "detach monitor")
	h.waitReport("a", "working", "The subagent waits on monitor.")
	h.waitAtRest("a")
	time.Sleep(agent.RestDelay + time.Second)
	h.waitReport("a", "working", "The subagent waits on monitor.")
	h.stillWaiting(ch)
	h.typeIn("a", "wake")
	h.only(h.waited(ch), "a", "done", "The background work is done, 0 still running.")
}

// An agent that leaves a shell command and a watch of its own running at
// its turn end shows them (#78): hq read --json and hq ls --json carry them
// in own_tasks, and hq ls starts LAST with their count. The artifact watch
// alone shows nothing.
func TestAnAgentShowsTheTasksItLeftRunningItself(t *testing.T) {
	testutil.FakeClaude(t)
	h := newRealHQ(t)
	h.cwd = testutil.GitRepo(t, "app")
	for _, name := range []string{"a", "b"} {
		if code, _, errOut := h.run("new", name, "hello"); code != 0 {
			t.Fatalf("new %s: %s", name, errOut)
		}
		h.waitReport(name, "done", "Done: hello")
		h.waitAtRest(name)
	}
	h.typeIn("a", "start a server")
	h.waitReport("a", "done", "Done: start a server")
	h.waitAtRest("a")
	h.typeIn("a", "watch the file")
	h.waitReport("a", "done", "Done: watch the file")
	_, out, _ := h.run("read", "a", "--json")
	var v struct {
		Last     string       `json:"last"`
		OwnTasks []state.Task `json:"own_tasks"`
	}
	if err := json.Unmarshal([]byte(out), &v); err != nil || v.Last != "Done: watch the file" || !slices.Equal(v.OwnTasks, []state.Task{{Type: "shell", Text: "npm run dev"}, {Type: "monitor", Text: "Wait for the file"}}) {
		t.Fatalf("hq read --json: %v %+v", err, v)
	}
	if _, out, _ = h.run("ls"); !strings.Contains(out, "1 shell, 1 monitor · Done: watch the file\n") {
		t.Fatalf("hq ls:\n%s", out)
	}

	h.typeIn("b", "publish the report")
	h.waitReport("b", "done", "Done: publish the report")
	for _, r := range h.ls() {
		if r.Name == "b" && (r.OwnTasks == nil || len(r.OwnTasks) != 0) {
			t.Fatalf("the artifact watch: %+v", r)
		}
	}
}

// A host restart takes the tmux server with every agent's window: hq
// restore brings each back under its name, in its sandbox, setup included,
// continuing its conversation, so hq ls lists it and a message reaches the
// continued session; an agent whose worktree was removed is reported, not
// relaunched (#140).
func TestRestoreBringsBackTheAgentsOfAKilledTmuxServer(t *testing.T) {
	testutil.FakeClaude(t)
	cfg := t.TempDir()
	t.Setenv("XDG_CONFIG_HOME", cfg)
	file := filepath.Join(cfg, "hq", "preferences.json")
	if err := os.MkdirAll(filepath.Dir(file), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(file, []byte(`{"sandboxes":{"local":{"model":"qwen-local","provider":"lmstudio"}}}`), 0o644); err != nil {
		t.Fatal(err)
	}
	h := newRealHQ(t)
	t.Setenv("HQ_TMUX_SOCKET", h.socket)
	h.cwd = testutil.GitRepo(t, "app")
	for _, args := range [][]string{{"new", "a", "hello"}, {"new", "b", "hi"}, {"new", "d", "hey", "--setup", "local"}} {
		if code, _, errOut := h.run(args...); code != 0 {
			t.Fatalf("%q: exit %d %s", args, code, errOut)
		}
	}
	h.waitReport("a", "done", "Done: hello")
	h.waitReport("b", "done", "Done: hi")
	h.waitReport("d", "done", "Done: hey")
	sessions := map[string]string{}
	ws, _ := h.d.tmux.Windows()
	for _, a := range agent.FromWindows(ws) {
		r, ok := h.d.readState(h.cwd, a.ID)
		if !ok || r.SessionID == "" {
			t.Fatalf("%s's session: %+v", a.Name, r)
		}
		sessions[a.Name] = r.SessionID
	}
	// An agent whose worktree went while tmux was down.
	gone := filepath.Join(t.TempDir(), "worktree")
	if err := state.WriteRecord(h.cwd, "0e0e0e", state.Record{Name: "w", Sandbox: "claude-app", Server: h.socket, Generation: version.Generation}); err != nil {
		t.Fatal(err)
	}
	stop := `{"hook_event_name":"Stop","session_id":"0e0e0e0e-0000-4000-8000-00000000000e","cwd":"` + gone + `","last_assistant_message":"done"}`
	// What its hook left before the server went, for hq to ingest.
	if err := os.MkdirAll(state.EventsDir(h.cwd, "0e0e0e"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(state.EventsDir(h.cwd, "0e0e0e"), "000000001.stop.1"), []byte("branch main\n"+stop), 0o600); err != nil {
		t.Fatal(err)
	}

	// The numbers before the server went, and a cursor taken then.
	code, out, errOut := h.run("ls", "--json")
	var before waitOutput
	if code != 0 || json.Unmarshal([]byte(out), &before) != nil {
		t.Fatalf("ls: exit %d %s%s", code, out, errOut)
	}
	if out, err := exec.Command("tmux", "-u", "-L", h.socket, "kill-server").CombinedOutput(); err != nil {
		t.Fatalf("kill-server: %v %s", err, out)
	}
	if rows := h.ls(); len(rows) != 0 {
		t.Fatalf("agents after the server went: %+v", rows)
	}
	code, out, errOut = h.run("restore")
	want := "restored a in app (sandbox claude-app)\nrestored b in app (sandbox claude-app)\nrestored d in app (sandbox hq-local-app)\n" +
		"not restored w in app: its worktree " + gone + " is gone (hq kill w forgets it)\n"
	if code != 0 || out != want {
		t.Fatalf("restore: exit %d\n%s%s", code, out, errOut)
	}
	for _, name := range []string{"a", "b", "d"} {
		h.waitPane(name, "fake claude: resumed "+sessions[name])
	}
	// Each keeps its last completed turn; its state moved with the
	// relaunch (#166, the operator's decision 2A). The cursor taken before
	// returns what changed since, and no number is used twice on the host.
	r := h.waited(h.wait("a", "--since", before.NextSince, "--timeout", "10s"))
	i := slices.IndexFunc(before.Agents, func(row lsRow) bool { return row.Name == "a" })
	if i < 0 || before.Agents[i].StateSeq == nil || before.Agents[i].CompletionSeq == nil {
		t.Fatalf("a before: %+v", before.Agents)
	}
	if was := before.Agents[i]; len(r.out.Agents) != 1 || r.out.Agents[0].CompletionSeq == nil || *r.out.Agents[0].CompletionSeq != *was.CompletionSeq || *r.out.Agents[0].StateSeq <= *was.StateSeq {
		t.Fatalf("a before %v/%v, after the restore %s", *was.StateSeq, *was.CompletionSeq, r.raw)
	}
	numbers := map[int64]string{}
	ws, _ = h.d.tmux.Windows()
	for _, a := range agent.FromWindows(ws) {
		j, err := h.d.journal.Read(a.ID)
		if err != nil {
			t.Fatal(err)
		}
		for _, e := range j.Events {
			if other, ok := numbers[e.Number]; ok {
				t.Fatalf("number %d is %s's and %s's", e.Number, other, a.Name)
			}
			numbers[e.Number] = a.Name
		}
	}
	for _, r := range h.ls() {
		if r.Name == "d" && (r.Sandbox != "hq-local-app" || r.Setup != "local") || r.Name != "d" && r.Sandbox != "claude-app" {
			t.Fatalf("row %+v", r)
		}
	}
	// A message reaches the continued session: its report is that
	// session's.
	ws, _ = h.d.tmux.Windows()
	for _, a := range agent.FromWindows(ws) {
		h.typeIn(a.Name, "back")
		h.waitReport(a.Name, "done", "Done: back")
		h.waitAtRest(a.Name)
		h.send("delivered: typed into "+a.Name+" as its next prompt", a.Name, "after the restart")
		h.waitReport(a.Name, "done", "Done: after the restart")
		if r, _ := h.d.readState(h.cwd, a.ID); r.SessionID != sessions[a.Name] {
			t.Fatalf("%s reports session %s, not %s", a.Name, r.SessionID, sessions[a.Name])
		}
	}
	if code, out, _ := h.run("restore"); code != 0 || out != "not restored w in app: its worktree "+gone+" is gone (hq kill w forgets it)\n" {
		t.Fatalf("restore again: exit %d %q", code, out)
	}
	if code, _, errOut := h.run("kill", "w", "-y"); code != 0 {
		t.Fatalf("kill w: exit %d %s", code, errOut)
	}
	if code, out, _ := h.run("restore"); code != 0 || out != "nothing to restore\n" {
		t.Fatalf("restore after the kill: exit %d %q", code, out)
	}
}

// With an sbx older than 0.48, hq new and hq ls exit 3 with one line that
// names the version sbx tells, when it tells one, the minimum and the
// remedy; no JSON or unknown flag error reaches the user (#172).
func TestNewAndLsSayAnSbxIsTooOld(t *testing.T) {
	h := newRealHQ(t)
	h.cwd = testutil.GitRepo(t, "app")
	for _, c := range []struct{ told, want string }{
		{"0.47.0", "hq: sbx 0.47.0 is too old, 0.48.0 or newer needed; update Docker Sandboxes\n"},
		{"none", "hq: sbx is too old, 0.48.0 or newer needed; update Docker Sandboxes\n"},
	} {
		t.Setenv("SBX_STUB_OLD", c.told)
		for _, cmd := range []string{"new", "ls"} {
			args := []string{cmd}
			if cmd == "new" {
				args = append(args, "a")
			}
			if code, out, errOut := h.run(args...); code != ExitEnvironment || out != "" || errOut != c.want {
				t.Errorf("%s with %s: exit %d %q %q", cmd, c.told, code, out, errOut)
			}
		}
	}
	if log, err := os.ReadFile(os.Getenv("SBX_STUB_DIR") + "/creates.log"); err == nil {
		t.Fatalf("created %q", log)
	}
}

// commandsRun waits until the fake Claude has run n slash commands and
// returns them, each "NAME ARGS" quoted as it records them.
func commandsRun(t *testing.T, path string, n int) []string {
	t.Helper()
	var lines []string
	for deadline := time.Now().Add(stateWait); time.Now().Before(deadline); time.Sleep(100 * time.Millisecond) {
		b, _ := os.ReadFile(path)
		if lines = strings.Split(strings.TrimSuffix(string(b), "\n"), "\n"); len(b) > 0 && len(lines) >= n {
			return lines
		}
	}
	t.Fatalf("not %d commands run: %q", n, lines)
	return nil
}

func TestSendRunsACommandWhateverItsLengthAndInTheOrderSent(t *testing.T) {
	testutil.FakeClaude(t)
	commands := filepath.Join(t.TempDir(), "commands")
	t.Setenv("FAKE_CLAUDE_COMMANDS", commands)
	h := newRealHQ(t)
	r := testutil.GitRepo(t, "app")
	h.cwd = r
	if code, _, errOut := h.run("new", "a", "hello"); code != 0 {
		t.Fatalf("exit %d: %s", code, errOut)
	}
	h.waitReport("a", "done", "Done: hello")
	const typed = "delivered: typed into a as its next prompt"

	// More than 3 lines, and over 800 characters with a short first line:
	// the command runs with the rest as its arguments (#173).
	h.waitAtRest("a")
	h.send(typed, "a", "/probe one\ntwo\nthree\nfour")
	h.waitReport("a", "done", "Done: /probe one two three four")
	long := strings.Repeat("x", 900)
	h.waitAtRest("a")
	h.send(typed, "a", "/probe short\n"+long)
	if got := commandsRun(t, commands, 2); got[0] != `"/probe" "one\ntwo\nthree\nfour"` || got[1] != `"/probe" "short\n`+long+`"` {
		t.Fatalf("commands %q", got)
	}

	// A plain message over the limits arrives whole, as one prompt, and
	// runs nothing.
	h.waitRow("a", "done", func(r lsRow) bool { return strings.HasPrefix(r.Last, "Done: /probe short xxx") })
	h.waitAtRest("a")
	h.send(typed, "a", "plain /probe\nb\nc\nd")
	h.waitReport("a", "done", "Done: plain /probe b c d")

	// Several waiting, a command among them: each command a prompt of its
	// own, in the order sent, typed in as the agent is back at its prompt.
	ws, _ := h.d.tmux.Windows()
	a, _ := agent.Find(agent.FromWindows(ws), "a")
	h.waitAtRest("a")
	for i, text := range []string{"first", "/probe second"} {
		if _, err := state.Post(r, a.ID, state.Message{Text: text}, false, time.Now().Add(time.Duration(i-60)*time.Second)); err != nil {
			t.Fatal(err)
		}
	}
	h.send("queued: typed an earlier message into a as its next prompt; this one follows as a prompt of its own once a is back at its prompt", "a", "third")
	h.waitReport("a", "done", "Done: third")
	if got := commandsRun(t, commands, 3); len(got) != 3 || got[2] != `"/probe" "second"` {
		t.Fatalf("commands %q", got)
	}
	if hist := h.history("a"); !(strings.Index(hist, "❯ first") < strings.Index(hist, "❯ /probe second") && strings.Index(hist, "❯ /probe second") < strings.Index(hist, "❯ third")) || !strings.Contains(hist, "❯ first") {
		t.Fatalf("not in the order sent:\n%s", hist)
	}
	if rows := h.ls(); rows[0].Pending != 0 {
		t.Fatalf("pending %+v", rows)
	}
}
