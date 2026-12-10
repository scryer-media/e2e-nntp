# e2e-nntp

`e2e-nntp` is a small, disk-backed NNTP server for deterministic integration
and benchmark tests. It is not a production Usenet service.

The project publishes Go source and version tags. It does not publish a server
container image. When a Compose topology is useful, the CLI builds a local
`scratch` image from an exact Go module version.

## Use from Go

```go
server, err := nntp.Start(context.Background(), nntp.Config{
    DataDir:    "./articles",
    ListenAddr: "127.0.0.1:119",
    Credentials: nntp.Credentials{
        Username: "fixture-user",
        Password: "fixture-password",
    },
})
if err != nil {
    return err
}
defer server.Close()
```

Each `Server` has independent listeners, article storage, metrics, synthetic
fault state, and credentials. `Start` accepts port `0` for test callers that
need an ephemeral address.

## Run from a script

Create a local password file with restrictive permissions, then run a pinned
version of the CLI:

```bash
go run github.com/scryer-media/e2e-nntp/cmd/e2e-nntp@v0.1.0 serve \
  --data-dir ./articles \
  --username fixture-user \
  --password-file ./nntp-password \
  --listen 127.0.0.1:119
```

TLS is disabled unless configured. For synthetic TLS, persist generated test
material in an ignored directory and declare every client hostname explicitly:

```bash
go run github.com/scryer-media/e2e-nntp/cmd/e2e-nntp@v0.1.0 serve \
  --data-dir ./articles \
  --username fixture-user \
  --password-file ./nntp-password \
  --listen 127.0.0.1:119 \
  --tls-listen 127.0.0.1:563 \
  --generate-test-tls \
  --tls-dir ./certs \
  --tls-dns-name nntp.bench.test
```

Use supplied certificate and key files instead of generated material whenever
the test environment already has a trusted CA.

## Build a local Docker image

The local builder cross-compiles a static Linux binary and loads it into the
current Docker daemon. It does not pull or publish an NNTP service image.

```bash
go run github.com/scryer-media/e2e-nntp/cmd/e2e-nntp@v0.1.0 image build \
  --version v0.1.0 \
  --tag e2e-nntp:v0.1.0 \
  --platform linux/arm64
```

It writes only a JSON provenance record to standard output. Store that record
with test artifacts; it includes the exact module version, target platform,
binary SHA-256, local tag, and Docker image ID. For a private development tree,
replace `--version` with `--source-dir /path/to/e2e-nntp`; the provenance uses
the neutral `source-directory` label and never emits the path.

Compose consumers must use the resulting local tag and `pull_policy: never`.
Provide the password through a mounted secret file, set
`NNTP_PASSWORD_FILE` to that file path, and pass `NNTP_ENABLE_TEST_CONTROL=1`
only to E2E suites that require the synthetic extensions.

The scratch image includes `e2e-nntp health --addr 127.0.0.1:119`, which
checks only the NNTP greeting and orderly `QUIT` response. Use it as the
Compose health check; it does not require credentials or test controls.

## Test controls

Standard NNTP operations are always available. `CHAOS`, `METRICS`, `DELETE`,
`DELETEID`, `RELOAD`, `POSTING`, `FAULT`, `LIMIT`, `EVENTS`, and `RESET` are
nonstandard test controls. They are unavailable unless `--enable-test-control`
is set and require successful NNTP authentication. Go callers have equivalent
`Server` methods.

A connection whose first command is `MODE CONTROL` is a control channel:
`200 Control channel, not counted as a session`. A control channel is not
counted by session peaks or by `LIMIT GREETING`, holds no `LIMIT USER` seat and
is never refused by one, and is exempt from `greeting` and `auth` faults. A
refused greeting (a `greeting` fault or `LIMIT GREETING`) sends its reply, or
nothing for `action=drop`, then reads one line: `MODE CONTROL` continues as a
control channel, and anything else, or the client closing its side, closes
the connection. Send `MODE CONTROL` before reading the greeting so a test can
always clear what it armed. `CHAOS greet_400`, `max_conns` and `reject_auth`
still apply to control channels.

`CHAOS hold_body=<lines>` serves that many more body lines, then blocks every
`BODY` before its next line until a configuration without a hold arrives.
`CHAOS hold_ids=<id1>;<id2>` blocks only the named articles' `BODY` after the
`222` line; a configuration that no longer names an ID, or `CHAOS off`,
releases every held body.

## Posting

`--posting` (or `NNTP_POSTING`, or `Config.Posting`) sets the posting
behaviour at start; `POSTING` reads it back, `POSTING key=value,...` changes
the named settings, and `POSTING default` restores the start settings. Lists
use `;`.

| Setting | Default | Meaning |
| --- | --- | --- |
| `mode` | `compat` | `compat` accepts any article with a Message-ID, as earlier releases did. `strict` validates as an injecting server. |
| `inject` | `off` | Strict: store `Path`, `Injection-Date` and `Xref`; drop client `Xref`, `Injection-*` and `NNTP-Posting-*`. |
| `path` | `e2e-nntp` | Server name in `Path`, `Xref` and generated Message-IDs. |
| `groups` | any | Strict: the only groups an article may name. |
| `max_bytes`, `max_groups` | `0` (none) | Strict: article size and crosspost limits. |
| `date_future`, `date_past` | `24h`, 30 years | Strict: allowed Date window around the server clock; `off` removes a side. |
| `posting` | `on` | `off` greets `201` and answers `POST` with `440`. |
| `no_post_users` | none | Users who may log in but get `440`. |
| `require_tls` | `off` | `AUTHINFO`, `POST` and `IHAVE` answer `483` on the plaintext listener. |
| `ihave` | `off` | Enables `IHAVE` (`335`, `235`, `435`, `437`). |
| `rate`, `user_rate` | `0` (none) | Bytes per second for reading articles, per connection or per user. |
| `peers` | none | Loopback `host:port` addresses of other instances; see Peering. |
| `peer_delay` | `0s` | How long after storing an article it is offered to peers. |

Strict mode answers `340`, then `240 <message-id> Article posted` or `441`
with the reason, after reading the whole article. It refuses missing or empty
From, Newsgroups or Subject; a malformed From, newsgroup or Message-ID; a
duplicate Message-ID; a header or body line over 998 octets; a header line
with no colon or space, an orphan continuation, a control byte, or a bare CR
or LF; no blank line after the headers; an empty body; a Date that does not
parse or falls outside the window; and a repeated single-use header. It adds a
Message-ID and Date when absent. It also limits command lines to 512 octets
(`501`), lists only `POST`/`IHAVE` when allowed in `CAPABILITIES`, and answers
`STAT`, `HEAD`, `BODY` and `ARTICLE` syntax errors with `412`, `420`, `423`
or `501`.

`FAULT ADD <stage> <options> [text=<reply text>]` arms a deterministic fault
and answers its id; `FAULT LIST` and `FAULT CLEAR <id>|ALL` manage them.
`text=` takes the rest of the line. A fault fires once unless `count=<n>` or
`sticky`; the lowest armed id that matches fires.

| Stage | Actions |
| --- | --- |
| `greeting` | `reply=<code>` then close, `action=drop` |
| `auth` | `reply=<code>` (481, 482, 502, ...), `action=drop` |
| `command` (POST, IHAVE) | `reply=<code>` [`close`], `action=stall delay=<d>`, `action=drop`, `action=malformed\|overlong\|garbage` [`reply=<code>`] [`close`] |
| `article` | `action=stall delay=<d>`, `action=drop`, `action=interject reply=<code> then=read\|close`; each after `bytes=<k>` |
| `reply` | `reply=<code>` or `family=duplicate\|rejected\|toomany\|failed`, `store=yes\|no`, `close`; `action=stall delay=<d>` [`reply=<code>`]; `action=malformed\|overlong\|garbage\|drop` |
| `propagation` | `action=hide` with `for=<d>`, `checks=<k>` or `never`: checks answer `430` |
| `check` (STAT, HEAD, BODY, ARTICLE) | `reply=<code>`, `action=statid statid=other\|none` |

Selectors: `count=<n>`, `sticky`, `msgid=<id>`, `user=<name>`,
`kth=<n>` (the nth post, check or login on a connection), `every=<n>`,
`chance=<percent> seed=<n>`, and `cmd=<command>`. `FAULT CLEAR` and `RESET`
release stalls in progress.

`LIMIT GREETING n=<n> [reply=<code>] text=<text>` refuses greetings while more
than `n` connections are open. `LIMIT USER n=<n> [user=<name>] [reply=<code>]
[close] text=<text>` refuses a login past `n` logged-in connections of a user;
seats are released when connections close. `LIMIT` lists both; `LIMIT OFF`
clears them.

`RESET` clears faults, limits and propagation holds, releases stalls,
cancels this instance's pending peer offers (see Peering), and restores the
start posting and `CHAOS` settings. `METRICS POSTING` answers posting
counters as JSON; `METRICS RESET` also clears them and the event log.
`EVENTS [n]` answers the last `n` (default 50, at most 1024) posting events,
one `key=value` line each, then `.`. Every `STAT`, `HEAD`, `BODY` and
`ARTICLE` is an event with `stage=check`, the command, the Message-ID and the
status line sent (empty when the connection dropped), so a test can see which
server a check reached.

### Peering

Two instances share no articles unless one names the other in `peers`. Each
article an instance stores, by `POST` or `IHAVE`, is then offered to each peer
`peer_delay` later, without delaying the poster's reply: the instance connects
over loopback, sends `MODE PEER <its own address>` before reading the
greeting, logs in with its own credentials, and sends `IHAVE`. The peer needs `ihave=on`; `435` (it already
has the article) ends the offer. An article a peer sent is never offered back
to it. Each offer is an event on the offering instance with `cmd=IHAVE`,
`stage=peer` and `reply="<peer> <last reply>"`, or `<peer> skipped: sender`;
the peer records the `IHAVE` as usual, so a test waits on that event.

A connection whose first command is `MODE PEER <address>` is a peer feed and
answers `200 Peer noted`. Like a control channel, it gets past a refused
greeting, is not counted by session peaks or `LIMIT GREETING`, holds no
`LIMIT USER` seat, and is exempt from `greeting`, `auth` and `command` faults,
so faults armed for clients do not keep an article from a peer. `article`,
`reply` and `propagation` faults still apply to it (a `propagation` fault on
the peer hides the article there as for any post), and so do strict-mode size
and validation refusals, which answer `437`.

`RESET` cancels every offer the instance scheduled before it: an offer still
waiting out `peer_delay` or not yet sending its article is dropped and
recorded as `<peer> cancelled: reset`, and an article already sent whole waits
for the peer's reply. `RESET` answers only once none of those offers is left
running, so no earlier offer reaches a peer after it. A peer cannot tell which
offers its sender scheduled, so `RESET` every peered instance between tests.

## Session limits

Every session line — commands and posted article lines alike — must fit in the
64 KiB session buffer. A longer line is answered with `501 Line too long` (or
`441 Posting failed` mid-article) and the session is closed, so a client that
never sends a terminator cannot make the server buffer an unbounded amount of
data before authenticating. NNTP commands are limited to 512 octets and
article lines to 1,000, so conforming clients never reach the cap; strict
posting mode enforces both. There is no idle timeout, and no article-size
limit unless strict mode sets `max_bytes`; keep the listener on a private test
network as [SECURITY.md](SECURITY.md) describes.

## Public-surface policy

Every retained commit is treated as public. Run the generic scanner before
review:

```bash
scripts/install-git-hooks
go run ./cmd/publiccheck --repo .
go run ./cmd/publiccheck --repo . --all
gitleaks git --redact --log-opts="--all"
```

Do not add real credentials, provider data, local names or paths, private
addresses, generated keys, captured articles, environment files, or benchmark
artifacts. See [SECURITY.md](SECURITY.md).
