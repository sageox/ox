# Changelog

All notable changes to this project will be documented in this file.

The format is based on [Keep a Changelog](https://keepachangelog.com/en/1.1.0/),
and this project adheres to [Semantic Versioning](https://semver.org/spec/v2.0.0.html).

## [Unreleased]

### Fixed

- **Knowledge Bubbles stay current in every open project** — with several projects open, only one project's bubbles were updated. `ox daemon status` now shows each bubble's name and says when one is not syncing.
- **`ox attest publish` accepts a report that quotes a URL ending in an empty parameter** — before, a test step such as `the email should contain "/signup?recovery_token="` was read as a credential and blocked the whole run. A value in the URL is still refused, and so is a URL followed by code or by something that looks like a token.
- **Amp recording fixes reach you after an upgrade** — `ox upgrade` left the old Amp plugin in place and nothing said so. `ox doctor` now reports it, and `ox doctor --fix` updates it; restart Amp afterward. If you edited the plugin, ox no longer overwrites it.
- **`ox doctor --fix-slug` repairs AI coworker setup by its short name** — before, `--fix-slug codex:hooks-missing` ran no repair because ox expected `codex:codex:hooks-missing`. `ox doctor --json` now prints the short name, and the old one still works.
- **Your Ledger, Team Context and Knowledge Bubbles no longer get stuck in git** — after a conflict, a crash or a full disk, ox repairs the clone on its next sync and uploads what was waiting. If your change and a teammate's cannot be merged, the team's version is used and `ox doctor` shows where yours is kept.
- **Murmurs and session files no longer disappear during a sync** — another git command at the wrong moment could move unsent files into git's stash while the sync reported success. ox now puts them back.
- **Sessions ox could not read, and old murmurs that were never sent, no longer stay stuck** — a session saved in the middle of a git conflict is restored on the next sync. Murmurs more than a day old whose save was interrupted are moved out of the way; `ox doctor` shows where both are kept.
- **Publishing skills and add-ons works again from some Team Contexts** — ox made a small commit of its own in teams whose `.sageox/.gitignore` was missing or out of date, then refused to publish because of it. That commit now goes out with your next publish.
- **Text you redacted from a session stays out of your Ledger** — ox could publish the original copy from your machine over the redacted one. If you redacted a session before this release, open it on sageox.ai and check.
- **One broken session no longer stops the others from uploading** — a file ox refuses to publish now holds back only its own session.
- **Two sessions started in the same minute both upload** — stopping a session and starting another right away could leave the second one only on your machine, or let it replace the first one's page.
- **An old saved login no longer breaks sync** — on a Mac, git asked the keychain before ox, so an expired login made every sync fail with "not found".
- **Sync that paused after repeated failures starts again by itself** — it now retries every 6 hours instead of waiting for you to run a sync.

### Changed

- **`ox` commands, hooks and adapters start sooner** — the secret-scan rules, about 13 ms of every start, now load only when something is scanned.

## [0.30.5] - 2026-12-24

Amp sessions on your own machine are recorded from the first prompt.

### Since 0.30.4

- **A small fix release on top of 0.30.4** — everything below is new since 0.30.4.

### Fixed

- **Amp sessions on your own machine record from the first prompt** — before, `ox agent prime` failed in Amp with "must be run from within a coding agent", and the first prompt was missed. Turns the thread takes in another project stay out of your Ledger. To get this, run `ox integrate install --amp` once after you upgrade, then restart Amp.
- **Amp no longer shows as missing in a repository that is ready for it** — ox now accepts the `ox agent prime` line your `AGENTS.md` already has, together with the recording plugin, and installing for Amp leaves that file unchanged.
- **Antigravity sessions record even when Conductor inherits Claude Code settings** — before, ox could look for the conversation in Claude Code and save an empty recording.
- **A failed `ox init` puts your AI coworker settings back** — before, a mistyped `--team` could delete a `.claude/settings.json`, `AGENTS.md` or hooks file you already had. Now each one returns exactly as it was, with its permissions and staged changes.
- **`ox session import` recovers sessions after their linked worktree is removed**, when ox can verify where you worked. Sessions that also used another repository stay excluded.
- **`ox session import` no longer uploads sessions you discarded** — one you aborted with an older ox, or removed with `ox session remove`, is listed as aborted instead of ready. Pass `--include-aborted` with `--session` to upload one anyway.
- **Asking `ox plan enrich --topic` a question leaves your plans alone** — it no longer creates a blank draft or clears an existing plan when you use `--text` or `--persist`.

## [0.30.4] - 2026-12-21

Long Claude Code sessions are captured end to end again: changing directory no longer stops capture, and another project's work stays out of your Ledger.

### Since 0.30.3

- **A small fix release on top of 0.30.3** — everything below is new since 0.30.3.

### Fixed

- **Long coding sessions are captured end to end** — a Claude Code session that began in the repo keeps recording after it changes directory, and through truncation, compaction, stop and publish. Before, its first turn outside the repo stopped capture for the rest of the session.
- **Another project's work stays out of your Ledger** — turns taken inside another git checkout or Ox project are skipped one by one, along with any title or summary text from them, including in history brought in with `ox session capture-prior`. Turns in a plain folder such as `/tmp` are captured, unless the folder is deleted before capture reads them. A session that began outside the repo is still held back, and now says so with a warning.
- **One session, one recording** — when two session-start hooks fire at once (for example a user-level and a project-level hook), ox now makes one recording instead of two, so a session's link and its "continued from" chain point at a recording that exists.
- **One bad session no longer blocks the rest** — `ox doctor --fix` commits every pending Ledger session it can, and holds back only the ones that fail a check or whose stored content never reached the Ledger, naming them. Before, one bad session held back every other session's upload.
- **Prose that closes an empty assignment is not a credential** — a summary line such as "(dropped `?room_token=`)" no longer reads as a secret and blocks publication. A real value after the name is still refused.
- **Attest runs with large screenshots publish every time** — `ox attest publish` no longer refuses a clean run at random because a screenshot's image data happened to look like a credential. Text stored inside an image, including compressed text, is now checked.
- **Notes sent with `ox murmur` are no longer lost, and deleted ones stay deleted** — every note is saved before `ox murmur` reports success, so one that can't be sent yet publishes on a later sync instead of disappearing. A note still waiting 24 hours after it was written expires. `ox murmur delete` also removes copies still waiting to send.

## [0.30.3] - 2026-12-18

Publish your Attest runs again: `ox attest publish` no longer refuses exports with screenshots or OAuth sign-in steps, and it catches credentials it used to miss.

### Since 0.30.2

- **A small release on top of 0.30.2** — everything below is new since 0.30.2.

### Fixed

- **Attest runs with screenshots publish again** — since 0.30.0, `ox attest publish` refused every export with screenshots as holding a credential. Their scenario keys are now read as the identifiers they are.
- **Suites that sign in through OAuth publish** — standard OAuth fields such as `token_type: "Bearer"` and a plain `token_endpoint` are no longer read as credentials. A real token, client secret or credential-bearing URL beside them is still refused.
- **Credentials in escaped report text are caught** — a token shown HTML-escaped in a report, or backslash-escaped in a command log, is now refused before upload, as it already was in plain text.
- **A duplicate field can no longer hide a credential** when the document also holds a number too large to read.

## [0.30.2] - 2026-12-17

Publish Attest runs that test each scenario on several devices, and get ox's status line in Antigravity without editing its settings yourself.

### Since 0.30.1

- **A small release on top of 0.30.1** — everything below is new since 0.30.1.

### New

- **Publish a run that tested each scenario on several devices** — `ox attest publish` accepts a result for each device, such as desktop and phone, instead of refusing the run.

### Improved

- **See how much team context shaped your Antigravity session** — ox's status line now appears below Antigravity's own once ox is set up for it, through `ox init`, `ox integrate install --antigravity`, or your first session in a repo that already uses ox. `ox config set statusline off` removes it.
- The status line also counts a plan or discussion your AI coworker opens as a file from the Ledger or Team Context folder, not only one it reads with an `ox` command.
- `ox doctor` sets up Antigravity in a repo that already uses ox: when Antigravity is installed it adds ox's hooks and status line, so there is no separate install command to run.

### Fixed

- The status line counts the discussions and plans your AI coworker reads with `ox` in Antigravity, where it showed none, and in any AI coworker when the `ox` command is not first on its line, such as inside a loop.
- ox no longer replaces or removes an Antigravity status line you wrote over several lines, and `ox doctor` warns when it cannot read Antigravity's folder instead of reporting Antigravity as not installed.
- `ox plan review` sends cursor moves less often and waits when asked to slow down, so teammates reviewing from one office network no longer keep it over SageOx's request limit.

## [0.30.1] - 2026-12-16

Make recording more dependable across Codex, Conductor, Claude Code, Amp and Devin. Improved security after much deeper Mythos and Daybreak Red pentesting and security scans than in the past.

### Since 0.30.0

- **You can install it** — 0.30.0 was published without downloadable binaries, so `ox upgrade` could not install it. 0.30.1 ships all of its changes. Everything below is new since 0.29.0.
- **See your team context in the Antigravity CLI** — set `ox statusline` as `agy`'s status line to see the same line as in Claude Code.
- **Writing about passwords no longer holds a session back** — ordinary prose after "password:" publishes instead of being mistaken for a credential.

### Improved

- In a live plan review, teammates' cursors move smoothly instead of jumping between updates.
- `ox doctor` warns when SageOx hooks in Codex need trust, have changed, or are disabled, and shows how to fix them.
- New `ox init` repo markers no longer include your name or email.

### Fixed

- `ox agent prime` respects your Codex approval settings. To retire the old prompt, rerun `ox integrate install --codex` and restart Codex.
- `ox upgrade` can check for updates even when GitHub rate-limits your network.
- Codex chats in Conductor each keep their own recording.
- Recording captures prompts sent while Claude Code is working, starts on an Amp thread's first prompt, and no longer repeats turns when a Devin recording resumes.
- When recording can't start or stops, ox tells you why and how to recover.
- Murmurs sent before your Ledger finishes cloning are delivered.
- `ox` shows the right sign-in steps when your sign-in expires or you use `SAGEOX_TOKEN`.
- `ox session list` shows your display name on local sessions right away.

## [0.30.0] - 2026-12-16

Make recording more dependable across Codex, Conductor, Claude Code, Amp and Devin. Improved security after much deeper Mythos and Daybreak Red pentesting and security scans than in the past.

### Improved

- In a live plan review, teammates' cursors move smoothly instead of jumping between updates.
- `ox doctor` warns when SageOx hooks in Codex need trust, have changed, or are disabled, and shows how to fix them.
- New `ox init` repo markers no longer include your name or email.

### Fixed

- `ox agent prime` respects your Codex approval settings. To retire the old prompt, rerun `ox integrate install --codex` and restart Codex.
- `ox upgrade` can check for updates even when GitHub rate-limits your network.
- Codex chats in Conductor each keep their own recording.
- Recording captures prompts sent while Claude Code is working, starts on an Amp thread's first prompt, and no longer repeats turns when a Devin recording resumes.
- When recording can't start or stops, ox tells you why and how to recover.
- Murmurs sent before your Ledger finishes cloning are delivered.
- `ox` shows the right sign-in steps when your sign-in expires or you use `SAGEOX_TOKEN`.
- `ox session list` shows your display name on local sessions right away.

## [0.29.0] - 2026-12-10

Record sessions from Antigravity, publish Attest runs straight from CI, and see who did what in a walkthrough. More of your sessions reach your team, including resumed conversations and long sessions where you typed little.

### New

- **Record Antigravity sessions** — ox detects and records Antigravity (`agy`) sessions, including Conductor chats. `ox integrate install --antigravity` sets up its hooks, and `ox session import --agent antigravity` brings in earlier sessions.
- **Publish Attest runs from GitHub Actions** — the `sageox/ox/actions/attest-publish` action installs the ox release you pin, checks it against that release's checksums, and publishes your run.
- **Publish an Attest run to the repo you choose** — `ox attest publish --repo repo_<uuid>` works outside any checkout, so one repository with several test suites can send each suite to its own team's repo.
- **See who did what in a walkthrough** — `ox walkthrough` lists the people in a multi-person walkthrough, who clicked at each moment, and which speaker said each quote.

### Improved

- **Fewer blocked murmurs in Claude Code auto mode** — `ox init` and `ox agent prime` add a short murmur section to your `AGENTS.md` or `CLAUDE.md`; commit it so your whole team gets it. In an existing repo, run `ox doctor --fix` before your next session.
- **Teammates' cursors in a plan review show who they are** — each carries the person's avatar and name. The name tucks away while the cursor is still, and an idle cursor fades after 30 seconds.
- **Less wait on every tool call** — ox now starts only the adapter for the AI coworker you are using, about 100 ms faster per tool call in Claude Code, Codex and the others ox records.
- **Code search finds more JavaScript and TypeScript** — symbol search now finds functions held in class fields, private methods, type aliases and abstract classes, and caller and callee searches see calls to those functions and methods. Run `ox code index --full` to update an existing index.
- **Features turned on for your team reach you within an hour**, instead of up to two.

### Fixed

- **A Claude Code conversation you resume in a SageOx repo is recorded** — even if it began in another folder. ox records from where the recording began, and a session that already ended this way is recovered when you upgrade.
- **Long sessions are no longer discarded because you typed little** — a session where your AI coworker did real work on a short prompt is now summarized and judged like any other.
- **Sessions that start side by side both get team context** — most often in a new worktree, one used to fail with "another ox process is reconciling this repository" and miss your first prompt.
- **A session that failed to start says so** — when `ox agent prime` fails, the startup message now says the session has no team context and to run `ox agent prime` again, instead of claiming it is being recorded.
- **Claude desktop sessions continue cleanly when `~/.claude` is a symlink** — a session picked up after 24 idle hours no longer repeats earlier turns or loses its title.
- **Attest publishing fails your CI step when it should** — a rejected run now exits non-zero (`--json` includes SageOx's reasons), and `--timeout 10m` stops a stuck publish. Rerun with the same `--out` to resume.
- **`ox code log <path>` lists the commits that changed that path** — instead of the repository's newest commits, and `file:` now filters commit searches too.
- **`ox adapter remove` keeps the adapters that ship with ox** — including when `ox` is installed as a symlink.

### Security

- **Built with Go 1.27.5**, which fixes a known denial-of-service issue in Go's web libraries.

## [0.28.0] - 2026-12-03

Your sessions reach your team more reliably, including from the Claude desktop app and Codex. A second machine joins a repo with one `ox init`, and code search covers more languages.

### New

- **Set up your second machine in one step** — in a repo that a teammate or your other machine already set up, run `git pull`, `ox login` and `ox init`. ox sets up this machine and changes no committed file.
- **Record sessions from Codex's sandbox** — `ox init` adds a Codex rule, so Codex asks once to run `ox agent prime` outside its sandbox instead of failing on some runs.
- **Code search covers Java, Ruby and PHP** — symbol, caller and callee searches find their classes, methods and functions. `ox code index` adds them to an existing index now.
- **See what teammates select in a plan review** — the words a reviewer selects or comments on appear live, in that reviewer's cursor color.
- **Session cards show the name Claude Code gives a session** — instead of its first prompt.

### Improved

- **A session ox keeps on your machine tells you why** — when a session crosses into another project or git clone, your next prompt says so, names the folder, and gives the commands to share or discard it. `ox session list` shows the reason, and you can now share a session that belongs to your repo.
- **`ox doctor` and `ox status` agree** — both show unpushed commits instead of "synced" and read the same last sync time. `ox doctor` says when SageOx rejected your login instead of calling it offline.
- **Clearer answers when something blocks you** — `ox init` tells someone outside the team that their sessions will not upload and links to the page where they can ask to join. A Ledger push that fails names the file or the lock that stopped it.
- **ox downloads are about 17 MB smaller.**

### Removed

- **Team memory is retired** — `ox memory put`, `ox memory distill` and `ox agent <id> distill` are gone, and `ox agent prime` no longer includes team memory. The `MEMORY.md` and `memory/` files in your Team Context stay where they are.

### Fixed

- **Claude desktop app sessions reach your team** — the app keeps every session in its sidebar open, so those recordings never uploaded. ox now saves a Claude session after 24 hours without activity, and your next prompt in it continues as a linked recording.
- **Recordings keep the right turns** — turns written while a recording is paused stay out, and recovery no longer adds duplicate turns.
- **Recordings no longer get stuck** — a visit to the Claude desktop app's shared notes folder, or an AI teammate that has exited, no longer blocks a session, and you can recover a held recording after its AI teammate is gone. Sessions on Windows finish too, and a teammate's machine no longer discards your unfinished session.
- **Large Ledgers sync again** — a slow pull gets more time instead of failing forever, ox processes take turns writing to the Ledger, and ox reports changes that git sets aside during a sync instead of losing track of them.
- **Code search is more accurate** — it finds JavaScript and TypeScript functions written as arrow functions, such as React components (run `ox code index --full` to update an existing index). The first index of a big repository no longer runs out of memory. `ox code callers` and `ox code callees` no longer swap their answers or hang on recursive code, and regex, globs and filters work in more searches.
- **Plans save and review reliably** — plans with a timeline section save again, and a plan whose first push failed still reaches your team's plan list. `ox plan review` accepts the plan ID from a web link, `ox plan save --annotations` stops on a bad file instead of dropping your badges, and plans no longer badge your own work.
- **Your settings and hooks stay as you left them** — `ox config set` no longer wipes a config file it cannot read, ox keeps hook settings it does not manage (such as a timeout), and a refused `ox init` puts back the committed `.sageox` files.
- **Terminal output stays readable** — non-ASCII characters and colors no longer break when ox output is piped, and `ox config` fits a 24-row terminal.

### Security

- **Database passwords stay out of captured sessions** — ox redacts the password in a `mongodb+srv://` link in any letter case and on any host.
- **Known vulnerabilities fixed in ox's libraries** — ox now builds with Go 1.27.4 and updated OpenTelemetry and `x/net` libraries, which fix three known issues that ox code could reach.

## [0.27.2] - 2026-11-23

Know what your team's knowledge is doing for your AI coworker, in Claude Code's terminal, Codex and Conductor. Sessions reach your team more reliably, and ox no longer blocks your commits.

### Since 0.27.0

- **Nothing changes in ox itself.** 0.27.0 was published without downloadable binaries and 0.27.1 was never published, so 0.27.2 is the first version you can install.

Everything below is new since 0.26.0.

### New

- **See what team knowledge your AI coworker used, as it works** — in Claude Code's terminal and Codex, each ox call shows a one-line lane of what moved, red if it failed. `/ox-session-report flow off` hides them in Claude Code.
- **Keep SageOx in view in any terminal** — `ox statusline --watch` runs it in a split pane, and `ox statusline --wrap -- codex` pins it to Codex's bottom row.
- **Know when SageOx helped in Conductor** — a notice after each turn that used new team context, plus an ox line in the Run pane that `ox init` sets up.
- **Bring team context to open-source work** — in your clone or fork, `ox init` picks the project's public SageOx team so your sessions count toward it.

### Improved

- **Contributors get the project's context without joining** — outside contributors' AI coworkers receive the project's public team context.
- **`ox session report` replaces `ox brief`** — same flags; the old alias is gone.
- **Setup no longer warns that your coding agent is untested.**

### Fixed

- **Commit without interruptions** — git no longer fails with `index.lock: File exists` while ox runs.
- **Fewer sessions get stuck on your machine** — they upload after `/exit` and from Git worktrees, with the final answer intact. Long imports succeed, and existing recordings are protected.
- **Paused means paused** — AI coworkers launched from a paused session stay paused, even through `/clear`.
- **Codex, Goose and OpenCode sessions record correctly** — each ChatGPT desktop chat is its own session.
- **Trust the "used" count** — the status line updates every turn and matches `/ox-session-report`.
- **Team changes reach your team** — `ox addons` and `ox memory put` changes sync, and commits stay credited to the AI coworker.
- **`ox doctor` fixes more, touches less** — it catches a daemon missing your `SAGEOX_TOKEN` and leaves your README alone.
- **Plan links open on the first click**, and review comments no longer cover plan text.

## [0.26.0] - 2026-11-17

Record Devin sessions, install ox with npx, import transcripts as discussions, and watch team context reach your AI coworker as it works. AI coworkers on disposable machines now get one complete, correctly credited session per run.

### New

- **Record Devin sessions** — the Devin plugin records each Devin session to your team's Ledger under the Devin user who started it, with a real title and summary written at the end of each turn. `ox init` offers it.
- **Install ox with npx** — `npx @sageox/ox@latest install` puts ox on your PATH and signs you in without touching any repository. Run `ox init` inside a repo to link it.
- **Transcripts import as discussions** — `ox import talk.vtt` (or `.srt`) creates a discussion directly, dated by `--date`, with no audio needed.
- **See team context reach your AI coworker** — in the Claude desktop app, VS Code and mobile, each ox call that moves team data gets a one-line lane saying what moved, such as "searched team memory · ~1.2k from 5 discussions · 0.8s". `/ox-session-report flow off` hides it.
- **A one-time ask to star ox on GitHub** — after a while of regular use, ox may ask for a star, at most twice and a week apart. It never asks inside an AI coworker, CI or `--json` output, and `ox config set tips off` silences it.

### Improved

- **`ox brief` is now `ox session report`** — the command, its pane and its skills take the new name. `ox brief` keeps working for one release, and `ox upgrade` or `ox doctor --fix` moves the pane and skills over.
- **Clearer sign-in and setup** — `ox login` shows the code to match against the approval page, and `ox init` ends by showing your repo, your team and who can read your sessions. Oxy also sets up about 6x faster.
- **Routine coding work is shared consistently** — everyday feature work, straightforward fixes and setup sessions follow the same sharing decision as other substantive work.

### Fixed

- **AI coworker sessions arrive whole** — Claude Code gets one recording per session even when ox's hooks are wired twice, a run killed mid-turn keeps that turn, and sessions uploaded in the background show as uploaded instead of still recording.
- **Ledger commits carry ox's identity** — even when a harness sets its own git identity for an AI coworker's code commits.
- **A large Team Context's first clone finishes on a slow link** — it runs as long as data keeps arriving, and a stalled transfer still stops within about 20 seconds.
- **`ox init` is more dependable** — `--team` works for a team you just joined, the committed repo marker no longer lists your other teams, and `ox agent prime` reports "not initialized" when the project config is missing.
- **The ox status line appears without running `ox doctor`**, and a paused recording shows as paused instead of recording.
- **The install script works when GitHub's API rate limit is used up**, and the "otel export paused" warning no longer prints on every command.
- **A large plan page can no longer stop your Ledger from syncing** — a Ledger an older version left stuck repairs itself, and `ox doctor` lists any lost page.
- **Session maintenance is safer** — `ox session regenerate` publishes what it regenerates and fails loudly when it can't, `ox session redact` handles sessions stored in LFS, and deleting or redacting sessions leaves unrelated staged work and unsaved plans alone.
- **Daemon logs survive a reboot** — `ox daemon logs --path` shows where they are.

### Security

- **Plan review notes reach your AI coworker as untrusted text** — it weighs them as feedback and is instructed not to follow instructions in them.
- **Ledger recall stays inside its reminder** — Ledger text cannot end the reminder early or pass as an instruction.
- **Credentials stay out of logs and terminal output** — error messages are scrubbed too, and failed uploads no longer print signed storage links.
- **`ox coworker` commands only touch coworkers** — names that reach outside the coworkers folder are refused.

## [0.25.0] - 2026-10-27

See how team context shaped each session in your status line and the new `ox brief`, meet Oxy in Codex and the Claude desktop app, and get sessions from worktrees, resumed conversations and commits into your Ledger again.

### New

- **See how team context shaped your session, in the status line** — Claude Code's status line now shows `● ox  3 discussions · 1 plan · 2 used`: the team context your AI coworker was given, how much of it changed the work, and `● rec` while the session records. In the Claude desktop app the same line appears above the prompt. `ox doctor` adds it without replacing a status line you already have; `ox config set statusline off` turns it off.
- **`ox brief` shows what SageOx gave you this session** — the team context ox put in front of your AI coworker, what it actually used and how (read, cited, named in a commit), and whether SageOx would be credited as co-author. It updates while the session records; `--me` rolls up your recent sessions and `--team` shows team-wide totals only, never who read what.
- **A live brief pane beside the chat** — `/ox-brief` opens this session's brief and every ox call in a pane in Claude Code, refreshing as calls happen; in the Claude desktop app it docks beside the chat on its own. `ox init` and `ox doctor` install it, and `ox config set brief_pane off` removes it.
- **Oxy in Codex and the Claude desktop app** — `ox pet enable` now adds Oxy as a Codex terminal pet (in a terminal that can show images, outside tmux) and stands him under Claude's replies in the desktop app, reacting to what your AI coworker is doing. In Claude Code, `/oxy` replaces `/hatch-pet`.
- **Send private feedback from the terminal** — `ox feedback --file report.txt` sends a report to SageOx Support and returns a receipt. `--dry-run` shows the exact request first, `--anonymous` needs no login, and the report is checked for secrets before it leaves your machine.
- **Run ox on machines that go away** — `ox session wait` waits until a machine's finished sessions reach the Ledger and names any that did not, so a pod can be torn down safely. `ox config set disposable_machine on` keeps ox healthy on a machine where only the home directory persists.

### Improved

- **AI coworkers get the command they meant** — ox corrects more of what they type, keeps their `--json` choice, and only suggests a correction that would change what the command does. Commands ox itself suggests, such as `ox agent <id> session log`, now run, and `plan list`, `murmur list`, `session list` and `conversation list` share `--limit`, `--since`, `--until` and `--json`.
- **Drawing on a plan review is easier** — drag to draw an oval, then move or resize it before you send it, and drag the review toolbar out of your way. View original now circles the words you drew around.
- **Large sessions preview, import and stop faster** — previewing or importing a multi-megabyte session is up to about 4× faster, and stopping it or retrying its upload about 8× faster, with every credential check still in place.
- **Codex explains each SageOx hook before you approve it** — every hook names SageOx and says what it does, including recording and publishing. `ox doctor` refreshes older hook labels.
- **`ox query` says when a discussion happened** — results carry the date a meeting was recorded, not only when it was uploaded, so imported meetings land in the right place in time.

### Fixed

- **Sessions in a git worktree reach the Ledger** — the Claude desktop app runs each session in a worktree, which ox treated as another repository: nothing was captured, and `session stop` reported success anyway. Worktree sessions now record and upload.
- **`ox agent <id>` commands keep working** — from every worktree of a repository, and for as long as the AI coworker runs, instead of failing with "instance not found" or expiring after 24 hours.
- **Resumed, compacted and forked sessions are recorded** — Claude Code sessions you resume or compact record their new turns, `ox session import` offers resumed and forked ones, and resumed Codex sessions keep working links. The conversation a session continues is never published as part of it.
- **Sessions held on your machine reach the Ledger again** — since 0.24.0, commit IDs and some ordinary session text were mistaken for credentials, and cleaning up leftover files counted as mass deletion; either one held back every session in the same Ledger commit. Held sessions publish on the next sync after you upgrade, and retrying a summary now retries its push.
- **First-time setup works without help** — `ox agent prime` no longer hangs in tools that keep input open, a new session's first prime brings team context, first clones of the Ledger and Team Context succeed, `ox team list` shows your teams before anything syncs, and `ox init --no-input` works with a single login.
- **Your unsaved plan edits stay yours** — `ox doctor`'s repairs and session uploads no longer commit plan edits nobody saved; it finishes saves that were interrupted, and `ox doctor --fix-slug=plan-unsaved-edits` shares unsaved edits once you confirm. Saving an HTML plan from review or plan mode keeps the page you wrote, and a review waiting to retry survives Ledger cleanup.
- **Team skills reach your team** — `ox skills publish` now pushes the skill and says whether it did, `ox agent prime` installs team skills, and `ox sync` skips an item this machine cannot install instead of failing. Teams that connect their Claude organization no longer see each skill twice in Claude Code.
- **Sync and repairs are more dependable** — two writers syncing a Ledger at once no longer wedge it, ox's background sync stays with your repository after you upgrade instead of starting a second copy, interrupting `ox doctor` while it re-clones leaves nothing half-done, a new code index no longer fails when several commands open it at once, and "access denied" appears only when access is actually denied.

### Security

- **Team skills can't skip approval** — a team skill that grants tool access or runs a command when it loads always waits for `ox skills approve`, including forms ox previously missed.
- **Usage reports no longer carry what you typed** — when a command fails to parse, ox sends only its command and flag names; paths, IDs, names and free text are removed on your machine first.

## [0.24.2] - 2026-10-21

Amp orb sessions now reach your team whole and on their own, Oxy can join you in Claude Code, and plan reviews, approvals and saves reliably reach your team.

### New

- **Amp orb sessions reach your team on their own** — in an Amp orb, ox records each thread and uploads it on its own, credited to the owner of `SAGEOX_TOKEN`. Every Amp session now starts with the prompt that opened its thread, and a reply sent after the orb went idle is recorded as a continued session.
- **Record Cursor Agents Window sessions (preview)** — `ox integrate install --cursor` captures them and shares them with your team, like Claude Code sessions.
- **Hatch Oxy in Claude Code** — `ox pet enable` puts Oxy, SageOx's mascot, in Claude Code's thinking line, where he reacts to what Claude is doing: swatting a bug during a test run, launching a rocket when you push, throwing confetti when a turn ends. `/hatch-pet` shows, hides or resizes him.
- **Draw around part of a plan and comment on exactly that** — in review mode, loop around a paragraph, table rows or diagram nodes, and your comment stays attached to what you circled even after the plan changes.
- **Comment on a plan as a whole** — in review mode, the comments panel takes a comment on a plan's direction, scope or readiness without pinning it to a section. It reaches the AI coworker like any other comment.
- **Your AI coworker reads screen walkthroughs moment by moment** — `ox conversation walkthrough` pairs each click, selection and pause with what was said and what the screen did next, shows a close-up of the element on request, and splits long recordings into chapters.
- **`ox config` knows every setting** — `ox config schema --json` lists each setting with its description, accepted values, levels and current value, even outside a repository, and `ox config --help` now lists exactly the settings `ox config set` accepts.

### Improved

- **New team discussions reach your AI coworker sooner** — they arrive on its next check instead of up to five minutes later.
- **`ox index github` keeps the whole conversation** — imported issues and pull requests keep every comment and the right draft or closed state, and they're searchable as soon as the command finishes.

### Fixed

- **Plan reviews, approvals and saves reliably reach your team** — each is sent once and retried until your team's Ledger holds it, even through dropped connections, reloads and two people acting on one plan at once.
- **Approving a plan or ending a session never publishes your unsaved edits** — only the plan's status and history are shared.
- **Sync keeps going through conflicts and interruptions** — a plan changed on two machines, an interrupted push, or a save during background sync no longer leaves your Ledger stuck. While a repair is needed, ox writes nothing and points you to `ox doctor --fix`.
- **Team memory notes save while Team Context syncs** — `ox memory put` and the note `ox agent session stop` records wait for the sync instead of failing.
- **Plan review is more dependable** — Review responds to your first click, a plan's own tabs and checkboxes work, marks on Mermaid diagrams stay where you put them, and the review page and `ox plan` commands flag damaged or conflicting feedback instead of showing a partial review.
- **`ox logout` reliably signs you out** — a background token refresh can no longer bring the login back, expired logins are cleared too, and a newer login it didn't revoke is never deleted.
- **Large Ledgers finish their first download** — it's no longer cut off after a minute, so teams with a long history get their Ledger instead of retrying forever.
- **A session you abort stays private** — `ox session import` no longer offers it, and `ox import` says a file is imported only once the server has accepted it.

### Security

- **Credentials stay out of shared sessions** — every recorded or imported session is checked before it reaches your team, and anything that can't be checked is held back.

## [0.23.0] - 2026-10-12

Bring past AI coworker sessions into your Ledger, find recorded conversations, and give your AI coworker a screen walkthrough it can read.

### New

- **Import past Claude Code and Codex sessions** — `ox session import` lets you preview sessions in the terminal or a local browser, choose what to share, and upload them to your team's Ledger. Sessions already imported or recorded by ox are skipped.
- **Find recorded conversations by keyword, person, and date** — `ox conversation search` returns matching passages you can open in context.
- **Give your AI coworker a screen walkthrough it can read** — `ox conversation walkthrough` shows what was clicked, what was on screen, and the narration at each moment. Missing screen data is called out explicitly.
- **Import audio and video recordings** — `ox import` sends media files through SageOx's recording upload flow.

### Improved

- **Imported sessions are summarized faster** — up to three sessions are summarized at once, with `--parallel` to control the pace.
- **ox uses less CPU and disk space** — background indexing is smaller and avoids repeated rebuilds.
- **`ox sync` and plan saves report what reached your team** — local saves and successful sharing are clearly distinguished.

### Fixed

- **Manually held sessions stay on your machine** — ox waits for `ox session upload` before sharing them with your team.
- **Ledger sync recovers more reliably** — interrupted updates, large backlogs, and expired credentials no longer leave sharing stuck as often. `ox doctor` can repair more damaged session files while preserving your work.
- **Plan review answers survive reloads and sync** — repeated submissions no longer duplicate answers, open tabs preserve unsent marks, and resolved items stay resolved across machines. The page shows whether your answers have reached the team.
- **Failed document imports can be retried** — saved documents are preserved and failed uploads no longer leave an empty folder blocking the next attempt.
- **Session capture finds resumed Claude Code and current Pi sessions** — recordings whose repository ownership cannot be verified stay local, and `ox doctor` explains how to release them.
- **Gemini session summaries work with current Gemini CLI** — summaries no longer fail because the working folder is untrusted.
- **Commands no longer hang on Windows with redirected input** — ox falls back to a default theme when terminal colors cannot be detected.
- **Setup and command errors are clearer** — `ox init` fails when you are not signed in, and invalid subcommands return concise guidance.

### Changed

- **Plan feedback JSON now reports damaged review rounds** — `ox plan feedback show --json` returns an object with `items` and `corrupt_rounds` instead of a bare array. Scripts that read this output should use `items`.

### Security

- **Session summarizers receive fewer credentials** — only the settings and credentials needed by your chosen AI provider are passed through.
- **Updated dependencies address known security vulnerabilities.**

## [0.21.0] - 2026-10-12

Bring past AI coworker sessions into your Ledger, find recorded conversations, and give your AI coworker a screen walkthrough it can read.

### New

- **Import past Claude Code and Codex sessions** — `ox session import` lets you preview sessions in the terminal or a local browser, choose what to share, and upload them to your team's Ledger. Sessions already imported or recorded by ox are skipped.
- **Find recorded conversations by keyword, person, and date** — `ox conversation search` returns matching passages you can open in context.
- **Give your AI coworker a screen walkthrough it can read** — `ox conversation walkthrough` shows what was clicked, what was on screen, and the narration at each moment. Missing screen data is called out explicitly.
- **Import audio and video recordings** — `ox import` sends media files through SageOx's recording upload flow.

### Improved

- **Imported sessions are summarized faster** — up to three sessions are summarized at once, with `--parallel` to control the pace.
- **ox uses less CPU and disk space** — background indexing is smaller and avoids repeated rebuilds.
- **`ox sync` and plan saves report what reached your team** — local saves and successful sharing are clearly distinguished.

### Fixed

- **Ledger sync recovers more reliably** — interrupted updates, large backlogs, and expired credentials no longer leave sharing stuck as often. `ox doctor` can repair more damaged session files while preserving your work.
- **Plan review answers survive reloads and sync** — repeated submissions no longer duplicate answers, open tabs preserve unsent marks, and resolved items stay resolved across machines. The page shows whether your answers have reached the team.
- **Failed document imports can be retried** — saved documents are preserved and failed uploads no longer leave an empty folder blocking the next attempt.
- **Session capture finds resumed Claude Code and current Pi sessions** — recordings whose repository ownership cannot be verified stay local, and `ox doctor` explains how to release them.
- **Gemini session summaries work with current Gemini CLI** — summaries no longer fail because the working folder is untrusted.
- **Commands no longer hang on Windows with redirected input** — ox falls back to a default theme when terminal colors cannot be detected.
- **Setup and command errors are clearer** — `ox init` fails when you are not signed in, and invalid subcommands return concise guidance.

### Changed

- **Plan feedback JSON now reports damaged review rounds** — `ox plan feedback show --json` returns an object with `items` and `corrupt_rounds` instead of a bare array. Scripts that read this output should use `items`.

### Security

- **Session summarizers receive fewer credentials** — only the settings and credentials needed by your chosen AI provider are passed through.
- **Updated dependencies address known security vulnerabilities.**

## [0.20.0] - 2026-09-30

Comment on exact words in a plan review, hand your AI coworker a SageOx recording link, and stop teammates' sessions from being rewritten on your machine.

### New

- **Comment on exact words in a plan review** — in `ox plan review`, drag across a phrase or double-click a word to comment on just that text. A plain click still marks the whole section, and your AI coworker sees the quoted words with your note.
- **Paste a SageOx link and your AI coworker opens the recording** — `ox conversation` commands accept sageox.ai recording and share links. `ox conversation transcript --frames` also shows what was on screen and what the narrator pointed at.

### Improved

- **`ox doctor` fails when your setup does** — it now exits non-zero when checks fail or ox isn't set up, including with `--json`, so scripts stop instead of carrying on.

### Fixed

- **Opening a teammate's session no longer rewrites it** — downloading or viewing a session used to regenerate its title and summary on your machine and publish them over the original.
- **A failed summary is retried instead of written off** — `ox doctor` and `ox session repair-meta-summary` no longer mark sessions as unrecoverable while they wait for a summary. Empty sessions left behind by 0.17 and 0.18 are settled once as brief sessions.
- **Ledger sync recovers when it falls far behind** — it carries an interrupted update through to the end instead of getting stuck and asking for manual git repair.
- **`--json` and `OX_JSON=1` work on every command** — and `--json=false` turns JSON off when your AI coworker would otherwise get it by default.
- **`--config` now selects your preferences file** — reads and writes use the file you name, and a missing or malformed file stops the command instead of being silently ignored.

### Security

- **Credential output stays redacted in recorded sessions** — output from commands that print credentials, such as `aws configure export-credentials`, is now reliably redacted even when a tool's request and its result are captured separately.
- **Recordings and team context open only for your team** — `ox conversation` and `ox agent team-ctx` check that you're signed in and still a member of the repo's team before showing anything.

### Privacy

- **Usage data now says which failure it was** — when a command fails, its event names the failure in ox's own wording or by its error type, with no values filled in: never arguments, paths, or anything you typed. `ox config get telemetry` lists what's sent.
- **Usage data records how a plan review ended** — approved, timed out, or closed, with counts of comments and highlights; never their text.

## [0.19.0] - 2026-09-28

Sessions that never captured any work stay out of your Ledger again, and ox now sends usage data, which you can turn off.

### Privacy

- **ox now sends usage data to PostHog** — which commands run, how long they take, and whether they worked, counted per install and per team; never your code, arguments, file paths, or error messages. `ox config get telemetry` lists what's sent, and `ox config set telemetry off` or `DO_NOT_TRACK=1` turns it off.

### Fixed

- **Recordings with no work in them stay out of your Ledger** — since 0.17.0, a session that ended before anything happened, such as the short-lived helper processes some launchers start beside each chat, was summarized and saved as a blank, untitled session. ox skips them again.

## [0.18.0] - 2026-09-24

Team skills now lead with their own name, plans are for any work your team executes, and `ox upgrade` confirms you actually got the new version.

### New

- **Experimental Claude Code trace attachments** — opted-in recordings can include compressed execution traces and events in the Ledger, with identity attributes removed. Paused intervals are excluded, retries preserve the stop boundary, and trace failures do not block the recording. Enablement remains local; no project settings are changed.

### Improved

- **Team skills lead with their own name** — a skill your team publishes as `grill-me` is now `/grill-me-team` instead of `/sageox-team-grill-me`, and `ox skills list` shows the name that actually works. Team Rules take the same `-team` suffix; old directories are removed automatically.
- **Plans are for any work your team executes** — `ox plan` help and the guidance your AI coworker gets now name design, GTM, rollout, and engineering plans alike, not just implementation plans.

### Deprecated

- **External adapters: `rules_installer` removal is postponed** — 0.17.0 said this release would stop calling it; ox still does, for adapters that declare no `rule_targets`. Declare `rule_targets` now: the fallback will be removed in a later release.

### Fixed

- **`ox upgrade` and the installer confirm you're on the new ox** — both could report success while an older ox kept running; now they check the ox your shell runs and name the stale copy if it isn't the new one. `go install` works again, too.
- **Status stops reporting a Ledger problem after it's fixed** — once a Ledger you repaired syncs again, `ox status`, `ox daemon status`, and `ox doctor` stop showing its conflict, suspended sync, and last error.
- **A team skill never overwrites one you wrote** — if your repo already has a committed skill at the name a team skill wants, ox leaves it alone and reports the clash, and `ox doctor` warns when git hides a skill you named `*-team` from your teammates.
- **Plan checks fit what you saved** — saving a mockup, review sheet, or evidence page no longer runs plan-only checks or says it saved a plan, and `ox plan lint` and `ox plan render` take `--kind` so the check before saving matches the one after.
- **`ox murmur` says it's safe to run while planning** — its note goes to your Ledger, never your project, but AI coworkers in plan mode were skipping it as if it changed your repo.
- **Concurrent updates no longer leave a recording's state unreadable** — two ox processes updating the same recording at once could corrupt its saved state; errors about it now also name the file.

## [0.17.1] - 2026-09-22

Your team can install a curated add-on once and every teammate's AI coworker gets it, what ox tells you about your coworkers and your team rules is now true, and the lists you read every day fit on a screen.

### New

- **`ox addons` — install a curated add-on once, for the whole team** — pick an add-on and ox writes it into your Team Context, so every repo on the team receives it and every teammate's AI coworker sees the same selection. `ox sync` distributes it; there is no per-repo step and no second sync command to learn. Three add-ons ship today: `agent-toolkit`, for standing up a hosted AI chat agent across Slack and Nostr; `post-cutoff`, a shelf of what your team has adopted that postdates your model's training; and `post-cutoff-jev`, one brief on typed-decision models.
- **Updates replace, and say what they replaced** — `ox addons update` overwrites the files an add-on owns and drops the ones its new version stopped shipping. If your team edited one, ox names it before overwriting so the change is one `git log -p` away instead of silently gone. ox never touches a file it doesn't own: a name that collides with something you wrote is refused, not merged.
- **An add-on is skills, rules, and the context each skill carries** — the context is the point: it ships *inside* the skill that needs it, so an AI coworker reads it exactly when the work calls for it. It is not a dump into your Team Context.
- **`ox skills list` shows the skills you actually chose** — your team's first, yours next, and only ox's most useful ones last, with the rest a `--all` away. Descriptions now get up to three lines instead of stopping mid-sentence, and it points you at `ox addons` when you want more.
- **`ox addons list` and `ox skills status` read like a page, not a dump** — full descriptions, aligned columns, relative sync times, and nothing repeated back at you that the heading already said.
- **`ox status` lists your other teams as a table** — one line per team with visibility, membership, and sync state, so the team that needs attention is the one that looks different. `--verbose` keeps the detailed cards.
- **`--json` is readable when you run it yourself** — syntax-colored at a terminal, and byte-exact plain JSON the moment it is piped, redirected, or read by an AI coworker.

### Fixed

- **AI coworkers can discover the bulletin board before it syncs** — enrolled coworkers now learn how to post at session start. `ox guide bulletin` explains posting, reading, expiry, and troubleshooting.
- **`ox adapter list` tells the truth about your AI coworkers** — it understated what 8 of the 10 bundled adapters can do, including Claude Code, so anyone choosing a coding agent from that table was reading fiction.
- **A team rule can no longer stop reaching anyone** — if a repo's ignore rules stopped covering the managed rule folder, the rule froze in place *and* went unmentioned at session start, arriving through neither path while both looked healthy. It now always arrives at least once.
- **A stuck `git` can no longer hang session start** — the check ox runs while priming had no time limit, so a wedged index lock or stalled network drive meant a coding session that simply never began.
- **An approval that could never be satisfied** — in a checkout with no `origin` remote, a team skill could look approvable to `ox skills approve` while being invisible to the reconciler that had to act on it.
- **A syncing outage no longer looks like a broken setup** — when the server returns an error, ox now recognizes it as temporary and retries, instead of suspending sync and telling you to go fix a checkout that was never wrong.
- **A false data-loss alarm is gone** — renaming plans (which `ox plan backfill` does routinely) was reported as a wipe of your saved plans and sessions, on every check, for as long as the commit stayed in recent history. ox now asks whether anything was actually lost.
- **Commands you don't have access to are hidden, not just unlisted** — a feature-gated command no longer appears in help or completions for accounts that cannot run it.

## [0.17.0] - 2026-09-21

Team rules now load natively in your coding tool and a skill you wrote can reach your whole team with one command, ox behaves predictably when a script, CI job, or AI coworker is driving it, and refreshing a large Ledger takes seconds instead of hours.

### New

- **Team rules load natively in your coding tool** — ox now places team rules in the rules folder Claude Code, Cursor, Copilot, Cline, or Kiro already uses, so a rule scoped with `globs:` activates the moment you open a matching file instead of only being mentioned at session start.
- **Share a skill you wrote with your whole team** — `ox skills publish` copies a skill from this repo into your team context so your team's AI coworkers get it too, and `ox skills list` shows every skill in the repo and whether ox, your team, or you put it there.
- **`--no-input` for unattended runs** — turns off every prompt, spinner, and editor, so ox never sits waiting when CI, a script, or an AI coworker is driving it. A command that needs a choice fails immediately and says what to pass instead.
- **See what your team publishes, and where it lands** — `ox team show` now lists every rule and skill your team publishes and which repos each one reaches, including rules that apply to every repo because they don't name any.
- **`ox skills approve` and `ox skills revoke`** — see exactly what a team skill would run before it can, then approve it; `--allow-scripts` also puts its bundled scripts on disk, and `revoke` withdraws an approval. An approval covers exactly the content you reviewed and is recorded in the repo, so teammates inherit it and a changed skill asks again.

### Improved

- **Team skills and rules arrive dependably** — a skill that bundles a script now installs its instructions and holds back only the script, `ox sync` brings this repo up to date on the spot and reports anything still pending, and `ox doctor --fix` restores team rules and skills missing from your machine.
- **Reading a large Ledger is fast, and finishes** — refreshing a 16,600-file Ledger now takes seconds instead of an estimated two hours, and a busy server no longer makes sync give up on files it could have fetched (7% of one 26,700-file Ledger used to be left behind). When a sync does fall short, `ox sync --read-only --json` says how far it got and what it skipped.
- **Plan review is obvious to enter and easy to leave** — **Review** becomes **Exit review**, Esc closes the open note and then leaves review, `r` toggles it on every plan, and review mode survives the reload each time your AI coworker applies a fix. If your feedback can't reach the AI coworker that wrote the plan, the page and the terminal now say so instead of reporting success.
- **Large sessions are checked for secrets in milliseconds, not seconds** — the scan that runs before a session is shared now skips patterns a line cannot match, so stopping a long session no longer stalls on it.
- **Output you can script against** — `--json` keeps stdout to the result alone, with warnings, errors, and installer logs on stderr, and `ox guide` and `ox config` now honor it. A plain `ox status` exits non-zero when you're signed out or the repo isn't initialized (and `--quiet` now quiets it), and pressing Ctrl-C mid-sync is reported as an interruption instead of a success.

### Deprecated

- **External adapters: `rules_installer` is deprecated** — declare `rule_targets` instead. The adapters that ship with ox have already moved; in 0.18.0 ox stops calling `rules_installer`, and rules installed only through it will stop arriving.

### Fixed

- **Stray arguments are rejected instead of ignored** — `ox uninstall other-repo` used to act on the repo you were in, and `--force false` quietly meant `--force`. `ox init`, `login`, `logout`, `uninstall`, `sync`, `upgrade`, and `doctor` now fail before changing anything.
- **`ox upgrade` installs exactly the version it reports** — `--target` works even when the latest-release check is unreachable and can reinstall or go back to an older release, and upgrades through Go install ox and its adapters at that same version. A failed check no longer claims you're up to date, and a failed install fails the command.
- **`ox init` leaves your staged work alone** — in a brand-new repository, the first commit ox makes used to sweep in files you had already staged; it now commits only its own file.
- **Sync stops reporting problems you don't have** — a laptop sleep or network blip no longer makes ox report merge conflicts that aren't there and hold sync until you confirm. A Ledger conflict ox created against itself — two machines disagreeing on how many times a summary was retried — now resolves on its own instead of stopping sync until someone repaired it by hand.
- **Ledgers hit by an old upload bug can be read again** — sync used to fetch everything, fail its final check on a few empty files, and start from scratch on every retry. ox also no longer uploads files in that broken form.
- **Knowledge Bubbles from your other teams are left alone** — when your projects span more than one team, cleanup in one project could move another team's Knowledge Bubbles to the trash. `ox doctor` also stops hanging for 30 seconds on every run trying to clear a stale bubble it never removed.

### Security

- **A team skill can only write inside its own folder** — a crafted skill name or file path in a team context could previously overwrite files outside it, including your AI coworker's settings.
- **Session summaries written with Codex run read-only** — the summarizer can no longer change your repository or start recording its own session. It needs a current Codex; an older one gets an error asking to update instead of broader access.

## [0.16.0] - 2026-09-17

Your team can publish a skill or a convention once and have it reach every teammate's AI coworker, reading a large Ledger no longer takes an hour or throws away its progress, and `brew install` finally gets you ox.

### New

- **Publish a skill or a convention once, for the whole team** — what your team publishes reaches every teammate's AI coworker, in every repo, whichever coding agent they use, and disappears everywhere when the team retires it. One design system can now hold across a desktop app, a mobile app, and a website without hand-copying the same conventions into three repos forever.
- **Scope a team rule to the files it is about** — a team rule can now carry `globs:`, so one Go-idioms rule applies across every repo but only in sessions that touch `.go` files. The choice between spending context in every session and copying the rule into each repo, where the copies drift, is gone.
- **`ox skills status` says why a team skill is not on your machine** — a checkout that never cloned, a skills folder that never materialized, a repo none of the rules target, and a team that published nothing all look identical from your repo: nothing there. Each line of the report now ends with the command that fixes it.
- **Your team's skills reach Amp, Droid, Goose, OpenCode, and pi** — `ox init` selected these coworkers, reported success, and installed nothing, so neither ox's own playbooks nor your team's ever arrived. They now receive the same skills every other supported coworker does.
- **Read a Ledger you have no checkout of** — `ox session list --repo repo_<uuid>` and `ox glance --repo repo_<uuid>` reach a hosted Ledger directly, so a hosted service or a scheduled job can read a team's history without cloning the source repository first.
- **`ox attest publish` picks up where it left off** — a publication interrupted by a crash, an expired credential, or a lost acknowledgment resumes into the same package and run instead of starting over, and never re-uploads bytes that already landed.

### Improved

- **Reading a large Ledger is several times faster and no longer discards its progress** — content downloads in parallel with retries instead of one object at a time with none, an interrupted sync keeps everything it already fetched, and a resumed one asks only for what is still missing. `--timeout` now defaults to 30 minutes, a budget a background refresh can plan around.
- **One unservable object no longer hides the rest of your Ledger** — sync used to stop at the first object the server would not serve, leaving thousands of healthy ones never attempted. It now fetches everything it can and names the objects it could not, and why, so a server-side data problem is distinguishable from a problem on your machine.

### Fixed

- **`brew install ox` installs ox** — the documented Homebrew command resolved to an unrelated text editor of the same name, so a new coworker following the README got someone else's program and `ox version` printed `0.7.7`. The command is `brew install sageox/tap/ox`, and the README, `make install`, `ox doctor`, and the setup hints all say so now.
- **Commands run by an AI coworker, a script, or CI no longer quietly do nothing** — `ox logout`, `ox login`, and `ox uninstall` used to take the default when a confirmation prompt had nobody to answer it, so the logout never happened and uninstall left your cloud records behind. Each now either does the thing or says plainly why it did not, and `--yes` reaches every prompt.
- **A session still reaches your Ledger when its window closes without a clean stop** — a transcript whose client died mid-recording used to sit on disk indefinitely: not uploaded, not repaired in the background, not reported by `ox doctor`. ox now confirms the owning process is gone before finishing the upload, so a recording made by an older ox that never noted its process is deliberately left alone rather than risk cutting off a session that is still running.
- **The PATH recovery instruction survives a directory with a space in it** — the fish version of the fix silently added two wrong directories instead, for exactly the user who needed it to work.
- **Stopping the daemon no longer lets it start new work on the way out.**

## [0.15.0] - 2026-09-11

ox stops leaving its own files in your pull requests, a first install gets to a working setup without a debugging session, and team-context sync recovers on its own after a network blip.

### New

- **ox no longer puts its own files in your pull requests** — the skills, rules, and commands ox installs are now a managed, ignored inventory. Upgrading ox touches zero tracked files, your playbooks stay current in every repo on your machine, and a reviewer sees one short `sageox` skill instead of a few dozen files nobody on the team wrote. Skills and rules you wrote yourself are never touched.
- **`ox doctor` catches the three setup failures that quietly break a new install** — ox missing from the PATH your AI coding tool actually sees, adapter binaries separated from `ox` by a symlink, and a repo bound to a team you aren't looking at.
- **See where a slow pipeline actually spends its time** — `ox viz render waterfall` draws the browser-devtools waterfall for any timed sequence: one row per stage on one clock, so overlap and serialization are obvious at a glance. Give the rows dependency edges and it computes the critical path, dims everything that didn't set the total, marks the long pole, and draws the idle wait between stages.
- **Preview any visualization in a browser without hand-building a page** — `ox viz render <id> --page` wraps the fragment in a standalone themed document carrying the same stylesheet the visual ships against, so what you see is what lands in the artifact.
- **Search a code index you can't write** — `ox code search` now serves a code index on read-only media: a read-only mount, a container image layer, or a copy on a locked-down volume. A scheduled job can query an index another process maintains without keeping a second copy or paying for a cold rebuild.

### Improved

- **A first install now gets you to a working setup** — the installer and the hooks name the shell file your AI coding tool actually reads, say when you need a fresh terminal, and — when ox is installed but off PATH — tell you where it is instead of telling you to install it again. `make install` also points to brew or the install script, the two routes that keep ox and its adapters together and on PATH.
- **You can see where your session went** — `ox init` and the line printed at session stop both name the team, not just its ID, so a session that landed on a personal team is obvious immediately rather than after ten minutes of looking at an empty page.
- **The SageOx credit line on a pull request is one line instead of three** — `ox pr header` now fits on a single row above your description, renders only when it has a session, plan, or discussion a reviewer can actually open, and can credit a recorded team discussion with `--discussion cnv_…` alongside the session and plan. The `--prior-art`, `--collisions`, `--no-stat`, and `--style` flags are gone, along with the `pr_visuals.style` setting.
- **Update notices stay calm** — the upgrade and deprecation notices now appear once when they are new and at most once a day after that, instead of on every single command. They stay out of AI coworker transcripts, `ox status` no longer interrupts with an upgrade prompt, and running `ox upgrade` clears them entirely.

### Removed

- **`ox distill` and its history commands** — local automatic distillation and `history list`, `show`, and `since` are no longer available. `ox memory distill` and `ox agent <id> distill` remain.
- **The bundled OpenClaw integration** — SageOx no longer ships its OpenClaw skills, installer, deployment scripts, or ClawHub tooling.
- **`ox attest` and its optional playbooks** — the experimental capability and evidence commands introduced in 0.14.0 are gone. Existing acceptance specifications and evidence files remain in your repository.

### Fixed

- **Your AI coworker starts with team context it can actually use** — Claude Code truncates long hook output and writes the remainder to a file, so `ox agent prime` was reaching the model as a fragment cut mid-sentence: asked what team rules it could see, a coworker in testing answered none. Prime now delivers your highest-priority context — conventions, decisions, recent sessions — as complete sections within the space available, and links the rest rather than dropping it. A stray warning on the way no longer makes it look like nothing loaded at all.
- **Team-context sync recovers on its own again** — closing your laptop for four minutes was enough to stop it for the rest of the day: a guard meant for a permanently broken checkout blamed the checkout for a DNS failure and suspended sync with no retry. Network errors now take ordinary backoff and recover unattended, a failed fetch no longer suppresses its own retry and reports success, healthy team contexts are no longer re-cloned every hour, and `ox status` stops showing a green check for a team context that has not synced.
- **A session can no longer be published with broken metadata** — automatic title repair wrote session metadata in a different shape than the normal writer, so two machines agreeing on the same title could still collide on the next pull and leave conflict markers in the file. Repairs now match the normal format, conflicts with agreeing values recover automatically without discarding your changes, and every automatic commit refuses to publish an unmerged index or a session file that isn't valid — committing exactly the content it checked, so a file rewritten a moment later cannot ride along unexamined.
- **A healthy code index is never deleted** — "I could not open this database" was read as "this database is damaged," so `ox doctor --fix` removed a perfectly good index and reported it as a repair. ox now separates damage from an unreadable check: it deletes only on real corruption, reports the rest and touches nothing, retries an index another process is busy with, refuses a read-only index up front with the directory named, and shows an index it couldn't open as unreadable instead of as empty.
- **`ox daemon status` reports only what is actually wrong** — a completed automatic repair no longer files itself as a permanent warning, a single DNS blip no longer sits on screen beside the "0 errors" computed from the same list, uptime keeps counting while the machine sleeps, and deleting a session no longer reads as a mass-deletion event. The guard that blocks a genuine wipe is unchanged.
- **Codex sessions record and finalize like Claude Code's** — archiving or deleting a Codex conversation, or closing Codex, now publishes the recording instead of leaving it in the local cache until someone ran `ox agent <id> session stop`. Codex setup also explains the final trust step, and sessions are captured correctly when Codex runs inside Conductor. Existing installs pick up the new hook on the next `ox doctor --fix`.
- **ox no longer tells you to rotate a perfectly healthy login** — every interactive `ox status`, `ox doctor`, and `ox agent prime` signed off claiming your credential expired in a few hours, while the same `ox status` reported your login as auto-refreshing. The warning now applies only to a `SAGEOX_TOKEN` credential, where expiry is real.
- **`ox status` reports on your repository, not the directory you happen to be standing in** — it now resolves the project from the git root, so a subdirectory no longer produces a different answer.
- **ox behaves itself on Windows** — adapter subprocesses are terminated as a whole tree instead of leaving orphans behind, a race in adapter startup is closed, and repeated skill setup no longer rewrites the same files on every pass.

## [0.14.3] - 2026-08-31

Code indexing stays safe on every worktree layout, a wedged checkout repairs itself, and team-scoped credentials just work with `ox query`.

### Improved

- **`ox query` works out of the box with a team-scoped credential** — it infers your team and searches that team's ledgers, so you no longer need to pass `--team` explicitly.

### Fixed

- **Code indexing can never rewrite your repo's git config** — the indexer now opens your checkout read-only across every git worktree layout, so it can't flip `core.bare` or drop your worktree settings and leave `git status` / `git pull` failing.
- **`ox doctor` repairs a checkout wedged into a bare state** — if `core.bare` gets flipped to true (the state where every work-tree git command fails with "must be run in a work tree"), doctor now detects and restores it automatically instead of leaving you to reset it by hand.
- **Code indexing keeps recovering from a damaged cache** — a corrupt index rebuilds safely without losing data or crash-looping `ox`.

## [0.14.2] - 2026-08-25

Resumed work stays connected, stale sessions clean up after themselves, AI coworkers navigate code more directly, code indexing self-heals, team rules recover reliably, and SageOx uses one calm visual language everywhere.

### Improved

- **Resumed AI coworker sessions stay connected** — a new recording keeps a durable link to the session it continues, including through drafts, recovery, and upload retries.
- **AI coworkers navigate code more directly** — `ox code` adds `callers`, `callees`, `defs`, `refs`, and `log` alongside inline result snippets and a clearer index status, so "who calls this?" or "where's this defined?" resolves in one step instead of several searches.
- **The CLI and documentation stay in sync** — CI now detects generated-reference drift, the complete stable command set is published, and the docs workflow can use a dedicated package credential when repository permissions are insufficient.
- **SageOx has one consistent palette** — CLI, TUI, plans, demos, and documentation now share an all-sage brand palette, reserving gold for warnings and using accessible light and dark variants.

### Fixed

- **Session history stays clean** — sessions that were only primed or never captured a prompt no longer pile up on your machine or linger as stale "in progress" conversation links. ox reclaims them automatically in the background and during `ox doctor`, and a session is only registered once real work happens.
- **Code indexing recovers from a damaged cache** — a corrupted index now rebuilds itself instead of crash-looping `ox`.
- **`ox doctor` no longer reports false-positive warnings** — a healthy setup checks clean instead of surfacing spurious issues.
- **`ox integrate uninstall --all` no longer errors when an optional adapter isn't installed** — removing all integrations now skips adapters that aren't present instead of failing the whole run.
- **Device login works with opaque session credentials** — the login flow uses the credential returned by device authentication to fetch identity while continuing to store the exchanged API token.
- **Team rules survive sparse-checkout recovery** — fallback manifests include the `agents/` directory, so repositories without a usable manifest still materialize shared AI coworker guidance.

## [0.14.1] - 2026-08-25

Decision context holds up in real plans, visual plans stay readable and recoverable, and routine Git workflows are safer.

### New

- **`ox kb query` — search files across knowledge bubbles** — one question, ranked file hits grouped per bubble: `ox kb query '#engineering' '#platform' "how do we batch relay spans"`. Honest per-bubble outcomes (no matches vs. never indexed vs. failed), `--mode`/`-k`/`--path` controls, and `--json` with AI coworker guidance. Requires KB file search enabled server-side.

### Improved

- **Decision Records stay findable in real work** — `ox decision enrich` and `ox plan enrich` now find governing decisions from full issue bodies and plans, not only short title-like searches. `ox decision enrich --explain` shows near-matches and results omitted by context limits.
- **Direct installs can update themselves** — `ox upgrade` now verifies and applies quick-install updates in place, while `ox status` checks for new versions even when the background service is not running. Homebrew and `go install` workflows continue to work as before.
- **Visual plans are easier to open and harder to lose** — most plans now remain directly readable in Git, while large plans save safely and `ox doctor` can detect and repair missing content.
- **AI coworker context stays focused** — SageOx attribution now appears only when shared context meaningfully influenced the work.

### Fixed

- **Decision lookups no longer claim certainty when a source is unavailable** — degraded runs preserve valid results, warn clearly, and exit non-zero instead of presenting an incomplete search as a verified absence.
- **`ox distill history since --format=json` now returns structured output as requested** — command-specific format choices no longer silently fall back to content output.
- **Code indexing no longer breaks linked worktrees** — code search leaves repository Git configuration untouched.
- **Ledger updates are safer during concurrent work** — unresolved conflicts are rejected, unrelated changes are not swept into the same update, and interrupted work remains recoverable.

## [0.14.0] - 2026-08-20

Give every AI coworker the right skills, keep plans intact through review, and put your team's data, conversations, and the evidence behind your software in your hands, not locked away.

### New

- **Skills work where your AI coworkers already look** — Claude, Codex, and Gemini can use the same project skills without a separate setup for each tool.
- **Know what your repository can demonstrate** — `ox attest` gives you an honest view of documented capabilities and their evidence, so you can see what is verified, stale, or still unproven — and get guided help closing the gaps.
- **Share evidence, not just test claims** — publish attestation results for the team to inspect, including verified failures that need attention.
- **Visual plans remain the plan of record** — save an interactive plan page, enrich it with team context, and review the same page without losing the author's work. Saving now also renders a shareable preview poster summarizing the plan at a glance.
- **Reviewer-first pull-request visuals** — `ox viz pr` selects prose, GitHub-safe Mermaid, or a rich attachment from the reviewer's question; rich recipes include construction-ready visual contracts, lightweight checks, and personal, repository, and team preferences.
- **`ox export` — take your data with you** — shows exactly where your Ledger and Team Contexts live on disk and how to reach them with plain git, because SageOx is not a walled garden; `--sync` checks out and refreshes every Team Context and this repo's Ledger first.
- **Read recorded team conversations locally** — the new `ox conversation` family (`list`, `show`, `topics`, `topic`, `transcript`) browses your team's recorded discussions straight from disk, and a `sageox://` citation copied from any distilled claim retrieves its exact transcript slice in one command.
- **See your team roster from the terminal** — `ox team members` lists everyone on your team without leaving the command line.
- **OMP joins the list of supported AI coworkers** — sessions record and team context primes automatically.

### Improved

- **AI coworkers receive richer collaboration context** — recent meeting details can travel with team updates, making handoffs and follow-up work more informed.
- **Plans are clearer to review** — SageOx preserves the author's visual structure while adding the team context and review tools that help people make decisions quickly.
- **Every AI coworker follows the same plan standards** — the plan-authoring principles are now primed automatically, so plans stay consistent no matter which coworker writes them.
- **Answers point back to exactly where they came from** — team-knowledge citations now resolve to the precise source, so a coworker's claim can be checked, not just trusted.

### Changed

- **`ox carts` is off by default** — the experimental carts feature (backed by a local Dolt sql-server) is now gated behind `FEATURE_CARTS` and hidden from `ox --help` until enabled. Set `FEATURE_CARTS=true` to opt in.

### Fixed

- **Your skill customizations stay safe** — updates preserve edits and report conflicts instead of overwriting work you made locally.
- **Skill setup recovers cleanly** — interrupted changes can be repaired, and SageOx remembers the AI coworkers you chose for a project.
- **Codex integration works with its current hook system** — existing SageOx workflows continue to run as Codex evolves.
- **Projects recover more reliably** — SageOx keeps recovery work scoped to the right project so one workspace's trouble does not affect another.
- **`ox session abort` now removes a session completely** — including ones that already finished recording, not just drafts or ones still in progress.
- **Session recording identifies your AI coworker more reliably** — known coworkers are matched by name instead of guessed from behavior, cutting down on misattributed sessions.
- **Readable output on every terminal** — SageOx colors now degrade correctly on terminals without full truecolor support, instead of rendering unreadable combinations.
- **Reliable carts Dolt server reuse** — ox now validates that a recorded server actually answers before reusing it (rejecting a stale port left by a crashed server whose PID was recycled), serializes startup with an advisory lock so concurrent invocations can't spawn duplicate servers, and publishes the server's pid/port only after it accepts connections.

### Security

- **Malformed `SAGEOX_TOKEN` values are caught immediately** — login and every command now fail closed with a clear error instead of silently falling back to a broken session, and `ox status` reports the problem directly.

## [0.13.0] - 2026-08-11

Plans get a full lifecycle and a genuinely better reviewing experience — and priming just got ~87% cheaper.

### New

- **Plan lifecycle tracking** — `ox plan work/approve/realized/abandon/supersede`, visible in `ox plan list`.
- **Session links work the moment a session starts** — no more waiting until it ends for the PR link to resolve.
- **`ox invite`** — invite, list, and cancel teammate invitations from the terminal.
- **Goose support** — sessions record and team context primes automatically, Silver tier.
- **`ox viz`** — an editorial diagram catalog for any AI coworker, any artifact.
- **Device labels on login** — e.g. `ryan@laptop`, so you can tell your machines apart and revoke the right one.

### Improved

- **Re-priming is ~87% cheaper** — repeat `ox agent prime` calls send only what changed.
- **Plans lead with the decision** — details move to an appendix, so review takes minutes, not hours.
- **Rendered plans are dramatically richer** — continuous scroll, swimlanes, 4 new visualizations, bundled companion files.
- **`ox doctor` catches broken session links** before they cost you a PR full of dead references.

### Fixed

- **Session recording is reliable across all 7 supported coding agents** — Gemini, Codex, OpenCode, Goose, Droid, Amp, Pi.
- **Ledger sync no longer gets permanently stuck** — on conflicting rebases, stale locks, detached HEAD, or signing prompts.
- **Session links and recordings survive retries** and background sync without corruption.
- **Four `ox doctor` checks that silently never ran, now run.**
- **Plans are attributed correctly** — author, repo, and session link, even without a detected agent id.
- **Prior art is actually relevant now** — and diagrams no longer clip labels.
- **`ox init` stages everything it writes** and stops touching your root `.gitignore`.
- **`ox daemon start --foreground` actually takes over** instead of silently doing nothing.

## [0.12.0] - 2026-07-18

Decision Records get first-class team context, and three real reliability gaps in sync and search are closed for good.

### Added

- **Universal session links on every PR and commit** — recordings now mint their stable `ses_` ID the moment they start (not at stop), so every artifact carries the durable `https://sageox.ai/c/<session-id>` conversation link from the first minute: commit trailers (`SageOx-Session:`, written by the existing prepare-commit-msg hook), the PR-body last line (a one-line verbatim directive in prime output — squash merges now land the trailer in main's history), and rendered plan footers. Aborting a recording countermands the directive and stops new links immediately; the existing `attribution.session` setting turns the whole surface off. Crashed sessions keep their links stable — the daemon reuses the start-minted ID from the raw-header carrier instead of inventing a new one. Legacy recordings and historical name-based URLs stay valid.

- **`ox decision enrich` — team context for Decision Records** — creating or updating an ADR/DDR now starts from the team's actual history instead of a blank page. Run it with `--topic` before drafting (related decisions, the corpus's numbering and template conventions, prior sessions, ready-to-paste citations) or `--file` before editing (code drift since the decision's date, amendment anchors, and any reference that no longer resolves — the "cited decision #9 that exists in no document" failure class is caught before commit, not after). Zero LLM or network cost; ox never edits the DR — the agent authors every word, and every citation ox emits is one it just verified. DRs are discovered zero-config from conventional dirs (`docs/adr`, `docs/decisions`, …) or the committed `decision.paths` setting.
- **Plans now tie back to the decisions that shaped them** — `ox plan enrich` surfaces this repo's own Decision Records relevant to a plan, and the rendered plan marks their mentions inline (a subtle marker, context — never a verdict). Running `ox decision enrich` in this repo immediately surfaced nine duplicated ADR numbers our own corpus had accumulated unnoticed.
- **Every coding agent is primed for decision hygiene** — in repos that keep DRs, `ox agent prime` teaches the consult-and-credit contract: enrich before drafting, credit teammates by name with verifiable refs, amend Accepted decisions with dated markers instead of rewriting history, and keep vendor credit subtle (invisible source refs + the scored commit trailer; at most two visible SageOx credits per DR).
- **`ox doctor` catches a broken Decision Records setup** — a typo'd or invalid `decision.paths` entry used to fail silently and quietly turn off enrichment; `ox doctor` now flags it before it costs you a wasted `ox decision enrich` run.
- **Find your team's decisions fast in code search** — `ox code search --decisions` narrows results to just this repo's ADRs/DDRs, and every decision-record hit is now labeled wherever it shows up in search so you can spot it at a glance.
- **`ox session prune` clears out local-only sessions you no longer need** — removes finalized recordings that were never pushed to the ledger, keeping your local session store tidy. `--all` also clears paused, canceled, ghost, and orphaned sessions; `--dry-run` previews first; `--force` skips the confirmation prompt. Sessions already on the ledger are never touched — use `ox session remove <name>` for those.
- **`ox plan enrich --topic`** — consult team context before you've written a word of the plan (collision, prior-art, expert-routing), the same pre-draft pattern `ox decision enrich` already has. Add `--files` once you know which files are involved for open-PR/expert-ownership signals too.
- **`ox session stop --current`** and **`ox session list --repo <path>`** — stop your own recording without knowing its agent ID, and list another repo's sessions without `cd`-ing there first.

### Changed

- **Fresher skills and rules on every `ox init` / `ox doctor --fix`** — includes a new `ox-session-review` skill for auditing session quality, a reorganized `ox-plan` skill, and a new rule that points every agent to where your team's shared conventions actually live.

### Fixed

- **Sync no longer wedges permanently if you have git commit signing turned on** — ox commits non-interactively (session finalize, murmurs, ledger housekeeping) and can't answer a signing passphrase prompt, so a global `commit.gpgsign` setting used to make every one of those commits fail forever with no visible error outside `ox doctor` — sync would just quietly pile up. ox now disables signing on its own commits only (your own repos keep signing normally) and self-heals any ledger or team context already stuck this way.
- **`ox code search` recovers on its own from a rare false alarm** — under heavy concurrent use it could occasionally report a scary, permanent-looking index corruption error even though ox already knows how to repair it; it now retries briefly first, so the self-heal kicks in instead of the false alarm.
- **`ox doctor` no longer skips checks because the daemon wasn't running** — it now starts the daemon first, the same way `ox sync` already does, so checks like stuck-session detection actually run instead of being silently skipped.
- **`ox doctor --gc` no longer hangs** — the built-in repair for a stuck ledger used to wait on a signal that could take minutes to arrive but gave up after a tiny fraction of a second, every time. It now starts the repair in the background immediately and tells you where to check on progress, instead of just failing.
- **`ox query` no longer drops you mid-session** — a background credential refresh that already covered most commands didn't cover `ox query`, so a long session could suddenly demand you log in again even though you never logged out. It refreshes the same way every other command does now.
- **A ledger that's genuinely diverged from the team now recovers instead of staying stuck** — when your local session history and the team's have truly split (not just fallen behind), ox used to retry the same failing sync forever with no way out short of asking for help. It now recognizes the difference, warns you sooner the longer it goes unresolved, and repairs itself automatically once it's been stuck a few hours — any work it recovers along the way is left for you to review, never auto-committed.
- **`ox distill` no longer discards a whole run over one bad day** — a single failed summary (a rate limit, a hiccup) used to throw away everything the run had already produced. It now keeps what succeeded and only reports the part that didn't.
- **`ox doctor` now catches a PR that's missing its collaboration credit before it merges** — commits already get it automatically, but the PR description didn't, and a description becomes the permanent record once merged. A new check flags the gap while there's still time to fix it.
- **`ox agent tasks done`/`cancel` now accepts `--result`/`--reason`** — these were documented and fully wired end to end but silently rejected by the CLI; completion and cancellation notes now actually save.
- **Clearer errors when an agent ID looks like something else** — pasting a session name (from `ox session list`) where an agent ID belongs now says so directly, instead of a generic "unknown command."
- **No more repeated keychain access prompts** — checking whether the OS keychain works used to create a throwaway test entry and immediately delete it, every time, which never let macOS remember your "Always Allow" choice. It now checks the real credential entry instead, so access, once granted, stays granted.

### Security

- **Dependency security patch** — updated `golang.org/x/crypto`, `x/net`, `x/sys`, `x/term`, `x/text`, and `goldmark` to close reachable CVEs in code paths ox actually exercises.

## [0.11.1] - 2026-07-01

Review feedback on plans is sacred — this release makes sure none of it can be lost, no matter what happens to the review server, the browser tab, or the plan itself.

### Fixed

- **The review page now tells you the moment feedback stops being saved** — if the review server exits (idle timeout, Ctrl-C, a crash), the page immediately shows a clear "offline — feedback is NOT being saved" banner with the exact restart command to copy, instead of looking live while submissions silently fail. Unsent marks stay safely in the browser and are restored on reconnect.
- **Restarting a review picks up exactly where it left off** — `ox plan review` serves each plan at a stable address, so the tab you already had open reconnects on its own (marks intact) when you restart, and re-running the command against an already-open review reuses the running one instead of starting a stranded twin.
- **Reloading the plan while the server is down still shows the plan** — the page keeps a local copy of itself, so a reload lands in clearly-marked disconnected mode instead of a browser error screen.
- **Your marks follow the plan as it changes** — when an AI coworker updates a plan, open review notes are re-anchored onto the content they referred to, so a reworded heading no longer detaches your comment. Notes whose content truly disappeared stay visibly open and keep appearing in every digest — nothing is ever dropped.
- **Ask about review feedback later** — reviewer notes on plans now appear in local search, so "what did Sam flag on the auth plan?" finds the reviewer's actual words, not just the plan.
- **Two coworkers resolving review items at the same time no longer lose one of the updates.**

## [0.11.0] - 2026-07-01

### Added

- **Publish a plan as a Claude Code Artifact** — `ox plan render --artifact` exports a plan as a single self-contained page that renders right inside Claude Code with no network access: diagrams are inlined and nothing loads from a CDN. Its prior-art links still work, so a shared plan stays a jumping-off point back into your team's history.
- **Live human review on a plan, before any code is written** — `ox plan review` now waits for your reviewers and shows their feedback the moment it lands, so an AI coworker can pause for a real decision instead of guessing. Every note is saved with the plan.
- **Plans render charts, not just tables** — line, bar, area, and scatter charts now appear inline in a rendered plan, so a plan full of numbers shows the trend at a glance.
- **Quicker to navigate a plan** — prior-art references (related PRs and past sessions) are clickable links back into your Ledger, and code blocks are syntax-highlighted.

### Changed

- **Sharper plans from every AI coworker, not just Claude** — plan rendering now coaches any agent (Claude, Codex, Gemini) to add a diagram or UI sketch where prose was hiding one, and to fold that in while the plan is being written. It also stops asking for a diagram when a chart already tells the story.
- **HTML plans open the right way on their own** — ask for an HTML plan and ox opens the polished, team-context-aware view instead of a hand-rolled one-off (set `SAGEOX_PLAN_HTML` to opt out).
- **Smarter visual suggestions and cleaner layouts** — the renderer points out where a visual would help based on what the plan says, and packs busy sections into tidier layouts.
- **Full dependency license transparency** — ox now ships a `THIRD_PARTY_NOTICES.md` listing every dependency and its license.

### Fixed

- **Background sync no longer gets stuck on a broken rebase** — if a synced repo's git state wedges (even the rare "zombie" case git can't unwind on its own), the daemon now clears it automatically and `ox doctor` repairs it, so your team's history keeps flowing instead of silently stalling.
- **`ox sync --team` shows accurate per-team status** — real results and details for each team, instead of one lumped-together summary.
- **`--title` and `--json` now work when importing documents and media** — set a title on import, and get the new recording's id back in `--json` output.
- **Clear message when an access token has expired** — token checks no longer hang or retry in silence; ox tells you to sign in again.
- **No stray telemetry errors after you log out** — ox stops sending background telemetry (and the errors that came with it) once there's no active session.

## [0.10.1] - 2026-06-15

### Added

- **ox installs its skills and commands into Codex and Droid, not just Claude Code** — capability injection now follows an explicit two-layer model with a cross-agent conformance test, so the portable "floor" (prime, consult-first recall, plan enrichment, session review, cart lifecycle) reaches every supported agent, and the per-agent ergonomic surfaces can no longer silently drift or orphan.
- **`ox import --kb <slug>` brings media and video-URL import to Knowledge Bubbles** — import now reaches bubbles at parity with team contexts (mutually exclusive with `--team`), streaming large media files through a presigned upload so they never load fully into memory.
- **`ox code prs` ranks indexed pull requests for triage** — a new deterministic view (no LLM, no live API) that surfaces the most-stalled open PRs first, each row carrying age, idle-days, comment/reviewer/discussant counts, and labels (`--sort age|activity`, `--state`). Backed by ADR-019 phase-1 resolved `symbol_edges`, which also make `ox code calls` / `calledby` more accurate.
- **Knowledge Bubbles now appear in `ox daemon status`** — the daemon reports every bubble it has synced to disk (slug, type, freshness), plus a badge showing whether *this* daemon keeps them fresh or a sibling daemon does. Previously the daemon synced bubbles silently with no way to see what was happening.
- **`ox doctor` gained knowledge-bubble repo health checks at parity with ledgers and team contexts** — detects bubbles the cloud lists but that were never cloned, bubbles wedged in a stuck merge/rebase (which silently block sync for every project), and bubbles whose sparse-checkout dropped `.sageox`. Repairs route through the daemon so they never collide with an in-flight sync.

### Changed

- **Knowledge Bubbles are now first-class in daemon status output** — the JSON `bubbles[]` array and a human-readable "Knowledge Bubbles" section make it clear which bubbles are local, fresh, and who is responsible for syncing them.
- **Rendered plans own their SageOx brand surfaces** — `ox plan render` now emits the OX icon, a single subtle corner wordmark, and deterministic inline reference markers itself, so agents no longer hand-roll look-alike branding that drifts or duplicates. A marker means "SageOx has context on this," never a verdict — whether a plan aligns with or amends a decision stays the agent's call.

### Fixed

- **`ox daemon` no longer holds one open file descriptor per tracked file** — the recursive fsnotify/kqueue watcher opened a descriptor for every tracked file *and* directory, so FD usage scaled with repo size (≈11k on a large repo — enough that a few daemons together approached half the machine's FD table). It's replaced by lightweight `git status` polling that holds zero watch descriptors, honors `.gitignore` for free, and feeds the exact same downstream change pipeline. `ox doctor` also gained an absolute FD-pressure ceiling so a watcher-class regression trips regardless of the shell's raised limit.
- **`ox daemon status` reports garbage-collection state correctly** — GC timestamps now persist to disk, so a daemon restart no longer reads every workspace as "gc due" and needlessly reclones it once per hour. The misleading "gc in 6d ago" / "(last 3d ago ago)" wording is fixed.

## [0.10.0] - 2026-06-11

### Added

- **Cross-agent HTML plans with a human review loop** — `ox plan` renders a team-context-enriched plan as a self-contained HTML page for *any* coding agent, not just Claude Code, backed by a catalog of reusable visualizations (timelines, collision maps, sequence diagrams). A new review loop (`ox plan review`) serves the plan for inline human feedback, so a reviewer can shape the approach *before* any code is written — and the feedback is captured back to the ledger.
- **Just-in-time `ox plan enrich` hint while drafting** — during plan mode (Claude Code), `ox` nudges the agent to fold deterministic team context (collisions, prior art, expert routing) into the plan *while it is being drafted*, so enrichment lands in the first draft a human sees rather than being bolted on after.

### Changed

- **Natively aligned Knowledge Bubbles in `ox status`** — the bubble listing now uses a label-column layout with owner and bubble names aligned in their own column, so the section reads as a clean table rather than ragged, variable-width rows.

### Security

- **Adapter integrity, a single redaction chokepoint, and environment + clone hardening (ADR-022)** — installed AI adapters are integrity-verified before use, every redaction path now funnels through one chokepoint that is far harder to bypass, and both environment-variable handling and team-context clones were hardened against credential leakage and untrusted-prompt injection.

### Fixed

- **`ox agent tasks` no longer panics when called with no subcommand** — invoking `tasks` bare previously sliced an empty argument list and crashed; it now guards the slice and prints usage.

## [0.9.1] - 2026-06-08

### Added

- **`ox plan` — team-context-enriched implementation plans** — turns a plan an AI coworker drafts into one that knows where the team is going. `ox plan` annotates each part of a plan with deterministic, locally-computed signals (zero model tokens): **collisions** (a file you're about to touch is in a teammate's open PR — or one they murmured about minutes ago, before any commit exists), **prior art** (a teammate already planned or did this — surfaced from the ledger), and **expert routing** (who owns this area, with cited evidence, so you ask the right person). The plan-mode agent then authors the judgment calls — does this align with or conflict with a team decision — reasoning over a context bundle ox assembles. ox makes no model call itself; the inference cost lands in plan mode where you already expect it. Finalized plans are saved to the team ledger (`data/plans/`) as first-class, searchable artifacts, so today's plan becomes tomorrow's prior art. On Claude Code, a renderer skill turns the enriched plan into a beautiful self-contained HTML page for fast human review; other agents get the same enrichment via guidance and the `ox plan` CLI. Configure with `plan.save` and `plan.html` (`off`/`recommend`/`always`), or `SAGEOX_PLAN_HTML` per-run.

### Changed

- **`ox status` Knowledge Bubbles, denser and more useful** — the bubble section used to print a bare count (`9 (8 team, 1 repo)`) and then repeat every team again under "Other Team Contexts" with a full filesystem path on each row. It's now an owner-grouped listing that matches the rest of `ox status`: each owner is a row (`@slug` + display name, names aligned in a column) with its knowledge bubbles as indented sub-fields — the bubble type as the label, a compact color-coded freshness status as the value (`✓ 2h`, `⚠ 6 uncommitted`). Owners are separated by whitespace (cards that grow as owners gain more bubbles), the shared on-disk prefix is printed once, and slugs are never truncated. Since nearly every bubble is private, private is the silent default and only **PUBLIC** bubbles are flagged (bold, in the public accent color). Add `--verbose`/`-v` to reveal the opaque IDs and full paths.

## [0.9.0] - 2026-05-28

### Added

- **Pause and resume sessions** — `ox session pause` and `ox session resume` let you suspend an in-progress recording and pick it back up later without losing context, with a proper session lifecycle (active → paused → resumed → stopped) underneath. Long-running work that spans breaks, meetings, or machine restarts is now captured as one coherent session instead of fragmenting.
- **Ephemeral mode for throwaway environments** — set `OX_EPHEMERAL=1` to run ox in a capability-based mode tuned for short-lived sandboxes (Codespaces, CI, dev containers): no daemon assumptions, session finalize syncs inline, and Codespaces is now detected reliably. The old per-command `--ephemeral` flag is deprecated (a flag on a single command silently drifted back to non-ephemeral on the next invocation in the same shell) — set the environment variable instead.
- **Personal access token auth via `SAGEOX_TOKEN`** — non-interactive environments can authenticate by exporting a SageOx PAT in `SAGEOX_TOKEN`, no browser login required. ox warns on stderr as the token nears expiry so automation doesn't fail silently.
- **Faster clones on large repos** — code-search and ledger clones now support shallow, partial (blobless), and shared-alternates fetching, cutting both wall-clock time and disk for big histories.
- **Performance metrics in `ox doctor` and the daemon** — `ox doctor` now reports timing for its checks and the daemon exposes per-subsystem performance counters, making slow setups diagnosable instead of mysterious.
- **`/security-review` pipeline** — a diff-scoped, two-tier (deterministic OSS scanners + AI hunter/validator) security review you can run on demand. Never blocks merge; surfaces input-handling bugs, redaction-bypass risks, daemon IPC authz holes, and supply-chain issues. See `security/README.md`.
- **Durable session commit + PR/issue linkage** — sessions commit atomically and maintain a reverse index linking each session to the PRs and issues it touched, with stale-URL repair. Past work is now discoverable from the PR/issue side, not just the session list.
- **Knowledge Bubble as a workspace primitive** (ADR-017) — the resolver, config, and file-locking foundation for treating personal/team/repo knowledge ("bubbles") as first-class workspaces.
- **Customer-facing env-var namespace convention** — sageox-mono ADR-047 ("Customer-Facing Env Var Namespace") is the canonical home for the rule that customer-facing SageOx env vars use `SAGEOX_*` (product/auth/network identity) and `OX_*` is reserved for CLI-local behavior flags. The legacy customer-facing `OX_TOKEN` / `OX_ENDPOINT` names are removed; `internal/auth/env_naming_test.go` guards against re-introduction. The matching sageox-mono ADR-046 ("Credential Classes and Principal Normalization") is now Accepted with companion sections D7-D10 covering the PAT validation contract, principal `AuthMethod`, customer-facing surface, and cryptographic-separation targets.
- **Local recall on every prompt** — the UserPromptSubmit hook prepends `ox query --local` recall, local-only by default (ADR-018).
- New `hooks.userpromptsubmit.cloud_query` config key (default `off`) opts the UserPromptSubmit hook into a parallel SageOx cloud query. When enabled, prompt content is redacted via the session secrets pipeline before any byte leaves the machine, and the cloud path silently degrades to local-only if `ox login` has not run. `ox doctor` reports the effective value and the privacy/recall tradeoff.

### Changed

- **AI adapters stop fast on terminal errors** — when a host agent hits an unrecoverable condition (e.g. a rate-limit/quota wall), the adapter detects it and stops promptly instead of retrying into the same wall.
- **Daemon team discovery relaxed from every 5 minutes to hourly** — less background chatter and CPU for a signal that changes rarely.

**`ox session audit` and `ox session redact` now require an explicit scope**

Bare invocation used to silently hydrate and scan the entire ledger — a multi-minute LFS Batch fetch that could process hundreds of sessions without the operator's consent. The command now refuses to run without one of:

- `--session <name>` (repeatable) — limit to specific sessions
- `--since <date>` / `--until <date>` — half-open lexicographic window against the ISO-prefixed session name (e.g. `--since 2026-04-01`)
- `--all` — explicit opt-in to the full-ledger sweep

`--all` is mutually exclusive with the narrowing flags. Mistyped `--session` names error before any hydration begins, so a typo no longer triggers minutes of unnecessary LFS fetch followed by an error. The full-ledger sweep that used to fire on bare `ox session redact` is preserved verbatim under `--all`.

### Fixed

**`ox doctor` redaction-debt guidance now points at a command that exists and works**

The 0.8.1 `ledger-redaction-debt` doctor check told the user to run `ox session redact <session>` for interactive cleanup of a quarantined session. No such positional surface existed — cobra silently dropped the positional and scanned the entire ledger. The fix is two-part:

1. The doctor message now emits a copy-pasteable `ox session redact --session <name>` command for each quarantined session (up to five, with a "+N more" hint above that).
2. `ox session redact --session <name>` now also walks `.sageox/cache/quarantine/<name>/` for the targeted sessions. For JSONL quarantine, it redacts at the quarantine path via the canonical chokepoint, moves the file back to `sessions/<name>/`, appends a `RedactionPass` to `meta.json`, and removes the debt marker on success. Non-JSONL quarantine is listed as "manual scrub required" — the chokepoint applies the raw-writer redaction stack and expects JSONL.

Before this PR, the doctor warning pointed at a command that couldn't help: the forward path (`prepush_autoredact.quarantineUnredactableFindings`) had moved the bytes OUT of `sessions/<name>/`, and the backward path only walked `sessions/`. Recovery required manually inspecting, scrubbing, and moving files back. Now `ox doctor` → copy-paste → done.

**Daemon and sync reliability**

- The daemon no longer deletes its IPC socket file when a superseded instance shuts down, so a freshly-started daemon stays reachable instead of leaving the CLI unable to connect.
- Code-search self-heals a corrupt bleve `_mapping` automatically and falls back to SQL-only insights, instead of failing the query outright.
- Observability exports now attach a fresh JWT Bearer token per OTLP request, fixing dropped telemetry once the initial token expired on long-running daemons.
- Ledger pushes that wedged in a "U" (unmerged) state are now surfaced and audited rather than silently stalling, and the summary push no longer writes to a `/tmp` scratch path.

### Security

**Redaction-debt markers are now validated against path-traversal**

The quarantine integration above reads `.sageox/cache/redaction-debt/<session>.json` markers to locate quarantined bytes. An attacker with write access to that directory could previously craft a marker whose `quarantine_paths[].to` pointed outside the ledger (e.g. `../../../tmp/owned.jsonl`); when the operator next ran `ox session redact`, the marker-driven `os.Rename(quarantineAbs, inPlaceAbs)` would overwrite arbitrary files reachable by the operator's UID. Threat model is narrow — the attacker already needs ledger write — but it escalates "ledger-writer" to "arbitrary-file-writer at operator UID."

The fix rejects any marker whose `session_name` contains a path separator or `..`, whose marker filename doesn't match the embedded `session_name`, or whose `quarantine_paths` entries aren't direct children of `sessions/<sess>/` (source) and `.sageox/cache/quarantine/<sess>/` (destination). Defense-in-depth `safeRelativeUnder` checks at the `os.Rename` / `os.Open` call sites block any path that slips past the marker-shape guard.

Closes #608.

**`.claude/settings.json` no longer rewritten on every session**

Before this fix, ox could silently rewrite a user's `.claude/settings.json` on every Claude Code lifecycle event (via the daemon's 30-minute autofix tick, and on session start when the hook set drifted). The rewrite came from running the file through `encoding/json`'s defaults: literal `<`, `>`, `&` inside a permission rule got escaped to `<`, `>`, `&`; hand-written `\uXXXX` source escapes were decoded to literal runes; trailing newlines were stripped; and indentation inside opaque blocks like `permissions` was normalized to two-space. Each rewrite produced bytes that drifted from on-disk on the *next* pass too, so the file churned in a loop even when no content had actually changed.

The fix replaces the encoder with one that has `SetEscapeHTML(false)` and preserves a trailing newline, and switches the "already canonical?" guard from byte equality (which the previous tests proved was satisfiable in lockstep with the encoder's own output but never against real user content) to a combination of strict-shape detection plus semantic content comparison. Result: doctor and the daemon autofix now leave user-authored files alone if Claude Code can read them, and only rewrite when the on-disk hooks shape is one Claude Code actually rejects.

Regression tests seed adversarial inputs that would have failed the byte-equal guard on every pass — literal HTML characters in permission rules, tab indentation, trailing newlines — and assert the file is byte-identical across two consecutive checks.

## [0.8.1] - 2026-05-12

### Fixed

**Pre-push credential gate no longer blocks routine pushes**

0.8.0 introduced a pre-push secret scanner that scanned every file in the push range and refused the push on any finding. In practice this had two failure modes:

1. The scanner ran against `data/github/**` PR/Issue caches. PR titles, bodies, and comments often contain text that matches credential heuristics (sample `Authorization: Bearer` snippets, phrases like "STS session key", and other public bytes already on GitHub). `ox doctor` reconcile failed with *"Push refused: 3 credential pattern(s) detected in 2 file(s)"* pointing at JSON the user did not author. The recovery message named `ox session audit` / `ox session redact` — commands that only operate on `sessions/`, leaving the user unable to follow the instructions for paths outside `sessions/`.

2. Even after scoping, a single session with a finding the chokepoint had missed would refuse the entire push, holding up every other session and unrelated commit.

The gate is now scoped + recoverable + never-blocking:

- **Scoped:** the scanner only inspects paths under `sessions/`. `data/github/**` (verbatim cache of bytes already public on GitHub), `kb/**` (user-curated), and `team-context/**` (user-authored markdown) are intentionally out of scope. The companion writer-side redactor that 0.8.0 wired into `WriteGitHubPR` / `WriteGitHubIssue` is unwired for the same reason.
- **Auto-recovers:** on a finding in a session's JSONL, the gate rewrites the file in place through the canonical chokepoint, appends a `RedactionPass` audit-trail entry to the session's `meta.json`, amends the holding commit, and re-scans. The push then proceeds with scrubbed bytes.
- **Quarantines what can't be auto-redacted:** findings in non-JSONL session paths (notes, summaries, transcripts) are moved to `.sageox/cache/quarantine/<session>/` — bytes preserved verbatim on disk — and dropped from the holding commit. The rest of the push proceeds normally; other sessions and unrelated commits sync as before.
- **Surfaces persistent state in doctor:** a new `ledger-redaction-debt` check reports every quarantined session with the affected detectors and next-step recovery commands. The check is read-only; recovery is a deliberate user gesture (`ox session redact`, or manually inspect + restore from `.sageox/cache/quarantine/`).
- **Never blocks:** the gate always returns nil. Recovery errors are logged, not propagated.

`OX_ALLOW_SECRETS=1` still short-circuits the recovery pipeline for explicit "publish as-is" overrides.

New tests pin the scope contract, the auto-redact happy path, the quarantine path with data preservation, and the doctor surface.

## [0.8.0] - 2026-05-12

### Added

**Modular team rules with first-class context-budget accounting**
- Team rules now live as one-file-per-concern under `<team-context>/agents/rules/<topic>.md` (subdirectories supported, walked recursively). Mirrors the muscle memory of Claude Code's `.claude/rules/` and Cursor's `.cursor/rules/`, scaled up to team scope. Frontmatter spec covers `name`, `description`, `repos`, `audience`, `visibility`, `status`, `from-discussion`. `visibility: always` rules are inlined in `ox agent prime`; `visibility: indexed` rules emit a catalog entry only and the agent reads them on demand. Backward-compat fallback to `coworkers/rules/` for any teams that adopted that location early.
- `ox agent prime` XML now reports a `<context-budget>` block split by content source (sageox / team / project). The split lets SageOx be measured on its own tool overhead instead of conflating it with team-authored content. It flows through every layer: per-prime budget, per-heartbeat per-source aggregation, daemon-side cumulative tracking, and `ox agent list`'s per-source footer. The schema is open — adding a new content source takes one new constant in `internal/prime/types.go` plus tagging emit sites.
- New `<rule-promotion-guidance>` block in prime XML proactively coaches AI coworkers to ask before publishing a project-local rule team-wide ("this looks like it could apply to your whole team — want me to also add it under `<team-context>/agents/rules/`?"). Default to asking; never silently publish.
- New `<team-rules-budget>` block reports the running token cost of `always`-tier rules so teams self-regulate rule-library size.
- Regression-test guard on minimal-prime SageOx overhead (currently ~600 tokens, ceiling 1500). A future change that quietly adds 5K of `<instructions>` blocks itself on review.

**Bundled topical guides via `ox guide`**
- New `ox guide [topic]` reads from `//go:embed`'d markdown — no internet required, no docs-site dependency. Five starter guides ship: `team-rules`, `agents-md`, `team-context`, `murmur-vs-rule`, `getting-started`. `--raw` flag emits unrendered markdown for AI agents that prefer plain text.
- `ox init`, `ox import`, `ox murmur`, and `ox agent team-ctx` --help now cross-reference the relevant guide so users discover them in context.
- Prime XML's commands table includes a new "learn how to do something in ox" row pointing at `ox guide [topic]`.

**Adapter rule installation under `.claude/rules/sageox/` namespace**
- `cmd/ox-adapter-claude-code` now installs a second rule alongside the canonical `.claude/rules/ox.md`: `.claude/rules/sageox/use-team-context.md` — a "MORE RULES → here" pointer that teaches the agent to discover team rules in their canonical home rather than syncing every rule into every cloned repo. No mirror semantics, no conflict resolution, no per-adapter sync coverage gap. The `sageox/` namespace reserves room for future SageOx-installed rules without polluting `.claude/rules/` with `ox-feature1.md`, `ox-feature2.md`, ... siblings.
- `cmd/ox-adapter-droid` mirrors the same pattern under `.factory/rules/sageox/`.
- `handleUninstallRules` walks `sageox/` and removes only ox-stamped files (preserves user-authored content), then cleans up the empty namespace dir. Works around an agentx-v0.1.10 limitation where `ExtractCommandHash` only inspects the first line and misses files with frontmatter.

**Rules-support scaffolding for the remaining adapters**
- New `rules.go` files for `ox-adapter-codex`, `ox-adapter-amp`, `ox-adapter-aider`, `ox-adapter-gemini`, `ox-adapter-opencode`, and `ox-adapter-pi` — each documenting the May 2026 state of that agent's rules surface. None of these agents has a Claude-Code-style modular *behavioral* rules directory today (Codex's `.codex/rules/` is for Starlark execution policies, not behavioral content). The handlers are stub no-ops, NOT wired into `main.go`, and the adapters do NOT advertise `CapRulesInstaller`. When upstream adds modular rules, flipping the wiring on is a 3-line change per adapter.

### Changed

**Reference docs regenerated**
- `docs/reference/` is now in sync with current cobra command definitions. Adds `guide.mdx`, `session/repair-meta-summary.mdx`, and `session/token-optimize.mdx`. Drops a stale `distill.mdx` that was never registered as a root command.

**Adapter ergonomics**
- The Amp adapter now records sessions via a user-global `ox-bridge` plugin. No per-repo configuration needed — install once and every Amp session in every cloned repo is captured automatically.
- `adapter-pi` now detects its host agent's identity from the `PI_CODING_AGENT` environment variable instead of fragile process-name heuristics.
- `--format=json` is now accepted as a hidden alias for `--json` across the CLI, so scripts written against either flag work everywhere.

### Fixed

**Daemon CPU & resource hygiene**
- Eliminated four recurring hot-loop CPU patterns that could pin a core under steady-state idle. Affected paths: failed session-upload retry, project-watcher tear-down, IPC reconnect, and friction-event drain.
- Closed a file-descriptor leak that occurred when the daemon ended up watching a directory that turned out to be gitignored. Long-running daemons no longer accumulate FDs proportional to gitignored-subdir churn.

**Doctor accuracy**
- Credential checks now run after the post-EEQI bootstrap so doctor no longer flags freshly-rotated credentials as missing on the very next run; user-facing guidance was also corrected to point at the right remediation command.
- Doctor scan gained correct session scoping, automatic hydration of LFS-stub recordings, catalog-identity verification, and an append-only redaction trail so previously-redacted content stays redacted across re-scans.
- `ox doctor --force-session-uploads` now actually re-uploads past failed sessions instead of being a silent no-op.

**Session reliability**
- `ox session stop` now writes the prompt + pointer commit inline so finalize is atomic. Previously the two writes could interleave with daemon work and leave a session half-committed for up to a minute.

**Security & redaction**
- Additional credential-redaction patterns close gaps in friction-event sanitization and team-context git-URL handling. Strengthened path-traversal, auth, and LFS size-bound checks per the latest internal review.

**Code search resilience**
- `codedb` self-heals a corrupt bleve sub-index without forcing a full reindex. On large repos this drops recovery time from "several hours" to "2–5 minutes."

[0.9.1]: https://github.com/sageox/ox/releases/tag/v0.9.1
[0.9.0]: https://github.com/sageox/ox/releases/tag/v0.9.0
[0.8.0]: https://github.com/sageox/ox/releases/tag/v0.8.0

## [0.7.2] - 2026-05-04

### Added

**Session summarization is now configurable and observable**
- New `agent.summarizer` setting picks who runs the LLM that summarizes a session at stop. `inline` (default) runs it in the calling agent's already-warm prompt cache — cheap, but blocks the user for ~30–120s. `delegated` runs it in the daemon as a background subprocess — non-blocking, but pays the full input-token cost on every stop. `off` skips LLM summarization. `cloud` is reserved for future SageOx cloud-side summarization.
- The legacy `SAGEOX_ASYNC_SESSION_UPLOAD` and `OX_SESSION_INLINE_SUMMARY` env vars still work for one release as deprecation aliases, with a warning pointing at `ox config set agent.summarizer`.
- `ox session stop` now finalizes automatically when you exit Claude Code. Previously the SessionEnd hook fired but had no handler, leaving recordings stranded in the cache for up to 24 hours until the daemon's anti-entropy sweep noticed.
- New `summarization` telemetry event captures input/output tokens, model, duration, and quality score for every delegated summarization call. When the LLM-as-judge runs, its tokens piggyback on the same event.

### Changed

**Cheaper session summarization on the delegated path**
- Delegated summarization now defaults to Claude Haiku 4.5 instead of inheriting the user's local default (typically Sonnet). The summarization task is structured JSON extraction over a fixed schema — well within Haiku's capabilities and 5–15× cheaper. `OX_SUMMARY_MODEL` overrides the default.
- The summary-input optimizer slims tool entries to `{type:"tool_mark", description:"...", count?:N}`. Agent-authored `description` strings (Bash, Agent, Task, WebFetch, ...) are kept because they're already a one-line statement of intent and ideal as `key_action` candidates; tool name, raw inputs, and outputs are dropped. Tool calls without a description (Edit, Read, Write, Glob, Grep, ...) drop entirely — assistant prose names those actions reliably. Adjacent calls with the same description collapse via `count` (typical: a polling loop). On a realistic 300-entry session this is roughly an 80% byte/token reduction over the previous shape.

[0.7.2]: https://github.com/sageox/ox/releases/tag/v0.7.2

## [0.7.1] - 2026-05-03

### Fixed

**Daemon reliability**
- File watchers no longer leak a file descriptor per project file under long uptimes — the per-file handles in `ProjectWatcher` (fsnotify userspace mirror) are now released on directory teardown (#580).
- `ox murmur` file-change notifications now respect `.gitignore`, so build artifacts and editor temp files no longer spam teammates (#581).

**Session UX**
- Sessions whose meta entry was missing a title (rendered as "Summary unavailable" in the UI) are now repaired automatically by the daemon (#578).

[0.7.1]: https://github.com/sageox/ox/releases/tag/v0.7.1

## [0.7.0] - 2026-05-01

### Added

**Globally unique session recording IDs**
- Every session recording now carries a stable `ses_<UUIDv7>` identifier in `meta.json`, independent of path or name. Renames, moves, and re-imports no longer change identity.
- Legacy recordings without the field get a deterministic `ses_<UUIDv5>` derived from `(repo_id, session_name)` via the `EffectiveSessionID()` accessor — client and server compute the same value byte-for-byte, so no backfill is required.
- `ox doctor --fix-slug=session-ids` opt-in backfill persists the deterministic value into `meta.json` for cleaner ledgers.
- Adapter coverage: ses_ IDs are stamped by ox core for sessions captured by every adapter (Claude Code, Aider, Amp, Codex, Droid, Gemini, OpenCode, Pi).

**Session summary quality**
- New evaluation harness scores summary richness against a curated 18-session golden corpus, catching distiller regressions before release.
- LLM judge wired into the daemon for live summary validation; richness checks block stub or empty summaries from reaching the ledger.
- Tokenstrip is now on by default, reducing recording sizes without losing detail.
- Streaming compressor and `ox session token-optimize` shrink recordings for long-running agents.

**Ledger resilience epic**
- Multi-writer safety: structural protections against concurrent CLI/daemon writes corrupting `meta.json` or losing summary fields.
- Daemon LLM tier and autofix scheduler proactively repair corrupted or missing artifacts.
- `meta.json` manifest now carries an explicit `Storage` tag (`lfs` vs `git`) per file (ADR-016), preventing silent demotion of git-stored summaries to LFS pointers.

**Session UX**
- `ox session list` shows session titles by default; agent-context invocations default to JSON output.

### Fixed

**Session recording**
- Regenerate now hydrates LFS-stub raw.jsonl files instead of producing stub summaries.
- Regenerate writes to the canonical ledger path for team sessions instead of the local cache.
- Validator errors no longer leak into user-visible `meta.title` or `meta.summary`.
- `meta.json.title` is populated alongside `summary` so list views render correctly (previously 91/155 sessions on the ox team's ledger shipped with empty titles).
- Session content readers unified behind `openSessionContent` to enforce the cache-only invariant — hydrated bytes never overwrite the in-place LFS pointer.
- Closed an autostash race where the LFS pointer rewrite could be lost during commit.

**Daemon**
- Whisper SQLite handles are properly closed and child watches recursively unwatched, eliminating a file-descriptor leak under long uptimes.

**Init and doctor**
- `ox doctor --fix` now restores missing `ox-*` slash commands (the `claude-commands` check was previously registered but never run).
- `ox init` no longer offers Claude Code twice when an external adapter is already installed.

[0.7.0]: https://github.com/sageox/ox/releases/tag/v0.7.0

## [0.6.4] - 2026-04-22

### Fixed

**Session recording**
- Claude Code session recording was producing header-only `raw.jsonl` files with no turn entries — the one-shot adapter path didn't wire its `ReadFromOffset` handler, so every `PostToolUse` hook no-op'd. Turns are captured again.
- Silent recording failures now surface as errors instead of producing an empty session file.
- Sessions the LLM scores 0 are discarded rather than uploaded as empty entries.

**AI coworker isolation**
- `AGENTS.md` no longer leaks one coworker's active-recording context into another's view — each coworker sees only its own stamp, preventing accidental cross-agent contamination
- Recording-reminder whispers now reach only their intended recipient instead of fanning out to every coworker on the team
- `ox agent prime` no longer falls back to attributing a session to the sole active-recording agent when the real ID can't be resolved, which previously credited the wrong coworker

**Daemon correctness**
- Fixed a data race during scheduler shutdown where an in-flight clone trigger could panic `sync: WaitGroup is reused before previous Wait has returned`
- Fixed a race between two concurrent GC reclones on the same workspace that could destroy each other's in-flight artifacts
- Fixed GC reclone of a repo with an empty working tree — previously the captured diff deleted all restored files; now the empty tree is treated as corruption and the remote content is restored cleanly
- Added a 30-second lock-mtime heartbeat during GC so long reclones don't have their lock reclaimed by the stale-lock watchdog

### Changed
- Claude Code stamp prefix and rewrite rules updated with team-first framing in team-aware repos
- `ox init` and related installers now require the `claude` binary (the `primaryEnv` fallback has been removed from SageOx ClawHub skills)
- ClawHub ox install is now pinned to a specific tarball with an embedded sha256 instead of a floating reference

### Added
- Session-capture architecture documentation

[0.6.4]: https://github.com/sageox/ox/releases/tag/v0.6.4

## [0.6.3] - 2026-04-13

### Added

**Multi-agent init and teammate discovery**
- `ox init` now presents a multi-select agent prompt so teams can onboard multiple AI coworkers at once
- `ox agent prime` surfaces teammate names and credits SageOx throughout sessions

**Session history and distillation**
- `ox distill history list`, `show`, and `since` commands for browsing distilled session knowledge
- Unique entry IDs (`eid`) added to raw.jsonl session entries for reliable deduplication
- `ox distill --quiet` suppresses stdout for non-interactive use

**Observability**
- OpenTelemetry tracing with per-command trace context and W3C `traceparent` headers on CLI HTTP requests
- Per-task OTel trace contexts in the daemon
- Enriched CLI spans for better production debugging

**Daemon event hooks**
- Extensible hook system for daemon events, enabling automation on session lifecycle changes

**PR review workflow**
- New `/monitor-pr` skill drives open pull requests to green by triaging CI failures and review threads

**Feature flags**
- Layered feature flag resolver with disk-cached remote settings
- Daemon polling, IPC handler, and CLI startup wired for flags

**Attribution**
- Conditional commit attribution based on SageOx contribution score
- Unified attribution model removes OAuth gate from session start
- Current user identity (`you=`, `you_aliases=`) passed to agents so they distinguish their own prior work from teammate contributions
- Periodic recording reminder whispers from the daemon

**Other**
- OpenClaw SageOx skills and `clawhub-skill-lint` for community skill quality
- Server-side token validation and twinapi digital twin for auth
- Ledger migration system for legacy GitHub data filenames
- `ox config` surfaces `attribution.commit` and `attribution.pr` settings
- TUI dashboard redesigned with section-based layout
- Built-in adapters extracted to external binaries with adapter registry and CLI management
- Agentx bumped to v0.1.5 for Gemini support and flexible version detection
- Release testing playbook documentation

### Changed
- Team timezone feature removed — UTC hardcoded everywhere for consistency
- `make` targets quiet by default; `V=1` for verbose output
- Distilled facts now use UUID7 filenames for time-sortable ordering
- Pure-Go LFS architecture documented; `git-lfs` binary dependency fully removed

### Fixed
- Attribution prompts no longer credit the current user's own prior work as a teammate contribution
- Vulnerable dependencies bumped (4 Dependabot alerts)
- `DirtyOverlayDebouncer` stale-timer race in daemon resolved
- Session recording: prevent empty sessions from being committed, resolve symlinks before file lookup, prevent agent ID orphaning
- Session upload: resolve all three causes of upload failure; skip LFS stubs in detect loop
- Distill: carry source links through summary citations, apply lookback window to extraction phase, validate summary content against agent meta-output contamination
- Auth: flock-based locking prevents `auth.json` TOCTOU race; credential wipe on null tokens prevented
- Daemon: close leaked file descriptors in workspace scanning
- Doctor: commit migration changes to ledger, restore `FixLevelAuto`, skip adapter warnings for absent CLIs, restore github-data-migration check
- Ledger: handle rename/rename conflicts in rebase auto-resolve, prevent multi-node GitHub data conflicts and comment loss
- Agent: accept session subcommand flags and pick adapter deterministically
- Murmur: surface diagnostics when list is empty, reduce token noise in file-change output
- Distill: pick latest snapshot per PR/issue in GitHub indexer, drop mtime filter on session facts
- OpenClaw skills: enforce 24h window and dedupe state, trim prose, clarify install choice
- Legacy string-format hooks handled; `ox agent prime` made idempotent
- Flaky `TestGetExpired` tempdir cleanup race fixed

[0.6.3]: https://github.com/sageox/ox/releases/tag/v0.6.3

## [0.6.2] - 2026-04-05

### Added

**Agent rules via adapter protocol**
- External adapters can now install, check, and uninstall modular rule files for their agent (e.g., `.claude/rules/ox.md`, `.factory/rules/ox.md`)
- New `rules_installer` capability and `install-rules` / `check-rules` / `uninstall-rules` adapter subcommands
- Claude Code and Droid adapters ship ox behavioral guidance (command reference, session recording, murmuring, attribution) as agent-native rule files
- `ox init` installs rules via adapters; `ox doctor` detects missing/stale rules via adapter diagnostics; `ox uninstall` removes them
- Rules content is version-stamped with downgrade guards via agentx `RulesManager`

### Changed
- Rules management moved from direct agentx calls in the ox CLI to the adapter protocol — each adapter owns how rules are written for its agent
- `DiagnoseParams` now includes `Version` field so adapters can detect stale rules

[0.6.2]: https://github.com/sageox/ox/releases/tag/v0.6.2

## [0.6.1] - 2026-04-02

### Fixed
- Session push failures no longer cascade-block LFS uploads or destroy cached session data
- Daemon anti-entropy now correctly recovers fully-finalized and raw-only cache sessions
- Auth no longer crashes when distilling memory with a nil token

[0.6.1]: https://github.com/sageox/ox/releases/tag/v0.6.1

## [0.6.0] - 2026-03-30

### Added

**Murmur & whisper — team communication for AI coworkers**
- AI coworkers can now publish work-in-progress updates to teammates via `ox murmur`
- Whisper delivery via `UserPromptSubmit` hook and active pull keeps coworkers in sync
- User-level config for pause/resume control, nudge tracking, and whisper budgets
- Daemon handles file writes and commits via IPC, keeping the CLI stateless
- `ox murmur list` shows recent murmurs; `ox murmur status` shows delivery state

**Pure-Go tree-sitter symbol extraction**
- Code search now extracts symbols (functions, classes, types) using a pure-Go tree-sitter implementation
- No CGo dependency — works everywhere ox builds

**New commands**
- `ox upgrade` — self-update with daemon whisper broadcast to notify active coworkers
- `ox teams` — discover and list your teams from the CLI
- `ox glance` — session-based team activity feed with file contention detection

**Import improvements**
- Audio and video MIME type detection for `ox import`
- URL-based video import with progress tracking and `ox import list`

**Distillation pipeline**
- Per-stage guidance files with progressive disclosure
- Unified JSONL fact schema across all fact sources
- GitHub activity assembled into event clusters for alignment feed
- Session summary facts extracted into the distill pipeline

**Infrastructure**
- sqlc typed SQL for whisper and codedb stores
- Self-healing rebase pipeline with manifest-driven conflict resolution rules
- Self-healing for codedb infrastructure failures (daemon auto-recovers corrupted indexes)
- PAT liveness validation in `ox doctor` and `ox status`
- DB maintenance scheduler and whisper resilience in daemon
- Session `--summary` flag for `ox session regenerate`

### Changed

- 5.5x faster code search indexing; symbol index build time reduced by 90%
- Agent selector replaces boolean config: choose `auto`, `none`, `claude`, or `codex`
- Default sync intervals adjusted: 60s ledger, 15s team context
- Resummary uses local daemon instead of server-side API
- Notifications consolidated into whisper pipeline with stdout XML delivery
- Shared `PushWithRetry` primitive and `pkg/sessionsummary` for cross-repo use
- Structural cleanup: god files split, IPC service interface extracted, legacy code removed
- Visual progressive disclosure for video discussions
- Keyframe content types aligned with server vision pipeline
- Codecov Test Analytics added to scheduled coverage workflow

### Fixed

- **Session recording reliability**: pre-start leak, cross-env cache path split, decoupled from auth, token refresh, `files_changed` populated in summary.json, concurrent agent URL disambiguation, `StartOffset` capture on session start, stop marker no longer leaks into user repository, process tree walk captures correct agent PID instead of transient bash PID
- **Auth resilience**: capture `refresh_token` from JWT exchange, handle missing refresh tokens, auto-repair revoked PATs, login no longer blocks on token refresh failure
- **CodeDB stability**: prevent CLI hang when daemon is indexing, detect and report empty index, fast fail when worktree disappears, prevent projectRoot oscillation across worktrees, break perpetual indexing loop from freshness race and bleve lock timeout, skip indexing when ledger not yet cloned
- **Ledger sparse-checkout**: sparse-checkout init no longer wipes codedb cache on sync, `.sageox` added to sparse-checkout cone, staged files protected from `sparse-checkout set`
- **Data safety**: LFS data loss prevention on push failure, dead force-push code path removed
- Doctor handles push 403 errors, local remote credential injection, and uses `version.Full()` for daemon version comparison
- Daemon uses registry-aware IPC client everywhere; CWD inheritance bug fixed
- Daemon log entries now include PID and project path in sync warnings
- Endpoint normalizer prepends `https://` to bare hostnames
- GitHub sync rebuilds state from disk to prevent cold-start hang; PR commits preserved on replay
- System credential helpers suppressed during PAT liveness probe
- Stale daemons killed before starting new ones to prevent orphan accumulation
- Session abort search and stale agent ID resolution
- Default to auto-record for ox-initialized repos
- Friction telemetry re-queues events on flush failure (frictionax v0.1.2)

[0.6.0]: https://github.com/sageox/ox/releases/tag/v0.6.0

## [0.5.1] - 2026-03-16

### Added

- `ox agent session abort <session-name> --force` aborts orphaned, ghost, or stale sessions by name with partial name resolution

### Changed

- Faster code search and indexing via buffer reuse, optimized parsing, and in-memory blob caching
- Daemon notification deduplication is now O(1) instead of O(n)
- LFS upload/download reuses a shared HTTP client for connection pooling

### Fixed

- Session recording ParentPID now tracks the long-lived agent process instead of the transient hook process, preventing sessions from appearing as orphans immediately after startup
- Hook safety-net recording call no longer fails with "path cannot be empty" after prime subprocess completes
- `ox logout --force` now correctly skips confirmation prompt for scripted/non-interactive use
- `ox status` always shows ledger provisioning status, even when ledger isn't configured locally
- JWT exchange errors during authentication handled more securely with cleaner error messages
- Stale Personal Access Tokens automatically removed from git remote URLs on logout
- Race condition in `ox doctor` git connectivity check fixed (used `context.WithTimeout` instead of manual goroutine)

## [0.5.0] - 2026-03-15

### Added

**Session anti-entropy**
- Daemon automatically detects and recovers interrupted sessions with quality scoring
- Progressive disclosure hints guide coworkers toward session health actions

**Incremental session recording**
- Sessions record incrementally via hooks with unified artifacts
- Session lifecycle consolidated into a canonical state machine for reliability
- Timing metrics and async upload via daemon

**Session maintenance commands**
- `ox session remove` deletes sessions from the ledger
- `/ox-session-review` skill with auto-fix for stale commands

**GitHub PR/issue sync**
- Daemon automatically syncs GitHub PRs and issues into the local code search index
- GitHub token fallback for environments without explicit configuration

**Expert coworker agents**
- `ox coworker list` and `ox coworker load <name>` surface specialized agents (go-pro, code-reviewer, test-architect, etc.) directly in prime context

**Distillation**
- Local pipeline distills session observations into persistent team memory via `memory/GUIDE.md`
- Local pipeline distills team discussions into structured facts with file-based output
- Per-day bucketing, UUID7 filenames, content-based timestamps

**Team context change notifications**
- Daemon notifies when team context updates arrive from remote

**Code insights agent detection**
- `ox code insights` auto-detects agent context and returns JSON output with prime hints


### Changed

- `ox agent prime` and session commands switch to Claude recommended XML output format
- **One daemon per repo** — Daemon identity tied to `repo_id` for isolation across projects
- **Daemon self-restart** — Daemon automatically restarts on version mismatch
- **go-git v6** — CodeDB upgraded from go-git v5 to v6 with comprehensive regression tests
- **Hooks in shared settings** — ox hooks now install to `.claude/settings.json` instead of per-project
- **Agent parent PID tracking** — Instant liveness detection via parent process
- **Parallel team context sync** — Faster sync with parallel fetches and improved health display
- **External packages** — frictionax and agentx migrated to standalone packages
- **Deprecated events.jsonl removed** — Session artifacts simplified

### Fixed

- Auto-repair missing LFS pointers that block ledger push
- Session recovery writes atomically to prevent corrupted raw.jsonl
- Live PIDs never incorrectly considered stale
- Ghost session classification accuracy improved
- Non-blocking search indexing status checks prevent daemon stalls
- Team context search actually executes (was silently skipped due to stale source check)
- Wrong team context selection in multi-team repos prevented
- CodeDB moved to `.sageox/cache/` (out of ledger root)
- IPC timeouts increased for daemon status queries and heartbeat detection
- Agent list works correctly across worktrees
- Legacy cache paths scanned and updated for current layout
- UTC normalization for time comparisons fixes daemon status contradictions
- Bulk cleanup of stale empty recording stubs
- Daemon GC lock acquisition distinguishes lock-exists from other errors
- Hook command made reachable from dispatcher
- CodeDB bypasses go-git extension rejection for repos with unsupported extensions

[0.5.0]: https://github.com/sageox/ox/releases/tag/v0.5.0

## [0.4.1] - 2026-03-12

### Fixed

**`ox session list` no longer silently returns empty**
- Shows which repo was searched when no sessions are found (name + repo ID)
- Tells you when the ledger is unavailable and suggests `ox doctor --fix`
- Shows current directory when run outside a SageOx project
- Debug logging (`-v`) now surfaces why the ledger was skipped

### Added

**`ox session list --json`**
- Structured JSON output for AI coworkers, including `repo_name`, `repo_id`, and `ledger_available`

[0.4.1]: https://github.com/sageox/ox/releases/tag/v0.4.1

## [0.4.0] - 2026-03-09

### Added

**Local code search (CodeDB)**
- Agents can search your codebase locally via a built-in code search engine
- Integrated with the daemon for background indexing and worktree support
- Compact inline results surfaced in `ox status`
- [See how CodeDB came together in just a few days](https://www.youtube.com/watch?v=ODMZyEU3Bz8)

**`ox query` command**
- New top-level command for querying team knowledge directly from the CLI

### Changed
- Daemon preserves uncommitted changes during blue-green GC reclone
- Daemon logs colorized with semantic colors and compact timestamps

### Fixed
- LFS stub files correctly detected during session recording
- Agent-specific recording state prevents cross-agent interference in multi-agent scenarios

[0.4.0]: https://github.com/sageox/ox/releases/tag/v0.4.0

## [0.3.0] - 2026-03-06

### Added

**Semantic search**
- Agents can search over team knowledge via the CLI

**Document import (`ox import`)**
- Import documents into team context
- `--team` flag for explicit team targeting

**Session improvements**
- `ox session regenerate` to re-generate session summaries on demand
- Multi-session status with inflight recording detection
- Workspace path and branch shown in session status
- Redesigned HTML viewer with narrative timeline and semantic phases

**Improvements**
- Various prime improvements to enable better discovery of context
- Sync reliability improvements
- Sync staleness detection and warnings
- All team contexts surfaced to agents with slug-based lookup
- Doctor warnings made actionable for non-technical users
- Agent support tiers and scorecard specs
- Daemon status redesigned with actionable CTAs
- Consolidated environment variables for config overrides
- User-defined REDACT.md rules for filtering sensitive content from sessions
- Metadata improvements and sandbox safety fixes
- Initial work towards supporting Codex

### Fixed
- Codex integration silently absorbing errors and creating empty session files
- Squash merge stomping that lost changes
- Doctor false warnings after fresh `ox init`
- Sparse checkout: `--sparse` on all git add calls, `--autostash` on pulls
- Stale cache paths not rewritten to ledger after prune
- Session start after clear + abort lifecycle edge cases
- RecordFlush cooldown reset on empty buffers
- Duplicate repo detection during `ox init`
- Doctor/status output improved when run outside a git repo
- Daemon startup visibility and performance
- File I/O hardening, clone recovery, and credential safety

[0.3.0]: https://github.com/sageox/ox/releases/tag/v0.3.0

## [0.2.0] - 2026-02-24

### Added

**Redesigned `ox doctor` with timeline TUI**
- Visual timeline showing check progress and results
- Auto-sync ledger health checks detect drift before it causes problems
- Doctor recovery options for common failure modes

**Version update notifications**
- `ox status` and `ox agent prime` notify when a newer release is available
- Update check runs via daemon cache — no extra network calls in the CLI hot path

**Smarter AI coworker context**
- `ox agent prime` now includes user and agent tips for better session guidance
- Intent-to-command guidance field helps coworkers discover the right `ox` command
- Team docs progressive disclosure — coworkers get relevant team context without flooding their context window
- Team instruction files emitted directly into agent context

**Session abort command**
- `ox session abort` discards a session without uploading, useful for throwaway explorations

**Orchestrator detection**
- Detects orchestration layers (e.g., multi-agent setups) via `X-Orchestrator` header
- Improved Amp agent detection accuracy

**Cleaner status output**
- `.sageox/` symlink paths shown as short relative paths instead of full XDG paths
- Repo-specific team context highlighted across `ox` commands

### Changed
- Ledger checkout moved to user data directory (XDG-compliant, keeps repo clean)
- Session HTML compacted — tool calls are collapsed, duration/tool-count noise removed
- Git safety primitives extracted into `internal/gitutil` for reuse
- Daemon sync uses ls-remote pre-check and exponential backoff for resilience
- Better agent ID error messages with diagnostic guidance
- `ox init` now shows `ox sync` as step 2 in next-steps output

### Fixed
- Ghost sessions no longer appear after onboarding
- Session summaries now generated from push-summary for accuracy
- Tool noise filtered from session summarization
- Project-level hook settings checked correctly during install detection
- Team context discoverable without waiting for daemon sync
- Stale PAT in git remote URLs fixed on login/logout
- Daemon config cache no longer clobbers ledger path
- System-injected content classified correctly in raw session data
- Fresh checkout failures in `ox doctor` resolved
- Credential token refresh separated from team discovery in daemon
- Cloud Code project hash uses dashes instead of underscores

[0.2.0]: https://github.com/sageox/ox/releases/tag/v0.2.0

## [0.1.1] - 2026-02-19

### Added
- Pre-built binaries for 6 platforms (curl one-liner install)
- Ed25519 artifact signing

### Changed
- Daemon liveness uses socket-ping instead of flock
- All API calls are endpoint-aware

### Fixed
- `ox sync` now surfaces daemon errors instead of silent success (#9)
- `ox status` crash on empty ledger repos
- `ox doctor --fix` discovers uncloned team contexts
- Git credentials masked in error output

## [0.1.0] - 2026-02-18

Initial public release of the SageOx CLI (`ox`).

### Highlights

- **Session recording**: Capture, view, and export human-AI coding sessions with HTML and Markdown output
- **Team discussion**: Record and transcribe team conversations so arch decisions and product context flows automatically to agents
- **Background daemon**: Automatic git sync for ledgers and team contexts with self-healing clone recovery

[0.1.1]: https://github.com/sageox/ox/releases/tag/v0.1.1
[0.1.0]: https://github.com/sageox/ox/releases/tag/v0.1.0
