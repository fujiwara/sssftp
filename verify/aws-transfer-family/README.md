# Checks against a real AWS Transfer Family server

[docs/aws-transfer-family.md](../../docs/aws-transfer-family.md) compares
sssftp with AWS Transfer Family. Where the documentation of AWS does not
say what the service does, this run asks the service: it creates an SFTP
server in a real account, does the thing, records what happened, and
destroys the server again.

```console
$ AWS_PROFILE=... ./verify/aws-transfer-family/run.sh
```

The report is `verify/aws-transfer-family/work/report.md`.

## What it creates, and what that costs

[main.tf](main.tf): a bucket, a role for the service to use it, an SFTP
server with a public endpoint, and one user with a key that the run makes.
All of it is named `sssftp-verify-<random>`, tagged `Project =
sssftp-verify`, and destroyed when the run ends, also when a check fails.

The server costs by the hour (0.30 USD in most Regions) and by the
gigabyte transferred, the bucket for what is stored. A run takes about a
quarter of an hour and uploads less than 200 MiB, which comes to well under
one dollar. `KEEP=1` leaves everything in place for a look by hand: destroy
it afterwards with `terraform destroy -var ssh_public_key=x` in this
directory, or it keeps costing.

The endpoint is reachable from the internet while it exists. It accepts
only the key of the run.

## What it needs

Terraform, the AWS CLI with credentials that may create the above, and
mise, which provides jq, uv (for paramiko) and OpenSSH from the tools of
the client run. `REGION` chooses the Region (`ap-northeast-1` by default).

## What it checks

| Check | Why |
|---|---|
| Rename of a file of 4.5 GiB and of one of 5.5 GiB, with the plain rename and with `posix-rename@openssh.com` | A rename in S3 is a copy, and CopyObject takes 5 GiB at most. Whether the service copies larger files in parts is not documented |
| Rename onto an existing file, both ways | Documented as not supported for the plain rename; the extension is not mentioned |
| `chmod` | Documented: an error unless the server is set to ignore it |
| What another session and S3 see of a file while it is uploaded | Not documented |
| What S3 has after the client of an upload is killed | Documented: the part that was received is stored |
| The extensions the server announces | Which of the above a client can use at all |

The large files are not uploaded: 64 MiB is, and the rest is made of it in
S3 by copying parts.

## What a run showed

2026-12-02, in `ap-northeast-1`, with OpenSSH 10.6 and paramiko as the
clients, twice with the same outcome; the figures are those of the first
run. The server identified itself as `AWS_SFTP_1.2`.

| Check | Observed |
|---|---|
| Rename of a file of 64 MiB | Works, 1.4 s |
| Rename of a file of 4.5 GiB | Works, 10.3 s |
| Rename of a file of 5.5 GiB | **Works**, 11.9 s: the old name is gone and the new one has all 5,905,580,032 bytes. The service does not stop at the limit of CopyObject |
| Rename onto an existing file | The plain rename fails, and both files are as they were. `posix-rename@openssh.com` fails with "Operation unsupported" |
| The extensions the server announces | None |
| `chmod` | Fails with "Operation unsupported", as documented for the default of the server |
| A file while it is uploaded (64 MiB over 35 s) | Not there for another SFTP session ("not found") and not in S3, until the upload has ended. Then whole in both |
| After the client of an upload was killed at 15 s | An object of what had been received (28,573,696 of 67,108,864 bytes), as documented, at once and still a minute later. No multipart upload left in progress |

What the comparison says of these is in
[docs/aws-transfer-family.md](../../docs/aws-transfer-family.md).
