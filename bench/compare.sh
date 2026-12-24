#!/usr/bin/env bash
# Runs the transfer cases of bench/run.sh against sssftp, against sssftp
# with the parts of uploads in files, and against SFTPGo, several times in
# turn, and writes the medians as the tables and
# the figures of docs/sftpgo-comparison.md. See bench/README.md.
#
#   ./bench/compare.sh              three rounds
#   ROUNDS=5 ./bench/compare.sh
#   TABLES_ONLY=1 ./bench/compare.sh  the tables and the figures again, from
#                                     the runs kept
set -euo pipefail

ROUNDS=${ROUNDS:-3}

cd "$(dirname "$0")/.."
OUT=$(pwd)/bench/compare
if [ -z "${TABLES_ONLY:-}" ]; then
    rm -rf "$OUT"
    mkdir -p "$OUT"
    # the day of the run, for tables that are made of it later
    date -u +%Y-%m-%d > "$OUT/date"
else
    [ -e "$OUT/sssftp.1.results.tsv" ] || { echo "no runs are kept in $OUT" >&2; exit 1; }
    # runs kept from before the day was written down have that of their files
    [ -e "$OUT/date" ] || date -u -r "$OUT/sssftp.1.results.tsv" +%Y-%m-%d > "$OUT/date"
    ROUNDS=0
fi

# What is run: sssftp as it is by default, sssftp with the parts of
# uploads in encrypted files (-upload-spool-dir), and SFTPGo.
SERVERS="sssftp sssftp-files sftpgo"
# The directory of the parts is in that of the run, which is made anew for
# every run: on the disk of the repository, and made by the gateway.
SPOOL=$(pwd)/bench/work/spool

# The servers in turn, so that whatever changes on the machine during the
# run changes for all.
for round in $(seq 1 "$ROUNDS"); do
    for server in $SERVERS; do
        echo "==> round $round of $ROUNDS: $server" >&2
        flags=""
        [ "$server" = sssftp-files ] && flags="-upload-spool-dir $SPOOL"
        IDLE_CASES="" CHURN_CASES="" SERVER=${server%-files} GATEWAY_FLAGS=$flags ./bench/run.sh > "$OUT/$server.$round.log" 2>&1 ||
            { echo "the run failed: see $OUT/$server.$round.log" >&2; exit 1; }
        cp bench/work/results.tsv "$OUT/$server.$round.results.tsv"
        cp bench/work/small.tsv "$OUT/$server.$round.small.tsv"
        grep '^Server: ' bench/work/report.md > "$OUT/$server.version"
    done
done

# The same number of runs of every server, and of both kinds of cases: a
# run that failed leaves fewer, and medians of unequal numbers of runs
# would compare nothing.
runs=$(find "$OUT" -name 'sssftp.*.results.tsv' | wc -l)
for server in $SERVERS; do
    for kind in results small; do
        kept="$server.*.$kind.tsv"
        n=$(find "$OUT" -name "$kept" | wc -l)
        if [ "$n" != "$runs" ] || [ "$n" = 0 ]; then
            echo "$n files $kept are kept in $OUT, and $runs runs of sssftp: run the comparison again" >&2
            exit 1
        fi
    done
done

# medians KIND KEYS IDLE PEAK: for each case (the first KEYS columns) and
# server, the median of every other column over the rounds, as
# "case...<TAB>server<TAB>median...". A column is added first, to every
# run by itself: the memory per connection, which is the peak (column
# PEAK) less the memory before the transfers (column IDLE), divided by the
# connections (the second column). Its median is that of the runs, not the
# difference of two medians.
medians() {
    local kind=$1 keys=$2 idle=$3 peak=$4 server
    for server in $SERVERS; do
        cat "$OUT/$server".*."$kind".tsv | awk -F'\t' -v OFS='\t' -v idle="$idle" -v peak="$peak" '
            { print $0, ($peak - $idle) / $2 }' | awk -F'\t' -v keys="$keys" -v server="$server" '
            {
                k = $1
                for (i = 2; i <= keys; i++) k = k "\t" $i
                if (!(k in n)) order[++cases] = k
                n[k]++
                for (i = keys + 1; i <= NF; i++) v[k, i, n[k]] = $i
                cols = NF
            }
            END {
                for (c = 1; c <= cases; c++) {
                    k = order[c]
                    line = k "\t" server
                    for (i = keys + 1; i <= cols; i++) {
                        m = n[k]
                        for (a = 1; a <= m; a++) s[a] = v[k, i, a] + 0
                        for (a = 1; a <= m; a++) for (b = a + 1; b <= m; b++) if (s[b] < s[a]) { t = s[a]; s[a] = s[b]; s[b] = t }
                        med = (m % 2) ? s[(m + 1) / 2] : (s[m / 2] + s[m / 2 + 1]) / 2
                        line = line "\t" med
                    }
                    print c "\t" line
                }
            }'
    done | sort -s -n -k1,1 | cut -f2-
}

{
    echo "$(cat "$OUT/date"), $runs rounds, the servers in turn; the medians. $(sed 's/^Server: //; s/\.$//' "$OUT/sssftp.version") and $(sed 's/^Server: //; s/\.$//' "$OUT/sftpgo.version")."
    echo
    echo "| Transfers | Connections | File size | Server | Throughput | Peak memory | Per connection | Processor time | Temporary files |"
    echo "|---|---|---|---|---|---|---|---|---|"
    # mode conns mib | server | seconds rate idle peak cpu temp per-connection
    medians results 3 6 7 | tee "$OUT/medians.results.tsv" | awk -F'\t' '{
        name = ($4 == "sftpgo") ? "SFTPGo" : ($4 == "sssftp-files") ? "sssftp, parts in files" : "sssftp"
        first = ($4 == "sssftp")
        temp = ($10 > 0) ? sprintf("%d MiB", $10) : ""
        printf "| %s | %s | %s | %s | %d MiB/s | %d MiB | %.1f MiB | %.1f s | %s |\n",
            first ? $1 : "", first ? $2 : "", first ? $3 " MiB" : "", name, $6, $8, $11, $9, temp
    }'
    echo
    echo "| Transfers | Files of each | File size | Server | Files per second | Peak memory | Per connection | Processor time | Temporary files |"
    echo "|---|---|---|---|---|---|---|---|---|"
    # mode conns files kib | server | seconds rate idle peak cpu temp per-connection
    medians small 4 7 8 | tee "$OUT/medians.small.tsv" | awk -F'\t' '{
        name = ($5 == "sftpgo") ? "SFTPGo" : ($5 == "sssftp-files") ? "sssftp, parts in files" : "sssftp"
        first = ($5 == "sssftp")
        temp = ($11 > 0) ? sprintf("%d MiB", $11) : ""
        printf "| %s | %s | %s | %s | %d | %d MiB | %.1f MiB | %.1f s | %s |\n",
            first ? $1 : "", first ? $3 : "", first ? $4 " KiB" : "", name, $7, $9, $12, $10, temp
    }'
} | sed 's/|  |/| |/g; s/|  |/| |/g' > "$OUT/tables.md"
cat "$OUT/tables.md"
echo "tables: $OUT/tables.md" >&2

# The figures of the page, of the same medians.
go run ./bench/chart "$OUT" docs/img
