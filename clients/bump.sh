#!/usr/bin/env bash
# Bumps every pin of the client compatibility run and of the test backends
# to the latest release that is old enough (clients/README.md, "Versions").
# It edits the files and stops there: a run (./clients/run.sh) says whether
# the bump holds.
#
#   ./clients/bump.sh
set -euo pipefail

cd "$(dirname "$0")"
mise trust --quiet 2>/dev/null || true
mise --cd .. trust --quiet 2>/dev/null || true
mise --cd .. install --quiet
mise install --quiet
eval "$(mise env --shell bash)"

# replace every OLD with NEW on the lines of FILE matching the regexp LINE,
# and report it as a change of WHAT
replace() { # WHAT FILE LINE OLD NEW
    local what=$1
    shift
    [ "$3" = "$4" ] && return
    LINE=$2 OLD=$3 NEW=$4 perl -pi -e 's/\Q$ENV{OLD}\E/$ENV{NEW}/g if /$ENV{LINE}/' "$1"
    grep -E -- "$2" "$1" | grep -qF -- "$4" || { echo "$1: could not replace $3 with $4" >&2; exit 1; }
    echo "  $what: $3 -> $4"
}

# the later of two versions
newer() { printf '%s\n' "$1" "$2" | sort -V | tail -n 1; }

# A release is held back for some days (minimum_release_age in mise.toml,
# which mise applies itself to what it installs): one that is withdrawn or
# tampered with is usually found within that time.
age=$(mise settings get minimum_release_age)
cutoff=$(date -u -d "${age%d} days ago" +%Y-%m-%dT%H:%M:%S)
# the latest of the "DATE VERSION" lines on stdin that is old enough
settled() { awk -v cutoff="$cutoff" '$1 < cutoff {print $2}' | sort -V | tail -n 1; }

# the tools of a mise.toml: the clients and tools of the run in this
# directory, the test backends in the repository's
bump_mise() { # FILE
    local file=$1 tool current latest
    for tool in $(yq -p toml -o json '.tools | keys' "$file" | jq -r '.[]'); do
        current=$(yq -p toml -o json '.tools' "$file" | jq -r --arg t "$tool" '.[$t] | .version? // .')
        latest=$(mise latest "$tool" 2>/dev/null)
        [ -n "$latest" ] || { echo "no release found for $tool" >&2; exit 1; }
        # never back to a release older than the pin
        replace "$tool" "$file" "^\"?$(sed 's/[.+]/\\&/g' <<<"$tool")\"? = " "$current" "$(newer "$current" "$latest")"
    done
}
echo "==> clients/mise.toml"
bump_mise mise.toml
echo "==> mise.toml"
bump_mise ../mise.toml
mise --cd .. install --quiet
mise install --quiet

echo "==> Python"
pypi_settled() {
    curl -fsS "https://pypi.org/pypi/$1/json" |
        jq -r '.releases | to_entries[] | select(.key | test("^[0-9.]+$")) | select(.value | length > 0 and all(.yanked | not))
               | "\(.value[0].upload_time_iso_8601) \(.key)"' | settled
}
bump_pypi() { # FILE PACKAGE VERSION
    current=$(sed -n "s/.*\"$2==\([^\"]*\)\".*/\1/p" "$1")
    replace "$2 ($(basename "$1"))" "$1" '^# dependencies' "$2==$current" "$2==$(newer "$current" "$3")"
}
bump_pypi lib/paramiko_client.py paramiko "$(pypi_settled paramiko)"

# The download: the version is in the URL and in the name the file is kept
# under, and the SHA-256 beside it. Two definitions use it.
echo "==> winscp"
old_version=$(grep -oE 'WinSCP/[0-9.]+/' defs/winscp.yml | cut -d/ -f2)
# The newest stable release that is old enough, from the feed of the files
# of the project, which has a date for each: the latest release alone would
# hide an older one that is due while the latest is still held back. A beta
# or a release candidate has a name that is not just a number.
new_version=$(curl -fsSL 'https://sourceforge.net/projects/winscp/rss?path=/WinSCP' |
    yq -p xml -o json '.rss.channel.item' |
    jq -r '.[] | select(.title | test("^/WinSCP/[0-9.]+/WinSCP-[0-9.]+-Portable\\.zip$"))
           | "\(.pubDate | strptime("%a, %d %b %Y %H:%M:%S UT") | mktime | strftime("%Y-%m-%dT%H:%M:%S")) \(.title | split("/")[2])"' |
    settled)
[ -n "$new_version" ] || { echo "no release of WinSCP found" >&2; exit 1; }
if [ "$old_version" != "$new_version" ] && [ "$(newer "$old_version" "$new_version")" = "$new_version" ]; then
    # SourceForge publishes no SHA-256: this pins what it serves today
    sum=$(curl -fsSL "https://sourceforge.net/projects/winscp/files/WinSCP/$new_version/WinSCP-$new_version-Portable.zip/download" | sha256sum | cut -d' ' -f1)
    for def in defs/winscp.yml defs/winscp-direct.yml; do
        replace "WinSCP sha256 ($(basename "$def"))" "$def" '^ +[0-9a-f]{64} ' "$(grep -oE '^ +[0-9a-f]{64} ' "$def" | tr -d ' ')" "$sum"
        replace "WinSCP ($(basename "$def"))" "$def" 'WinSCP' "$old_version" "$new_version"
    done
fi
