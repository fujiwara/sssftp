#!/usr/bin/env bash
# lftp.sh VERB ARG...: the verbs through lftp, which has an SFTP
# implementation of its own and runs ssh only as the transport. Logged in
# with the public key; the password in the URL is a placeholder that keeps
# lftp from asking for one.
set -euo pipefail

q() { local s=${1//\\/\\\\}; printf '"%s"' "${s//\"/\\\"}"; }

run() {
    lftp -c "set cmd:fail-exit yes; set net:max-retries 1; set sftp:auto-confirm no;
        set sftp:connect-program \"ssh -a -x $SSH_OPTS\";
        open -u $USER_NAME,unused -p $PORT sftp://$HOST;
        $1"
}

verb=$1
shift
case $verb in
    put)      run "put $(q "$1") -o $(q "/$BUCKET/$2")" ;;
    get)      run "get $(q "/$BUCKET/$1") -o $(q "$2")" ;;
    list)     run "cls -1 $(q "/$BUCKET/$1/")" ;;
    delete)   run "rm $(q "/$BUCKET/$1")" ;;
    rename)   run "mv $(q "/$BUCKET/$1") $(q "/$BUCKET/$2")" ;;
    mkdir)    run "mkdir $(q "/$BUCKET/$1")" ;;
    rmdir)    run "rmdir $(q "/$BUCKET/$1")" ;;
    put_tree) run "mirror -R $(q "$1") $(q "/$BUCKET/$2")" ;;
    resume)   run "put -c $(q "$1") -o $(q "/$BUCKET/$2")" ;;
    *)        echo "unknown verb: $verb" >&2; exit 2 ;;
esac
