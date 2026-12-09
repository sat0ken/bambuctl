#!/bin/sh
# Print the lines of deploy/slicer.env for a Bambu Studio release: its
# Ubuntu 24.04 AppImage, with the SHA-256 GitHub records for it.
#   scripts/slicer-release.sh          the latest release
#   scripts/slicer-release.sh TAG      a release by tag, e.g. v02.04.00.70
# Needs the gh command (or GH_TOKEN in GitHub Actions).
set -eu
if [ $# -gt 0 ]; then
	path=repos/bambulab/BambuStudio/releases/tags/$1
else
	path=repos/bambulab/BambuStudio/releases/latest
fi
gh api "$path" --jq '
	.tag_name as $tag
	| [.assets[] | select(.name | test("ubuntu.*24\\.04.*\\.AppImage$"; "i"))]
	| if length == 0 then error("\($tag) に Ubuntu 24.04 の AppImage がありません") else .[0] end
	| "SLICER_VERSION=\($tag | ltrimstr("v"))",
	  "SLICER_URL=\(.browser_download_url)",
	  "SLICER_SHA256=\((.digest // "") | ltrimstr("sha256:"))"'
