#!/usr/bin/env bash
# Runs the transfer cases of bench/run.sh against sssftp and against
# SFTPGo, several times in turn, and writes the medians as the tables of
# docs/sftpgo-comparison.md. See bench/README.md.
#
#   ./bench/compare.sh              three rounds
#   ROUNDS=5 ./bench/compare.sh
set -euo pipefail

ROUNDS=${ROUNDS:-3}

cd "$(dirname "$0")/.."
OUT=$(pwd)/bench/compare
rm -rf "$OUT"
mkdir -p "$OUT"

# The two servers in turn, so that whatever changes on the machine during
# the run changes for both.
for round in $(seq 1 "$ROUNDS"); do
    for server in sssftp sftpgo; do
        echo "==> round $round of $ROUNDS: $server" >&2
        IDLE_CASES="" CHURN_CASES="" SERVER=$server ./bench/run.sh > "$OUT/$server.$round.log" 2>&1 ||
            { echo "the run failed: see $OUT/$server.$round.log" >&2; exit 1; }
        cp bench/work/results.tsv "$OUT/$server.$round.results.tsv"
        cp bench/work/small.tsv "$OUT/$server.$round.small.tsv"
        grep '^Server: ' bench/work/report.md > "$OUT/$server.version"
    done
done

# medians KIND KEYS: for each case (the first KEYS columns) and server, the
# median of every other column over the rounds, as
# "case...<TAB>server<TAB>median..."
medians() {
    local kind=$1 keys=$2 server
    for server in sssftp sftpgo; do
        cat "$OUT/$server".*."$kind".tsv | awk -F'\t' -v keys="$keys" -v server="$server" '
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
    echo "$(date -u +%Y-%m-%d), $ROUNDS rounds, the two servers in turn; the medians. $(sed 's/^Server: //; s/\.$//' "$OUT/sssftp.version") and $(sed 's/^Server: //; s/\.$//' "$OUT/sftpgo.version")."
    echo
    echo "| Transfers | Connections | File size | Server | Throughput | Peak memory | Per connection | Processor time | Temporary files |"
    echo "|---|---|---|---|---|---|---|---|---|"
    # mode conns mib | server | seconds rate idle peak cpu temp
    medians results 3 | awk -F'\t' '{
        name = ($4 == "sftpgo") ? "SFTPGo" : "sssftp"
        first = ($4 == "sssftp")
        temp = ($10 > 0) ? sprintf("%d MiB", $10) : ""
        printf "| %s | %s | %s | %s | %d MiB/s | %d MiB | %.1f MiB | %.1f s | %s |\n",
            first ? $1 : "", first ? $2 : "", first ? $3 " MiB" : "", name, $6, $8, ($8 - $7) / $2, $9, temp
    }'
    echo
    echo "| Transfers | Files of each | File size | Server | Files per second | Peak memory | Per connection | Processor time |"
    echo "|---|---|---|---|---|---|---|---|"
    # mode conns files kib | server | seconds rate idle peak cpu temp
    medians small 4 | awk -F'\t' '{
        name = ($5 == "sftpgo") ? "SFTPGo" : "sssftp"
        first = ($5 == "sssftp")
        printf "| %s | %s | %s | %s | %d | %d MiB | %.1f MiB | %.1f s |\n",
            first ? $1 : "", first ? $3 : "", first ? $4 " KiB" : "", name, $7, $9, ($9 - $8) / $2, $10
    }'
} | sed 's/|  |/| |/g; s/|  |/| |/g' > "$OUT/tables.md"
cat "$OUT/tables.md"
echo "tables: $OUT/tables.md" >&2
