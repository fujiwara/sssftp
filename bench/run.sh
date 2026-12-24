#!/usr/bin/env bash
# Runs many concurrent uploads and downloads against the reference server
# in front of a local versitygw, and records the throughput and the memory
# of the gateway process. See bench/README.md.
#
#   ./bench/run.sh                      the default cases
#   CASES="10:64 100:8" ./bench/run.sh  connections:MiB per file, per case
#   SMALL_CASES="50:200:64" ./bench/run.sh  connections:files each:KiB per file
#   SERVER=sftpgo ./bench/run.sh        SFTPGo in place of sssftp, to compare
set -euo pipefail

# the server under load: sssftp, or sftpgo with its S3 backend
SERVER=${SERVER:-sssftp}
case $SERVER in
    sssftp | sftpgo) ;;
    *) echo "unknown SERVER: $SERVER (sssftp or sftpgo)" >&2; exit 2 ;;
esac

PORT=${PORT:-7522}
BACKEND_PORT=${BACKEND_PORT:-7570}
# connections:size of each file in MiB. Each case stores connections x size.
CASES=${CASES-"1:1024 10:128 50:32 100:16"}
# connections:files of each:size of each file in KiB. Each connection
# transfers its files one after another.
SMALL_CASES=${SMALL_CASES-"50:200:64 50:40:1024"}
# workers:files of each:size of each file in KiB. Each worker logs in,
# sends one file and disconnects, for every file.
CHURN_CASES=${CHURN_CASES-"50:100:64 10:10:32768"}
# connections that log in and then do nothing, per case
IDLE_CASES=${IDLE_CASES-"100 1000"}
# extra flags for the gateway, such as "-max-connections 10"
GATEWAY_FLAGS=${GATEWAY_FLAGS:-}
# environment of the gateway, such as "GOGC=400 GOMEMLIMIT=1GiB"
GATEWAY_ENV=${GATEWAY_ENV:-}

cd "$(dirname "$0")/.."
ROOT=$(pwd)
WORK=$ROOT/bench/work
rm -rf "$WORK"
mkdir -p "$WORK/backend/load" "$WORK/keys"

ACCESS_KEY=SSSFTPLOADKEY0000000
SECRET_KEY=sssftploadsecret00000000000000000000000k

# versitygw from the repository's mise.toml, jq from the client run's
mise trust --quiet 2>/dev/null || true
mise --cd clients trust --quiet 2>/dev/null || true
mise install --quiet
mise --cd clients install --quiet
eval "$(mise --cd clients env --shell bash)"

if [ "$SERVER" = sftpgo ]; then
    mise --cd bench trust --quiet 2>/dev/null || true
    mise --cd bench install --quiet
    eval "$(mise --cd bench env --shell bash)"
fi

echo "==> building"
go build -o "$WORK/sssftp" ./cmd/sssftp
if [ "$SERVER" = sftpgo ]; then
    SERVER_VERSION=$(sftpgo -v | cut -d' ' -f1-2)
else
    SERVER_VERSION="sssftp $(git describe --always --dirty)"
fi
go build -o "$WORK/load" ./bench/load

listening() { (exec 3<> "/dev/tcp/127.0.0.1/$1") 2>/dev/null; }
wait_for() {
    for _ in $(seq 1 50); do
        listening "$1" && return 0
        sleep 0.2
    done
    echo "nothing is listening on port $1" >&2
    return 1
}
if listening "$BACKEND_PORT" || listening "$PORT"; then
    echo "port $BACKEND_PORT or $PORT is already in use" >&2
    exit 2
fi

echo "==> starting versitygw"
versitygw --port "127.0.0.1:$BACKEND_PORT" --access "$ACCESS_KEY" --secret "$SECRET_KEY" --quiet \
    posix "$WORK/backend" > "$WORK/versitygw.log" 2>&1 &
backend_pid=$!
gateway_pid=""
watcher_pid=""
trap 'kill "$backend_pid" $gateway_pid $watcher_pid 2>/dev/null || true' EXIT
wait_for "$BACKEND_PORT"

# A gateway per phase, so that its peak memory is that of the phase.
start_gateway() {
    # shellcheck disable=SC2086
    : > "$WORK/gateway.err"
    # gctrace prints a line for each collection, which the churn phase counts
    # shellcheck disable=SC2086
    if [ "$SERVER" = sftpgo ]; then
        # Portable mode: one user, whose files are the bucket of the load,
        # with the same name and password as the access key sssftp is
        # logged in to with. It makes its host keys in the configuration
        # directory, and keeps data in transfer in files in the user's
        # directory. Its binding would otherwise be every interface, and
        # it would allow an address 20 connections.
        mkdir -p "$WORK/sftpgo/home"
        env $GATEWAY_ENV GODEBUG=gctrace=1 SFTPGO_SFTPD__BINDINGS__0__ADDRESS=127.0.0.1 \
            SFTPGO_COMMON__MAX_PER_HOST_CONNECTIONS=0 \
            sftpgo portable --config-dir "$WORK/sftpgo" --directory "$WORK/sftpgo/home" \
            --sftpd-port "$PORT" --username "$ACCESS_KEY" --password "$SECRET_KEY" --permissions '*' \
            --fs-provider s3fs --s3-bucket load --s3-endpoint "http://127.0.0.1:$BACKEND_PORT" \
            --s3-region us-east-1 --s3-force-path-style \
            --s3-access-key "$ACCESS_KEY" --s3-access-secret "$SECRET_KEY" \
            --log-level warn --log-file-path "$WORK/sftpgo.log" $GATEWAY_FLAGS \
            > /dev/null 2> "$WORK/gateway.err" &
        gateway_pid=$!
        wait_for "$PORT"
        HOST_KEY_PUB=$WORK/sftpgo/id_ed25519.pub
        REMOTE_DIR=/case
    else
        env $GATEWAY_ENV GODEBUG=gctrace=1 "$WORK/sssftp" -listen "127.0.0.1:$PORT" -host-key "$WORK/keys/host_key" \
            -endpoint "http://127.0.0.1:$BACKEND_PORT" $GATEWAY_FLAGS 2> "$WORK/gateway.err" &
        gateway_pid=$!
        wait_for "$PORT"
        ssh-keygen -y -f "$WORK/keys/host_key" > "$WORK/keys/host_key.pub"
        HOST_KEY_PUB=$WORK/keys/host_key.pub
        REMOTE_DIR=/load/case
    fi
    watch_temp &
    watcher_pid=$!
}
# What the gateway keeps in files it has deleted and still holds open, in
# MiB, sampled until the gateway is gone: the peak is left in temp.peak.
# sssftp has none unless it keeps the parts of uploads in files
# (-upload-spool-dir). SFTPGo passes transfers through such files. What is
# in them does not count as the memory of the process.
watch_temp() {
    local pid=$gateway_pid peak=0 bytes
    echo 0 > "$WORK/temp.peak"
    while [ -d "/proc/$pid" ]; do
        # The sizes of the open files that have no name left. Not their
        # blocks: those are allocated when the data is written back, which
        # can be after the transfer.
        # find fails when a file is closed while it looks, which is no
        # reason to stop sampling
        bytes=$( (find -L "/proc/$pid/fd" -maxdepth 1 -type f -links 0 -printf '%s\n' 2>/dev/null || true) | awk '{ n += $1 } END { print n + 0 }')
        if [ "$bytes" -gt "$peak" ]; then
            peak=$bytes
            echo $((peak / 1048576)) > "$WORK/temp.peak"
        fi
        sleep 0.1
    done
}
peak_temp_mib() { cat "$WORK/temp.peak"; }
stop_gateway() {
    kill "$gateway_pid"
    wait "$gateway_pid" 2>/dev/null || true
    wait "$watcher_pid" 2>/dev/null || true
    gateway_pid=""
    grep -v '^gc [0-9]' "$WORK/gateway.err" >> "$WORK/sssftp.log" || true
}
# the peak resident memory of the gateway so far, in MiB
peak_mib() { awk '/^VmHWM:/ { printf "%d", $2 / 1024 }' "/proc/$gateway_pid/status"; }

# One phase: a fresh gateway, the transfers, and what they cost.
phase() { # MODE CONNECTIONS MIB
    local mode=$1 conns=$2 mib=$3 out idle seconds rate peak cpu temp
    start_gateway
    idle=$(peak_mib)
    out=$("$WORK/load" -addr "127.0.0.1:$PORT" -user "$ACCESS_KEY" -password "$SECRET_KEY" \
        -host-key "$HOST_KEY_PUB" -dir "$REMOTE_DIR" -connections "$conns" \
        -size $((mib * 1024 * 1024)) -mode "$mode" -server-pid "$gateway_pid" -clk-tck "$(getconf CLK_TCK)")
    # each on a line of its own, so that a failure ends the run and no row
    # is written with a figure missing
    seconds=$(jq -er '.seconds * 10 | round / 10' <<<"$out")
    rate=$(jq -er '.mib_per_second | round' <<<"$out")
    peak=$(peak_mib)
    cpu=$(jq -er '.server_cpu_seconds * 10 | round / 10' <<<"$out")
    temp=$(peak_temp_mib)
    [ -n "$idle" ] && [ -n "$peak" ] && [ -n "$cpu" ] || { echo "could not read the figures of the gateway" >&2; exit 1; }
    printf '%s\t%s\t%s\t%s\t%s\t%s\t%s\t%s\t%s\n' "$mode" "$conns" "$mib" "$seconds" "$rate" "$idle" "$peak" "$cpu" "$temp" >> "$WORK/results.tsv"
    stop_gateway
}

# One phase of small files: every connection transfers several, one after
# another.
small_phase() { # MODE CONNECTIONS FILES KIB
    local mode=$1 conns=$2 files=$3 kib=$4 out idle seconds rate peak cpu temp
    start_gateway
    idle=$(peak_mib)
    out=$("$WORK/load" -addr "127.0.0.1:$PORT" -user "$ACCESS_KEY" -password "$SECRET_KEY" \
        -host-key "$HOST_KEY_PUB" -dir "$REMOTE_DIR" -connections "$conns" \
        -files "$files" -size $((kib * 1024)) -mode "$mode" -server-pid "$gateway_pid" -clk-tck "$(getconf CLK_TCK)")
    seconds=$(jq -er '.seconds * 10 | round / 10' <<<"$out")
    rate=$(jq -er '.files_per_second | round' <<<"$out")
    peak=$(peak_mib)
    cpu=$(jq -er '.server_cpu_seconds * 10 | round / 10' <<<"$out")
    temp=$(peak_temp_mib)
    [ -n "$idle" ] && [ -n "$peak" ] && [ -n "$cpu" ] || { echo "could not read the figures of the gateway" >&2; exit 1; }
    printf '%s\t%s\t%s\t%s\t%s\t%s\t%s\t%s\t%s\t%s\n' "$mode" "$conns" "$files" "$kib" "$seconds" "$rate" "$idle" "$peak" "$cpu" "$temp" >> "$WORK/small.tsv"
    stop_gateway
}

# Connections that come and go: every file is sent on a connection of its
# own. Besides the memory, what the gateway spends on it: processor time,
# and garbage collections.
churn_phase() { # WORKERS FILES KIB
    local conns=$1 files=$2 kib=$3 out idle seconds rate peak cpu gcs
    start_gateway
    idle=$(peak_mib)
    out=$("$WORK/load" -addr "127.0.0.1:$PORT" -user "$ACCESS_KEY" -password "$SECRET_KEY" \
        -host-key "$HOST_KEY_PUB" -dir "$REMOTE_DIR" -connections "$conns" \
        -files "$files" -size $((kib * 1024)) -mode upload -reconnect -server-pid "$gateway_pid" -clk-tck "$(getconf CLK_TCK)")
    seconds=$(jq -er '.seconds * 10 | round / 10' <<<"$out")
    rate=$(jq -er '.files_per_second | round' <<<"$out")
    peak=$(peak_mib)
    cpu=$(jq -er '.server_cpu_seconds * 10 | round / 10' <<<"$out")
    gcs=$(grep -c '^gc [0-9]' "$WORK/gateway.err" || true)
    [ -n "$idle" ] && [ -n "$peak" ] && [ -n "$cpu" ] || { echo "could not read the figures of the gateway" >&2; exit 1; }
    printf '%s\t%s\t%s\t%s\t%s\t%s\t%s\t%s\n' "$conns" "$files" "$kib" "$seconds" "$rate" "$peak" "$cpu" "$gcs" >> "$WORK/churn.tsv"
    stop_gateway
}

# Connections that are logged in and do nothing: what one costs to keep.
idle_phase() { # CONNECTIONS
    local conns=$1 idle peak
    start_gateway
    idle=$(peak_mib)
    "$WORK/load" -addr "127.0.0.1:$PORT" -user "$ACCESS_KEY" -password "$SECRET_KEY" \
        -host-key "$HOST_KEY_PUB" -connections "$conns" -mode idle -hold 5s > /dev/null
    peak=$(peak_mib)
    [ -n "$idle" ] && [ -n "$peak" ] || { echo "could not read the memory of the gateway" >&2; exit 1; }
    printf '%s\t%s\t%s\n' "$conns" "$idle" "$peak" >> "$WORK/idle.tsv"
    stop_gateway
}

echo "==> running"
: > "$WORK/idle.tsv"
for conns in $IDLE_CASES; do
    echo "    $conns idle connections"
    idle_phase "$conns"
done
: > "$WORK/results.tsv"
for case in $CASES; do
    conns=${case%:*} mib=${case#*:}
    echo "    $conns connections, $mib MiB each"
    phase upload "$conns" "$mib"
    phase download "$conns" "$mib"
    rm -rf "$WORK/backend/load/case"
done
: > "$WORK/churn.tsv"
for case in $CHURN_CASES; do
    IFS=: read -r conns files kib <<<"$case"
    echo "    $conns workers, $files connections each with a file of $kib KiB"
    churn_phase "$conns" "$files" "$kib"
    rm -rf "$WORK/backend/load/case"
done
: > "$WORK/small.tsv"
for case in $SMALL_CASES; do
    IFS=: read -r conns files kib <<<"$case"
    echo "    $conns connections, $files files of $kib KiB each"
    small_phase upload "$conns" "$files" "$kib"
    small_phase download "$conns" "$files" "$kib"
    rm -rf "$WORK/backend/load/case"
done

{
    if [ -s "$WORK/idle.tsv" ]; then
        echo "| Idle connections | Peak memory of the gateway | Per connection |"
        echo "|---|---|---|"
        awk -F'\t' '{ printf "| %d | %d MiB | %d KiB |\n", $1, $3, ($3 - $2) * 1024 / $1 }' "$WORK/idle.tsv"
        echo
    fi
    if [ -s "$WORK/results.tsv" ]; then
        echo "| Transfers | Connections | File size | Time | Throughput | Peak memory of the gateway | Per connection | Processor time | Temporary files |"
        echo "|---|---|---|---|---|---|---|---|---|"
        awk -F'\t' '{
            printf "| %s | %d | %d MiB | %s s | %d MiB/s | %d MiB | %.1f MiB | %s s | %d MiB |\n", $1, $2, $3, $4, $5, $7, ($7 - $6) / $2, $8, $9
        }' "$WORK/results.tsv"
        echo
    fi
    if [ -s "$WORK/small.tsv" ]; then
        echo "| Transfers | Connections | Files of each | File size | Time | Files per second | Peak memory of the gateway | Per connection | Processor time | Temporary files |"
        echo "|---|---|---|---|---|---|---|---|---|---|"
        awk -F'\t' '{
            printf "| %s | %d | %d | %d KiB | %s s | %d | %d MiB | %.1f MiB | %s s | %d MiB |\n", $1, $2, $3, $4, $5, $6, $8, ($8 - $7) / $2, $9, $10
        }' "$WORK/small.tsv"
        echo
    fi
    if [ -s "$WORK/churn.tsv" ]; then
        echo "| Uploads, each on a connection of its own | At once | File size | Time | Files per second | Peak memory of the gateway | Processor time of the gateway | Garbage collections |"
        echo "|---|---|---|---|---|---|---|---|"
        awk -F'\t' '{
            printf "| %d | %d | %d KiB | %s s | %d | %d MiB | %s s | %d |\n", $1 * $2, $1, $3, $4, $5, $6, $7, $8
        }' "$WORK/churn.tsv"
        echo
    fi
    echo "Server: $SERVER_VERSION."
    echo
    echo "Peak memory is the peak resident set size (VmHWM) of the gateway process, which is started anew for each row. Per connection is that peak less the memory of the gateway before the transfers, divided by the connections. Processor time is what the gateway used during the transfers, in user and system mode. Temporary files is the peak of what the gateway held in files it had deleted and kept open, which is not part of its memory."
} > "$WORK/report.md"
cat "$WORK/report.md"
echo "report: $WORK/report.md"
