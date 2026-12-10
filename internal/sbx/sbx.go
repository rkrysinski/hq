// Package sbx talks to Docker Sandboxes (design §3.6).
package sbx

import (
	"encoding/json"
	"errors"
	"fmt"
	"path/filepath"
	"strings"

	"github.com/rkrysinski/hq/internal/platform"
	"github.com/rkrysinski/hq/internal/prefs"
	"github.com/rkrysinski/hq/internal/proc"
)

// Sandbox is one sandbox as sbx ls reports it.
type Sandbox struct {
	Name       string   `json:"name"`
	Agent      string   `json:"agent"`
	Status     string   `json:"status"`
	Workspaces []string `json:"workspaces"`
}

// Running reports whether the sandbox is running.
func (s Sandbox) Running() bool { return s.Status == "running" }

// Client runs the sbx command. Paths cross the platform at this boundary:
// workspaces come back from sbx as hq sees them, and the workspace hq gives
// goes to sbx as sbx understands it (design §3.10).
type Client struct {
	Run      proc.Runner
	Platform platform.Platform
}

// MinVersion is the oldest sbx hq supports: 0.48.0 changed the JSON of
// sbx ls and the flags of sbx create and sbx run (#172).
const MinVersion = "0.48.0"

// TooOldError is an sbx older than MinVersion; Version is the version sbx
// told, "" when it told none.
type TooOldError struct{ Version string }

func (e *TooOldError) Error() string {
	found := "sbx"
	if e.Version != "" {
		found += " " + e.Version
	}
	return found + " is too old, " + MinVersion + " or newer needed; update Docker Sandboxes"
}

// List returns every sandbox. sbx ls --json prints their array; the object
// that holds them under "sandboxes" is what an sbx older than MinVersion
// prints, a TooOldError.
func (c Client) List() ([]Sandbox, error) {
	out, err := c.run("ls", "--json")
	if err != nil {
		return nil, err
	}
	var all []Sandbox
	if err := json.Unmarshal(out, &all); err != nil {
		var old struct {
			Sandboxes json.RawMessage `json:"sandboxes"`
		}
		if json.Unmarshal(out, &old) == nil && old.Sandboxes != nil {
			return nil, &TooOldError{Version: c.version()}
		}
		return nil, fmt.Errorf("sbx ls: %w", err)
	}
	for _, s := range all {
		for i, ws := range s.Workspaces {
			if s.Workspaces[i], err = c.Platform.FromSbx(ws); err != nil {
				return nil, err
			}
		}
	}
	return all, nil
}

// version is the version sbx version tells ("sbx version v0.48.0 <commit>",
// before 0.48 with a colon after version), without its v; "" when it tells
// none.
func (c Client) version() string {
	out, err := c.run("version")
	if err != nil {
		return ""
	}
	f := strings.Fields(strings.ReplaceAll(string(out), ":", " "))
	if len(f) < 3 || f[0] != "sbx" || f[1] != "version" {
		return ""
	}
	return strings.TrimPrefix(f[2], "v")
}

// Options are what a sandbox is created with besides its workspace; the
// zero value is sbx's defaults.
type Options struct {
	Name     string // the sandbox's name, --name; sbx's own when empty
	Template string // the image, sbx create --template
	// Pull is how sbx fetches the image as it creates the sandbox, --pull
	// (always, missing or never; sbx's own policy when empty, #372).
	Pull      string
	StaticMCP []string // MCP servers registered with sbx mcp add, --static-mcp
	// Model and Provider are the model sbx serves the agent's API calls
	// from, --model and --provider (#135).
	Model, Provider string
}

// Create creates a Claude sandbox for the workspace. sbx create takes no
// model, so one with a model or provider is created by sbx run --detach,
// which starts it without a session; given to a sandbox that exists,
// --model would recreate it, so it is only ever given here.
func (c Client) Create(workspace string, o Options) error {
	ws, err := c.Platform.ToSbx(workspace)
	if err != nil {
		return err
	}
	withModel := o.Model != "" || o.Provider != ""
	args := []string{"create", "--no-progress"}
	if withModel {
		args = []string{"run", "--detach"}
	}
	if o.Name != "" {
		args = append(args, "--name", o.Name)
	}
	if o.Template != "" {
		args = append(args, "--template", o.Template)
	}
	if o.Pull != "" {
		args = append(args, "--pull", o.Pull)
	}
	if len(o.StaticMCP) > 0 {
		args = append(args, "--static-mcp", strings.Join(o.StaticMCP, ","))
	}
	if o.Model != "" {
		args = append(args, "--model", o.Model)
	}
	if o.Provider != "" {
		args = append(args, "--provider", o.Provider)
	}
	_, err = c.run(append(args, "claude", ws)...)
	return err
}

// DefaultPull is the pull policy for a template the user gave none for
// (#372): "always" when the image is named with its registry, so a
// sandbox gets the tag as the registry has it now and not a copy sbx
// fetched earlier, which sbx's own policy for a Claude sandbox from a
// template, missing, keeps for good; "" otherwise, leaving sbx's own
// policy to a local tag (sbx template load), which a pull would look up
// on Docker Hub. The registry is told as Docker tells it: the part
// before the first slash, when it has a dot or a colon, is localhost or
// has a capital letter; without it the name is Docker Hub's or local.
func DefaultPull(template string) string {
	host, _, ok := strings.Cut(template, "/")
	if ok && (strings.ContainsAny(host, ".:") || host == "localhost" || host != strings.ToLower(host)) {
		return "always"
	}
	return ""
}

// Stop stops a sandbox, ending every session in it; its state is kept.
func (c Client) Stop(sandbox string) error {
	_, err := c.run("stop", sandbox)
	return err
}

// Remove deletes a sandbox and its state without sbx asking again (hq has
// asked).
func (c Client) Remove(sandbox string) error {
	_, err := c.run("rm", "--force", sandbox)
	return err
}

// Exec runs a command inside a running sandbox.
func (c Client) Exec(sandbox string, args ...string) error {
	_, err := c.run(append([]string{"exec", sandbox}, args...)...)
	return err
}

// Output runs a command inside a running sandbox and returns what it
// printed on its standard output.
func (c Client) Output(sandbox string, args ...string) ([]byte, error) {
	return c.run(append([]string{"exec", sandbox}, args...)...)
}

// RunArgv is the command that runs one more Claude session in a sandbox,
// starting the sandbox when it is stopped; agentArgs go to Claude.
func (c Client) RunArgv(sandbox string, agentArgs ...string) []string {
	return append([]string{c.bin(), "run", "--name", sandbox, "--"}, agentArgs...)
}

// MCPCommand is the command line of the local MCP server registered with
// sbx under name (sbx mcp inspect NAME --json: its "command", the program
// then its arguments); ok is false when sbx knows no server of that name.
// sbx fails the inspect of a name it does not know, saying it is not
// found; any other failure is sbx's error.
func (c Client) MCPCommand(name string) (argv []string, ok bool, err error) {
	out, err := c.run("mcp", "inspect", name, "--json")
	var pe *proc.Error
	if errors.As(err, &pe) && !pe.NotFound && strings.Contains(strings.ToLower(pe.Stderr), "not found") {
		return nil, false, nil
	}
	if err != nil {
		return nil, false, err
	}
	var s struct {
		Command []string `json:"command"`
	}
	if err := json.Unmarshal(out, &s); err != nil {
		return nil, false, fmt.Errorf("sbx mcp inspect %s: %w", name, err)
	}
	return s.Command, true, nil
}

// MCPAdd registers a local MCP server with sbx under name, replacing the
// one of that name (sbx mcp add NAME --command COMMAND --args A,B). sbx
// splits --args at commas, so no argument may hold one (the caller checks).
func (c Client) MCPAdd(name, command string, args []string) error {
	_, err := c.run("mcp", "add", name, "--command", command, "--args", strings.Join(args, ","))
	return err
}

// MCPLoad loads the MCP server registered under name into a sandbox's
// gateway: every agent in the sandbox sees its tools. A restart of the
// sandbox loses it.
func (c Client) MCPLoad(name, sandbox string) error {
	_, err := c.run("mcp", "load", name, "--sandbox", sandbox)
	return err
}

func (c Client) bin() string { return c.Platform.SbxCommand() }

// run runs sbx; a failure carries sbx's own error and remedy (Failure),
// and a missing sbx what the platform says was not found.
func (c Client) run(args ...string) ([]byte, error) {
	out, err := c.Run.Run(c.bin(), args...)
	var pe *proc.Error
	if errors.As(err, &pe) {
		if pe.NotFound {
			missing := *pe
			missing.Msg = c.Platform.Missing()
			return out, &missing
		}
		if msg := Failure(pe.Stderr); msg != "" {
			failed := *pe
			failed.Msg = msg
			return out, &failed
		}
	}
	return out, err
}

// Failure is what sbx's stderr says went wrong, as one line: its "error:"
// line, not a warning or progress printed before it, followed by the remedy
// sbx prints under it ("  try: sbx login"). Without an "error:" line it is
// the first line that is not a warning; "" when stderr is empty.
func Failure(stderr string) string {
	lines := strings.Split(strings.ReplaceAll(stderr, "\r", ""), "\n")
	at := -1
	for i, l := range lines {
		l = strings.TrimSpace(l)
		if hasPrefixFold(l, "error:") {
			at = i
			break
		}
		if at < 0 && l != "" && !hasPrefixFold(l, "warn") {
			at = i
		}
	}
	if at < 0 {
		for i, l := range lines {
			if strings.TrimSpace(l) != "" {
				return strings.TrimSpace(lines[i])
			}
		}
		return ""
	}
	msg := strings.TrimSpace(lines[at])
	if !hasPrefixFold(msg, "error:") {
		return msg
	}
	// The remedy: the lines sbx indents under its error.
	for _, l := range lines[at+1:] {
		if l == strings.TrimLeft(l, " \t") || strings.TrimSpace(l) == "" {
			break
		}
		msg += "; " + strings.TrimSpace(l)
	}
	return msg
}

func hasPrefixFold(s, prefix string) bool {
	return len(s) >= len(prefix) && strings.EqualFold(s[:len(prefix)], prefix)
}

// setupPrefix starts the name of every sandbox of a setup but the default.
const setupPrefix = "hq-"

// Find returns the sandbox of a setup for the repository at path: among
// the sandboxes whose primary workspace is path, compared with same (which
// may resolve symlinks), the default's is the first whose name does not
// start with hq-, whatever its name, so one made by hand is adopted; another
// setup's is the one named SandboxName(setup, base of path) (#135).
func Find(all []Sandbox, path, setup string, same func(a, b string) bool) (Sandbox, bool) {
	want := SandboxName(setup, filepath.Base(path))
	for _, s := range all {
		if len(s.Workspaces) == 0 || !same(s.Workspaces[0], path) {
			continue
		}
		if want == "" && !strings.HasPrefix(s.Name, setupPrefix) || want != "" && s.Name == want {
			return s, true
		}
	}
	return Sandbox{}, false
}

// OfRepository returns every sandbox of the repository at path, the
// default's first (Find), then each setup's, named hq-<setup>-<dir>, in
// sbx's order. Another sandbox on the workspace, which hq never uses, is
// not one of them (#136).
func OfRepository(all []Sandbox, path string, same func(a, b string) bool) []Sandbox {
	var out []Sandbox
	if def, ok := Find(all, path, prefs.DefaultSetup, same); ok {
		out = append(out, def)
	}
	dir := filepath.Base(path)
	for _, s := range all {
		if len(s.Workspaces) > 0 && same(s.Workspaces[0], path) && SetupOf(s.Name, dir) != prefs.DefaultSetup {
			out = append(out, s)
		}
	}
	return out
}

// SandboxName is the name hq gives the sandbox of a setup for a repository
// in directory dir: hq-<setup>-<dir>, dir cleaned as sbx cleans it for the
// names it gives (lowercased, anything but letters, digits, hyphens and
// periods a hyphen: cleanDir). It is "" for the default setup, whose
// sandbox has sbx's own name.
func SandboxName(setup, dir string) string {
	if setup == prefs.DefaultSetup {
		return ""
	}
	return setupPrefix + setup + "-" + cleanDir(dir)
}

// DefaultName is the name sbx gives the Claude sandbox it creates for a
// repository in directory dir without being given one, the default setup's:
// claude-<dir>, dir cleaned as for SandboxName. hq only shows it, for a
// sandbox not created yet (spec §6.6); it never looks a sandbox up by it.
func DefaultName(dir string) string { return "claude-" + cleanDir(dir) }

// SetupOf is the setup of the sandbox named name for a repository in
// directory dir: what stands between hq- and -<dir>, the default for any
// other name.
func SetupOf(name, dir string) string {
	rest, ok := strings.CutPrefix(name, setupPrefix)
	if !ok {
		return prefs.DefaultSetup
	}
	setup, ok := strings.CutSuffix(rest, "-"+cleanDir(dir))
	if !ok || setup == "" {
		return prefs.DefaultSetup
	}
	return setup
}

// cleanDir is dir as sbx cleans it for its names (verified with sbx
// v0.47.0): lowercased as Unicode lowercases it, then each byte that is not
// a lowercase ASCII letter, a digit, a hyphen or a period a hyphen, so a
// letter beyond ASCII is as many hyphens as it takes bytes.
func cleanDir(dir string) string {
	b := []byte(strings.ToLower(dir))
	for i, c := range b {
		if (c < 'a' || c > 'z') && (c < '0' || c > '9') && c != '-' && c != '.' {
			b[i] = '-'
		}
	}
	return string(b)
}
