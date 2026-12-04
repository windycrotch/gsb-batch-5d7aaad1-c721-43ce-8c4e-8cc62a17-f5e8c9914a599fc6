#!/bin/sh
# Build imece.app and an installer for it: dist/imece.app and
# dist/imece-<version>.pkg, which puts imece.app in /Applications. Opening the
# app opens the setup page in the browser (imece app).
#
# Usage: tools/build-macos-pkg.sh
#
# macOS on Apple Silicon only, like the release it is made from. The app and
# the package are signed ad hoc, not with a Developer ID, and not notarized:
# they install on the Mac that built them, but Gatekeeper blocks them on a Mac
# that downloads them.
set -eu

root=$(cd "$(dirname "$0")/.." && pwd)
cd "$root"

tools/build-release.sh darwin-arm64 >/dev/null
rel=dist/imece-darwin-arm64

version=$(sed -n 's/^const version = "\(.*\)"$/\1/p' cmd/imece/main.go)
[ -n "$version" ] || { echo "no version in cmd/imece/main.go" >&2; exit 1; }
id=com.imece.app

app=dist/imece.app
rm -rf "$app" dist/pkgroot "dist/imece-$version.pkg"
mkdir -p "$app/Contents/MacOS" "$app/Contents/Resources"

# The library stays beside the binary: imece loads it from there only.
cp "$rel/imece" "$rel/libstoolap.dylib" "$app/Contents/MacOS/"
cp tools/macos/launch.sh "$app/Contents/MacOS/imece-launch"
chmod 755 "$app/Contents/MacOS/imece-launch" "$app/Contents/MacOS/imece"
cp tools/macos/imece.icns "$app/Contents/Resources/imece.icns"
cp "$rel/LICENSE-stoolap" "$app/Contents/Resources/"

cat >"$app/Contents/Info.plist" <<EOF
<?xml version="1.0" encoding="UTF-8"?>
<!DOCTYPE plist PUBLIC "-//Apple//DTD PLIST 1.0//EN" "http://www.apple.com/DTDs/PropertyList-1.0.dtd">
<plist version="1.0">
<dict>
	<key>CFBundleName</key><string>imece</string>
	<key>CFBundleDisplayName</key><string>imece</string>
	<key>CFBundleIdentifier</key><string>$id</string>
	<key>CFBundleExecutable</key><string>imece-launch</string>
	<key>CFBundleIconFile</key><string>imece</string>
	<key>CFBundlePackageType</key><string>APPL</string>
	<key>CFBundleVersion</key><string>$version</string>
	<key>CFBundleShortVersionString</key><string>$version</string>
	<key>CFBundleInfoDictionaryVersion</key><string>6.0</string>
	<key>LSMinimumSystemVersion</key><string>13.0</string>
	<key>LSArchitecturePriority</key><array><string>arm64</string></array>
	<!-- No Dock icon: the app is a page in the browser. -->
	<key>LSUIElement</key><true/>
</dict>
</plist>
EOF

xattr -cr "$app"
codesign --force --sign - "$app/Contents/MacOS/libstoolap.dylib" "$app/Contents/MacOS/imece"
codesign --force --sign - "$app"
codesign --verify --deep --strict "$app"

# Install to /Applications only: a relocatable bundle would let Installer
# update a copy of imece.app it finds elsewhere, such as this one in dist/.
mkdir -p dist/pkgroot
cp -R "$app" dist/pkgroot/
pkgbuild --analyze --root dist/pkgroot dist/components.plist >/dev/null
plutil -replace 0.BundleIsRelocatable -bool NO dist/components.plist
pkgbuild --root dist/pkgroot --component-plist dist/components.plist \
	--identifier "$id" --version "$version" --install-location /Applications \
	"dist/imece-$version.pkg" >/dev/null
rm -rf dist/pkgroot dist/components.plist

echo "$app"
echo "dist/imece-$version.pkg"
