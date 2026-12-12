# Commander

One folder for your accounts, tools and repositories, ready for any coding agent.

Choose a session and press enter to open Codex, Claude Code or Pi in its
workspace. Each session defines the accounts and repositories available to the
agent. Agents can read any public Git repository, such as Claude plugins, but
push only to the session repositories. Each launch opens a new chat. In Codex
or Claude Code, use `/resume` to reopen a local conversation from the same
Commander session and agent account, even after a reboot. If you renamed the
session, use `codex resume --all` in its shell to include the old workspace.

```sh
mkdir -p ~/commander && cd ~/commander
curl -fL -o commander https://github.com/plaxtoris/commander/releases/download/latest/commander-$(uname -m)
chmod +x commander && ./commander
```

```
  commander                                                      2 sessions
  ──────────────────────────────────────────────────────────────────────────

  › client      claude · work
    personal    codex · personal
    + new session

    github         alice
    repositories   acme/*

  [enter] start  [e] edit  [r] rename session  [d] delete  [c] check
  [x] export  [i] import  [w] remote control  [q] quit
```

- **Start.** One agent account opens directly. With several, pick the login
  you want. An OpenAI compatible endpoint opens in Pi. Model, effort and
  keyboard shortcuts belong to the native agent. Exiting returns to Commander.
  Each agent gets a private home that still shows your `~/.ssh` folder.
- **New session.** Name it, highlight an agent account and press enter to start.
  Use space to select several agents. Open `accounts & repos` for GitHub
  logins, organizations and repositories. Codex starts with approvals and sandboxing disabled. Pi trusts project files
  for the run. Claude uses bypass permissions as a regular user and requests
  auto mode under root, where its CLI rejects bypass permissions.
- **Edit.** Connect more accounts or change the scope. Choose a GitHub login
  per repository or organization when several can reach it. Changes save
  immediately.
- **Rename.** On the home screen, highlight a session and press `r` to rename it.
  In the account list, highlight a login and press `r` to edit its display name
  across all sessions. The account selector still works with its original value.
  Press enter to save or escape to cancel.
- **Startup.** Each normal launch checks for a Commander release in the background.
  Open windows share concurrent checks and check again hourly. A verified download
  shows `update ready  [u] restart` below the build time on the home screen.
  Press `u` to restart this window, or let the next normal launch apply the
  update. Downloads continue after the menu closes. Open chats keep running.
  The build date and time use Berlin time. Installed tools are checked hourly.
  Use `commander update` to check and apply a release immediately.
- **Accounts.** Commander checks session accounts in the background. Press
  `l` on the home screen to jump to a problem account.
  Its detail lists the sessions using it. Press enter to sign in again for a
  rejected login or retry an inconclusive check. For a missing provider account
  with no direct reconnect, enter opens the session editor. Press `c` on the
  home screen to check all session accounts.
- **Gmail and Calendar.** Add `gmail and calendar` as an account. The first
  time, open the shown Google page, click create and paste the client id and
  client secret from its copy buttons. Then open the sign in link, select all
  and continue. Agents read and change mail and events with
  `commander exec -- google api PATH`, while sending mail, guest invitations
  and calendar sharing stay turned off.
- **Delete.** Press `d` on a session and confirm. To open a shell, run
  `commander session shell NAME`.
- **Export.** Press `x` to save an encrypted `commander.zip` in the Commander
  folder. All sessions and memory start selected. Use space to change the
  selection and enter to save. The archive includes logins for the selected
  sessions and all shared agent settings. For one session, use
  `commander export SESSION` to save `SESSION.zip` in the current folder.
  To migrate SSH, check `~/.ssh (includes private keys)`. The box starts empty.
  Commander includes the user's SSH files, subdirectories and relative links
  within that folder. It skips absolute or external links, sockets and other
  special files. The top level `~/.ssh` must be a directory.
- **Import.** Press `i` to choose a ZIP or enter its path, then enter its
  password. Commander shows the filename and contents. Confirm once with `y`
  to permanently delete every local session, login, chat history, memory and
  shared agent setting. Only the data in that ZIP is restored. This also
  applies to an archive containing just one session or just memory.
  Use the current Commander version to open a ZIP containing SSH.
  Check `restore ~/.ssh` on the confirmation screen
  to add missing files and overwrite matching ones. Other SSH files stay in
  place. An archive containing only SSH restores only that folder.
  Project files and installed tools stay. Close open sessions before importing
  profile data.
  Claude subscriptions require a fresh sign in through Claude Code.
- **Portable.** Commander installs the official CLIs on demand in its tools
  directory. Use `commander update` to update Codex, Claude Code and Pi.
  In a session shell, `codex update`, `claude update` and `pi update`
  update the selected tool through Commander. The hourly check also downloads
  new versions. Ordinary tools use the new version on their next invocation.
  When an agent update is waiting, the home screen shows its name and version.
  Close all chats using that agent and reopen it to use the download.
  Pi lives in `tools/pi/`.

Commander supports Linux and WSL on x86_64 and aarch64 (arm64).
Sessions, Git tasks and local project checks work without Docker. Follow the
project README and run its build or test command in the workspace. Cloning
or pulling a repo does not start its devcontainer.
Use `commander up SESSION/REPO` when you need the project's devcontainer.
It requires a reachable Docker Engine and prints the Docker ID for your editor
and the Commander command for running a process in that container.
Inside that container, `commander-make dev` and `commander-make prd` run
those product targets on the host.

For parallel work, `commander task new SESSION/REPO NAME` creates a worktree.
Use its printed absolute path as the argument to `commander up` if needed.
Commit in the worktree, then run `commander task finish NAME -- CHECK`.
Commander starts the check on the host in the merged worktree before pushing.
Use the repo's check command, such as `make test` or `./scripts/test`. A
check that runs in Docker must mount or build from its current working directory.

## Remote control

Use your phone to start and revisit terminals on this computer. Remote control
is off at startup. Keep Commander open and the computer awake while sharing.

1. Point a public DNS name you control at the router. For WSL 2 using NAT or
   mirrored networking, forward TCP 443 to port 443 on the Windows PC.
   Use one active private Windows network with a stable LAN address.
   For Linux, forward TCP 443 directly to TCP 8443 on the host.
   A public route to the host is required.
2. Press `w` on the home screen or run `commander remote`. Press enter and
   type just the hostname. Mark sessions with space, then press `s` to
   start. Review the existing passkeys and confirm. Shell access starts off.
   On WSL, leave Windows forwarding checked and approve the firewall prompt.
   Commander verifies that Windows reaches this specific WSL listener before
   opening access. It uses localhost in mirrored mode and the guest IPv4 address
   in NAT mode. The Windows helper forwards encrypted traffic while Commander
   is open. If you already manage forwarding yourself, clear the checkbox.
3. Scan the QR code within 60 seconds. Create a passkey on your phone.
   Compare the six digits on both screens and press `y` on the computer
   only if they match. Use `p` for another invitation. Next time, open the
   same HTTPS address and sign in with your passkey.
4. Tap a session tab and start the agent. Type or dictate with the phone
   keyboard, review the draft and tap send. The keyboard button sends keys
   directly. Switching tabs or losing signal keeps terminals running. On the
   computer, press enter on a session to take control and Ctrl + ] to detach.
   Previously opened desktop chats stay separate. Use `/resume` in supported
   agents to open a saved conversation.
5. The lock button signs out. Access expires after five minutes of inactivity
   or twelve hours in total. Select a passkey and press `d` on the computer
   to revoke it, including before starting the server. Press `q` on the
   sharing screen and confirm to stop the server and its terminals.

**Trust and permissions.** Every approved passkey can access all sessions
selected for that run. Passkeys can sync between devices. Treat access like
access to the Linux account. Agents can run code with its permissions, even
with the shell checkbox off. Use a dedicated account without root privileges
and share only the sessions you need. Remote launches skip the SSH link and
the automatic approval flags used by local launches. Keep the installation
and `.remote/` private. That folder holds the hostname, registered public keys
and private TLS material and stays out of session exports.

**Connection problems.** Commander serves the app directly over TLS 1.3.
[Let's Encrypt](https://letsencrypt.org/docs/challenge-types/#tls-alpn-01)
validates the name through TCP 443. Check that every published A and AAAA
record reaches this host and that another HTTPS service is not using the port.
A router behind carrier NAT may lack an inbound route. After an interrupted
Windows shutdown, check for a stale firewall rule named
`Commander remote control`. Commander creates no persistent port proxy.
The router rule stays under your control.

## Shared agent settings

Use `commander config codex config.toml`, `commander config claude settings.json`
or `commander config pi settings.json` to set defaults for all sessions. Omit
the file to print the saved settings. Use `-` to read from standard input. An
empty file clears the saved settings for that agent.

Commander stores these preferences in `.secrets/coding-config.json` in its
installation directory. New launches load the shared settings. When an agent
exits, Commander saves changes it made to its native settings for future
launches. If another session or the config command has already changed that
agent's shared settings, Commander keeps the newer version and reports a
conflict. Logins are selected from the current session. Claude loads its
shared user preferences alongside project settings. To adopt settings from
an existing Claude account profile, import its user settings with
`commander config claude FILE`.

Claude keeps inactive conversations for 36,500 days by default. Set
`cleanupPeriodDays` in its shared settings to choose a shorter retention period.
Chat history is local to this installation. Import permanently deletes it.

Pi remembers the last model and thinking level you chose in each Commander
session, separately for each endpoint. Changes take effect immediately for the
next chat. For a new session or an unavailable model, Commander uses the
shared `defaultModel` if available, then the first model from the endpoint.
Commander reads context and output limits from the endpoint's model catalog and
optional LiteLLM model information. For llama.cpp it uses the configured serving
window even when a model is unloaded. In Pi the footer shows the context window
and the output limit for the current request. `context unknown` means the
endpoint did not publish its window. Pi still uses its internal context estimate.
With `output server default`, the server sizes the reply because no separate
output limit is known. If Pi's context reserve leaves just one token despite
available space, Commander requests up to half the estimated remaining space.
The request stays within the model's output limit and any cap you configured.

Use `/thinking` to select the effort on a model that advertises reasoning.
Commander also checks the templates of loaded llama.cpp models. On supported
templates the thinking budget shares the output allowance with the answer.
If the server ends a reply at its length limit, Pi shows the requested limit
and any reported output count. Tool output previews have their own size limits.

For a catalog with missing metadata, add the known values to your existing
Pi settings with `commander config pi settings.json`. Use the endpoint account
name and the exact model ID. Each field is optional. Published limits take
precedence when smaller.

```json
{
  "endpointModels": {
    "local": {
      "my-model": { "contextWindow": 32768, "maxTokens": 8192, "reasoning": true }
    }
  }
}
```

Commander includes `pi-token-speed` in its release. Every new Pi chat shows
tokens per second in the status bar during a reply and the average when it
finishes. Use `/tps` in Pi to customize the display.

Use the current Commander version to open archives with shared agent settings.
Use these files for preferences and manage logins through the Commander menu.

## Update cleanup

After a successful update check, Commander removes abandoned update downloads.
Private runtime directories for agents and tools live under `.secrets/.runtime`
and are removed when their commands exit. If a command was interrupted, the
updater removes its marked runtime directory after the next system boot. It
also removes marked tool installation staging directories from earlier boots.

The first run of this version records the current boot in a filesystem
attribute. After the next boot, Commander uses one shared lock file for
installation operations and removes the old empty lock files and recognizable
legacy runtime directories during an update check. On filesystems without
extended attributes it keeps the legacy locks. Interrupted imports are kept
for recovery. Session command wrappers are shared by all sessions.

## Development

Use Go 1.27.4, Git and GNU Make on Linux or WSL, or open the development
container. Run `make test` and `make build` to check the code and write one
binary per architecture to `dist/`. Run
`cd dist && ./commander` to try the build with its own sessions and logins.
Installed tools update in the background. Rebuild to update Commander itself.
The source lives in `src/`. Agent guidance comes from `AGENTS.template.md`,
the command reference from `commander.go` and tool pins from `tools.go`.
Use synthetic login fixtures for tests.
CI tests races and real containers on x86_64 and aarch64, publishes a fresh
`latest` release for every build of `main` and installs it on both.

The mobile client lives in `src/remote/web`. It loads the terminal after
sign in. To refresh the bundled MIT assets from the repository root, use
the following commands. Normal builds use the embedded files directly.

```sh
web=src/remote/web
npm install --prefix .data/terminal --ignore-scripts --no-audit --no-fund @xterm/xterm@6.0.0 @xterm/addon-fit@0.11.0
pkgs=.data/terminal/node_modules/@xterm
(for f in xterm/lib/xterm.js addon-fit/lib/addon-fit.js; do
  sed '/^\/\/# sourceMappingURL=/d' "$pkgs/$f"
  echo ';'
done) | gzip -n -9 > "$web/terminal.js.gz"
gzip -n -9 < "$pkgs/xterm/css/xterm.css" > "$web/terminal.css.gz"
cat "$pkgs/xterm/LICENSE" "$pkgs/addon-fit/LICENSE" > "$web/LICENSE.txt"
```
