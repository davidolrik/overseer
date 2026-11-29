# Installation

## Homebrew (Recommended) {#homebrew}

```sh
brew install davidolrik/tap/overseer
```

To start overseer as a background service:

```sh
brew services start overseer
```

To update later:

```sh
brew upgrade overseer
```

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

Download a precompiled binary from the [GitHub releases page](https://github.com/davidolrik/overseer/releases/latest), extract it, and move it to a directory in your `PATH`:

```sh
# Example for macOS (Apple Silicon)
curl -L https://github.com/davidolrik/overseer/releases/latest/download/overseer_darwin_arm64.tar.gz | tar xz
sudo mv overseer /usr/local/bin/
```

### Available Binaries

| Binary | Platform |
|--------|----------|
| `overseer_darwin_arm64.tar.gz` | macOS (Apple Silicon) |
| `overseer_darwin_amd64.tar.gz` | macOS (Intel) |
| `overseer_linux_arm64.tar.gz` | Linux (ARM64) |
| `overseer_linux_amd64.tar.gz` | Linux (x86_64) |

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

The service runs the `overseer` executable the install command was invoked
through, so install it from the overseer you want to keep — for a Homebrew
install that is the one on your `PATH`. The daemon's log is written to
`~/Library/Logs/overseer.log`.

## Next Steps

Continue to the [Quick Start](/guide/quick-start) to set up your first configuration.
