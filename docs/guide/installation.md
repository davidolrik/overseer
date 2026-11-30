# Installation

## Homebrew (Recommended) {#homebrew}

overseer ships as a cask: `Overseer.app` goes to `/Applications` and the
`overseer` command is linked into Homebrew's `bin`. The bundle is what lets
macOS remember permission grants across upgrades (see
[macOS permission prompts](/troubleshooting/macos-tcc-prompts)).

```sh
brew install --cask davidolrik/tap/overseer
```

To start overseer when you log in, and keep it running:

```sh
overseer service install
```

To update later:

```sh
brew upgrade --cask overseer
```

A running daemon is hot-reloaded into the new version, keeping its tunnels.

### Upgrading from the formula {#formula-to-cask}

Versions before 2.11 were a Homebrew formula, started with `brew services`.
Homebrew does not move an installed formula over to a cask by itself — `brew
upgrade` just leaves the old version in place — so do it once by hand:

1. Stop and remove the formula:

   ```sh
   brew services stop overseer
   brew uninstall overseer
   ```

1. Install the cask and the login service:

   ```sh
   brew install --cask davidolrik/tap/overseer
   overseer service install
   ```

1. If your companion scripts read other apps' data (for example `op`), grant
   **Full Disk Access** to `/Applications/Overseer.app`. The grant you made for
   the old binary was tied to its path and no longer applies; remove that
   stale entry while you are there. See
   [macOS permission prompts](/troubleshooting/macos-tcc-prompts).

::: tip More than one overseer on the same Mac
A mise install, a manual download and the cask can coexist: each is a
complete `Overseer.app`, and macOS treats them as the same application, so
permission grants apply to all of them. Two things decide which one actually
runs. The first `overseer` on your `PATH` is the client you talk to, and the
login service runs the executable `overseer service install` was invoked
through — `overseer service status` shows which. Keep those two pointing at
the same install, or `overseer version` will warn about a client and daemon
that differ.
:::

## mise {#mise}

[mise](https://mise.jdx.dev/) is a polyglot runtime manager. It handles versioning and updates automatically.

```sh
mise use --global github:davidolrik/overseer@latest
```

To update later:

```sh
mise upgrade overseer
```

## go install {#go-install}

If you have Go installed:

```sh
go install go.olrik.dev/overseer@latest
```

This installs to your `$GOPATH/bin` directory (usually `~/go/bin`). Make sure it's in your `PATH`.

## Manual Download {#manual}

Every release on the [GitHub releases page](https://github.com/davidolrik/overseer/releases/latest)
ships the files below.

### macOS disk image

`overseer_Darwin_universal.dmg` holds one `Overseer.app` that runs on both
Apple Silicon and Intel. Open the image, drag `Overseer.app` to the
`Applications` link next to it, then put the command on your `PATH`:

```sh
ln -s /Applications/Overseer.app/Contents/MacOS/overseer /usr/local/bin/overseer
```

The image and the app are notarized, so macOS opens them without complaint.

### Archives

The macOS archives contain `Overseer.app` plus `bin/overseer`, a symlink into
it; the Linux archives contain the `overseer` executable. Extract one and add
its `bin` directory (macOS) or the executable (Linux) to your `PATH`:

```sh
# Example for macOS (Apple Silicon)
mkdir -p ~/.local/overseer
curl -L https://github.com/davidolrik/overseer/releases/latest/download/overseer_Darwin_arm64.tar.gz | tar xz -C ~/.local/overseer
ln -s ~/.local/overseer/bin/overseer ~/.local/bin/overseer
```

| File | Platform |
|------|----------|
| `overseer_Darwin_universal.dmg` | macOS (Apple Silicon and Intel), drag-and-drop install |
| `overseer_Darwin_arm64.tar.gz` | macOS (Apple Silicon) |
| `overseer_Darwin_x86_64.tar.gz` | macOS (Intel) |
| `overseer_Linux_arm64.tar.gz` | Linux (ARM64) |
| `overseer_Linux_x86_64.tar.gz` | Linux (x86_64) |

## Verify Installation

```sh
overseer version
```

## Run as a Login Service {#service}

By default the daemon is started on demand by the first `overseer` command that
needs it. To have it start when you log in, and be restarted if it ever exits
unexpectedly, install it as a service:

```sh
overseer service install
```

On macOS this registers a LaunchAgent in your user session; it shows up under
**System Settings → General → Login Items & Extensions** as "Overseer". A
daemon that is already running is handed over to the service without
disconnecting its tunnels. `overseer start`, `stop`, `restart` and `reload`
keep working and go through the service manager.

```sh
overseer service status     # is it installed and running?
overseer service uninstall  # stop the daemon and remove the service
```

The service does not run a fixed executable. It runs through a link,
`~/.config/overseer/bin/overseer`, that overseer points at the executable the
daemon was last started from: `service install` sets it, and `overseer
reload`, `restart` and `start` move it to the overseer they were run from. So
after upgrading, whether through Homebrew, mise or a new download, a plain
`overseer reload` from the new install moves the service over, tunnels
included. Install the service from the overseer you want to keep — for a
Homebrew install that is the one on your `PATH`. `overseer service status`
shows where the link points. The daemon's log is written to
`~/Library/Logs/overseer.log`.

## Next Steps

Continue to the [Quick Start](/guide/quick-start) to set up your first configuration.
