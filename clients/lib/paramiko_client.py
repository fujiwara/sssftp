# /// script
# requires-python = ">=3.12"
# dependencies = ["paramiko==5.1.0"]
# ///
"""paramiko_client.py VERB ARG...: the verbs through Paramiko, the SSH and
SFTP library most Python programs use. Logged in with the access key as
user name and password."""

import os
import sys

import paramiko


def connect() -> paramiko.SSHClient:
    client = paramiko.SSHClient()
    client.load_host_keys(os.environ["KNOWN_HOSTS"])
    client.set_missing_host_key_policy(paramiko.RejectPolicy())
    client.connect(
        os.environ["HOST"],
        port=int(os.environ["PORT"]),
        username=os.environ["ACCESS_KEY"],
        password=os.environ["SECRET_KEY"],
        look_for_keys=False,
        allow_agent=False,
    )
    return client


def remote(key: str) -> str:
    return f"/{os.environ['BUCKET']}/{key}"


def put_tree(sftp: paramiko.SFTPClient, local: str, prefix: str) -> None:
    sftp.mkdir(remote(prefix))
    for root, dirs, files in os.walk(local):
        rel = os.path.relpath(root, local)
        base = prefix if rel == "." else f"{prefix}/{rel}"
        for d in dirs:
            sftp.mkdir(remote(f"{base}/{d}"))
        for f in files:
            sftp.put(os.path.join(root, f), remote(f"{base}/{f}"))


def main() -> None:
    verb, args = sys.argv[1], sys.argv[2:]
    with connect() as client, client.open_sftp() as sftp:
        match verb:
            case "put":
                sftp.put(args[0], remote(args[1]))
            case "get":
                sftp.get(remote(args[0]), args[1])
            case "list":
                for name in sftp.listdir(remote(args[0])):
                    print(name)
            case "delete":
                sftp.remove(remote(args[0]))
            case "rename":
                sftp.rename(remote(args[0]), remote(args[1]))
            case "mkdir":
                sftp.mkdir(remote(args[0]))
            case "rmdir":
                sftp.rmdir(remote(args[0]))
            case "put_tree":
                put_tree(sftp, args[0], args[1])
            case "resume":
                # what a program that resumes does: append what the
                # remote file lacks
                have = sftp.stat(remote(args[1])).st_size
                with open(args[0], "rb") as src, sftp.open(remote(args[1]), "ab") as dst:
                    src.seek(have)
                    dst.write(src.read())
            case _:
                sys.exit(f"unknown verb: {verb}")


main()
