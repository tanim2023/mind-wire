#!/bin/sh
# Builds Mind-wire into one folder, mindwire/, holding everything needed to run it, and makes a zip of it to share.
# Run it on the machine you build for (Windows: in Git Bash). It needs Go and nothing else: no C compiler.
#
#   sh build.sh
#
# Result:
#   mindwire/                     the app folder: the exe, config.example.json, README.md
#   dist/mindwire-<system>.zip    the same files packed for sharing (.tar.gz on Linux and Mac). Your config.json,
#                                 data and workspace are never put in it.
set -e
cd "$(dirname "$0")"
APP=mindwire

case "$(uname -s)" in
  MINGW*|MSYS*|CYGWIN*) OS=windows; ARCH=amd64; EXE=mindwire.exe ;;
  Linux)  OS=linux; EXE=mindwire
          case "$(uname -m)" in aarch64|arm64) ARCH=arm64 ;; *) ARCH=amd64 ;; esac ;;
  Darwin) OS=mac; EXE=mindwire
          case "$(uname -m)" in arm64) ARCH=arm64 ;; *) ARCH=amd64 ;; esac ;;
  *) echo "unknown system $(uname -s)"; exit 1 ;;
esac

mkdir -p "$APP" dist
NEWEXE="$APP/.new-$EXE"
CGO_ENABLED=0 go build -o "$NEWEXE" .

# put the new exe in place; on Windows this fails while the agent is running
if ! mv -f "$NEWEXE" "$APP/$EXE" 2>/dev/null; then
  echo "The new build is ready as $NEWEXE, but $APP/$EXE is in use. Stop Mind-wire and run this script again."
  exit 1
fi
# library files that earlier versions needed beside the exe (the LadybugDB graph index) are no longer used
rm -f "$APP"/lbug_shared.dll "$APP"/libssl-3-x64.dll "$APP"/libcrypto-3-x64.dll "$APP"/liblbug.so* "$APP"/liblbug*.dylib
cp -f config.example.json README.md "$APP/"

# the package to share: program files only
NAME="mindwire-$OS-$ARCH"
FILES="$EXE config.example.json README.md"
rm -f "dist/$NAME.zip" "dist/$NAME.tar.gz"
if [ "$OS" = windows ]; then
  LIST=$(for f in $FILES; do printf "'%s'," "$APP/$f"; done)
  powershell.exe -NoProfile -Command "Compress-Archive -Path ${LIST%,} -DestinationPath 'dist/$NAME.zip' -Force"
  PKG="dist/$NAME.zip"
else
  tar -czf "dist/$NAME.tar.gz" -C "$APP" $FILES
  PKG="dist/$NAME.tar.gz"
fi
echo "built $APP/$EXE"
echo "to share: $PKG"
