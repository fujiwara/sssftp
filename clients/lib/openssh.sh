#!/usr/bin/env bash
# openssh.sh VERB ARG...: the verbs through OpenSSH's sftp in batch mode,
# logged in with the public key.
set -euo pipefail

# a batch argument is double-quoted, with a quote or backslash inside escaped
q() { local s=${1//\\/\\\\}; printf '"%s"' "${s//\"/\\\"}"; }

# batch mode echoes each command; the rest is the command's output
batch() {
    # shellcheck disable=SC2086
    printf '%s\n' "$@" | sftp -q $SSH_OPTS -P "$PORT" -b - "$USER_NAME@$HOST" | { grep -v '^sftp> ' || true; }
}

verb=$1
shift
case $verb in
    put)      batch "put $(q "$1") $(q "/$BUCKET/$2")" ;;
    get)      batch "get $(q "/$BUCKET/$1") $(q "$2")" ;;
    list)     batch "ls -1 $(q "/$BUCKET/$1")" ;;
    delete)   batch "rm $(q "/$BUCKET/$1")" ;;
    rename)   batch "rename $(q "/$BUCKET/$1") $(q "/$BUCKET/$2")" ;;
    mkdir)    batch "mkdir $(q "/$BUCKET/$1")" ;;
    rmdir)    batch "rmdir $(q "/$BUCKET/$1")" ;;
    put_tree) batch "put -r $(q "$1") $(q "/$BUCKET/$2")" ;;
    resume)   batch "reput $(q "$1") $(q "/$BUCKET/$2")" ;;
    *)        echo "unknown verb: $verb" >&2; exit 2 ;;
esac
