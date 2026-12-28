#!/bin/bash
# Prints the index.json that Silo reads as a plugin repository.
# Usage: tools/index.sh <SHA256SUMS of the release>
set -euo pipefail
manifest="$(dirname "$0")/../manifest.json"
repo=https://github.com/izzseezzs/book-silo-plugin
jq --rawfile sums "$1" --arg repo "$repo" '
  # Silo reads these as numbers in an index, unlike in manifest.json.
  {"ADMIN_FORM_CONTROL_UNSPECIFIED": 0,
     "ADMIN_FORM_CONTROL_TEXT": 1,
     "ADMIN_FORM_CONTROL_TEXTAREA": 2,
     "ADMIN_FORM_CONTROL_PASSWORD": 3,
     "ADMIN_FORM_CONTROL_NUMBER": 4,
     "ADMIN_FORM_CONTROL_SWITCH": 5,
     "ADMIN_FORM_CONTROL_SELECT": 6,
     "ADMIN_FORM_CONTROL_MULTI_SELECT": 7} as $controls
  | "\($repo)/releases/download/v\(.version)" as $release
  | {plugins: [{
      manifest: (del(.checksum) | (.. | objects | select(has("control")).control) |= ($controls[.] // error("unknown control \(.)"))),
      repo_url: $repo,
      binaries: ($sums | split("\n") | map(select(. != "") | split("  ")
        | {key: (.[1] | sub("^silo-chaptarr-linux-"; "linux/")), value: {url: "\($release)/\(.[1])", checksum: .[0]}})
        | from_entries)
    }]}
  | if (.plugins[0].binaries | length) == 2 then . else error("expected two binaries") end' "$manifest"
