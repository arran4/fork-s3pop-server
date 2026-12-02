# S3 POP3 Server

S3 POP3 Server lets a POP3 mail client retrieve raw MIME messages stored in AWS S3 or S3-compatible storage. AWS SES or a Cloudflare Email Routing Worker can deliver incoming mail into the bucket. Use your chosen SMTP provider for outgoing mail.

## Quick start

1. Download the server binary and copy `server-config.json.example` to `server-config.json`.
2. Create a private bucket or dedicate a prefix to raw email. Set `mailboxes.inbox.bucket` and, for a prefix, set `prefix` to its exact value, including any trailing slash.
3. Generate a bcrypt password hash. In Bash, read the password without terminal echo or a command-line argument, then copy the resulting hash into `auth.users.reader.passwordHash`.

   ```bash
   read -rs -p 'POP3 password: ' pop_password; printf '\n'
   printf '%s\n' "$pop_password" | ./s3pop-server -hash-password
   unset pop_password
   ```

4. Configure storage credentials. On AWS, the AWS SDK can use a role, `AWS_ACCESS_KEY_ID` and `AWS_SECRET_ACCESS_KEY`, or an optional shared profile. For an S3-compatible service, configure its endpoint, region and addressing style under `storage`. Keep secrets outside the JSON.
5. Start `./s3pop-server -config server-config.json` and configure your client for POP3 on `127.0.0.1:5110`. The username in the example is `reader`. Start with a test message and set your client's “leave messages on server” option if you want to retain messages in `direct` mode.

The stock example uses `read-only` as a safe starting point. When `mode` is omitted, the server uses `direct`. A successful POP3 `QUIT` can remove objects in direct mode. Use a dedicated mail bucket or prefix and grant the runtime only the permissions for the chosen mode.

### Storage and mailbox configuration

| Setting | Behaviour |
| --- | --- |
| `storage.<name>` | A named S3-compatible connection. Omit `endpoint` for AWS S3. Set `endpoint` to an HTTP(S) origin and `pathStyle` to suit a custom provider. |
| `region`, `profile` | Optional connection settings. The default chain can supply an AWS region, with `us-east-1` as a fallback. An explicit `profile` selects a shared AWS profile. |
| `caFile` | An optional PEM CA bundle for a private HTTPS storage endpoint. The server adds it to the system trust roots. |
| `accessKeyEnv`, `secretKeyEnv`, `sessionTokenEnv` | Names of environment variables for per-connection static credentials. Set the first two together. An optional named token supports temporary credentials. Use this option or `profile` for a given connection. |
| `conditionalDelete` | Defaults to true for standard AWS S3 and false for custom origins. Set to true on a custom provider only after verifying atomic `DeleteObject` with an ETag `If-Match` precondition there. |
| `mailboxes.<name>` | A mailbox with a `bucket` and optional `storage` name. If one connection exists, `storage` can be omitted. |
| `prefix`, `recipient` | The defaults select the bucket root. `prefix` is a literal prefix, including non-slash prefixes such as `incoming-`. A configured `recipient` adds one literal segment plus `/` to the optional slash-terminated base prefix. |
| `nonrecursive`, `suffix` | Search nested objects by default. Set `nonrecursive` to match one level below the prefix. An optional literal filename suffix such as `.eml` filters results. Leave it empty for extensionless SES objects. |
| `auth.users.<username>` | Each configured account has a bcrypt `passwordHash` and an explicit `mailbox` name. Multiple accounts can share a mailbox. The POP3 username can differ from the email recipient. |

Configure custom endpoints in the connection's `endpoint` field. The server ignores SDK S3 endpoint overrides. Connections to the same custom service should use the same endpoint hostname and port so the server recognizes aliases and detects overlapping selections. Overlapping mailbox selections on the same service and bucket are rejected unless their scope, filters and mode are identical. Use one mailbox entry for shared access whenever possible. POP3 sessions to a shared mailbox use one process-local lock.

Keep each object as a complete email, including headers, a blank separator and its MIME body. Use unique keys per delivery. Deliver writers and POP3 readers should use separate credentials. Nested keys with identical basenames represent separate messages. Objects ending in `/` and objects exactly equal to the configured prefix are skipped.

### Maildrop modes

| Mode | Committed deletion | Storage permissions | Local state |
| --- | --- | --- | --- |
| `direct` (default) | Deletes the listed object with an ETag-conditional request on `QUIT`. AWS S3 versioned buckets normally add a delete marker. | List bucket at the configured prefix, get/head objects, conditional delete | None |
| `immutable` | Records logical deletions on `QUIT`. Source objects remain intact. | List and get objects | File containing identities of committed deletions |
| `read-only` | Rejects `DELE`. | List and get objects | None |

`DELE` marks a message in the transaction, `RSET` clears marks, and dropping the connection discards them. After authentication, the server follows all listing pages and assigns stable numbers for that session in modification-time and full-key order. UIDLs remain stable across restarts for unchanged objects. A changed ETag, size or listed modification time produces a different UIDL. For direct mode, the server checks the snapshot identity before deleting and sends `If-Match` so a changed ETag fails atomically. Providers may expose the same ETag for a replacement with the same content. Use unique keys and avoid overwriting them. A failed or partial direct update returns `-ERR`.

Messages stream on demand. `LIST` and `STAT` can require reading the selected message bodies once per transaction to report exact CRLF octet counts. No message bodies or indexes are kept on disk. The `TOP`, `UIDL` and `CAPA` commands are supported.

Archive, provider-metadata and local-spool modes are extension opportunities. Metadata/tag filters and aggregation of multiple sources into one mailbox are also currently unsupported.

Legacy `s3Bucket`, `s3Endpoint`, `s3ForcePathStyle` and old mailbox-layout settings are rejected. Translate the old bucket and prefix to an explicit mailbox. Use `immutable` to retain logical deletions or `read-only` to reject them. The old spool and index require no migration. Previously hidden messages still present in the bucket can appear again, so review the selected bucket or prefix before opening it in a mail client.

### Immutable state

Set the mailbox's `mode` to `immutable` and add this top-level setting to the configuration:

```json
"state": { "type": "file", "path": "/var/lib/s3pop/deleted.json" }
```

Create the parent directory before starting the server and give the server account exclusive write access. The file is created when the first deletion is committed. One server process can share the file among multiple immutable mailboxes. Use a separate state file for each process. Back it up to preserve hidden messages across restarts and upgrades. For Docker, mount the writable parent directory at `/var/lib/s3pop` because state updates atomically replace the file. The configured storage connection still needs only list and get access.

The file records the service namespace, bucket, full key, ETag, size and last modification time for each committed deletion. A replacement with a changed identity is visible again. Use a new key for each delivery because the provider can expose identical identity fields for a reused key. State grows with committed deletions. Use a storage lifecycle policy if you also need to expire old source objects independently of POP3.

## Listening, TLS and timeouts

The native listener defaults to `127.0.0.1:5110`. Set `listen` to a host or an unbracketed IP address, including `::1` for IPv6, and set `port` separately. For one listener, CLI flags override environment variables, which override JSON. `-config` takes precedence over `S3POP_CONFIG`. Run `-help` for flags and environment names.

To listen on several addresses, set `listeners` to entries such as `{"host":"127.0.0.1","port":5110}` and `{"host":"::1","port":5110}`. This setting replaces `listen` and `port` and their CLI and environment overrides. All listeners share the TLS policy and mailbox locks.

Set `tls.mode` to `implicit` for POP3 over TLS or `stls` for clients that negotiate STARTTLS. Supply a PEM certificate chain via `tls.certFile` and the private key via `tls.keyFile`. See `server-config.tls.json.example`. Use a certificate your mail client trusts, covering the server name or IP. Both modes require TLS 1.2 or later. An STLS listener requires the upgrade before accepting `USER` or `PASS`. Select SSL/TLS in the client for implicit TLS or STARTTLS for STLS.

A listener can run without TLS on numeric loopback addresses with configured authentication. For a non-loopback or hostname listener, use TLS. To run without TLS on a trusted network with configured accounts, explicitly set `allowCleartext` to `true`. S3 credential pass-through always requires TLS.

`idleTimeout` defaults to 600 seconds, `operationTimeout` to 300 seconds per command, and `shutdownTimeout` to a 30 second grace period. Timeouts and shutdown disconnects discard pending POP3 deletions unless the session already entered UPDATE by issuing `QUIT`.

### S3 credential pass-through

Choose `s3-pass-through` explicitly and map each allowed S3 Access Key ID to a configured mailbox. Here `inbox` is a mailbox name from `mailboxes`.

```json
"auth": {
  "type": "s3-pass-through",
  "accessKeys": { "REPLACE_WITH_ACCESS_KEY_ID": "inbox" }
}
```

Use the access key ID as the POP3 username and its secret access key as the POP3 password. Use a TLS listener and an HTTPS S3 endpoint. The server verifies the credentials with a signed listing scoped to the configured bucket and prefix. The scope must reject unsigned listing requests. All storage operations in the authenticated session use that key pair. This mode does not use saved AWS profiles, server credential variables or AWS STS. Keep service data private and scope the keys to the required bucket and prefix with only the permissions for the selected mode.

One deployment selects either `configured` or `s3-pass-through` authentication. Configured authentication accepts an AWS role or session token through the SDK. The pass-through form accepts long-lived S3-compatible key pairs. Use configured authentication for temporary AWS credentials that also require a session token.

## AWS S3 with SES email receiving

1. Select an [SES email receiving region](https://docs.aws.amazon.com/general/latest/gr/ses.html), verify your domain in SES, and publish the required inbound MX record (for that region) and domain verification DNS records. Your DNS can be hosted by any provider. For this example use `us-east-1`.
2. Create a private general-purpose S3 bucket in the same region, with Block Public Access enabled and ordinary S3-managed encryption (SSE-S3). Do not enable SES receipt-action client-side KMS encryption: the POP3 backend expects raw MIME and does not implement that decryption.
3. Grant the SES service permission to deposit messages as described below. Create and activate a receipt rule set. For each mailbox, configure a recipient condition matching that envelope address and a Deliver to S3 action with bucket `my-email-bucket` and object key prefix `alice@example.com/` (include the slash). SES appends its own message identifier. Repeat for other recipients with distinct prefixes; a domain-wide rule with a single fixed prefix creates a shared inbox, not separate mailboxes. Review rule ordering and behavior for messages with multiple recipients.
4. Create a separate runtime IAM principal with the permissions for your chosen mode. Prefer an execution role with short-lived credentials when supported by your environment, otherwise use a dedicated IAM user's access keys, not root or administrator credentials.
5. Configure and start the POP3 server as described below.

### SES delivery permission (S3 bucket policy)

Example for classic SES receipt rules in the same account and region. Replace the bucket, region, account ID, rule set, and receipt rule name. Merge the statement into an existing bucket policy rather than replacing unrelated statements. Repeat with the correct resource and source ARN for additional rules.

```json
{
  "Version": "2012-10-17",
  "Statement": [
    {
      "Sid": "AllowSesAliceDelivery",
      "Effect": "Allow",
      "Principal": {"Service": "ses.amazonaws.com"},
      "Action": "s3:PutObject",
      "Resource": "arn:aws:s3:::my-email-bucket/alice@example.com/*",
      "Condition": {
        "StringEquals": {
          "AWS:SourceAccount": "123456789012",
          "AWS:SourceArn": "arn:aws:ses:us-east-1:123456789012:receipt-rule-set/mail-rules:receipt-rule/alice"
        }
      }
    }
  ]
}
```

If SES validates the S3 action with a test object or requires permissions outside the chosen prefix, check the actual object key/CloudTrail and adjust the policy narrowly as necessary; do not broaden the reader policy. Other arrangements (cross-account buckets, different regions, IAM role-based delivery or KMS) may need additional permissions. See [SES receiving permissions](https://docs.aws.amazon.com/ses/latest/dg/receiving-email-permissions.html) and [Deliver to S3 bucket](https://docs.aws.amazon.com/ses/latest/dg/receiving-email-action-s3.html).

### POP3 reader IAM policy

Attach this identity policy to the dedicated reader role or user. This example allows listing exactly the two configured recipient prefixes and reading objects beneath them.

```json
{
  "Version": "2012-10-17",
  "Statement": [
    {
      "Sid": "ListMailboxes",
      "Effect": "Allow",
      "Action": "s3:ListBucket",
      "Resource": "arn:aws:s3:::my-email-bucket",
      "Condition": {
        "StringEquals": {
          "s3:prefix": ["alice@example.com/", "bob@example.com/"]
        }
      }
    },
    {
      "Sid": "ReadMessages",
      "Effect": "Allow",
      "Action": "s3:GetObject",
      "Resource": [
        "arn:aws:s3:::my-email-bucket/alice@example.com/*",
        "arn:aws:s3:::my-email-bucket/bob@example.com/*"
      ]
    }
  ]
}
```

For one server per bucket, a simpler bucket-scoped policy can omit the ListBucket condition and use `arn:aws:s3:::my-email-bucket/*` for GetObject. Read-only and immutable modes need only list and get access. Direct mode needs `s3:DeleteObject` on the selected object ARNs in addition to `s3:GetObject`, which covers HeadObject. Apply an IAM or bucket-policy condition requiring `If-Match` for direct-mode deletes. SSE-KMS storage may require additional KMS permissions. This example uses SSE-S3. [S3 IAM examples](https://docs.aws.amazon.com/AmazonS3/latest/userguide/example-policies-s3.html)

## Cloudflare Email Routing with R2

Cloudflare Email Routing can hand an incoming message to an Email Worker. R2 alone does not accept incoming SMTP and routing does not automatically deposit raw emails in R2. The following is a minimal single-domain example; no outbound Email Sending subscription is required for this routing design. R2 and Workers usage limits and billing still apply.

1. Add your domain to Cloudflare and enable Email Routing, following its DNS instructions. Review existing MX records before changing a domain's delivery provider.
2. Create a private R2 bucket `my-email-bucket`. Leave public access disabled.
3. Create a Worker with an email handler, and add an R2 bucket binding named `MAIL_BUCKET` pointing to that bucket (Dashboard: Worker settings/bindings, or Wrangler configuration below).
4. Deploy the Worker. In Email Routing, configure explicit custom address rules for `alice@example.com` and `bob@example.com` to send to this Worker. Do not enable catch-all unless you intentionally handle it.
5. In the R2 API token management page, create a token with **Object Read only**, scoped to this bucket. Copy the generated S3 Access Key ID, Secret Access Key and account endpoint. These are not a general Cloudflare API bearer token. The Worker writes through its R2 binding and does not need those credentials. The reader credential is bucket-scoped; keep each deployment accessible only to trusted clients.
6. Configure the POP3 server with the R2 endpoint, path style and region `auto`. Choose `immutable` to keep a local deletion record or `read-only` to reject deletion.

### Example Worker (index.js)

Explicitly map accepted envelope recipients to safe fixed prefixes. Do not use the MIME To header, since it can differ from the delivered recipient (e.g. Bcc). Add aliases to the map deliberately if they should feed the same mailbox.

```javascript
const mailboxes = new Map([
  ["alice@example.com", "alice@example.com"],
  ["bob@example.com", "bob@example.com"],
]);

export default {
  async email(message, env) {
    const mailbox = mailboxes.get(message.to);
    if (!mailbox) {
      message.setReject("Unknown mailbox");
      return;
    }

    const key = mailbox + "/" + crypto.randomUUID() + ".eml";
    // Preserve the MIME bytes. Buffering also gives R2 a known body length.
    const raw = await new Response(message.raw).arrayBuffer();
    await env.MAIL_BUCKET.put(key, raw, {
      httpMetadata: { contentType: "message/rfc822" },
    });
  },
};
```

Example `wrangler.toml` (or configure the equivalent binding in the dashboard):

```toml
name = "mail-to-r2"
main = "index.js"
compatibility_date = "2026-11-26"

[[r2_buckets]]
binding = "MAIL_BUCKET"
bucket_name = "my-email-bucket"
```

For Wrangler deployment, authenticate and run `npx wrangler deploy` from the directory containing these two files, then configure the email routes. This is a minimal example, not a production queue: it buffers the whole message in memory, uses one UUID per delivery invocation (retries may create duplicate objects), and awaits the write without swallowing errors. Test message sizes within Worker limits and confirm delivery failure behavior for your deployment before relying on it. For large messages, consider known-length streaming or a durable ingestion design. The example does not forward mail; use a separate test address before switching existing routes.

See [Email Routing setup](https://developers.cloudflare.com/email-service/get-started/route-emails/), [email handler API](https://developers.cloudflare.com/email-service/api/route-emails/email-handler/), [R2 binding API](https://developers.cloudflare.com/r2/api/workers/workers-api-reference/) and [R2 token setup](https://developers.cloudflare.com/r2/api/tokens/).


Configure R2 under the chosen storage connection with its S3 API origin, `"region": "auto"` and `"pathStyle": true`. Use the S3 Access Key ID and Secret Access Key issued for the bucket, distinct from the Cloudflare API bearer token. Direct mode requires conditional `DeleteObject`, which R2 does not advertise. [R2 S3 API compatibility](https://developers.cloudflare.com/r2/api/s3/api/)

## Docker

The release image runs as the non-root `s3pop` user and explicitly binds to `0.0.0.0` using `S3POP_LISTEN`. Keep the published host port on loopback in a local deployment. Start from `server-config.tls.json.example` and set its TLS files to `/run/s3pop-tls/server.pem` and `/run/s3pop-tls/server-key.pem`. Make the mounted files readable by the container user. Pass a dedicated SDK credential file or explicitly selected environment variables when using configured accounts. The stateless modes require no writable volume. When using `listeners`, clear the image's `S3POP_LISTEN` environment value.

```bash
docker run --rm -p 127.0.0.1:9950:5110 \
  -e AWS_SHARED_CREDENTIALS_FILE=/run/secrets/storage-credentials \
  --mount type=bind,src="$PWD/server-config.json",dst=/etc/s3pop/config.json,readonly \
  --mount type=bind,src="$PWD/tls",dst=/run/s3pop-tls,readonly \
  --mount type=bind,src="$PWD/storage-credentials",dst=/run/secrets/storage-credentials,readonly \
  ghcr.io/arran4/s3pop-server:latest -config /etc/s3pop/config.json
```

Connect the client to port `9950` on the Docker host using implicit TLS. Use a release that includes this configuration format or build a matching binary from the repository. The container connects to the storage endpoint from its own network namespace.

## Validation

```bash
go test ./...
go test -race ./...
go vet ./...
```

The automated suite uses local object-storage fixtures. To opt into the MinIO integration test, set `S3POP_TEST_MINIO` to a local MinIO executable and run `go test -run TestLocalMinIO -count=1 ./...`. It starts an isolated service on loopback with a temporary data directory. For a real AWS or R2 smoke test, explicitly select a dedicated private test bucket and test credentials. Use read-only mode on any bucket containing real mail.
