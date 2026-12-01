#!/usr/bin/env bash
# curl.sh VERB ARG...: the verbs through curl, whose SFTP is libssh2's.
# Logged in with the access key as user name and password.
set -euo pipefail

q() { local s=${1//\\/\\\\}; printf '"%s"' "${s//\"/\\\"}"; }
url() { printf 'sftp://%s:%s/%s' "$HOST" "$PORT" "$(jq -rn --arg k "$1" '$k | split("/") | map(@uri) | join("/")')"; }
c() { curl -fsS --user "$ACCESS_KEY:$SECRET_KEY" --hostpubsha256 "${HOST_FINGERPRINT#SHA256:}" "$@"; }
# a command without a transfer: it is sent before the listing of /, which
# is dropped
quote() { c -o /dev/null -Q "$1" "$(url "")"; }

verb=$1
shift
case $verb in
    put)    c -T "$1" "$(url "$BUCKET/$2")" ;;
    resume) c -C - -T "$1" "$(url "$BUCKET/$2")" ;;
    get)    c -o "$2" "$(url "$BUCKET/$1")" ;;
    list)   c -l "$(url "$BUCKET/$1")/" ;;
    delete) quote "rm $(q "/$BUCKET/$1")" ;;
    rename) quote "rename $(q "/$BUCKET/$1") $(q "/$BUCKET/$2")" ;;
    mkdir)  quote "mkdir $(q "/$BUCKET/$1")" ;;
    rmdir)  quote "rmdir $(q "/$BUCKET/$1")" ;;
    *)      echo "unknown verb: $verb" >&2; exit 2 ;;
esac
