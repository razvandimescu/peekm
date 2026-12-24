# peekm

**Read and review your Claude Code sessions and share the files they write.**

**[peekm.dev](https://peekm.dev)**

[![GitHub stars](https://img.shields.io/github/stars/razvandimescu/peekm)](https://github.com/razvandimescu/peekm)
[![GitHub Release](https://img.shields.io/github/v/release/razvandimescu/peekm)](https://github.com/razvandimescu/peekm/releases)
[![License](https://img.shields.io/badge/License-Apache_2.0-blue.svg)](LICENSE)

A Claude Code session leaves a git diff and a JSONL log. The diff does not show which prompt made each change and the log has one JSON object per line. peekm matches each edit to its session and shows the session as a transcript with line diffs. The timeline lists the sessions of your projects by day and the memory browser shows what Claude Code remembers about each one.

![peekm transcript view with line diffs](assets/hero.png)

**peekm has no accounts and no telemetry. Your files leave your machine only when you share them or reply to a session.** See [Network Use](#network-use).

## Getting Started

```bash
npx @peekm/peekm .
```

peekm shows the directory that you run it in. To see all your projects, run it in their parent directory, for example `~/projects`. The timeline lists the past sessions of these projects and a new session appears while it runs.

AI tracking needs Claude Code or [pi](https://github.com/earendil-works/pi). The Claude Code hook script also needs `bash`, `curl` and `jq`.

To install peekm, use one of these commands:

```bash
npm i -g @peekm/peekm
brew install razvandimescu/tap/peekm
go install github.com/razvandimescu/peekm@latest
```

Binaries for macOS, Linux and Windows are on the [releases page](https://github.com/razvandimescu/peekm/releases). To upgrade, run `peekm update`. It runs the upgrade command of the tool that installed peekm, then restarts the background service if you installed it. For a binary from the releases page, download the new release.

## Features

**Read and review:**

- **Transcripts** show the full conversation of a session, with tool calls, line diffs and thinking blocks. They refresh while the session runs.
- The **Changes** tab of a Claude Code transcript shows one diff for each file that the session edited, from the file before the first edit to the file after the last edit. peekm rebuilds the diffs from the session log and the checkpoint backups of Claude Code. Files that only shell commands changed are not shown. **View changes** above a file that a session edited opens the diff of that file.
- The **timeline** shows the sessions of your projects, grouped by day. Each session shows its duration, files and tools. An active session also shows its last tool call. A filter can hide the sessions without edits.
- The **recap** lists the sessions, edited files and git commits of one day (yesterday by default). **Save** writes it to `standup-YYYY-MM-DD.md` in the directory that peekm shows.
- The **memory browser** shows what Claude Code remembers about each project on your machine, from `~/.claude/projects/*/memory/` and each project's `.claude/CLAUDE.md`.
- You can **reply** to a Claude Code transcript with a follow-up question. peekm runs the reply in a copy of the session with read-only tools (Read, Grep, Glob). The copy cannot edit files or change the session in your terminal.
- **Notifications** tell you when an agent changes a file in your projects. An open file reloads when it changes. When a Claude Code session waits for your permission or finishes its turn, a notification tells you and the timeline marks it **Needs you** or **Done**. To get desktop notifications while you are in another window, click **Notify me** on the timeline.

**Share:**

- Open a file and click **Share** to get a link for your local network. Then click **Make public** to get an HTTPS link through `share.peekm.dev`. Each link expires after 1 hour and recipients need no account. Recipients on your network see changes live.
- You can share Markdown, HTML, SVG and TXT files. An HTML share includes the CSS, JS and image files that the page uses. Recipients of a Markdown share can download it as DOCX.

**Also included:**

- The **file viewer** shows Markdown, HTML, SVG and TXT files in a sidebar tree, with fuzzy search (Cmd/Ctrl+P), syntax highlighting and Mermaid diagrams. You can edit Markdown files in the browser. A click on a task-list checkbox updates the file. A click on a Mermaid diagram opens it full screen.
- The **Recent AI Edits** smart folder lists the files that an agent changed in the last 24 hours, newest first. Plans show their title. **Agent Memory** lists the memory files that agents wrote in that time and starts collapsed.
- The **Today** page shows your plan for the day from `~/.peekm/days/YYYY-MM-DD.md` and refreshes when an agent edits it. You can carry over the open tasks from your last plan.

## Usage

```bash
peekm .              # browse the current directory
peekm ~/projects     # browse all projects in ~/projects
peekm README.md      # open a file and browse its git repository
peekm -port 8080 .   # serve on port 8080
```

| Flag | Default | Description |
|------|---------|-------------|
| `-port` | `6419` | Port to serve on |
| `-browser` | `true` | Open the browser at start |
| `-no-ai-tracking` | `false` | Do not install the hooks or track sessions |
| `-trusted-cidr` | (none) | Comma-separated CIDRs that can connect in addition to localhost |
| `-allow-host` | (none) | Comma-separated hostnames to accept in addition to `localhost` and IP addresses |
| `-show-ignored` | `false` | List the excluded directories and exit |
| `-version` | `false` | Show the version and exit |

peekm accepts connections only from localhost. To accept other devices, add their network with `-trusted-cidr`. For example, `peekm -trusted-cidr 100.64.0.0/10 .` accepts the devices on your Tailscale tailnet. Add only networks that you trust. Any device in these networks can read the files that peekm serves. To connect with a hostname instead of an IP address, add the hostname with `-allow-host`.

A program on this computer that relays connections to the port of peekm gives its clients your access. peekm refuses other devices that come through an HTTP proxy that reports their address, for example Caddy, Traefik or [numa](https://github.com/razvandimescu/numa) 0.22.0 or later. peekm cannot detect a proxy that does not report them, or a TCP port forward such as `ssh -R`.

## Background Service

Install peekm first (see [Getting Started](#getting-started)). Then run:

```bash
peekm install ~/projects  # start peekm at login and browse ~/projects
peekm uninstall           # remove the service
```

`peekm install` accepts the same options and path as `peekm`. Without a path, the service browses the current directory. The service uses launchd on macOS, systemd on Linux and the Startup folder on Windows. It starts peekm without a browser window. `peekm update` restarts the service with the same options.

When peekm is already running, `peekm <directory>` switches it to that directory and `peekm <file>` opens the file in it.

The hook records edits even when peekm is off. The service keeps peekm available for notifications and the live tool status.

## How It Works

peekm uses Claude Code hooks to match each file edit to the session that made it and to show the state of each session. When `~/.claude` exists, peekm installs the hooks each time it starts:

- It writes the hook script to `~/.claude/peekm-hook.sh`.
- It adds the script to the `PostToolUse`, `Notification`, `Stop`, `UserPromptSubmit` and `SessionEnd` hooks in `~/.claude/settings.json`. Your other hooks stay unchanged.

After each hook call, the script sends an event to peekm on `localhost`. It tries the port that peekm runs on, then ports 6419, 8080 and 3000. The event contains these fields:

- **Write, Edit, NotebookEdit**: the session ID, file path, tool name, permission mode, tool use ID and working directory. The hook also appends this event to `~/.peekm/events.jsonl`. peekm reads this file when it starts, so it also shows the edits that sessions made while peekm was off.
- **Plan files** in `~/.claude/plans/`: the event also contains the plan text.
- **Other tools**: the session ID, the tool name and the first 300 bytes of the tool's description, command, file path, pattern or prompt. The hook does not store these events.
- **Session state** (`Notification`, `Stop`, `UserPromptSubmit`, `SessionEnd`): the session ID, the hook name and the working directory. A permission or dialog notification also contains its text. A `Stop` event also contains the first 300 characters of Claude's last response and the number of background tasks. The hook does not store these events.

When `~/.pi/agent` exists, peekm also writes a pi extension to `~/.pi/agent/extensions/peekm.ts` each time it starts. The extension sends the same file and tool events as the Claude Code hook. It does not send session state.

To remove the hooks, run `peekm setup claude-code --remove`. For pi, run `peekm setup pi --remove`. peekm installs them again when it starts. To keep them removed, start peekm with `-no-ai-tracking`.

### Network Use

The hook and the pi extension send events only to `localhost`. peekm connects to other hosts in these cases:

- Once a day, when peekm runs in a terminal, it reads `peekm.dev/latest.json` (a static file on GitHub Pages) to find a new version. `peekm update` also reads it. The request contains no file or session data.
- A shared page loads the Mermaid library from `cdn.jsdelivr.net`. The app itself serves its own copy.
- When you make a share public, the file goes through the `share.peekm.dev` relay. For an HTML file, the relay also sends the assets that the page loads.
- A reply sends your question and the files that the copy reads to the Anthropic API, as any Claude Code session does.

<details>
<summary><strong>Ignoring Directories</strong></summary>

peekm skips dot-directories (except `.claude`), linked git worktrees and these directories: `node_modules`, `vendor`, `dist`, `venv`, `env`, `virtualenv`, `target`, `__pycache__`.

To skip more directories, add a `.peekmignore` file with one pattern per line. A pattern matches a directory name, so it cannot contain `/`. You can use `*`, `?` and `[...]`. The patterns apply to the directory of the file and to all directories below it. peekm reads the `.peekmignore` files in each directory from `$HOME` down.

```
_site
build
fixtures-*
```

To see the exclusions for a directory, run `peekm -show-ignored [dir]`.

</details>

## Requirements & Limits

- The binary runs on macOS, Linux and Windows, with no runtime dependencies.
- Replies need the `claude` CLI on your `PATH`.
- Desktop notifications work only on `localhost` or HTTPS.
- peekm runs on one machine. It does not sync data between machines or users.
- On macOS, peekm keeps a file descriptor open for each file that it watches. It uses at most 3/4 of the file descriptor limit and 1/8 of the system vnode limit (`kern.maxvnodes`). If a directory tree has more files, peekm logs a warning and does not detect new files in the deepest directories. To prevent this, add large directories to `.peekmignore`.

## FAQ

**Does a reply cost anything?**
peekm is free. A reply runs `claude -p` with your Claude Code login, so the usage rules of your plan apply. Each reply sends the session history with your question, as a resumed session does in the terminal.

**Does it work with Cursor, Copilot or Aider?**
No. peekm supports Claude Code and pi. To request another agent, [open an issue](https://github.com/razvandimescu/peekm/issues).

## Contributing

If something breaks, [open an issue](https://github.com/razvandimescu/peekm/issues). Pull requests are welcome. You need Go 1.25 or later. `make all` builds peekm, runs the tests with `-race` and runs the linters.

## License

Apache 2.0. See [LICENSE](LICENSE).
