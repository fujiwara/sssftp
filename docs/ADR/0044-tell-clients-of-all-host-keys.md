# 0044: Clients that have logged in are told of all host keys

- Status: Accepted
- Date: 2026-12-09

## Context

A host key is replaced by serving the new one beside the old one until clients know it ([ADR 0043](0043-host-keys-of-different-types-side-by-side.md)). How a client comes to know it was left to its user: someone has to accept the new fingerprint.

OpenSSH has an extension for that. The server sends the global request `hostkeys-00@openssh.com` with all its public host keys once a client has logged in. The client asks with `hostkeys-prove-00@openssh.com` for proof that the server holds those it does not know, gets a signature by each over the name of the request, the session identifier and the key, and adds them to its known hosts. It also removes the keys of the host that the server no longer names. The client does so by default (`UpdateHostKeys`) unless the user has set another known hosts file or verifies host keys by DNS, and only when the host was authenticated by a plain key from the user's own known hosts. An OpenSSH server sends the request to every client, but for a few that it knows to break on it.

The SSH library does not implement the extension. It hands global requests to the program and lets it send them, which is all that is needed.

## Decision

- The server sends the request to every client that has logged in and passed the limits on connections, and answers requests for proof. `Server.DisableHostKeyUpdate` turns both off; the reference server has `-host-key-update`, true by default.
- Not to the clients an OpenSSH server leaves out, by the same patterns of the version string: `Cisco-1.*`, and Tera Term up to TTSSH 2.72.
- Certificates among the host keys are not named, as an OpenSSH server does not name them. A server with certificates only sends nothing.
- Proof is given for host keys of the server only, and a request that names another key, more keys than the server has, or none, is refused as a whole. A connection has one request answered at a time.
- An RSA key signs the proof with the algorithm of the key exchange if that was signed by an RSA key, which an OpenSSH client then expects, and otherwise with the first of `rsa-sha2-512` and `rsa-sha2-256` that `HostKeyAlgorithms` allows. An OpenSSH server looks at what the client offered in the key exchange instead, which the library does not show.

## Consequences

- A key that is added to a server reaches the users of OpenSSH, `sftp`, `scp`, and what runs them, such as lftp and sshfs, on their next login, without anything for them to do. When the old key is removed later, their clients forget it.
- Other clients learn nothing from it. In the [compatibility run](../../clients/README.md) every client behaves as before with the request sent.
- A login costs one more packet, and for an OpenSSH client that learns a key a signature. Measured with the logins of the load test (`CASES="" SMALL_CASES="" IDLE_CASES="" CHURN_CASES="50:100:64" ./bench/run.sh`: 5,000 logins by a Go client, each with a file of 64 KiB), five times in turn with `GATEWAY_FLAGS=-host-key-update=true` and `=false`, the medians were 962 and 975 files a second and 25.8 s and 25.5 s of processor time: about 1%. Transfers are not touched.
- A client that has logged in can have the server sign with its host keys. What is signed begins with the name of the request and has the session identifier in it, so it is of no use as a signature of a key exchange or in another session, and the number of signatures is bounded by the keys per request and one request at a time per connection.
- A client that knows only a key which has been removed gets nothing from this: it is refused in the key exchange, before it logs in. The time between adding a key and removing the old one has to cover the users who log in seldom.
- Instances that do not have the same keys, in the middle of a deployment, make a client add and remove a key as it reaches one or the other. The key it authenticated the host with is always among those named, so it is not locked out by that.
- Rejected: sending the request only to clients whose version string says OpenSSH. Clients are used to the request from OpenSSH servers, and one that implements the extension under another name would be left out.
