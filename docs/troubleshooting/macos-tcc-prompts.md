# macOS: "overseer would like to access data from other apps"

If a companion script reads data belonging to another app — for example calling
`op` to fetch a secret from 1Password, or reading a file inside another app's
container — macOS shows this dialog:

> **"overseer" would like to access data from other apps.**

Clicking **Allow** does not make it go away: the dialog comes back on the next
companion run. On recent macOS versions it may not appear at all, and the
companion simply fails with `operation not permitted` (for `op`, this shows up
as 1Password asking to "add an account manually" until the companion times
out).

## What is going on

macOS records consent decisions in TCC (Transparency, Consent, and Control).
Four facts about how TCC treats overseer explain everything on this page:

1. **overseer is the process being judged.** Companion scripts are started with
   macOS "responsibility" disclaimed, so the companion wrapper — the overseer
   binary itself — is the responsible process for everything the script runs.
   When `op` reads 1Password's container, macOS asks whether *overseer* may do
   so, not `op` and not your terminal.

2. **The check is Full Disk Access first, then App Data.** The sandbox first
   asks TCC whether the responsible process has Full Disk Access
   (`kTCCServiceSystemPolicyAllFiles`). If it does, the read is allowed and
   nothing else is consulted. Only otherwise does it fall through to the App
   Data service (`kTCCServiceSystemPolicyAppData`), which is what the dialog
   belongs to. **App Management** is a different service (modifying other
   apps' bundles) and is never consulted, so granting it does nothing here.

3. **App Data has no switch in System Settings.** The Privacy & Security pane
   does not list this service, so the dialog is the only way to grant it — and
   a grant made through the dialog is scoped to the responsible process that
   asked. Every companion run is a fresh wrapper process, so every run asks
   again. Full Disk Access is the only persistent permission that covers it.

4. **TCC identifies overseer by its absolute path.** overseer is a plain
   executable, not an `.app` bundle, so TCC keys its decisions on the *resolved*
   path of the binary — symlinks are followed, both by the file picker in
   System Settings and by TCC at runtime. The code signature is verified
   against the stored record but is not what the record is looked up by: the
   same signed binary at a different path has no grant.

Point 4 is what makes upgrades painful. A Homebrew install lives at
`/opt/homebrew/Cellar/overseer/<version>/bin/overseer`, and a mise install at
`~/.local/share/mise/installs/github-davidolrik-overseer/<version>/overseer`.
Every release is a new path, so a grant made for one version is silently dead
after the next upgrade, leaving a stale entry in the Full Disk Access list.

## The fix: Full Disk Access on a path that never changes

### 1. Pick the path

The path you grant must be the **real file** macOS will execute, and it must
stay the same across upgrades. Symlinks do not help: System Settings resolves
them when you pick the file, and TCC resolves them when overseer runs.

**Homebrew.** `/opt/homebrew/bin/overseer` is a symlink into the Cellar. If you
pick it, System Settings will show the resolved Cellar path — that is expected
and correct for the version you have installed right now. The grant stops
working after `brew upgrade overseer`, so either re-add the new Cellar path
after each upgrade, or keep a copy of the binary at a fixed path and run the
daemon from that copy instead:

```sh
mkdir -p ~/.local/libexec
cp "$(readlink -f /opt/homebrew/bin/overseer)" ~/.local/libexec/overseer
```

Repeat the `cp` after each upgrade; because the path does not change, the grant
survives. If you use `brew services`, the launchd job runs the Cellar binary,
so the copy only helps when you start the daemon yourself with
`~/.local/libexec/overseer start`.

**mise.** Same situation: the `latest` symlink resolves to the versioned
directory. Copy the binary to a fixed path as above, or re-add the new
versioned path after each `mise upgrade`.

### 2. Grant the binary Full Disk Access

1. Open **System Settings → Privacy & Security → Full Disk Access**.
2. Click **`+`**.
3. Press **⇧⌘G** and paste the path from the previous step.
4. Toggle the entry on.
5. Restart the daemon so the new permission applies: `overseer restart`.

Grants made here are recorded as "System Set" and are honored on every run,
unlike the dialog's **Allow** button.

## Checking what TCC is doing

TCC's attribution lines are only logged at info/debug level, so pass
`--info --debug`. Use the full path to `log`; in zsh, `log` is shadowed by a
shell builtin.

```sh
/usr/bin/log show --last 30m --info --debug --style compact \
  --predicate 'process == "tccd" AND eventMessage CONTAINS "overseer"'
```

Lines to look for:

- `IDENTITY_ATTRIBUTION: identifier = /path/to/overseer, type 1` — the path TCC
  is keying on. This is the path to grant.
- `Handling access request to kTCCServiceSystemPolicyAllFiles ... Allowed
  (System Set)` — the Full Disk Access grant was found and the read proceeds.
- `... kTCCServiceSystemPolicyAllFiles ... Denied` followed by a
  `kTCCServiceSystemPolicyAppData` request — no grant for this path; you are
  about to get the dialog, or a silent denial.

## Development builds

A binary produced by a plain `go build` is only ad-hoc signed, so its code
signature changes with every build and TCC refuses the stored record even if
the path matches. The "access data from other apps" check is then refused
silently, and a companion script that calls `op` sits on 1Password's "No
accounts configured... Do you want to add an account manually now?" prompt
until the companion times out. Run from a terminal, the same script works,
because there the terminal app is the one being judged.

`mise run host:install` builds a snapshot with goreleaser, exactly the way
releases are built, and signs it when `CODESIGN_IDENTITY` is set. Put the same
Developer ID the releases use in `mise.local.toml` (it is not committed):

```toml
[env]
CODESIGN_IDENTITY = "Developer ID Application: Your Name (TEAMID)"
```

The bundle is placed in `.host/Overseer.app` in the repository, registered
with mise as version `host`, made the active version, and the daemon is
reloaded. Grant `.host/Overseer.app` Full Disk Access once, as described
above. Because neither the bundle identifier nor the signing identity changes
from build to build, the grant survives rebuilds. `mise run host:uninstall`
switches back to the released version.
