# 0034: Where sssftp differs from AWS Transfer Family on purpose

- Status: Accepted
- Date: 2026-12-01

## Context

sssftp follows AWS Transfer Family in its path namespace (ADR 0005), and users who come from it expect the rest to behave alike. A comparison with what AWS documents for SFTP with S3 storage found differences. For each, the choice was to follow AWS, to keep what sssftp does, or to make it a setting.

## Decision

Follow AWS in the idle timeout: 30 minutes by default in the library (ADR 0033).

Keep what sssftp does in these:

- **SETSTAT is accepted and ignored, always** (ADR 0006). AWS answers it with an error unless the server is set to ignore it, and then has to tell users of WinSCP and others to change their settings, because their uploads end with an error although the file is stored. A setting to make it an error is not added.
- **An upload whose connection is lost stores nothing** (ADR 0007). AWS stores the part it received as an object, and tells users to compare sizes after an interruption. A truncated object under the name of the file, replacing what was there, is what an abort prevents. A setting to store the part is not added.
- **Uploaded objects get no metadata naming the gateway or the user.** AWS adds the user name to every object, where everyone who can read the object reads it. Who stored what is in the audit events.
- **`posix-rename@openssh.com` replaces an existing file** (ADR 0012), which AWS does not support. sshfs and rclone depend on it.

Document the differences for users who come from Transfer Family, in `docs/aws-transfer-family.md`.

## Consequences

- Clients work with their default settings in more cases than with AWS: nothing has to be turned off for SETSTAT.
- A tool that relies on a partial object after an interruption, on an error from SETSTAT, or on the object metadata of AWS behaves differently and has to be adapted.
- Parts of an interrupted upload stay on the storage service only when the gateway could not abort it, for example when the process is killed. A lifecycle rule for incomplete multipart uploads is needed for that, as it is with AWS.
- The comparison is with the documentation of AWS on one day. It has to be read again when either side changes.
