#!/usr/bin/env bash
# winscp.sh VERB ARG...: the verbs through WinSCP's scripting, run under
# Wine. Each call is one session: a script that opens it, runs the
# commands given as arguments, and exits. Logged in with the access key as
# user name and password. Transfers use WinSCP's defaults, so a large
# upload goes to a temporary name and is renamed, and times are set after
# an upload.
set -euo pipefail

# Wine maps Z: to the root directory
win() { printf 'Z:%s' "${1//\//\\}"; }
# a script argument is double-quoted, with a quote inside doubled
q() { printf '"%s"' "${1//\"/\"\"}"; }

session() {
    local script=$STATE_DIR/session.txt
    {
        echo "option batch abort"
        echo "option confirm off"
        echo "open sftp://$ACCESS_KEY:$SECRET_KEY@$HOST:$PORT/ -hostkey=\"ssh-ed25519 255 ${HOST_FINGERPRINT#SHA256:}\""
        printf '%s\n' "$@"
        echo "exit"
    } > "$script"
    local run=(wine "$TOOLS/winscp/WinSCP.com" /ini=nul "/log=$(win "$STATE_DIR/winscp.log")" "/script=$(win "$script")")
    # WinSCP.com starts WinSCP.exe, a GUI program that needs a display even
    # when it never shows a window
    [ -n "${DISPLAY:-}" ] || run=(xvfb-run -a "${run[@]}")
    "${run[@]}" < /dev/null | tr -d '\r'
}

verb=$1
shift
case $verb in
    put)      session "put ${WINSCP_PUT_OPTIONS:-} $(q "$(win "$1")") $(q "/$BUCKET/$2")" ;;
    get)      session "get $(q "/$BUCKET/$1") $(q "$(win "$2")")" ;;
    # an entry's line starts with its permissions; the rest is the session's chatter
    list)     session "ls $(q "/$BUCKET/$1/")" | grep -E '^[-dD]' | grep -Ev ' \.\.?$' ;;
    delete)   session "rm $(q "/$BUCKET/$1")" ;;
    rename)   session "mv $(q "/$BUCKET/$1") $(q "/$BUCKET/$2")" ;;
    mkdir)    session "mkdir $(q "/$BUCKET/$1")" ;;
    rmdir)    session "rmdir $(q "/$BUCKET/$1")" ;;
    resume)   session "put -resume $(q "$(win "$1")") $(q "/$BUCKET/$2")" ;;
    put_tree) session "put ${WINSCP_PUT_OPTIONS:-} $(q "$(win "$1")\\*") $(q "/$BUCKET/$2/")" ;;
    *)        echo "unknown verb: $verb" >&2; exit 2 ;;
esac
