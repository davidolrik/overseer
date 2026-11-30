#!/bin/sh
# Turn the freshly built macOS executable into Overseer.app.
#
# goreleaser builds the binary straight into
# <dist>/<build>/Overseer.app/Contents/MacOS/overseer and runs this script as a
# post-build hook. The script completes the bundle around that executable,
# signs it (when CODESIGN_IDENTITY is set), notarizes and staples it (when the
# Apple credentials are set), and finally copies the finished bundle to
# <dist>/app-<os>-<arch>/, a path the archive configuration can name without
# knowing goreleaser's build directory layout.
#
# Why a bundle: macOS TCC identifies an executable inside an .app by its bundle
# identifier, so a Full Disk Access grant follows dev.olrik.overseer across
# upgrades and install locations. A bare executable is identified by its path
# and loses the grant whenever the path changes.
#
# Usage: bundle.sh <binary> <version> <bundle-version> <os> <arch> <snapshot>
set -eu

BINARY=$1
VERSION=$2
BUNDLE_VERSION=$3
OS=$4
ARCH=$5
SNAPSHOT=$6

HERE=$(cd "$(dirname "$0")" && pwd)
LOGO="$HERE/../../docs/public/overseer.png"
APP=$(cd "$(dirname "$BINARY")/../.." && pwd)
CONTENTS="$APP/Contents"
DIST=$(cd "$(dirname "$APP")/.." && pwd)
OUT="$DIST/app-$OS-$ARCH"

case "$APP" in
*.app) ;;
*)
	echo "bundle.sh: $BINARY is not inside an .app bundle" >&2
	exit 1
	;;
esac

# A release that is not signed and notarized would be stopped by Gatekeeper
# on every machine Homebrew installs it on (the cask download is quarantined),
# so a release build without the credentials is refused outright. Snapshots
# are local and may skip both.
if [ "$SNAPSHOT" != "true" ]; then
	if [ -z "${CODESIGN_IDENTITY:-}" ] || [ -z "${APPLE_ID:-}" ] || [ -z "${APPLE_APP_PASSWORD:-}" ] || [ -z "${APPLE_TEAM_ID:-}" ]; then
		echo "bundle.sh: release builds must be signed and notarized; set CODESIGN_IDENTITY, APPLE_ID, APPLE_APP_PASSWORD and APPLE_TEAM_ID" >&2
		exit 1
	fi
fi

cp "$HERE/Info.plist" "$CONTENTS/Info.plist"
plutil -replace CFBundleShortVersionString -string "$VERSION" "$CONTENTS/Info.plist"
plutil -replace CFBundleVersion -string "$BUNDLE_VERSION" "$CONTENTS/Info.plist"
printf 'APPL????' >"$CONTENTS/PkgInfo"

# The app icon is built from the project logo, the same image the
# documentation uses, so there is one master. iconutil wants an .iconset
# folder with fixed file names; sizes larger than the master are left out
# rather than upscaled.
ICONSET=$(mktemp -d)/Overseer.iconset
mkdir -p "$ICONSET" "$CONTENTS/Resources"
for size in 16 32 128 256 512; do
	sips -z "$size" "$size" "$LOGO" --out "$ICONSET/icon_${size}x${size}.png" >/dev/null
	double=$((size * 2))
	if [ "$double" -le 512 ]; then
		sips -z "$double" "$double" "$LOGO" --out "$ICONSET/icon_${size}x${size}@2x.png" >/dev/null
	fi
done
iconutil -c icns -o "$CONTENTS/Resources/Overseer.icns" "$ICONSET"
rm -rf "$ICONSET"

if [ -n "${CODESIGN_IDENTITY:-}" ]; then
	# Releases are timestamped (notarization requires it); snapshot builds
	# skip the timestamp so a local build never has to reach Apple.
	if [ "$SNAPSHOT" = "true" ]; then
		TIMESTAMP="--timestamp=none"
	else
		TIMESTAMP="--timestamp"
	fi
	codesign --sign "$CODESIGN_IDENTITY" --options runtime \
		--entitlements "$HERE/entitlements.plist" "$TIMESTAMP" --force --verbose "$APP"
else
	echo "Skipping code signing (CODESIGN_IDENTITY not set)"
fi

if [ -n "${APPLE_ID:-}" ] && [ -n "${APPLE_APP_PASSWORD:-}" ] && [ -n "${APPLE_TEAM_ID:-}" ]; then
	echo "Notarizing $APP..."
	ditto -c -k --keepParent "$APP" "$APP.zip"
	xcrun notarytool submit "$APP.zip" --apple-id "$APPLE_ID" --password "$APPLE_APP_PASSWORD" \
		--team-id "$APPLE_TEAM_ID" --wait
	rm "$APP.zip"
	xcrun stapler staple "$APP"
else
	echo "Skipping notarization (credentials not set)"
fi

rm -rf "$OUT"
mkdir -p "$OUT"
cp -R "$APP" "$OUT/"
echo "Bundle ready: $OUT/$(basename "$APP")"
