#!/usr/bin/env bash
# Checks, against a real AWS Transfer Family server, behaviour that its
# documentation leaves open. See README.md.
#
#   AWS_PROFILE=... ./verify/aws-transfer-family/run.sh
#
# It creates what main.tf describes, runs the checks, writes
# work/report.md, and destroys everything again, also when a check fails.
# KEEP=1 leaves the resources in place; destroy them with
# `terraform destroy -var ssh_public_key=x` in this directory.
set -uo pipefail

cd "$(dirname "$0")"
DIR=$(pwd)
WORK=$DIR/work
REGION=${REGION:-ap-northeast-1}
export AWS_REGION=$REGION AWS_DEFAULT_REGION=$REGION AWS_PAGER=""

# jq, uv (for paramiko) and a current OpenSSH from the client run's tools
mise --cd ../../clients trust --quiet 2>/dev/null || true
mise --cd ../../clients install --quiet
eval "$(mise --cd ../../clients env --shell bash)"
for tool in terraform aws jq uv sftp ssh-keygen ssh-keyscan; do
    command -v "$tool" > /dev/null || { echo "$tool is needed" >&2; exit 2; }
done
aws sts get-caller-identity > /dev/null || { echo "no AWS credentials: set AWS_PROFILE" >&2; exit 2; }

rm -rf "$WORK"
mkdir -p "$WORK"
ssh-keygen -q -t ed25519 -N '' -C sssftp-verify -f "$WORK/key"
TF_VARS=(-var "region=$REGION" -var "ssh_public_key=$(cat "$WORK/key.pub")")

destroy() {
    if [ "${KEEP:-}" = 1 ]; then
        echo "==> KEEP=1: the resources are left in place" >&2
        return
    fi
    echo "==> destroying" >&2
    terraform destroy -input=false -auto-approve "${TF_VARS[@]}" > "$WORK/destroy.log" 2>&1 ||
        { echo "terraform destroy failed: see $WORK/destroy.log, and destroy by hand" >&2; tail -20 "$WORK/destroy.log" >&2; }
}
trap destroy EXIT

echo "==> creating the server (a few minutes)" >&2
terraform init -input=false > "$WORK/init.log" 2>&1 || { cat "$WORK/init.log" >&2; exit 1; }
terraform apply -input=false -auto-approve "${TF_VARS[@]}" > "$WORK/apply.log" 2>&1 ||
    { tail -30 "$WORK/apply.log" >&2; exit 1; }
HOST=$(terraform output -raw endpoint)
SFTP_USER=$(terraform output -raw user)
BUCKET=$(terraform output -raw bucket)
FINGERPRINT=$(terraform output -raw host_key_fingerprint | tr -d "=")

# The host key is taken from the server and checked against the
# fingerprint the API reports for it.
echo "==> waiting for the SFTP endpoint" >&2
for _ in $(seq 1 60); do
    ssh-keyscan -T 5 "$HOST" 2> /dev/null > "$WORK/scanned" && [ -s "$WORK/scanned" ] && break
    sleep 5
done
[ -s "$WORK/scanned" ] || { echo "the endpoint did not answer" >&2; exit 1; }
# Only the key with that fingerprint is trusted, not whatever else the
# scan was answered with.
: > "$WORK/known_hosts"
while IFS= read -r line; do
    if ssh-keygen -lf - <<< "$line" 2> /dev/null | grep -qF " $FINGERPRINT "; then
        echo "$line" >> "$WORK/known_hosts"
    fi
done < "$WORK/scanned"
if [ ! -s "$WORK/known_hosts" ]; then
    echo "no host key of $HOST has the fingerprint the API reports ($FINGERPRINT)" >&2
    exit 1
fi
SSH_OPTS=(-F /dev/null -i "$WORK/key" -o IdentitiesOnly=yes -o "UserKnownHostsFile=$WORK/known_hosts"
    -o StrictHostKeyChecking=yes -o BatchMode=yes)
# sftp_batch COMMAND...: the commands in one session; output and status
sftp_batch() { printf '%s\n' "$@" | sftp "${SSH_OPTS[@]}" -b - "$SFTP_USER@$HOST" 2>&1; }
logged_in=""
for _ in $(seq 1 30); do
    sftp_batch "pwd" > /dev/null && { logged_in=1; break; }
    sleep 5
done
[ -n "$logged_in" ] || { echo "could not log in to $HOST over SFTP" >&2; sftp_batch "pwd" >&2; exit 1; }

REPORT=$WORK/report.md
{
    echo "# Checks against AWS Transfer Family"
    echo
    echo "$(date -u +%Y-%m-%d), region $REGION, an SFTP server with a public endpoint, service-managed users, Amazon S3 storage, and a user with a home directory of type PATH. Client: $(ssh -V 2>&1)."
} > "$REPORT"
# section TITLE: a heading; note TEXT...: a paragraph; block: stdin as code
section() { printf '\n## %s\n\n' "$1" >> "$REPORT"; echo "==> $1" >&2; }
note() { printf '%s\n\n' "$*" >> "$REPORT"; }
block() { { echo '```'; cat; echo '```'; echo; } >> "$REPORT"; }
# the size of an object, "absent" if S3 says there is none, and "unknown"
# with the error if it could not be asked
object_size() {
    local out
    if out=$(aws s3api head-object --bucket "$BUCKET" --key "$1" --query ContentLength --output text 2>&1); then
        echo "$out"
    elif grep -q '(404)' <<< "$out"; then
        echo absent
    else
        echo "unknown ($(tr -s ' \n' ' ' <<< "$out"))"
    fi
}
# setup COMMAND...: a step the checks depend on; the run ends if it fails
setup() { "$@" || { echo "setup failed: $*" >&2; exit 1; }; }
# paramiko SCRIPT: Python with an SFTP client `sftp` connected
paramiko_run() {
    uv run --quiet --with paramiko python3 -c "
import paramiko, sys, time
client = paramiko.SSHClient()
client.load_host_keys('$WORK/known_hosts')
client.set_missing_host_key_policy(paramiko.RejectPolicy())
client.connect('$HOST', username='$SFTP_USER', key_filename='$WORK/key', look_for_keys=False, allow_agent=False)
sftp = client.open_sftp()
def attempt(what, fn):
    start = time.time()
    try:
        fn(); print(f'{what}: ok ({time.time() - start:.1f} s)')
    except Exception as e:
        print(f'{what}: {type(e).__name__}: {e} ({time.time() - start:.1f} s)')
$1
client.close()" 2>&1
}

# --- the files: 64 MiB uploaded, and larger ones made of it in S3 by
# copying parts, so that nothing large is uploaded
section "Setup"
setup head -c $((64 * 1024 * 1024)) /dev/urandom > "$WORK/seed.bin"
setup aws s3 cp --quiet "$WORK/seed.bin" "s3://$BUCKET/seed.bin"
# compose KEY SOURCE COUNT: KEY made of COUNT copies of SOURCE
compose() {
    local key=$1 source=$2 count=$3 id etag n parts=""
    id=$(aws s3api create-multipart-upload --bucket "$BUCKET" --key "$key" --query UploadId --output text) || return
    for n in $(seq 1 "$count"); do
        etag=$(aws s3api upload-part-copy --bucket "$BUCKET" --key "$key" --upload-id "$id" --part-number "$n" \
            --copy-source "$BUCKET/$source" --query CopyPartResult.ETag --output text) || return
        parts="$parts{\"PartNumber\":$n,\"ETag\":$etag},"
    done
    aws s3api complete-multipart-upload --bucket "$BUCKET" --key "$key" --upload-id "$id" \
        --multipart-upload "{\"Parts\":[${parts%,}]}" > /dev/null
}
setup compose half.bin seed.bin 8  # 512 MiB
setup compose under.bin half.bin 9 # 4.5 GiB: below the limit of CopyObject
setup compose over.bin half.bin 11 # 5.5 GiB: above it
note "Objects made in S3: \`seed.bin\` $(object_size seed.bin) bytes, \`under.bin\` $(object_size under.bin) bytes, \`over.bin\` $(object_size over.bin) bytes. The limit of CopyObject is 5 GiB, 5368709120 bytes."
sftp_batch "ls -l" | block

section "Extensions the server announces"
sftp -vv "${SSH_OPTS[@]}" -b - "$SFTP_USER@$HOST" <<< "pwd" 2>&1 | grep -iE 'extension|Remote version|remote software' | block

section "Rename of a small file"
paramiko_run "attempt('SSH_FXP_RENAME seed.bin -> seed2.bin', lambda: sftp.rename('seed.bin', 'seed2.bin'))" | block
note "Afterwards: \`seed.bin\` $(object_size seed.bin), \`seed2.bin\` $(object_size seed2.bin)."

section "Rename of a file of 4.5 GiB"
paramiko_run "attempt('SSH_FXP_RENAME under.bin -> under2.bin', lambda: sftp.rename('under.bin', 'under2.bin'))" | block
note "Afterwards: \`under.bin\` $(object_size under.bin), \`under2.bin\` $(object_size under2.bin)."

section "Rename of a file of 5.5 GiB"
paramiko_run "attempt('SSH_FXP_RENAME over.bin -> over2.bin', lambda: sftp.rename('over.bin', 'over2.bin'))" | block
note "Afterwards: \`over.bin\` $(object_size over.bin), \`over2.bin\` $(object_size over2.bin)."
if [ "$(object_size over.bin)" != absent ]; then
    paramiko_run "attempt('posix-rename@openssh.com over.bin -> over3.bin', lambda: sftp.posix_rename('over.bin', 'over3.bin'))" | block
    note "Afterwards: \`over.bin\` $(object_size over.bin), \`over3.bin\` $(object_size over3.bin)."
    note "With OpenSSH's sftp, which uses the extension when the server announces it:"
    sftp_batch "rename over.bin over4.bin" | block
    note "Afterwards: \`over.bin\` $(object_size over.bin), \`over4.bin\` $(object_size over4.bin)."
fi

section "Rename onto an existing file"
setup aws s3 cp --quiet "$WORK/key.pub" "s3://$BUCKET/a.txt"
setup aws s3 cp --quiet "$WORK/scanned" "s3://$BUCKET/b.txt"
paramiko_run "
attempt('SSH_FXP_RENAME a.txt -> b.txt', lambda: sftp.rename('a.txt', 'b.txt'))
attempt('posix-rename@openssh.com a.txt -> b.txt', lambda: sftp.posix_rename('a.txt', 'b.txt'))" | block
note "Afterwards: \`a.txt\` $(object_size a.txt), \`b.txt\` $(object_size b.txt) (\`a.txt\` was $(wc -c < "$WORK/key.pub") bytes, \`b.txt\` $(wc -c < "$WORK/scanned"))."

section "Changing the mode of a file (SETSTAT)"
sftp_batch "chmod 600 seed2.bin" | block

# --- an upload in progress, slowed down so that there is time to look
section "What can be seen of a file while it is uploaded"
note "An upload of 64 MiB limited to 16 Mbit/s, and every five seconds what another SFTP session and S3 report of the file."
sftp -l 16000 "${SSH_OPTS[@]}" -b - "$SFTP_USER@$HOST" <<< "put $WORK/seed.bin slow.bin" > "$WORK/slow.log" 2>&1 &
upload=$!
# what another session and S3 have of the file now
seen() {
    printf '%s  sftp: %s | s3: %s\n' "$(date +%T)" \
        "$(sftp_batch "ls -l slow.bin" | grep -v -e '^sftp>' -e '^\*\*' | tr -s ' ' | tail -1)" "$(object_size slow.bin)"
}
# not in a pipeline: the upload has to stay a child of this shell to be
# waited for
while kill -0 "$upload" 2> /dev/null; do
    seen
    sleep 5
done > "$WORK/seen.log"
wait "$upload"
status=$?
{
    cat "$WORK/seen.log"
    printf 'the upload ended with status %s\n' "$status"
    seen
} | block

section "An upload whose client is killed"
note "The same upload under another name, with the client killed after 15 seconds, and what S3 has afterwards."
sftp -l 16000 "${SSH_OPTS[@]}" -b - "$SFTP_USER@$HOST" <<< "put $WORK/seed.bin cut.bin" > "$WORK/cut.log" 2>&1 &
upload=$!
sleep 15
kill -9 "$upload"
wait "$upload" 2> /dev/null
{
    for wait_s in 0 10 30 60; do
        sleep "$wait_s"
        printf '%s  s3: %s | multipart uploads in progress: %s\n' "$(date +%T)" "$(object_size cut.bin)" \
            "$(aws s3api list-multipart-uploads --bucket "$BUCKET" --query 'length(Uploads || `[]`)' --output text)"
    done
} | block

echo "report: $REPORT" >&2
