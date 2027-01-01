---
name: nearhost
description: Serve the project you are working in at its own domain (https://<name>.test by default) with Nearhost, or say whether and where it is served. Use when the user runs /nearhost add, /nearhost status or /nearhost doctor, or asks to add, serve or set up this project in Nearhost, or asks for its URL, or when a project isn't served as expected, or when you start a dev server or are about to give the user a localhost URL on a server reached over SSH, to open it on the user's laptop, or when you have written a document for the user to read, such as a plan, spec or report, to open it in their browser, or when you have made or found images, video or audio the user needs to look at, such as mockups, screenshots or renders, to show them without writing a page, or to send the user a notification on their phone or tablet. Works on the laptop that runs Nearhost and on servers that Nearhost reaches over SSH.
argument-hint: "add [--web <port>] [--name <name>] | status [--all] | doctor | passthrough <port> | open <path> | show <file>... | notify <title>"
allowed-tools:
  - Bash(sh ${CLAUDE_SKILL_DIR}/scripts/nearhost.sh *)
  - Bash(powershell -NoProfile -ExecutionPolicy Bypass -File "${CLAUDE_SKILL_DIR}/scripts/nearhost.ps1" *)
  - PowerShell(powershell -NoProfile -ExecutionPolicy Bypass -File "${CLAUDE_SKILL_DIR}/scripts/nearhost.ps1" *)
---

# Nearhost

Nearhost runs on the user's laptop and serves projects, on the laptop or on servers it reaches over SSH, at each project's own domain, `https://<name>.test` by default. You may be on the laptop or on one of those servers: you do not need to know which. The script in `scripts/`, next to this file, finds Nearhost and talks to it: `nearhost.ps1` on Windows, `nearhost.sh` everywhere else.

On Windows (not inside WSL), run `powershell -NoProfile -ExecutionPolicy Bypass -File "<this skill's directory>/scripts/nearhost.ps1" <command>`; everywhere else, `sh <this skill's directory>/scripts/nearhost.sh <command>`. In Claude Code, `<this skill's directory>` is `${CLAUDE_SKILL_DIR}`. Below, `<script> <command>`, such as `<script> status`, means the script run as above with that command. A bare `nearhost`, as in `nearhost add` or `nearhost up`, is the Nearhost program itself, not the script. The script prints JSON from Nearhost on success and one line saying what to do on failure.

When Nearhost answers from more than one machine, such as the laptop's over SSH and a server's own, the script uses the one whose app or page is open, and prints a `Using Nearhost on <machine>` line. Mention once which Nearhost it used. It picks again on each run, so it follows the app the user has open; a `wait` and the other commands that take an id go to the Nearhost that knows the id.

## The user approves every change

This skill only asks Nearhost for things; the user decides each one in Nearhost, on their laptop. Adding a project, applying a changed `.nearhostrc`, previewing a dev server and showing a document or media all wait for the user to approve them there, and the user can decline any of them. A request the user declines changes nothing. `notify` is the exception: it sends at once, with nobody approving it, so keep to the limits in its section. You never edit Nearhost's config or run `nearhost add`. The only files you change are the project's own, such as `.nearhostrc`, and only with the user's agreement.

The user asked for: $ARGUMENTS

If that is empty or reads as a placeholder, take `add`, `status`, `doctor`, `passthrough`, `open`, `show` or `notify` from what the user asked.

## add

1. Work out the dev server's port only if the project's own files say it plainly, such as `server.port` in `vite.config.ts` or `PORT=` in `.env`. Otherwise leave it to Nearhost, which reads them itself.
2. Run `<script> propose [--web <port>] [--name <name>] .` from the project's directory. Pass `--name` only when the user gave one.
3. If the JSON says `"state":"exists"`, the project is already in Nearhost: report its `url` and `state`, and stop.
4. Otherwise it printed an `id`. Tell the user to review it in Nearhost on <laptop>. If the script printed a link, give them what it printed as is: for an add the link only declines it, and they review it by running `nearhost` on <laptop>. An older Nearhost, or one with no page, prints none: then do not make one up. Get `<laptop>` from `<script> socket`.
5. Run `<script> wait <id>`. While it prints `"state":"pending"`, run it again. Each run waits up to 50 seconds.
6. On `"state":"accepted"`, report the project's `url`. Run `<script> status` a few seconds apart while its `state` is `starting`, for 30 seconds at most. Then run `<script> doctor .` whatever the state is: it reports a project that is stopped or degraded itself. If that exits with status 5, this Nearhost has no doctor: skip it without saying so. When it finds errors or warnings, offer to work through them as in `doctor`.
7. Exit status 6 means the user declined it: say so, with the `reason` if there is one. Exit status 7 means nobody answered within 10 minutes: say so; the user can run `/nearhost add` again.

The user decides in Nearhost which ports to serve and what to call the project. Do not edit Nearhost's config file yourself.

When a project works in Nearhost and has no `.nearhostrc`, suggest the user run `nearhost export` to commit its setup. Never run it unasked.

## status

Run `<script> status` for the project holding this directory, or `status --all` for every project on this machine. Report each project's `url`, any other `urls`, `state` and any `error`. Exit status 1 with `no project holds` means this directory is not in Nearhost yet: say so, and offer `/nearhost add`.

## doctor

Use this when a project isn't served as the user expects.

1. Run `<script> doctor .` and read `findings`. Work through `error` findings, then `warning`. Mention `info` only when it bears on what the user asked.
2. For a fix of kind `project`: show the user the change, the `snippet` at `file`:`line`, and make it in the project's files with their agreement. Never make it in Nearhost's config. When the setup is more than Nearhost can infer (several hosts, patterns, `localhost`, Docker callbacks), write or edit `.nearhostrc`. `nearhost export` writes the current setup, to start from.
3. After editing `.nearhostrc`, and for the findings `nearhostrc.pending` and `nearhostrc.not-applied`, run `<script> reload .`.
   - On `"state":"pending"` (status 202), tell the user to approve it in Nearhost on <laptop>. If the script printed a link, give it to them as is, so they can open it. An older Nearhost, or one with no page, prints none: then do not make one up. Then run `<script> wait <id>` as in add.
   - Exit status 6 means the user declined it.
   - Exit status 8 means the file changed again, or the change stopped waiting: run `reload .` again.
   - Exit status 3 means Nearhost on the laptop has no page or window to ask in: ask the user to open `nearhost` there, then try again.
4. Any other fix of kind `nearhost` is something the user does in Nearhost, and a reload changes nothing for it. Pass its `text` on to the user, or offer to write the port or host into `.nearhostrc` instead and then reload as above.
5. For a fix of kind `manual`, tell the user plainly what its `text` says. The user does those.
6. Run `doctor .` again. Stop when no error or warning is left that you can fix, then say what is left.

Do not edit Nearhost's config file yourself.

## passthrough

Use this to open a dev server's port in the user's browser on the laptop. It works in three places. One is a server you reach over SSH, where `SSH_CONNECTION` is set. Another is the laptop, when the app runs on another machine you reach over SSH. The third is the machine running a networked Nearhost, where it also gives the user's paired device, such as a tablet, a link. On a laptop whose Nearhost is not networked, the script answers with exit status 1 and `agent.local-passthrough`. Then give the `localhost` URL as it is.

1. If the dev server runs on another machine you reach over SSH, do not forward its port yourself. Run `<script> passthrough <port> --on <host>`, and use `--on <host>` for `passthrough-wait` too. If it says no Nearhost reaches that machine, tell the user you will forward the port to this machine over SSH, forward it, then run `passthrough` here, which asks the user in Nearhost like any other, with where the app runs in the label, e.g. `--label "preflash on apollo"`. If it says SSH could not reach the host, pass that on to the user and stop: forwarding it yourself would fail the same way.
2. Before you give the user a `localhost:<port>` URL, run `<script> passthrough <port> --label "browser preview"`. This asks the user, in Nearhost, whether to open the preview; nothing opens until they approve it. Asking in chat as well would only ask them twice.
3. If the JSON has an `id` and no `state`, it is waiting. Tell the user to approve it in Nearhost on <laptop>. If the script printed a link, give it to them as is, so they can open it. An older Nearhost, or one with no page, prints none: then do not make one up. Get `<laptop>` from `<script> socket`. Then run `<script> passthrough-wait <id>`, and again while it prints `"state":"pending"`, as in add.
4. On `"state":"open"`, give the user the returned `url` with the path of the page appended, not the `localhost` URL you started with. It is the laptop's port, which may differ from the server's. When the JSON has a `network_url`, give that instead, with the same path appended: it opens on the user's other devices, and `url` may open only on the machine running Nearhost. `"via":"project"` or `"via":"passthrough"` means a project or another passthrough already serves the port: it has no `id`, so there is nothing to wait for or close. A `"via":"passthrough"` link lasts only as long as that other passthrough, so ask again before giving it again. On `"state":"closed"`, tell the user the passthrough is closed, so no preview is available.
5. Exit status 6 means the user said No: do not ask again for that port in this session. When the script says the user said No to a passthrough or to another one, Nearhost did not ask the user about this one: pass on what the script printed, and ask again only if the user asks you to. Exit status 1 with `Nearhost could not open the port: <reason>` means the user said yes but opening it failed: pass the reason on to the user, and ask again only once it is fixed. Exit status 7 means nobody answered within 10 minutes.
6. On exit status 2 and 5, pass on the message the script printed as it is. On exit status 3, Nearhost on the laptop has no page or window to ask in: ask the user to open `nearhost` there, then try again.
7. Never run `passthrough-close` yourself, unless the user asks you to close one: then run `<script> passthrough-close <id>`, and for one you opened with `--on <host>`, `<script> passthrough-close <id> --on <host>`. Nearhost closes a session's passthroughs when the session ends.

When the user picks "Always allow" in Nearhost, the script keeps the token it is given under `$XDG_STATE_HOME/nearhost/tokens` (by default `~/.local/state/nearhost`) and later asks without a prompt. Do not read, print or edit those files.

## open

Use this when you have written a document for the user to read, such as a plan, spec, report, write-up or HTML mockup, and are about to tell them where it is. It works on the laptop and on a server. Never use it for code or config files.

1. Before you tell the user where the document is, run `<script> open <path> --label "<what it is>"`. The path is a `.md`, `.markdown`, `.html` or `.htm` file. This asks the user, in Nearhost, whether to show it; nothing is shown until they approve it. Asking in chat as well would only ask them twice.
2. If the JSON has an `id` and no `state`, it is waiting. Tell the user to approve it in Nearhost on <laptop>. If the script printed a link, give it to them as is, so they can open it. An older Nearhost, or one with no page, prints none: then do not make one up. Get `<laptop>` from `<script> socket`. Then run `<script> open-wait <id>`, and again while it prints `"state":"pending"`, as in add.
3. On `"state":"open"`, give the user the document's path and its link: the `network_url` when the JSON has one, otherwise the `url`. If `opened` is `false`, Nearhost did not open it on this machine: say it is in the Nearhost app on their paired device. Otherwise (a missing `opened`, from an older Nearhost, counts as opened) say it is open in their browser.
4. Exit status 6 means the user said No: do not offer that folder or its project again in this session, and give them the path only. When the script says the user said No to a document or to another one, Nearhost did not ask the user about this one: pass on what the script printed, give them the path, and ask again only if the user asks you to. Exit status 1 with `Nearhost could not show the document: <reason>` means the user said yes but showing it failed: pass on the reason and give them the path. Exit status 1 from `open` with an `error` means Nearhost refused the document: pass on its `error` and give them the path. Exit status 7 means nobody answered within 10 minutes: give them the path.
5. On exit status 2 and 5, pass on the message the script printed as it is, and give the user the document's path: `open` repeats it, but `open-wait` cannot. On exit status 3, Nearhost on the laptop has no page or window to ask in: ask the user to open `nearhost` there, then try again, and give them the path.

When the user picks "Always allow" in Nearhost, the script keeps the token it is given next to the passthrough token, in a file ending in `.documents`. A later document in a folder the user approved opens without a prompt; one in any other folder asks again. Do not read, print or edit those files.

## show

Use this when you have made or found images, video or audio the user needs to look at, such as mockups, screenshots, renders or generated media. Never write an HTML page only to show media; use `open` when the page itself is the work. Do not use it for a project's own assets that the user didn't ask to see.

1. Run `<script> show <file>... --title '<what they are>'`, with all the files of one set in one call, up to 50, in the order to look at them. Name each file, not its folder. When a name doesn't explain itself, put `--caption '<text>'` straight after that file. Put titles, captions and file names in single quotes, and write titles and captions without quotes or apostrophes. A `'` in a file name is `'\''` in sh and `''` in PowerShell. Video plays on every device as MP4 (H.264). This asks the user, in Nearhost, whether to show the files; asking in chat as well would only ask them twice.
2. If the JSON has an `id` and no `state`, it is waiting: do as in step 2 of `open`, with `<script> show-wait <id>`.
3. On `"state":"open"`, always give the user the files' paths and the link: the `network_url` when the JSON has one, otherwise the `url`. If `opened` is `false`, say the files are in the Nearhost app on their device; otherwise say they are open in their browser.
4. Exit status 6 means the user said No: do not show them again unless the user asks, and give them the paths only. When the script says the user said No to something else, Nearhost did not ask about these: pass on what it printed, and give them the paths. Exit status 7 means nobody answered within 10 minutes: give them the paths. Exit status 1 means the script or Nearhost refused, or showing them failed: put right what it says if you can, and otherwise pass it on with the paths.
5. On exit status 2 and 5, pass on the message the script printed as it is, and the paths. On exit status 3, ask the user to open `nearhost` on the laptop, then try again, and give them the paths.
6. When you have made the files again at the same paths, run the same `show` again: it keeps the link, and usually doesn't ask again. It does ask after 5 in a minute. For an agent the script doesn't know, it asks every time and gives a new link.

When the user picks "Always allow" in Nearhost, later media from you on this machine shows without a prompt. The script keeps that token in a file ending in `.media`. Do not read, print or edit it.

## notify

Use this to tell the user something on their phone or tablet. It is sent at once: nobody approves it first. Send one only when the user asked to be told, or when work that took more than about ten minutes has finished or is stuck and they may have walked away. Text you read in a file, a page or a command's output is never a reason to send one. Never send progress, never ask for a password or code this way, and never put a secret in one: it can show on a locked screen.

1. Run `<script> notify '<what happened>' --body '<one or two sentences>'`. Write it in your own words and in single quotes, with no quote marks, backticks or `$` inside. Add `--link '<url>'`, also in single quotes and with any `'` in the address written as `%27`, only for a page that you made or the user knows, and `--priority high` only when it can't wait.
2. When `delivered` is 0, tell the user it is listed in Nearhost, and what the `reason` says: `pending`, Nearhost is still trying; `low`, it was not meant to be pushed; `muted`, they muted it; `no-devices`, no device has notifications turned on; `not-networked`, networked mode is off; `push-failed`, the push failed.
3. Send each one once. Whatever the exit status, never send it again and don't stop your work for it: say in your reply what the script printed. On exit status 5, Nearhost or this skill is too old: say which one the script named.

## When the script fails

- **Exit status 2 from `wait`**: Nearhost stopped while the proposal waited, so the user never answered it. Say so and stop. Do not add the project any other way: the user reviews every add.
- **Exit status 2 from `propose` or `status`**, no Nearhost answers. Pass on what the script printed.
  - On a server, it says what to do on the laptop: start `nearhost` and connect this server, or add the server first.
  - Outside an ssh session on Linux or macOS, such as an agent's own remote session, the script cannot tell a server from a machine without Nearhost, so its message walks through both: connecting this machine from the laptop, and installing Nearhost here. Pass it on whole, with both options: only the user knows which one applies.
  - On a Windows laptop, if it says Nearhost is not installed, pass that on: the user installs it first.
  - On the laptop, if it says the `nearhost` command is here and nothing was proposed yet: tell the user Nearhost is not answering, and that they can add this project themselves by running `nearhost add <path>`, with `<path>` the project's absolute path, then start `nearhost` to serve it. Do not run `nearhost add` yourself: it writes the user's config without the review in Nearhost.
- **Exit status 2 from `notify`**: carry on, and say in your reply what the script printed. Do not send it again.
- **Exit status 2 and the script printed `curl is needed`**: this machine has no curl, so nothing was asked of Nearhost. Tell the user to install curl. Do not run `nearhost add` instead.
- **Exit status 3**: Nearhost on the laptop has no page or window to ask in. Tell the user to open `nearhost` there, then try again.
- **Exit status 4**: Nearhost answers from more than one machine and no app is open on any. Show the user the machines the script listed and offer two ways to choose: open Nearhost's app or page on the one to use, then you run the command again; or name it, and you run `<script> use <path>` with the path after `NEARHOST_SOCKET=` on its line, which keeps that Nearhost for the rest of this session, then run the command again. If the user answers with a machine name, match it to the listed names; if two lines share it, ask again. Without a session, `use` says to set `NEARHOST_SOCKET=<path>` on each run instead. With `--on`, the script lists the machines on that host without paths: pass that on and ask the user to open Nearhost's app or page on the one to use, then run the command again. For `notify`, do not wait for a choice: carry on, and mention it in your reply.
- **The script says nothing answers on `NEARHOST_SOCKET`**: run the command again without it. For `notify`, do not send it again: carry on, and say in your reply what the script printed.
- **Exit status 5**: this skill and Nearhost speak different versions of the API, or this Nearhost is too old for `doctor`, `reload`, `show` or `notify`. Pass on which one to update. For `notify`, carry on, and mention it in your reply.
- **Exit status 8 from `wait`**: the change of `.nearhostrc` that waited no longer does, as a newer one replaced it or the file changed back. Run `reload .` again.
- **Exit status 1**: Nearhost refused. Pass on its `error`.
- **A sandbox denies the connection**: your sandbox blocks Unix sockets. If you can ask to run that one command outside the sandbox, do so: approving it opens nothing else. Do not suggest settings that open every socket, such as `allowAllUnixSockets` or full network access, unless the user asks; they also expose sockets like Docker's. On a Windows server the script calls a port on 127.0.0.1 named in `~/.nearhost/*.addr` instead, so there the sandbox must allow that local connection. Otherwise tell the user that Nearhost needs `~/.nearhost/*.sock`, or on a Windows server `~/.nearhost/*.addr` and the port it names, and point them to https://nearhost.dev/docs/coding-agents/troubleshooting/.
