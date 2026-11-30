# macOS: "overseer would like to access data from other apps"

If a companion script reads data belonging to another app — for example calling
`op` to fetch a secret from 1Password, or reading a file inside another app's
container — macOS shows this dialog:

> **"Overseer" would like to access data from other apps.**

Clicking **Allow** does not make it go away: the dialog comes back on the next
companion run. On recent macOS versions it may not appear at all, and the
companion simply fails with `operation not permitted` (for `op`, this shows up
as 1Password asking to "add an account manually" until the companion times
out).

## The fix: grant Overseer.app Full Disk Access once

1. Open **System Settings → Privacy & Security → Full Disk Access**.
2. Click **`+`**.
3. Pick `Overseer.app`. For a Homebrew install it is in `/Applications`; for
   other installs it is the `Overseer.app` inside the extracted archive
   (press **⇧⌘G** and paste the path).
4. Toggle the entry on.
5. Restart the daemon so the new permission applies: `overseer restart`.

Because overseer is an application bundle, macOS records this grant against
the bundle identifier `dev.olrik.overseer`, not against a file path. It
survives upgrades and keeps working if the bundle moves.

## What is going on

macOS records consent decisions in TCC (Transparency, Consent, and Control).
Four facts about how TCC treats overseer explain everything on this page:

1. **overseer is the process being judged.** Companion scripts are started with
   macOS "responsibility" disclaimed, so the companion wrapper — the overseer
   executable itself — is the responsible process for everything the script
   runs. When `op` reads 1Password's container, macOS asks whether *overseer*
   may do so, not `op` and not your terminal.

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

4. **TCC identifies an `.app` bundle by its bundle identifier, and a bare
   executable by its path.** Up to version 2.9 overseer shipped as a bare
   executable, so a grant was tied to the resolved path of the binary and
   silently died whenever that path changed — on every Homebrew or mise
   upgrade, since both install into a versioned directory. From 2.10 overseer
   is `Overseer.app`, identified by `dev.olrik.overseer` wherever it lives.

If you granted Full Disk Access to a pre-2.10 binary, that entry is now stale.
Remove it and add `Overseer.app` instead.

## Checking what TCC is doing

TCC's attribution lines are only logged at info/debug level, so pass
`--info --debug`. Use the full path to `log`; in zsh, `log` is shadowed by a
shell builtin.

```sh
/usr/bin/log show --last 30m --info --debug --style compact \
  --predicate 'process == "tccd" AND eventMessage CONTAINS "overseer"'
```

Lines to look for:

- `IDENTITY_ATTRIBUTION: identifier = dev.olrik.overseer, type 0` — TCC sees
  the bundle. `type 1` with a path instead means a bare executable is running;
  check which `overseer` is on your `PATH`.
- `Handling access request to kTCCServiceSystemPolicyAllFiles ... Allowed
  (System Set)` — the Full Disk Access grant was found and the read proceeds.
- `... kTCCServiceSystemPolicyAllFiles ... Denied` followed by a
  `kTCCServiceSystemPolicyAppData` request — no grant; you are about to get
  the dialog, or a silent denial.

## Development builds

A binary produced by a plain `go build` is only ad-hoc signed and not a bundle,
so TCC treats every rebuild as a program it has never seen. The "access data
from other apps" check is refused silently, and a companion script that calls
`op` sits on 1Password's "No accounts configured... Do you want to add an
account manually now?" prompt until the companion times out. Run from a
terminal, the same script works, because there the terminal app is the one
being judged.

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
