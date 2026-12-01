#!/usr/bin/env bash
# Runs SFTP clients that real deployments use against sssftp in front of a
# local S3-compatible server. See clients/README.md.
#
#   ./clients/run.sh [client...]     default: every client in clients/defs
#   BACKEND=s3rp ./clients/run.sh    default: versitygw
set -euo pipefail

PORT=${PORT:-7422}
BACKEND_PORT=${BACKEND_PORT:-7470}
BACKEND=${BACKEND:-versitygw}

cd "$(dirname "$0")/.."   # repo root
ROOT=$(pwd)
WORK=$ROOT/clients/work
RESULTS=$WORK/results
rm -rf "$RESULTS" "$WORK/out" "$WORK/state" "$WORK/backend"
mkdir -p "$RESULTS" "$WORK/fixtures" "$WORK/keys" "$WORK/backend"

if [ "$#" -gt 0 ]; then
    CLIENTS=("$@")
else
    CLIENTS=()
    for f in clients/defs/*.yml; do CLIENTS+=("$(basename "$f" .yml)"); done
fi

# Nothing of the caller's AWS configuration reaches a helper's curl.
for v in $(compgen -e AWS_); do unset "$v"; done

# what the client definitions, the scenarios and the helpers read
export HOST=127.0.0.1 PORT
export BACKEND_ENDPOINT=http://127.0.0.1:$BACKEND_PORT
# password login: the access key of the backend
case $BACKEND in
    versitygw)
        # the root account versitygw is started with
        export ACCESS_KEY=SSSFTPCLIENTKEY00000
        export SECRET_KEY=sssftpclientsecret000000000000000000000k
        EXPECTED=clients/expected.tsv
        ;;
    s3rp)
        # the key of the tenant "main", fixed in s3rp's s3tests-harness
        export ACCESS_KEY=S3RPMAINKEY000000000
        export SECRET_KEY=s3rpmainsecret0000000000000000000000000k
        EXPECTED=clients/expected-s3rp.tsv
        ;;
    *)
        echo "unknown backend: $BACKEND (versitygw or s3rp)" >&2
        exit 2
        ;;
esac
# public key login: a user of the gateway's static user file
export USER_NAME=compat
export KEY_FILE=$WORK/keys/id_ed25519
export KNOWN_HOSTS=$WORK/keys/known_hosts
export FIXTURES=$WORK/fixtures
export LIB=$ROOT/clients/lib
# where a definition's setup keeps a client mise has no package for
export TOOLS=$WORK/tools

echo "==> installing tools (mise, pinned in mise.toml and clients/mise.toml)"
mise trust --quiet 2>/dev/null || true
mise --cd clients trust --quiet 2>/dev/null || true
# A download or its verification fails now and then; what is installed
# stays, so another attempt goes on from there.
mise_install() {
    for attempt in 1 2 3; do
        mise "$@" install && return 0
        echo "mise install failed (attempt $attempt)" >&2
        sleep 5
    done
    return 1
}
mise_install
mise_install --cd clients
# the tools under test, runn, yq, jq and the root mise.toml's backends
eval "$(mise --cd clients env --shell bash)"
export PATH=$ROOT/clients/bin:$PATH

echo "==> generating fixtures"
[ -f "$FIXTURES/1k.bin" ] || head -c 1024 /dev/urandom > "$FIXTURES/1k.bin"
[ -f "$FIXTURES/2k.bin" ] || head -c 2048 /dev/urandom > "$FIXTURES/2k.bin"
# what an upload of 2k.bin that was cut off half way would have left
[ -f "$FIXTURES/2k.head.bin" ] || head -c 1024 "$FIXTURES/2k.bin" > "$FIXTURES/2k.head.bin"
# several parts of the gateway's multipart upload (8 MiB each) and a rest
BIG=$((64 * 1024 * 1024 + 12345))
[ -f "$FIXTURES/big.bin" ] && [ "$(wc -c < "$FIXTURES/big.bin")" = "$BIG" ] || head -c "$BIG" /dev/urandom > "$FIXTURES/big.bin"
if [ ! -d "$FIXTURES/tree" ]; then
    mkdir -p "$FIXTURES/tree/sub/deep"
    for i in $(seq 1 20); do echo "$i" > "$FIXTURES/tree/f$i.txt"; done
    for i in $(seq 1 10); do echo "sub $i" > "$FIXTURES/tree/sub/s$i.txt"; done
    echo deep > "$FIXTURES/tree/sub/deep/d.txt"
fi
export TREE_FILES=31

# the key of the public key user. sssftp makes its host key itself.
[ -f "$KEY_FILE" ] || ssh-keygen -q -t ed25519 -N '' -C compat -f "$KEY_FILE"
# what the OpenSSH-based clients are run with: nothing of the caller's
# configuration, this key only, and the gateway's host key required
export SSH_OPTS="-F /dev/null -i $KEY_FILE -o IdentitiesOnly=yes -o UserKnownHostsFile=$KNOWN_HOSTS -o StrictHostKeyChecking=yes -o BatchMode=yes"

cat > "$WORK/users.json" <<JSON
{"users": [{
  "name": "$USER_NAME",
  "authorized_keys": ["$(cat "$KEY_FILE.pub")"],
  "home_directory": "/",
  "s3": {"endpoint": "$BACKEND_ENDPOINT", "region": "us-east-1",
         "access_key_id": "$ACCESS_KEY", "secret_access_key": "$SECRET_KEY", "use_path_style": true}
}]}
JSON

listening() { (exec 3<> "/dev/tcp/127.0.0.1/$1") 2>/dev/null; }
wait_for() {
    for _ in $(seq 1 50); do
        listening "$1" && return 0
        sleep 0.2
    done
    return 1
}

echo "==> starting $BACKEND"
if listening "$BACKEND_PORT" || listening "$PORT"; then
    echo "port $BACKEND_PORT or $PORT is already in use" >&2
    exit 2
fi
case $BACKEND in
    versitygw)
        versitygw --port "127.0.0.1:$BACKEND_PORT" --access "$ACCESS_KEY" --secret "$SECRET_KEY" --quiet \
            posix "$WORK/backend" > "$RESULTS/backend.log" 2>&1 &
        ;;
    s3rp)
        # the s3rp gateway in front of its in-process object store, kept in
        # a directory so that the large fixture is not held in memory
        s3tests-harness -listen "127.0.0.1:$BACKEND_PORT" -backend-endpoint "directory:$WORK/backend" \
            > "$RESULTS/backend.log" 2>&1 &
        ;;
esac
backend_pid=$!
trap 'kill "$backend_pid" 2>/dev/null || true' EXIT
wait_for "$BACKEND_PORT" || { echo "$BACKEND did not start (see $RESULTS/backend.log)" >&2; exit 2; }

echo "==> building sssftp"
go build -o "$WORK/sssftp" ./cmd/sssftp

# A common scenario is named after its file; one of a client's own
# (clients/own/<client>/) is prefixed with the client.
scenario_name() {
    case $1 in
        clients/own/*) echo "$(basename "$(dirname "$1")"):$(basename "$1" .yml)" ;;
        *) basename "$1" .yml ;;
    esac
}

# What a client's run leaves: its mount or the like, and the gateway.
cleanup() {
    if [ -n "${teardown:-}" ]; then
        (eval "$teardown") >> "$dir/setup.log" 2>&1 || true
    fi
    [ -z "${gateway_pid:-}" ] || kill "$gateway_pid" 2>/dev/null || true
}

# One gateway and one bucket per client, so a client never finds what
# another left, and the gateway's log holds this client's requests only.
run_client() {
    local client=$1
    local def=$ROOT/clients/defs/$client.yml
    # not local: cleanup reads them when the subshell exits
    dir=$RESULTS/$client teardown="" gateway_pid=""
    export BUCKET=compat-$client
    export STATE_DIR=$WORK/state/$client OUT_DIR=$WORK/out/$client
    mkdir -p "$dir" "$OUT_DIR" "$STATE_DIR"
    curl -fsS -o /dev/null -X PUT --aws-sigv4 "aws:amz:us-east-1:s3" \
        --user "$ACCESS_KEY:$SECRET_KEY" "$BACKEND_ENDPOINT/$BUCKET"
    trap cleanup EXIT

    local log=$dir/sssftp.log
    # for the helpers that wait for what the gateway has done
    export GATEWAY_LOG=$log
    # -debug logs every SFTP request, which the report counts
    "$WORK/sssftp" -listen "127.0.0.1:$PORT" -host-key "$WORK/keys/host_key" \
        -endpoint "$BACKEND_ENDPOINT" -users "$WORK/users.json" -debug -log-format json 2> "$log" &
    gateway_pid=$!
    wait_for "$PORT" || { echo "sssftp did not start (see $log)" >&2; exit 2; }
    # the host key in the forms clients take it
    local pub
    pub=$(ssh-keygen -y -f "$WORK/keys/host_key")
    echo "[127.0.0.1]:$PORT $pub" > "$KNOWN_HOSTS"
    HOST_FINGERPRINT=$(echo "$pub" | ssh-keygen -lf - | awk '{print $2}')   # SHA256:<base64>
    export HOST_FINGERPRINT

    # the client's own configuration, with this run's port and keys
    # (yq prints one line of an empty assignment for a definition without env)
    eval "$(yq -r '.env // {} | to_entries | .[]
        | "export \(.key)=\(.value | envsubst | @sh)"' "$def" | grep -v '^export =')"
    export CLIENT_FILE=$def
    if ! (eval "$(yq -r '.setup // ""' "$def")") > "$dir/setup.log" 2>&1; then
        printf '%s\t%s\tFAIL\tsetup failed\n' "$client" "(setup)" >> "$RESULTS/results.tsv"
        echo "    $client: setup FAILED (see $dir/setup.log)"
        return
    fi
    teardown=$(yq -r '.teardown // ""' "$def")

    # the common scenarios, then the client's own
    local scenario name out missing verb offset result detail
    for scenario in clients/scenarios/*.yml clients/own/"$client"/*.yml; do
        [ -f "$scenario" ] || continue
        name=$(scenario_name "$scenario")
        out=$dir/${name#*:}
        missing=""
        for verb in $(grep -o 'vars\.client\.verbs\.[a-z_]*' "$scenario" | sort -u | sed 's/.*\.//'); do
            [ "$(yq -r ".verbs.$verb // \"\"" "$def")" != "" ] || missing="$missing $verb"
        done
        if [ -n "$missing" ]; then
            printf '%s\t%s\tskip\tno verb:%s\n' "$client" "$name" "$missing" >> "$RESULTS/results.tsv"
            continue
        fi
        offset=$(wc -c < "$log")
        result=pass detail=""
        # --debug puts each command and its output in the log; stdin closed
        # because runn waits on an open one
        if ! runn run --debug --scopes run:exec,read:parent "$scenario" > "$out.log" 2>&1 < /dev/null; then
            result=FAIL detail="scenario failed"
        fi
        # a line that is not JSON (a Go runtime message) must not end the read
        tail -c +"$((offset + 1))" "$log" | jq -cR 'fromjson?' > "$out.server.jsonl"
        jq -c 'select(.msg == "sftp request")' "$out.server.jsonl" > "$out.requests.jsonl"
        # the gateway logs at this level only what should not happen
        if [ -n "$(jq -c 'select(.level == "ERROR")' "$out.server.jsonl")" ]; then
            result=FAIL
            detail="${detail:+$detail; }the gateway logged an error"
        fi
        printf '%s\t%s\t%s\t%s\n' "$client" "$name" "$result" "$detail" >> "$RESULTS/results.tsv"
        echo "    $client $name: $result${detail:+ ($detail)}"
    done
}

echo "==> running ${#CLIENTS[@]} clients"
: > "$RESULTS/results.tsv"
for client in "${CLIENTS[@]}"; do
    [ -f "clients/defs/$client.yml" ] || { echo "no such client: $client" >&2; exit 2; }
    # a subshell, so one client's environment does not reach the next; not
    # as the left side of ||, where bash ignores errexit in run_client
    set +e
    (set -e; run_client "$client")
    rc=$?
    set -e
    [ "$rc" -eq 0 ] || { echo "aborted at $client" >&2; exit 2; }
done

echo "==> report"
status=0
# the list of expected failures is exact: an unlisted failure fails the
# run, and so does a listed scenario that passes
grep -v '^#' "$EXPECTED" | cut -f1-2 | sort > "$RESULTS/expected.txt" || true
awk -F'\t' '$3 == "FAIL" { print $1 "\t" $2 }' "$RESULTS/results.tsv" | sort > "$RESULTS/failed.txt"
comm -13 "$RESULTS/expected.txt" "$RESULTS/failed.txt" > "$RESULTS/unexpected.txt"
# only for what this run covered
comm -23 "$RESULTS/expected.txt" "$RESULTS/failed.txt" \
    | awk -F'\t' -v cs=" ${CLIENTS[*]} " 'index(cs, " " $1 " ")' > "$RESULTS/fixed.txt"

SCENARIOS=()
for scenario in clients/scenarios/*.yml; do SCENARIOS+=("$(scenario_name "$scenario")"); done
{
    echo "# SFTP client compatibility ($BACKEND)"
    echo
    echo "| client | $(printf '%s | ' "${SCENARIOS[@]}")own |"
    echo "|---|$(printf -- '---|%.0s' "${SCENARIOS[@]}")---|"
    for client in "${CLIENTS[@]}"; do
        # a failure expected.tsv lists is an xfail
        cell() {
            awk -F'\t' -v c="$client" -v s="$1" -v x="$RESULTS/expected.txt" '
                BEGIN { while ((getline line < x) > 0) expected[line] = 1 }
                $1 == c && $2 == s {
                    print ($3 == "FAIL" && (c "\t" s) in expected) ? "xfail" : $3
                }' "$RESULTS/results.tsv"
        }
        row="| $client |"
        for name in "${SCENARIOS[@]}"; do row="$row $(cell "$name") |"; done
        own=""
        for scenario in clients/own/"$client"/*.yml; do
            [ -f "$scenario" ] || continue
            name=$(scenario_name "$scenario")
            own="$own${own:+, }${name#*:}: $(cell "$name")"
        done
        echo "$row $own |"
    done
    echo
    echo "pass; xfail = failed as $(basename "$EXPECTED") says; FAIL = failed otherwise; skip = the client has no such verb."
    if [ -s "$RESULTS/unexpected.txt" ]; then
        echo
        echo "## Unexpected failures"
        echo
        awk -F'\t' 'NR == FNR { u[$0] = 1; next } ($1 "\t" $2) in u { printf "- %s %s: %s\n", $1, $2, $4 }' \
            "$RESULTS/unexpected.txt" "$RESULTS/results.tsv"
    fi
    if [ -s "$RESULTS/fixed.txt" ]; then
        echo
        echo "## Listed in $(basename "$EXPECTED") but passing"
        echo
        awk -F'\t' '{ printf "- %s %s\n", $1, $2 }' "$RESULTS/fixed.txt"
    fi
    echo
    echo "## Expected failures"
    echo
    # (grep finds nothing while expected.tsv lists nothing)
    { grep -v '^#' "$EXPECTED" || true; } | awk -F'\t' -v cs=" ${CLIENTS[*]} " \
        'index(cs, " " $1 " ") { printf "- %s %s — %s\n", $1, $2, $3 }'
    echo
    echo "## Requests sent"
    for client in "${CLIENTS[@]}"; do
        dir=$RESULTS/$client
        [ -f "$dir/sssftp.log" ] || continue
        echo
        echo "### $client"
        echo
        echo "SSH version string, with the logins that carried it:"
        echo
        jq -rR 'fromjson? | select(.event == "login") | .client_version' "$dir/sssftp.log" | sort | uniq -c \
            | sed -E 's/^ *([0-9]+) (.*)$/- `\2`: \1/'
        echo
        echo "SFTP requests:"
        echo
        jq -rR 'fromjson? | select(.msg == "sftp request") | .method' "$dir/sssftp.log" \
            | sort | uniq -c | awk '{ printf "- %s: %s\n", $2, $1 }'
    done
} > "$RESULTS/report.md"

[ -s "$RESULTS/unexpected.txt" ] || [ -s "$RESULTS/fixed.txt" ] && status=1
cat "$RESULTS/report.md"
echo "report: $RESULTS/report.md"
exit "$status"
