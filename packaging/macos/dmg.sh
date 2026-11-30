#!/bin/sh
# Pack a finished Overseer.app into a disk image for people who install by
# hand: open the image, drag the app to the Applications link next to it.
#
# The image is signed, notarized and stapled on its own. Notarizing the app
# inside is not enough: a downloaded image is quarantined and Gatekeeper
# assesses the image before anything in it can run.
#
# Usage: dmg.sh <Overseer.app> <output.dmg> <snapshot>
set -eu

APP=$1
OUT=$2
SNAPSHOT=$3

if [ "$SNAPSHOT" != "true" ]; then
	if [ -z "${CODESIGN_IDENTITY:-}" ] || [ -z "${APPLE_ID:-}" ] || [ -z "${APPLE_APP_PASSWORD:-}" ] || [ -z "${APPLE_TEAM_ID:-}" ]; then
		echo "dmg.sh: release images must be signed and notarized; set CODESIGN_IDENTITY, APPLE_ID, APPLE_APP_PASSWORD and APPLE_TEAM_ID" >&2
		exit 1
	fi
fi

STAGE=$(mktemp -d)
cp -R "$APP" "$STAGE/"
ln -s /Applications "$STAGE/Applications"

rm -f "$OUT"
hdiutil create -quiet -volname "Overseer" -srcfolder "$STAGE" -fs HFS+ -format UDZO -ov "$OUT"
rm -rf "$STAGE"

if [ -n "${CODESIGN_IDENTITY:-}" ]; then
	if [ "$SNAPSHOT" = "true" ]; then
		TIMESTAMP="--timestamp=none"
	else
		TIMESTAMP="--timestamp"
	fi
	codesign --sign "$CODESIGN_IDENTITY" "$TIMESTAMP" --force --verbose "$OUT"
else
	echo "Skipping code signing (CODESIGN_IDENTITY not set)"
fi

if [ -n "${APPLE_ID:-}" ] && [ -n "${APPLE_APP_PASSWORD:-}" ] && [ -n "${APPLE_TEAM_ID:-}" ]; then
	echo "Notarizing $OUT..."
	xcrun notarytool submit "$OUT" --apple-id "$APPLE_ID" --password "$APPLE_APP_PASSWORD" \
		--team-id "$APPLE_TEAM_ID" --wait
	xcrun stapler staple "$OUT"
else
	echo "Skipping notarization (credentials not set)"
fi

echo "Image ready: $OUT"
