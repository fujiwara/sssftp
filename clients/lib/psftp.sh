#!/usr/bin/env bash
# psftp.sh VERB ARG...: the verbs through PuTTY's psftp in batch mode.
# Logged in with the access key as user name and password.
set -euo pipefail

# a batch argument is double-quoted, with a quote inside doubled
q() { printf '"%s"' "${1//\"/\"\"}"; }

batch() {
    printf '%s\n' "$@" > "$STATE_DIR/batch.txt"
    psftp -P "$PORT" -l "$ACCESS_KEY" -pw "$SECRET_KEY" -hostkey "$HOST_FINGERPRINT" \
        -batch -b "$STATE_DIR/batch.txt" "$HOST"
}

verb=$1
shift
case $verb in
    put)      batch "put $(q "$1") $(q "/$BUCKET/$2")" ;;
    get)      batch "get $(q "/$BUCKET/$1") $(q "$2")" ;;
    # an entry's line starts with its permissions; the rest is chatter
    list)     batch "ls $(q "/$BUCKET/$1")" | grep -E '^[-d]' | grep -Ev ' \.\.?$' ;;
    delete)   batch "del $(q "/$BUCKET/$1")" ;;
    rename)   batch "mv $(q "/$BUCKET/$1") $(q "/$BUCKET/$2")" ;;
    mkdir)    batch "mkdir $(q "/$BUCKET/$1")" ;;
    rmdir)    batch "rmdir $(q "/$BUCKET/$1")" ;;
    put_tree) batch "put -r $(q "$1") $(q "/$BUCKET/$2")" ;;
    resume)   batch "reput $(q "$1") $(q "/$BUCKET/$2")" ;;
    *)        echo "unknown verb: $verb" >&2; exit 2 ;;
esac
