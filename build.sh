#!/bin/sh
# Builds Mind-wire into one folder, mindwire/, holding everything needed to run it, and makes a zip of it to share.
# Run it on the machine you build for (Windows: in Git Bash).
#
#   sh build.sh          with the LadybugDB graph index (needs Go and a C compiler: MinGW-w64 gcc on Windows,
#                        gcc on Linux, Xcode command line tools on Mac). The first build takes a minute or two.
#   sh build.sh plain    without it: pure Go, one file, no C compiler
#
# Result:
#   mindwire/                     the app folder: the exe, the LadybugDB library file, config.example.json, README.md
#   dist/mindwire-<system>.zip    the same files packed for sharing (.tar.gz on Linux and Mac). Your config.json,
#                                 data and workspace are never put in it.
set -e
cd "$(dirname "$0")"
VER=0.23.0   # LadybugDB library version; its vector add-on must exist for the same version
MODE=${1:-ladybug}
APP=mindwire

case "$(uname -s)" in
  MINGW*|MSYS*|CYGWIN*) OS=windows; ARCH=amd64; LIBZIP=liblbug-windows-x86_64.zip; PLAT=win_amd64; EXE=mindwire.exe; LIBFILES="lbug_shared.dll libssl-3-x64.dll libcrypto-3-x64.dll" ;;
  Linux)  OS=linux; EXE=mindwire; LIBFILES="liblbug.so*"
          case "$(uname -m)" in
            aarch64|arm64) ARCH=arm64; LIBZIP=liblbug-linux-aarch64.tar.gz; PLAT=linux_arm64 ;;
            *)             ARCH=amd64; LIBZIP=liblbug-linux-x86_64.tar.gz;  PLAT=linux_amd64 ;;
          esac ;;
  Darwin) OS=mac; EXE=mindwire; LIBFILES="liblbug*.dylib"; LIBZIP=liblbug-osx-universal.tar.gz
          case "$(uname -m)" in arm64) ARCH=arm64; PLAT=osx_arm64 ;; *) ARCH=amd64; PLAT=osx_amd64 ;; esac ;;
  *) echo "unknown system $(uname -s)"; exit 1 ;;
esac

mkdir -p "$APP" dist
NEWEXE="$APP/.new-$EXE"

if [ "$MODE" = plain ]; then
  CGO_ENABLED=0 go build -o "$NEWEXE" .
else
  # 1. the library (downloaded once)
  if [ ! -f lib-ladybug/lbug.h ]; then
    echo "downloading LadybugDB $VER library ($LIBZIP)"
    mkdir -p lib-ladybug
    curl -fL --retry 3 -o "lib-ladybug/$LIBZIP" "https://github.com/LadybugDB/ladybug/releases/download/v$VER/$LIBZIP"
    case "$LIBZIP" in
      *.zip) (cd lib-ladybug && unzip -o -q "$LIBZIP") ;;
      *)     tar -xzf "lib-ladybug/$LIBZIP" -C lib-ladybug ;;
    esac
    rm -f "lib-ladybug/$LIBZIP"
  fi
  # on Windows the library needs OpenSSL's two DLLs; Git for Windows ships them (they are on the PATH in Git Bash)
  if [ "$OS" = windows ]; then
    for d in libssl-3-x64.dll libcrypto-3-x64.dll; do
      [ -f "lib-ladybug/$d" ] || cp "$(command -v $d)" lib-ladybug/ || { echo "$d not found: install Git for Windows"; exit 1; }
    done
  fi
  # 2. the vector add-on, packed into the exe (downloaded once)
  if [ ! -f lbext/libvector.lbug_extension ]; then
    echo "downloading the vector add-on for $PLAT"
    mkdir -p lbext
    curl -fL --retry 3 -o lbext/libvector.lbug_extension "https://extension.ladybugdb.com/v$VER/$PLAT/vector/libvector.lbug_extension"
  fi
  # 3. build. The path is quoted because the project folder may have a space in its name.
  LIB="$(pwd)/lib-ladybug"
  [ "$OS" = windows ] && LIB="$(pwd -W)/lib-ladybug"
  export CGO_ENABLED=1 CGO_CFLAGS="'-I$LIB'"
  case "$OS" in
    windows) export CGO_LDFLAGS="'-L$LIB' -llbug_shared" ;;
    linux)   export CGO_LDFLAGS="'-L$LIB' -llbug -lstdc++ -lm -Wl,-rpath,\$ORIGIN" ;;
    mac)     export CGO_LDFLAGS="'-L$LIB' -llbug -lc++ -Wl,-rpath,@executable_path" ;;
  esac
  go build -tags "ladybug system_ladybug" -o "$NEWEXE" .
fi

# put the new exe in place; on Windows this fails while the agent is running
if ! mv -f "$NEWEXE" "$APP/$EXE" 2>/dev/null; then
  echo "The new build is ready as $NEWEXE, but $APP/$EXE is in use. Stop Mind-wire and run this script again."
  exit 1
fi
for f in $LIBFILES; do rm -f "$APP"/$f; done
if [ "$MODE" != plain ]; then
  for f in $LIBFILES; do cp -f lib-ladybug/$f "$APP/"; done     # the library files must sit next to the exe
fi
cp -f config.example.json README.md "$APP/"

# the package to share: program files only
NAME="mindwire-$OS-$ARCH"
[ "$MODE" = plain ] && NAME="$NAME-plain"
FILES="$EXE config.example.json README.md"
[ "$MODE" != plain ] && FILES="$FILES $(cd "$APP" && ls $LIBFILES)"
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
