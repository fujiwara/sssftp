#!/usr/bin/env bash
# Runs bench/chaos against the reference server in front of a local
# versitygw, restarts the server under it, and checks what is left on the
# storage service and in the server. See bench/README.md.
#
#   ./bench/chaos.sh                    a minute, 16 workers
#   DURATION=600 WORKERS=40 ./bench/chaos.sh   ten minutes
#   SEED=123 ./bench/chaos.sh           what the workers did in an earlier run
set -euo pipefail

PORT=${PORT:-7523}
BACKEND_PORT=${BACKEND_PORT:-7571}
# seconds
DURATION=${DURATION:-60}
WORKERS=${WORKERS:-16}
# Every so many seconds the server gets a SIGTERM and is started again; 0
# for a server that stays. The last quarter of a minute is without
# restarts, so that the server whose goroutines are looked at in the end
# is one that has served.
RESTART_EVERY=${RESTART_EVERY:-12}
# how long a shutdown waits for transfers, which is less than some take
SHUTDOWN_TIMEOUT=${SHUTDOWN_TIMEOUT:-1s}
# fewer connections and uploads than the workers want
GATEWAY_FLAGS=${GATEWAY_FLAGS:-"-max-connections $((WORKERS * 3 / 4)) -max-uploads $((WORKERS / 2)) -max-rename-size 64MiB"}
SEED=${SEED:-}

cd "$(dirname "$0")/.."
WORK=$(pwd)/bench/work/chaos
rm -rf "$WORK"
mkdir -p "$WORK/backend/chaos" "$WORK/keys"

ACCESS_KEY=SSSFTPCHAOSKEY000000
SECRET_KEY=sssftpchaossecret0000000000000000000000k

mise trust --quiet 2>/dev/null || true
mise install --quiet
eval "$(mise env --shell bash)"

echo "==> building (the server with the race detector)"
go build -race -o "$WORK/sssftp" ./cmd/sssftp
go build -o "$WORK/chaos" ./bench/chaos
ssh-keygen -q -t ed25519 -N '' -f "$WORK/keys/host_key"

listening() { (exec 3<> "/dev/tcp/127.0.0.1/$1") 2>/dev/null; }
wait_for() {
    for _ in $(seq 1 100); do
        listening "$1" && return 0
        sleep 0.1
    done
    echo "nothing is listening on port $1" >&2
    return 1
}
if listening "$BACKEND_PORT" || listening "$PORT"; then
    echo "port $BACKEND_PORT or $PORT is already in use" >&2
    exit 2
fi

versitygw --port "127.0.0.1:$BACKEND_PORT" --access "$ACCESS_KEY" --secret "$SECRET_KEY" --quiet \
    posix "$WORK/backend" > "$WORK/versitygw.log" 2>&1 &
backend_pid=$!
gateway_pid=""
restarter_pid=""
trap 'kill $restarter_pid $gateway_pid "$backend_pid" 2>/dev/null || true' EXIT
wait_for "$BACKEND_PORT"

runs=0
start_gateway() {
    runs=$((runs + 1))
    # shellcheck disable=SC2086
    "$WORK/sssftp" -listen "127.0.0.1:$PORT" -host-key "$WORK/keys/host_key" \
        -endpoint "http://127.0.0.1:$BACKEND_PORT" -shutdown-timeout "$SHUTDOWN_TIMEOUT" \
        $GATEWAY_FLAGS 2> "$WORK/gateway.$runs.log" &
    gateway_pid=$!
    echo "$gateway_pid" > "$WORK/gateway.pid"
    wait_for "$PORT"
}
# the goroutines of a server, from the dump
# it writes when it is sent SIGQUIT: for each, the first function of its
# stack that is not of the runtime or the standard library's plumbing.
# Goroutines that have none are the runtime's own, which come and go.
goroutines() { # LOG
    awk '
        function flush() { if (inside && !pooled && fn != "") print fn; inside = 0 }
        /^goroutine [0-9]+ / { flush(); inside = 1; pooled = 0; fn = ""; next }
        /^$/ { flush(); next }
        # The connections to the storage service that wait to be used
        # again are no leak: the server keeps them on purpose, for a
        # minute and a half.
        inside && /net\/http\.\(\*persistConn\)\.(readLoop|writeLoop)/ { pooled = 1 }
        inside && fn == "" && /^[^\t ]/ {
            f = $0
            sub(/\(.*/, "", f)
            sub(/^created by /, "", f)
            sub(/ in goroutine.*/, "", f)
            if (f !~ /^(runtime|internal\/|sync|time|os\/signal|syscall)[.\/]/) fn = f
        }
        END { flush() }
    ' "$1" | sort | uniq -c | sort -rn
}

# --- what an idle server looks like, to compare with at the end
echo "==> an idle server, for its goroutines"
start_gateway
sleep 1
kill -QUIT "$gateway_pid"
wait "$gateway_pid" 2>/dev/null || true
goroutines "$WORK/gateway.$runs.log" > "$WORK/goroutines.idle"
# a comparison of two empty lists would say nothing
[ -s "$WORK/goroutines.idle" ] || { echo "no goroutines found in the dump of the idle server: $WORK/gateway.$runs.log" >&2; exit 1; }

# --- the run
start_gateway
if [ "$RESTART_EVERY" != 0 ]; then
    (
        # By the clock, not by a count: a shutdown takes time too, and
        # the last one must be over well before the workers end.
        last=$((SECONDS + DURATION - 15))
        while [ $((SECONDS + RESTART_EVERY)) -le "$last" ]; do
            sleep "$RESTART_EVERY"
            pid=$(cat "$WORK/gateway.pid")
            kill -TERM "$pid" 2>/dev/null || true
            # The server is a child of the script, not of this subshell,
            # so it is watched, not waited for. One that has not ended
            # after a minute is stuck in its shutdown: it is made to
            # write its goroutines, which also ends it, and the run goes
            # on to report that.
            for _ in $(seq 1 600); do
                kill -0 "$pid" 2>/dev/null || break
                sleep 0.1
            done
            if kill -0 "$pid" 2>/dev/null; then
                echo "$pid" >> "$WORK/stuck"
                kill -QUIT "$pid" 2>/dev/null || true
                sleep 2
                kill -KILL "$pid" 2>/dev/null || true
            fi
            touch "$WORK/restart"
        done
    ) &
    restarter_pid=$!
fi
echo "==> chaos for $DURATION s with $WORKERS workers"
"$WORK/chaos" -addr "127.0.0.1:$PORT" -user "$ACCESS_KEY" -password "$SECRET_KEY" \
    -host-key "$WORK/keys/host_key.pub" -endpoint "http://127.0.0.1:$BACKEND_PORT" \
    -workers "$WORKERS" -duration "${DURATION}s" ${SEED:+-seed "$SEED"} > "$WORK/chaos.out" 2> "$WORK/chaos.err" &
chaos_pid=$!
while kill -0 "$chaos_pid" 2>/dev/null; do
    if [ -e "$WORK/restart" ]; then
        rm -f "$WORK/restart"
        wait "$gateway_pid" 2>/dev/null || true
        start_gateway
    fi
    sleep 0.1
done
chaos_status=0
wait "$chaos_pid" || chaos_status=$?
if [ -n "$restarter_pid" ]; then
    wait "$restarter_pid" 2>/dev/null || true
    restarter_pid=""
fi
if ! kill -0 "$gateway_pid" 2>/dev/null; then
    echo "the server is gone at the end of the run: see $WORK/gateway.$runs.log" >&2
    exit 1
fi

# --- what is left in the last server: nothing but what an idle one has
sleep 2
kill -QUIT "$gateway_pid"
wait "$gateway_pid" 2>/dev/null || true
gateway_pid=""
goroutines "$WORK/gateway.$runs.log" > "$WORK/goroutines.end"

problems=0
{
    echo "# Chaos run"
    echo
    echo "$(date -u +%Y-%m-%d), $WORKERS workers for $DURATION s, the server restarted every $RESTART_EVERY s ($runs servers in all) with \`-shutdown-timeout $SHUTDOWN_TIMEOUT $GATEWAY_FLAGS\`."
    echo
    echo '```'
    # what the workers said of themselves: their seed, and why they
    # failed if it was for something else than a problem they found
    grep '^chaos:' "$WORK/chaos.err" || true
    cat "$WORK/chaos.out"
    echo '```'
    echo
    if [ "$chaos_status" != 0 ]; then
        echo "The workers ended with status $chaos_status."
        echo
    fi
    if grep -q '^PROBLEM' "$WORK/chaos.err"; then
        echo "## Problems"
        echo
        echo '```'
        # the first fifty; not through head, which would end grep with a
        # signal that ends the script
        grep -m50 '^PROBLEM' "$WORK/chaos.err"
        echo '```'
        echo
    fi
    echo "## The servers"
    echo
    for log in "$WORK"/gateway.*.log; do
        if grep -q -e 'WARNING: DATA RACE' -e '^panic:' -e '^fatal error:' "$log"; then
            problems=$((problems + 1))
            echo "- $(basename "$log"): a data race, a panic or a fatal error:"
            echo
            echo '```'
            grep -m1 -A25 -e 'WARNING: DATA RACE' -e '^panic:' -e '^fatal error:' "$log"
            echo '```'
        fi
    done
    echo "- $runs servers, checked for data races, panics and fatal errors: $problems with one."
    if [ -e "$WORK/stuck" ]; then
        problems=$((problems + 1))
        echo "- $(wc -l < "$WORK/stuck") servers had not ended a minute after their SIGTERM, with a shutdown timeout of $SHUTDOWN_TIMEOUT, and were killed. Their logs end with their goroutines."
    fi
    echo
    echo "## Goroutines of the last server, after the workers had gone"
    echo
    if diff "$WORK/goroutines.idle" "$WORK/goroutines.end" > "$WORK/goroutines.diff"; then
        echo "The same as an idle server has."
    else
        echo "Not what an idle server has (\`<\` idle, \`>\` at the end):"
        echo
        echo '```'
        cat "$WORK/goroutines.diff"
        echo '```'
        problems=$((problems + 1))
    fi
    echo
    if [ "$chaos_status" = 0 ] && [ "$problems" = 0 ]; then
        echo "**Result: nothing wrong was found.**"
    else
        echo "**Result: FAILED.** See above."
    fi
} > "$WORK/report.md"
cat "$WORK/report.md"
echo "report: $WORK/report.md"
[ "$chaos_status" = 0 ] && [ "$problems" = 0 ]
