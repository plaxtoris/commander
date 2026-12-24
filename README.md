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

  [enter] start  [n] new  [e] edit  [r] rename session  [d] delete
  [c] check accounts  [t] tools  [x] export  [i] import  [q] quit
```

- **Start.** One agent account opens directly. With several, pick the login
  you want. An OpenAI compatible endpoint opens in Pi. Choose a model and
  reasoning effort in the agent. Commander remembers your choice for that
  login across sessions and restarts. Exiting returns to Commander.
  Each agent gets a private home that still shows your `~/.ssh` folder.
- **New session.** Press `n`, name the session and press enter on an agent
  account to start. Use space to select several agents. Press `a` to add one.
  Open `accounts & repos` for GitHub logins, organizations and repositories.
  With no accounts yet, you can also create an empty session there.
  Codex starts with approvals and sandboxing disabled. Pi trusts project files
  for the run. Claude uses bypass permissions as a regular user and requests
  auto mode under root, where its CLI rejects bypass permissions.
- **Edit.** Connect more accounts or change the scope. Choose a GitHub login
  per repository or organization when several can reach it. Changes save
  immediately.
- **Rename.** On the home screen, highlight a session and press `r` to rename it.
  In the account list, highlight a login and press `r` to edit its display name
  across all sessions. The account selector still works with its original value.
  Press enter to save or escape to cancel.
- **Startup.** Each normal launch checks Commander and the tools you use in
  the background. Windows share concurrent checks and check again hourly.
  Use `commander menu` to skip this check. A verified release
  shows `update ready  [u] restart` below the build time on the home screen.
  Press `u` to restart this window, or let the next normal launch apply the
  update. Downloads continue after the menu closes. Open chats keep running.
  The build date and time use Berlin time.
- **Tools.** Press `t` for versions, progress and problems. Press `r` to retry.
  The progress bar counts completed steps. A failed check can leave a working
  version in place. Use `commander update` to check and apply a release now.
  Use `commander setup` to repair incomplete installations.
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
- **Delete.** Press `d` on a session and confirm to remove its chats and
  containers. Project files and connected logins stay.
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
  Project files stay. Close open sessions before importing profile data.
  The preview lists the tools needed by the selected accounts. After restoring
  the profile, Commander installs missing tools and updates those already
  present. The local catalog supplies the packages for this machine.
  If a download fails, retry from `t` without importing again.
- **Portable.** Commander installs the official CLIs on demand in its tools
  directory. Use `commander update` to update Codex, Claude Code and Pi.
  In a session shell, `codex update`, `claude update` and `pi update`
  update the selected tool through Commander. Agent downloads must report the
  requested version before activation. Ordinary tools use the new version
  on their next invocation.
  When an agent update is waiting, the home screen shows its name and version.
  Close all chats using that agent and reopen it to use the download.
  Pi lives in `tools/pi/`.

### Moving logins to a trusted device

Update Commander on both devices first. Export a fresh ZIP after your last
chat. The encrypted file includes the selected Codex login cache and any
available Claude Code subscription login in the Commander profile. It also
carries selected API keys. Use a strong password and protect the ZIP like a
password. Delete it after you verify the move.

The native clients handle authentication. An older archive may contain only
the Claude account name. An expired or revoked login, a provider check or
token rotation on another device can require signing in again. Press `l` for
account issues. Chat history, project trust and device settings stay local.

## Commands

Run `commander help` for the overview or `commander session --help` for
examples. Each command accepts `--help`. Use `commander session` to list
sessions and `commander session shell NAME` to open a shell. In a session,
`commander task` lists its tasks. The explicit `list` forms work too.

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

## Shared agent settings

Use `/model` in Codex or Claude Code and press enter to save your choice.
Claude Code also supports `/effort` and remembers effort separately for each
model. In Pi use `/model` and `/thinking`. New chats use the saved choice for
the selected Codex login, Claude login or Pi endpoint, even if the previous
chat is still open. Choices marked for this chat only stay temporary.
Personal choices stay on this installation. Shared defaults travel in exports.

Use `commander config codex config.toml`, `commander config claude settings.json`
or `commander config pi settings.json` to set defaults for all sessions.
Saved model and effort choices take precedence over these defaults. Omit
the file to print the saved settings. Use `-` to read from standard input. An
empty file clears the saved settings for that agent.

Commander stores these preferences in `.secrets/coding-config.json` in its
installation directory. New launches load the shared settings. When an agent
exits, Commander saves changes to its other native settings for future
launches. If another session or the config command has already changed that
agent's shared settings, Commander keeps the newer version and reports a
conflict. Logins are selected from the current session. Claude loads its
shared user preferences alongside project settings. To adopt settings from
an existing Claude account profile, import its user settings with
`commander config claude FILE`.

Claude keeps inactive conversations for 36,500 days by default. Set
`cleanupPeriodDays` in its shared settings to choose a shorter retention period.
Chat history is local to this installation. Import permanently deletes it.

On the first launch after upgrading, Pi starts with the current session's
previous choice for that endpoint. If there is no saved model or it is
unavailable, Commander uses the shared `defaultModel` if available, then
the first model from the endpoint.
Commander reads context and output limits from the endpoint's model catalog and
optional LiteLLM model information. For llama.cpp it uses the configured serving
window even when a model is unloaded. In Pi the footer shows the context window
and the output limit for the current request. `context unknown` means the
endpoint did not publish its window. Pi still uses its internal context estimate.
With `output server default`, the server sizes the reply because no separate
output limit is known. If Pi's context reserve leaves just one token despite
available space, Commander requests up to half the estimated remaining space.
The request stays within the model's output limit and any cap you configured.

OpenRouter checks credit against the requested maximum before generating a reply.
For models with OpenRouter's `top_provider` metadata, Commander defaults to 32,768
output tokens per request and keeps the model's context window unchanged.
Set `maxTokens` under `endpointModels` to raise or lower the default within the
model's limits. If the remaining credit does not cover the maximum, Pi says so
and retries up to three times, each time with half the limit. The next prompt
starts with the full limit again. Batch only models are not listed.

With more than 16 models, Pi shows the startup header and skips the full list
of models and resources. Use `/model` to browse the catalog or set `quietStartup`
to `false` in Pi settings to show the full list at startup.

Use `/thinking` to select the effort. Commander reads the model catalog and
checks the templates of loaded llama.cpp models. If a vLLM model omits its
reasoning capabilities, Commander sends a single period to `/tokenize` at
different effort levels. Pi offers levels that produce distinct token sequences.
These checks use no chat history and generate no answers. On supported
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
