#!/bin/sh
# Print the Helm chart's slicer values (charts/bambuctl/values.yaml) for a
# Bambu Studio release: its Ubuntu 24.04 AppImage, with the SHA-256 GitHub
# records for it.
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
	| "slicer:",
	  "  version: \"\($tag | ltrimstr("v"))\"",
	  "  url: \(.browser_download_url)",
	  "  sha256: \((.digest // "") | ltrimstr("sha256:"))"'
