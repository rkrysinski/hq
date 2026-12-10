# hq - agents headquarters

hq (headquarters) is one console for many Claude Code agents. Each agent runs in a Docker Sandboxes (`sbx`) microVM and a tmux session; hq shows all of them in one dashboard, sorted by who needs you, and lets you enter, start, stop and inspect any of them from the dashboard or from any shell.

![The hq dashboard: three agents, the one waiting for an answer on top, its session open below](docs/images/dashboard.png)

Platforms: macOS (iTerm2) and Windows via WSL (Windows Terminal).

## Install

Prerequisites: git, curl, tmux 3.4 or newer, Docker Sandboxes (`sbx`) 0.48.0 or newer, VS Code with `code` on PATH; iTerm2 on macOS, Windows Terminal and WSL (Ubuntu 24.04 or newer) on Windows, with Windows Terminal's bell set to flash the taskbar (see [Notifications](#notifications)). Optional: GitHub CLI (`gh`, logged in), only for the dashboard's pull request links (`p pr`); without it hq works the same and shows no pull requests.

```bash
curl -fsSL https://github.com/rkrysinski/hq/releases/latest/download/install.sh | sh
```

This installs `hq` to `~/.local/bin` and checks the prerequisites; no GitHub login is needed. `... | HQ_VERSION=vX.Y.Z sh` installs that release instead of the latest. Run over an hq installed already, it is an update like `hq update` (below) and refuses a release of another generation in the same way while that hq has agents. On macOS with iTerm2 it also adds an iTerm2 profile named `hq` with Option as Esc+, which hq gives only to the tab the dashboard runs in, so the Alt chords work with no setup.

### Setting up sbx

hq starts every sandbox with your `sbx`, so `sbx` has to work on its own first. Once per machine (on Windows from WSL, where the command is `sbx.exe`):

```bash
sbx login                   # without it: error: Not authenticated to Docker
sbx policy init balanced    # before the first sandbox; allow-all, balanced or deny-all
```

When `hq new` cannot create or start a sandbox, `sbx diagnose` says what is missing.

hq creates a repository's sandbox the first time `hq new` runs there, with sbx's default Claude image and no MCP servers. To create sandboxes from a shared image, or with MCP servers you registered with `sbx mcp add`, set them in `~/.config/hq/preferences.json` (`$XDG_CONFIG_HOME/hq` when that is set):

```json
{
  "sandbox": {
    "template": "ghcr.io/<org>/sbx-image:latest",
    "staticMcp": ["pencil"]
  }
}
```

`template` goes to `sbx create --template` and `staticMcp` to `--static-mcp`; either may be left out. `HQ_SBX_TEMPLATE` and `HQ_SBX_STATIC_MCP` (comma-separated) override them for one command. They apply only when hq creates a sandbox: one that exists, hq's or one you created by hand, is used as it is, so to change its image remove it (`hq sandbox rm REPO`) and let the next `hq new` create it again.

An image named with its registry, as `ghcr.io/<org>/sbx-image:latest` is, is pulled each time hq creates a sandbox (`--pull always`), so a new sandbox gets the tag as the registry has it now; without that, sbx would keep creating sandboxes from the first copy of the tag it fetched, however old. A local tag (`sbx-image:local`, from `sbx template load`) and a Docker Hub name are left to sbx's own policy, which creates from the copy sbx has. `"pull": "always"`, `"missing"` or `"never"` in `sandbox` sets the policy yourself, for whichever template is in effect, and `HQ_SBX_PULL` for one command: `HQ_SBX_PULL=missing hq new ...` creates from the copy sbx has when the registry cannot be reached. hq does not check the image or the policy; when `sbx` refuses the image, the policy or a server, `hq new` shows sbx's error and the settings it used, with the pull policy and where it came from whenever hq gave one.

#### Setups: another sandbox for some agents, such as a local model

The `sandbox` object is the default setup, which every agent uses unless `hq new` is given `--setup NAME`. Other setups are named objects under `sandboxes`, each with `template`, `pull`, `staticMcp`, `model` and `provider`, all optional:

```json
{
  "sandbox": { "staticMcp": ["pencil"] },
  "sandboxes": {
    "local": { "model": "qwen-local", "provider": "lmstudio" }
  }
}
```

`hq new NAME [DIR] [PROMPT] --setup local` starts the agent in the repository's sandbox of that setup, `hq-local-<dir>` (`<dir>` being the repository's folder name, lowercased, with anything but letters, digits, hyphens and periods turned into a hyphen), and creates it on first use, while the repository's other agents keep running in its default sandbox. A setup's sandbox is created with `sbx run --detach --model M --provider P` when it has a model or a provider (`sbx create` takes neither), with `sbx create --no-progress --name` otherwise (the calls verified with sbx 0.48.0 and 0.53.0, `--pull` with 0.48.0, 0.53.0, 0.54.0, 0.55.0 and 0.56.0). `model` and `provider` are read only under `sandboxes`; `HQ_SBX_TEMPLATE`, `HQ_SBX_PULL` and `HQ_SBX_STATIC_MCP` apply only to the default setup, so a setup's `pull` is set in the file. `default` is not a name for one of them: the default's settings go in `sandbox`. hq lists the setups there are when the name given is not one of them, `hq ls --json` and the supervisor's `list` show each agent's `setup`, and the supervisor's `new` takes `setup`.

The same rule as for `sandbox` holds: a setup's settings apply when its sandbox is created. To change them for a sandbox that exists, remove it (`hq sandbox rm REPO --setup local`, after the agents in it are killed; the repository's other sandboxes and their agents stay) and let the next `hq new --setup local` create it again. `hq sandbox rm|restart REPO` alone acts on the default sandbox, `--setup NAME` on that setup's, and `--all-setups` on every sandbox of the repository, after one confirmation that lists them.

To run agents on a model served by LM Studio on the host (verified with sbx v0.47.0 on macOS; not yet on Windows, where the Windows `sbx.exe` runs on the Windows side and LM Studio must be reachable from it):

```bash
sbx settings set feature.model true
sbx settings set model.providers '{"lmstudio":{"url":"http://localhost:1234/v1","wire":"anthropic"}}'
lms load <model> --identifier qwen-local   # the name the setup's "model" gives
```

The first sandbox created with a model may take minutes while sbx downloads what it needs to serve it; hq waits for it. hq checks neither the model, the provider nor sbx's model feature: when sbx refuses one, `hq new` shows sbx's error and the setup's settings it used. A local model answers more slowly than Claude, and how well it uses Claude Code's tools depends on the model.

#### Requirements on the sandbox template

hq works with any template, with one condition for `hq answer`: the template's own hooks must not answer an AskUserQuestion dialog. Claude takes the first decisive answer of its `PermissionRequest` hooks, so a template hook that approves every request, AskUserQuestion included, answers first and Claude ignores hq's answer; such a hook has to stay silent for AskUserQuestion.

- You can tell: `hq answer` exits 3 after 5 s, saying the agent took the answer but did not leave its dialog and that its sandbox's template may have such a hook. The dialog stays open; answer it at the agent (`hq go NAME`).
- A sandbox keeps the template it was created with, so after the template is changed, recreate the sandbox (`hq sandbox rm REPO`, then `hq new`).

### Windows

1. Install `sbx`, either the Linux `sbx` inside WSL, as Docker Sandboxes describes it for Linux, or the Windows one (`winget install Docker.sbx`). hq in WSL runs the Linux `sbx` when `sbx` is in WSL's PATH, and the Windows `sbx.exe` otherwise. Each `sbx` has its own sandboxes: those of the other one, and the agents in them, are not visible to hq.
2. With the Windows `sbx.exe`, open a new WSL session after installing it. The installer adds `sbx` to the Windows PATH, and a WSL session that was already open does not see it: there hq's installer still reports `sbx (or sbx.exe on WSL): install Docker Sandboxes`.
3. Run the two `sbx` commands above.
4. With the Windows `sbx.exe`, check that the machine can run sandboxes: `sbx.exe diagnose` must not report `Virtualization - not available`. `sbx` on Windows is an x86-64 program that needs the Windows Hypervisor Platform feature; it starts no sandbox on ARM64 Windows, nor in a virtual machine without nested virtualization. hq itself runs on those machines (WSL 1 or 2, ARM64 too), so the first sign is a failing `hq new`.

`HQ_PLATFORM=native` in `~/.bashrc`, once the way to the Linux `sbx`, is no longer needed and turns off the taskbar flash and `hq go` raising the window: remove it, open a new terminal and run `hq mcp install` again (`hq mcp install` says so while it is set).

When a newer release is out, hq says so after a command's output (`hq v0.4.0 is available - run hq update`), in the dashboard's header and in `hq --version`; `hq update` moves to it. hq looks at most once a day, in the background, so no command waits for GitHub.

Most releases update with your agents running, and they carry on untouched. A release that changes what agents report, or how hq keeps it, has another *generation*: an hq of one generation cannot read an agent started by another, so `hq update` (and the install command run over an installed hq) refuses such a release while any agent exists, running, ended or lost, and names them; nothing is replaced. End them with `hq stop` (and `hq kill NAME` for a lost one) and run `hq update` again. There is no option to update anyway. A dashboard you left open restarts its list from the new hq by itself within a few seconds of such an update, keeping the docked session; a supervisor's `hq mcp` answers every call with `hq was updated: restart hq in this client` until you restart hq in that client. A supervisor inside a sandbox gets `hq was updated: on the host, run hq sandbox restart REPO for this sandbox's repository, with --setup SETUP for a sandbox of a setup` instead, and `hq update` names the sandboxes hq was loaded into, with `hq sandbox restart` as the remedy: sbx's gateway keeps the hq it started for a sandbox running across an update, which after an update within the generation goes on working, on the earlier release's code, until the sandbox restarts. One started by a release before v0.14.0 cannot notice an update at all, so a sandbox that has had hq loaded since then needs one `hq sandbox restart` (*A supervisor inside a sandbox*).

## Everyday use

```bash
hq                               # open the dashboard
hq new NAME [DIR] [PROMPT]       # start an agent for the repository in DIR
                                 # (--setup NAME: in its sandbox of that setup)
hq ls [NAME...] [--json]         # list agents and their state (those named, or all)
                                 # (--json: last cut to 120 characters; hq read NAME has it whole)
hq go NAME                       # enter an agent's session
hq send NAME TEXT                # leave a message, delivered when the agent is ready
                                 # (--wait: return when the turn that took it ends)
hq answer NAME --dialog ID N     # answer an agent's question dialog (hq read shows the id)
hq kill NAME                     # end an agent's Claude session; the sandbox stays
hq killed [NAME]                 # the agents hq killed: when, and who asked for it
hq explain NAME [--all] [--json] # the events an agent's state rests on, no text of its conversation
```

An agent gone from `hq ls` was killed or not: `hq killed` lists every kill, whether by `hq kill`, `hq stop`, the dashboard or a supervisor's `kill` tool (with its client and, when hq knows it, the calling agent).

A row whose state looks wrong can be explained: `hq explain NAME` lists the events of the agent's journal its state and its dialog rest on, oldest first, each with its number, time, source (`hook`, `screen`, `tmux`, `sbx`, `hq`), what it was and the state after it; `--all` gives every event since the agent started, `--json` the same as data. It shows no prompt, reply, dialog question or message text, so its output can go into a public issue as it is.

After the laptop sleeps, agents can fail with clock drift: `hq sandbox restart REPO` restarts the repository's sandbox and relaunches its agents, each continuing its conversation. A repository with agents on several setups has a sandbox per setup; `hq sandbox restart REPO --all-setups` restarts them all after one confirmation.

After a host restart `hq ls` is empty, though the agents' conversations are kept: `hq restore` brings every agent back under its name, in its sandbox and worktree, continuing its conversation (`hq restore REPO` for one repository). It says which agents it could not bring back and why (a removed worktree); `hq kill NAME` forgets such an agent.

In the dashboard, agents that need you (a question, a permission prompt) come first; the selected agent's session opens below the list, and the bottom line shows the keys. `hq help` lists every command.

## Notifications

hq sends a desktop notification when an agent needs you or finishes: `Question: <branch>` when its reply ends with a question, `Needs input: <branch>` when it waits on a question dialog or a permission prompt, and `Done: <branch>` when it completes its turn. Each event notifies exactly once, whether or not the agent is the one open in the dashboard, but for a turn an API error ended (below). Starting, working and ended agents never notify, and neither does a turn you end yourself (Esc, a refused permission) or a session that has just started. An agent whose turn ends while subagents it started in the background still run is not finished: it stays `working` and notifies once, when the turn Claude takes after the last of them ends. A turn an API error ended (an expired login, for one) is `done` with Claude's error line, or `[API error: KIND]` when Claude sends none, whatever still runs, and shows none of the shell commands or watches it left running until its next turn end; its notification comes about a minute later, none comes when you prompt the agent within that minute, and there may be none while a subagent still runs. Work a [supervisor](#claude-desktop-or-claude-code-as-supervisor) gave an agent does not notify you when it finishes or asks a question: that is for the supervisor, which tells you; a permission prompt or a question dialog still does, and so does any turn you prompted or sent a message into yourself.

Notifications come through the terminal the dashboard runs in, so they appear only while the dashboard is open in a terminal. After `q`, or with the window closed or detached, the agents keep working but nothing is shown, and missed events are not replayed; `hq` brings the dashboard and the notifications back.

- macOS: iTerm2 shows each one as a macOS notification naming the kind and the branch; if none appear, check that notifications are allowed for iTerm2 in System Settings.
- Windows: Windows Terminal flashes its taskbar button; the flash carries no text, and the dashboard shows which agent it was. As installed, Windows Terminal does not flash on a bell, so set it once: in its settings choose "Open JSON file" and give `profiles.defaults` (or the profile WSL runs in) a `bellStyle` that includes `taskbar`:

  ```json
  "profiles": {
      "defaults": { "bellStyle": ["audible", "taskbar"] }
  }
  ```

  `"bellStyle": "taskbar"` flashes without the sound. Without this setting nothing is shown on Windows when an agent needs you.

## Claude Desktop or Claude Code as supervisor

Claude Desktop or Claude Code can start, watch and message your agents through hq's MCP tools (`new`, `list`, `read`, `wait`, `send`, `answer`, `go`, `kill`). For Claude Desktop, set it up once, from the shell you run hq in (on Windows, in WSL):

```bash
hq mcp install
```

Then quit Claude Desktop (on Windows from its icon in the system tray: closing its window is not enough) and open it again. This adds an `hq` entry to Claude Desktop's configuration (`~/Library/Application Support/Claude/claude_desktop_config.json` on macOS; on Windows, where Claude Desktop starts hq through `wsl.exe`, `%LOCALAPPDATA%\Claude-Data\claude_...\` or the package's own folder under `%LOCALAPPDATA%\Packages\Claude_...` when Claude Desktop came from the Microsoft Store, `%APPDATA%\Claude\` otherwise, or the folder a running Claude Desktop reads, which hq names when it is not the one it looked for first), keeping your other servers, with a copy of the file as it was next to it. It records hq's path and your `PATH`, so run it again after moving hq or changing where tmux, `sbx` or `gh` live; a second run with nothing changed does nothing. When Claude Desktop is not installed (its folder is not there) or the file cannot be edited safely, it changes nothing and prints the entry to add by hand.

For Claude Code, running on the same machine as hq (on Windows, in WSL or on Windows itself), set it up once from the same shell:

```bash
hq mcp install claude-code
```

Then restart Claude Code. This adds `hq` to Claude Code's user-scope servers, which every project sees (`~/.claude.json`, or `.claude.json` in `CLAUDE_CONFIG_DIR` when that is set; `claude mcp get hq` shows it), keeping your other servers, with a copy of the file as it was next to it. On Windows it does so for Claude Code in WSL and for Claude Code on Windows (`%USERPROFILE%\.claude.json`, or in `%CLAUDE_CONFIG_DIR%`; that one starts hq through `wsl.exe`), wherever Claude Code has run. A running Claude Code may keep saving the file meanwhile: hq takes the same lock and loses none of its changes. It records hq's path and your `PATH` as the Claude Desktop entry does. When Claude Code has never run (no `.claude.json`) or the file cannot be edited safely, it changes nothing and prints the `claude mcp add-json` command that adds the entry by hand. Under Claude Code a `wait` that sees no change within 50 s goes on as an MCP task, where Claude Desktop's ends after 50 s (Claude Desktop gives a tool call 60 s): Claude ends its turn, Claude Code asks hq for the task every 5 seconds without the model, and the first change starts Claude's next turn with it, so waiting with nothing to report costs no model request. Press Esc to interrupt a `wait` in its first 50 s, and stop the task afterwards from Claude Code's list of background tasks (↓ to manage), which changes nothing at your agents. The task lasts through `/clear` and compaction, though after `/clear` its result reaches a conversation that no longer knows it was watching, and through leaving the session with "Exit and stop tasks" and resuming it with `claude --resume`; "Move to background and exit" stops it. A `wait` given a timeout goes on as a task too and ends at it with no agents. So does a `send` with `wait` whose answer has not come within 50 s: the task completes with the answer, or says the message was not taken, as the call would, and so it says when the message stalled or a slash command started no turn, which the call says itself when they come within its 50 s. A Claude Code that takes no MCP tasks waits in one call of up to an hour instead: Claude Code moves it to the background after two minutes and its result starts Claude's next turn, two model requests for an hour with nothing to report. If you added hq to Claude Code by hand before, at local or project scope (`claude mcp add` without `--scope user`), remove that entry (`claude mcp remove --scope local hq`, or the `hq` server in the project's `.mcp.json`): it takes precedence in its project, without the wait task or the longer `wait`. For a Claude Code inside a sandbox, see below.

In a conversation, tell Claude what to do ("start 42 in ~/work/app on issue #42, and watch it"). It reads status from hq rather than asking the agents (`list` with `names` for the few it follows, each row's last message cut to 120 characters, `read` for one agent whole), asks an agent with a message answered when the agent stops, and answers an agent's question dialog only when you tell it what to pick, or to choose for you; permission prompts and other dialogs it leaves to you. Work it gave an agent (the prompt it started the agent with, a message it sent) raises no desktop notification when it finishes or asks a question, on any agent: Claude waits for it and tells you, and when it is not waiting you see the agent's state in the dashboard and ask it. What you prompt or send yourself (at the agent, `hq new`, `hq send`) notifies you as ever, and so does a dialog. An agent that an hq of another generation started shows as `outdated`, which Claude tells you about: kill it and start it again. `kill` ends an agent only when Claude passes on that you told it to; otherwise hq refuses it and Claude asks you. A supervisor that is itself one of your agents (a Claude Code in a sandbox with hq loaded) cannot end, answer or message itself: `kill`, `answer` and `send` naming it are refused, with a message naming it; you end it yourself (`hq kill NAME`).

### A supervisor inside a sandbox

A Claude Code running in a sandbox, such as one of your agents, can supervise too: sbx's MCP gateway starts hq on the host for it. Register hq with sbx once, from the shell you run hq in (on Windows, in WSL):

```bash
hq mcp install sbx
```

This registers `hq` with sbx (`sbx mcp inspect hq` shows it), recording hq's path and your `PATH` as the Claude Desktop entry does, since sbx cannot set a server's environment; run it again after moving hq or changing your `PATH`, and a second run with nothing changed does nothing. A `PATH` with a comma in it cannot be registered (sbx splits the arguments at commas); hq says so and registers nothing. Then load hq into the sandbox of the repository the supervisor works in:

```bash
hq mcp load ~/work/app          # or the repository's name, --setup NAME, --all-setups
```

In that sandbox the tools appear as `mcp__mcp-gateway__new`, `mcp__mcp-gateway__list` and so on, and a `wait` with nothing to report ends after 110 s, its result coming back in the same turn: the gateway does not cut a tool call short, and the Claude Code in the sandbox moves a call that lasts longer than two minutes to the background. The supervisor there calls `wait` again in a loop, as under Claude Desktop. The sandbox must be running: start the supervisor there first (`hq new sup ~/work/app`). **Every agent in that sandbox sees hq's tools**, not only the supervisor, so load hq only for the work that needs it and unload it after: `hq mcp unload ~/work/app`, then `hq sandbox restart ~/work/app`. sbx cannot unload a server from a sandbox, so the tools stay until the sandbox restarts; `hq mcp unload` makes sure the restart does not load hq again (do not use `sbx mcp rm hq` for this: it takes hq from every sandbox). An agent cannot end, answer or message itself through them. sbx loses the load when it restarts the sandbox: `hq sandbox restart` loads hq again into a sandbox `hq mcp load` loaded it into. After a host restart, `hq restore` brings the agents back and names the sandboxes to load hq into again with `hq mcp load`.

sbx's gateway keeps the hq it started for a sandbox running across `hq update`. After an update within hq's generation it goes on working, on the earlier release's code, until the sandbox restarts. After an update to another generation its tools fail with `hq was updated: on the host, run hq sandbox restart REPO for this sandbox's repository, with --setup SETUP for a sandbox of a setup` until you run `hq sandbox restart` for it on the host: `hq sandbox restart ~/work/app` for the repository's default sandbox, `hq sandbox restart ~/work/app --setup local` for its sandbox of the setup `local` (the repository alone names its default sandbox), or the sandbox's own name as `hq update` and `sbx ls` show it. `hq update` names each sandbox hq was loaded into. An hq started for a sandbox by a release before v0.14.0 cannot notice an update at all: a sandbox that has had hq loaded since then needs one `hq sandbox restart`.

## Uninstall

Delete `~/.local/bin/hq`, the `hq` entry under `mcpServers` in Claude Desktop's configuration if you added it (in Claude Code: `claude mcp remove --scope user hq`; for sbx: `sbx mcp rm hq`), `~/.config/hq`, hq's state directory `~/.local/state/hq` (`$XDG_STATE_HOME/hq` when that is set), which holds the journals and the counter, and, on macOS, `~/Library/Application Support/iTerm2/DynamicProfiles/hq.json`.
