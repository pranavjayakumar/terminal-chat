# tc wire protocol — v1

Status: **draft r2** (after protocol-guardian review). Changes to this file must
be reviewed by the `protocol-guardian` agent. `internal/proto` is the executable
form of this document; if they disagree, that is a bug.

## 1. Goals

- One connection per client carries everything (control, chat, later voice).
- Survives flaky networks: cheap reconnect, gap-free catch-up, no duplicate sends.
- Small and boring: length-prefixed frames, MessagePack payloads, one request/response pattern.
- Forward compatible: old clients keep working when the server adds features.

## 2. Transport

| Transport | Port | Use |
|---|---|---|
| QUIC (UDP) | 7443 | Primary. ALPN `tc/1`. Client opens **one bidirectional stream** for frames. Voice (cap `voice1`, §14) uses QUIC datagrams on the same connection. |
| TLS over TCP | 7443 | Fallback when UDP is blocked. ALPN `tc/1`. Same frames; voice (cap `voice_tcp`) as VOICE frames, §14.4. |
| HTTPS (TLS over TCP) | 7443 | Webhooks only (§12). ALPN `http/1.1` on the same TCP listener. |

Client dials both, giving QUIC a 300 ms head start, uses whichever finishes the
TLS handshake first and cancels the other. No persisted preference.

TLS 1.3 only (`MinVersion = VersionTLS13`). QUIC 0-RTT and TLS early data are disabled.

The server's QUIC stateless reset key (RFC 9000 §10.3) is derived from its TLS private key
(SHA-256 over a fixed label and the PKCS#8 key; resets are off if that encoding fails), so it survives restarts: after a crash the
restarted server resets connections it no longer knows, and clients reconnect at once instead of
waiting out the idle timeout.

### TLS identity (no domain / CA needed)

The server generates a long-lived self-signed ed25519 certificate on first start.
Clients **pin** the SHA-256 of its SubjectPublicKeyInfo, delivered inside the
invite code. The client sets `InsecureSkipVerify` and in `VerifyConnection`
requires exactly one certificate whose SPKI SHA-256 equals the pin; expiry,
hostname and chain are ignored. Mismatch is fatal (never trust-on-first-use).
The server key never rotates in v1; rotating means re-issuing invites.

## 3. Framing

```
+----------------+---------+--------------------------+
| length: u32 BE | type: u8| payload: msgpack (len-1) |
+----------------+---------+--------------------------+
```

- `length` counts `type` + `payload` bytes. 1 ≤ length ≤ 1 MiB (1,048,576).
  Before authentication the limit is 8 KiB. Over the limit → BYE `frame_too_large`.
- Payload is a MessagePack map with **string keys** (VOICE, 0x40, is the one exception: raw
  bytes, §14.4). Unknown keys MUST be ignored.
  Decoders cap nesting depth (16) and container lengths by remaining bytes, and the item
  count of any one array or map (pairs, for a map): 65,536 in general, and 8,192 in frames
  the server reads from clients (above every list limit a client may send, the largest
  being `devices.list` `users`). A HELLO or REQ over it → BYE `protocol_error`; an
  EPHEMERAL over it is dropped.
- Unknown frame `type` values MUST be skipped, not fatal.

### Frame types

| Type | Name | Dir | Payload |
|---|---|---|---|
| 0x01 | HELLO | C→S | `{client: str, caps: [str], auth: Auth}` |
| 0x05 | WELCOME | S→C | `{server: str, caps: [str], server_id: bin16, user: User, time: i64, agent?: Agent, max_upload?: u64}` (`agent` §15.1, `max_upload` §16) |
| 0x10 | REQ | C→S | `{id: u32, op: str, args: map}` |
| 0x11 | RES | S→C | `{id: u32, ok: bool, data?: any, err?: {code: str, msg: str, retry_after_ms?: u32}}` (`retry_after_ms`: cap `retry_after`, §5) |
| 0x20 | EVENT | S→C | `Event` (persistent, carries `seq`) |
| 0x21 | EPHEMERAL | both | `{kind: str, ...}` (typing, presence; never stored) |
| 0x22 | SNAPSHOT | S→C | `{users?: [User], chans?: [Channel], msgs?: [Message], read?: {chan: seq}, groups?: [Group], devs?, revoked?, revoked_seqs?, endorse?, keys?, agents?}` (one part; `groups` §8, `devs`/`revoked`/`revoked_seqs`/`endorse` §13.2, `keys` §13.6, `agents` §15.2) |
| 0x30 | PING | both | `{t: i64}` |
| 0x31 | PONG | both | `{t: i64}` (echo) |
| 0x40 | VOICE | both | one voice or screen datagram (§14.3 layout, raw bytes, **not** MessagePack) on a session without datagrams; cap `voice_tcp`, §14.4 (screen kinds: cap `watch1`, §14.5) |
| 0x7F | BYE | both | `{code: str, msg: str, keys?: [str]}` then close (`keys`: §4.1 key hint) |

Effective caps = intersection of HELLO and WELCOME caps, except the server-advertised ones:
a client never sends those in HELLO and they apply whenever WELCOME has them (`hooks`, `pins`,
`groups`, `remind`, `team_invites`, `invite_manage`, `key_invites` and `member_invites` §4.1,
`key_endorse` §13.2, `agent_key_proof` §15.2, `incarnation` §6, `blob1` §16, `search_filters` §5; `key_hint` §4.1 goes the other way, HELLO only;
`passive` §4.3 echoes a HELLO request; `retry_after` §5 is an ordinary negotiated cap).
Protocol version is the ALPN. (`voice_tcp` §14.4 and
`watch1` §14.5 are advertised by both sides and need `voice1` too.)

## 4. Handshake & authentication

Identity = the user's **SSH public key**. ed25519 preferred; ECDSA and RSA
accepted; RSA must sign with `rsa-sha2-256`/`rsa-sha2-512` (`ssh-rsa`/SHA-1 is
rejected). Signing goes through `ssh-agent` when available, so
passphrase-protected and hardware-backed keys work.

One round trip:

```
C → HELLO {auth}
S → WELCOME | BYE{code}
```

```
Auth = {pubkey: bin, sig: bin, invite?: str, name?: str}
```

- `pubkey`: SSH wire format (`ssh.PublicKey.Marshal`).
- `sig`: SSH wire format `ssh.Signature` over
  `"tc-auth-v1\x00" || tls_exporter(32)`.
- `tls_exporter`: TLS 1.3 keying-material exporter, label `"EXPORTER-tc-auth"`,
  empty context, 32 bytes, computed after the handshake. Identical on quic-go and
  crypto/tls. It is unique per TLS session (contains both sides' randomness), so a
  signature can't be replayed on another connection or relayed by a MITM.
- Without `invite`: log in an existing key.
- With `invite` (+ `name` for a new user): redeem an invite (§4.1).
- A key that is already registered always logs in, as the user it belongs to, whatever
  `invite`/`name` come with it; the invite is not checked, applied or spent (BYE `revoked`
  if that user is disabled). The key alone already proves who this is, and so a join retried
  after a lost WELCOME, or an invite code reused on a second computer, signs in. An admin or
  add-key invite grants nothing to such a key (it doesn't become admin or move to the
  invite's user), and an unknown or garbage `invite` gets the same WELCOME, so this is no
  oracle for invite validity. Clients should say when the invite went unused. (Servers
  through v0.2.0 checked the invite first, answering `invite_invalid` for a spent, expired or
  key-bound invite and `key_exists` otherwise; clients retry either as a plain login.)
- Clients give a second computer the server as `tc://<host>:<port>#<pin>` (an invite code
  without the token): `tc login` with it sends a HELLO without `invite`.

The server waits 20 s for HELLO after the TLS handshake (≤ 10 s), then BYE
`handshake_timeout` (hardware keys may wait for a touch). A TCP connection that sends no
byte within 8 s of connecting is closed (a client sends its ClientHello at once).
Connections that haven't authenticated yet are capped: at most 32 per IPv4 /24 or IPv6 /64
(beyond that, a TCP connection is closed before the TLS handshake and a QUIC one right after
it, no BYE), 64 per IPv6 /56, 128 per IPv6 /48 and 512 in all. When a /56, a /48 or the total
is full, a newcomer evicts the oldest pending connection among the groups holding the most
slots in it — /64s within a /56 or /48; IPv4 /24s and IPv6 /48s in the total — provided they
hold more than the newcomer's own group; otherwise it is refused like above. An evicted
connection is closed the same way, or its transport closed if it already finished TLS. A
flood from a few prefixes therefore only displaces itself, and a client from a quiet prefix
gets in; one spread over hundreds of prefixes (one connection each) can still age out pending
connections faster than slow ones (a hardware-key touch) authenticate. A connection stops
counting once HELLO verified. The server operator can change 512 and 32 (`tc server --max-pending`,
`--max-pending-per-source`; the IPv6 /56 and /48 caps scale with the latter).

### 4.1 Invites

Created by an admin (`/invite [uses] [ttl] [--key github:<login>]`, `tc invite`, op
`invite.create`), by a member when the server allows it (below), or on the server host
(`tc server invite [--uses N] [--ttl 24h] [--admin] [--key github:<login>]`). An invite allows `uses`
redemptions (1–100, default 1) until it expires (`ttl` 1 minute–30 days, default 7 days);
it is live while `expires > now`, everywhere (redemption, list, revoke, the member cap).
Redemption decrements the remaining uses — conditionally (`uses > 0`), in the same
transaction that creates the user/key, so concurrent redemptions of an N-use invite
produce exactly N users. A redemption that fails (`name_taken`, a reserved name, or
`key_exists` when a concurrent redemption registered the same key first) rolls back and
spends nothing. A key that was already registered never redeems (§4). Exhausted, expired or unknown → BYE `invite_invalid`.
Add-key invites are always single-use. Redeeming one re-checks its target: a user disabled
(or gone, or a bot) since the invite was made → BYE `invite_invalid`, and nothing is spent. Admin invites (server host only) are single-use and
last at most 24 hours (default 24 hours). `uses`/`ttl_ms` in `invite.create` need cap
`team_invites` (servers without it ignore them and mint a 1-use, 7-day invite).

Admins can list and revoke invites (cap `invite_manage`; `/invites`, `/invite-revoke id`,
`tc server invite --list` / `--revoke id` on the host). An invite's `id` is the first 12 hex
digits of the SHA-256 of its token (the server stores only that hash), so listing never
reveals a usable token. `invite.list` returns only invites that can still be redeemed.
`invite.revoke` deletes one at once; it is serialized with redemption, so a concurrent
redemption either completed before it or fails with `invite_invalid`.

**Member invites** (cap `member_invites`, advertised only while the server runs with
`tc server --member-invites=true`, the default). Members (not bots) may then use `invite.create`,
`invite.list` and `invite.revoke` within tighter limits; admins are unaffected:
- `invite.create` makes a new-user invite that never grants admin. `user` (an add-key
  invite) → `forbidden`, even for the member's own account: only admins add login keys, so
  a stolen SSH key can't mint a second key that outlives revoking it. `uses` 1–10, `ttl`
  at most 7 days (default 7 days); beyond → `bad_request`.
- At most 5 live (redeemable) invites per member; a 6th → `conflict`. The count and the
  insert are one serialized transaction, so concurrent creates can't exceed it. Spent,
  expired and revoked invites free their slot.
- `invite.list` returns only the caller's own invites; `invite.revoke` of anyone else's id
  → `not_found` (indistinguishable from no such invite). Admins may revoke any open
  (unused, unexpired) invite by id, including members' invites hidden while the setting is off.
- While the setting is off, members get `forbidden` for all three ops (the v0.2.0
  behaviour), and invites members made earlier are neither listed nor redeemable
  (`invite_invalid`); they come back, if unexpired, when it is turned on again.
- Disabling a user (`user.disable`), member or admin, deletes every invite they created
  in the same transaction. Redemption also re-checks that the creator is still enabled and
  still allowed to invite. An add-key invite whose creator isn't an admin (members could make
  them for themselves in development builds) is neither listed nor redeemable (`invite_invalid`).

**Key-bound invites** (cap `key_invites`). `invite.create {keys: [bin], key_src?: str}`
binds an invite to SSH public keys (wire format, `ssh.PublicKey.Marshal`): only a joiner
whose HELLO `pubkey` is one of them can redeem it, so a leaked code alone is useless. Any
other key → BYE `invite_invalid` and nothing is spent. **Key hint:** if HELLO `caps`
contains `key_hint`, that BYE also carries `keys`: the SHA256 fingerprints
(`SHA256:<base64 without padding>` of the wire-format key, sorted) of every key the invite
accepts, so a client holding several keys retries once with the right one instead of
signing with each (hardware keys and password-manager agents prompt per signature). It is
only sent for a live (unexpired, unspent, creator still allowed) key-bound invite and a
HELLO whose signature verified; the fingerprints are of public keys the invitee published or
handed over, so a token holder learns nothing secret. Without `key_hint` the BYE is as
before (servers ignore unknown HELLO caps; clients ignore unknown BYE fields). `key_hint` is
a request cap in HELLO only; servers don't echo it in WELCOME.
Rules (else `bad_request`, nothing stored):
- 1–32 keys, each at most 4096 bytes, canonically encoded, of a type tc logs in with:
  ed25519, ECDSA (nistp256/384/521), their `sk-` security-key forms, or RSA of
  2048–16384 bits. Duplicates collapse; the server stores only fingerprints.
- Key-bound invites are single-use (`uses` > 1 → `bad_request`). They may be new-user,
  add-key or (server host) admin invites, made by admins or (new-user only, with
  `member_invites`) members.
- `key_src` is a label shown by `invite.list`: empty or `github:<login>`, `login` matching
  `^[A-Za-z0-9][A-Za-z0-9-]{0,38}$`; it needs `keys`. It is the creator's claim, not
  checked by the server: informational only.
- **Where keys come from:** the creator's client resolves `--key github:<login>` by
  fetching `https://github.com/<login>.keys` itself (HTTPS only, same-origin redirects only,
  15 s timeout, a body over 256 KiB is an error), keeps the keys that pass the rules above,
  and refuses to create the invite if none remain or more than 32 do. The server never makes outbound
  requests; it only validates what it is sent. Trusting GitHub's answer is the creator's
  decision, made at creation time.
- Clients MUST NOT send `keys` to a server without `key_invites`: an older server ignores
  unknown fields and would mint an unbound invite. A reply without `keys` means the server
  didn't bind it; clients refuse that invite (and try to revoke it).
- Servers store key-bound and member invites under a hash an older server never looks up
  (`SHA-256("tc-invite-v2\0" || token)` instead of `SHA-256(token)`), so after a downgrade
  they are unusable rather than unbound; the `id` is the first 12 hex digits of whichever
  hash the invite is stored under. Invites expired for over 24 hours are deleted.

Clients show an invite as the code and as the install command
`curl -fsSL https://raw.githubusercontent.com/pranavjayakumar/terminal-chat/<ref>/install.sh | sh -s -- '<code>'`,
where `<ref>` is the client's own version when it is a release tag `vX.Y.Z` (so the script
can't change after the invite is made) and `main` otherwise.
The code is single-quoted; a code containing any byte outside `[A-Za-z0-9:/#.\-_\[\]]`
(so never a quote) is refused rather than formatted.

```
tc://<host>:<port>/<token>#<pin>
```

A server line without the token, `tc://<host>:<port>#<pin>` (an empty path, `/#`, too), is
a client-side form for `tc login` (§4); it is not an invite, and invite parsers reject it.

`token` = 16 random bytes, lowercase base32 without padding, compared in
constant time. `pin` = base64url (no padding) SHA-256 SPKI pin.

Kinds:
- **new user**: requires `name`; `--admin` invites (CLI only) create admins.
  Admin rights come from the invite, never from registration order. Names ending in
  `-bot` are reserved for webhook bots (§5 `hook.create`), and `me` is reserved because
  clients read `@me` as the caller's own notes; either → BYE `protocol_error`. A name
  that exists → BYE `name_taken`. Accounts named `me` from before the reservation keep
  working (login doesn't check names), but clients resolve `@me` to the caller, so others
  can't address such an account by name.
- **add key** (`invite.create {user}`; `tc invite --for @user`, `/invite --for @user`, admins
  only): attaches `pubkey` to an existing user (new laptop with its own key). `name` is ignored.
  A `user` that is a bot or disabled → `bad_request` (unknown → `not_found`).

### 4.2 BYE codes

`auth_failed, invite_invalid, name_taken, key_exists, frame_too_large,
handshake_timeout, protocol_error, slow_consumer, server_shutdown, revoked,
too_many_sessions`.
(`key_exists` now only when a concurrent redemption registered the key first, §4.)
`too_many_sessions`: the account (or its agent) already has 32 sessions (§9); clients reconnect later as
after any other BYE (older clients do).

### 4.3 Passive sessions (cap `passive`)

A client that only listens (`tc background`, which shows desktop notifications while the chat
window is closed) puts `passive` in HELLO `caps`. A server that supports it echoes `passive` in
WELCOME (only when asked: unlike other WELCOME caps it says "this session is passive", so it is
never advertised unconditionally) and, for that session:

- doesn't count it toward the user's presence: connecting or disconnecting it never broadcasts
  `presence`, and a user whose only sessions are passive is `offline` to everyone;
- drops its `typing` and `presence` EPHEMERALs (`key.need` still works, §13.7);
- refuses `huddle.join` with `forbidden` before any other check (`unknown_op` without `voice1`,
  §14); rosters still arrive with cap `voice1`, so it can ring.

Everything else (sync, events, requests) is as for any session. Older servers ignore the cap;
the session then counts as online like any other.

## 5. Requests

Every REQ gets exactly one RES with the same `id`. Client chooses ids. Error codes:
`bad_request, unauthorized, forbidden, not_found, conflict, rate_limited,
too_large, unknown_op, internal`, and `stale_epoch` (§13.8).

**Retry hint** (cap `retry_after`, negotiated: the client puts it in HELLO, the server in
WELCOME). In such a session a `rate_limited` error from a §9 token bucket (agent sessions: §15.1) or a key-rotation cap
(§13.3) carries `retry_after_ms: u32` (1 to 30000) in `err`: how long until the same request would
pass, as far as the server can tell then (another session of the same user may spend the token
first). Other `rate_limited` errors (`agent.update`'s daily cap) carry none. A client clamps the
hint to 30 s. Without the cap the field is never sent. tc's outbox, refused a `send`, waits the
hint (2 s without one, never less than 350 ms), then spaces its next sends by 350 ms (the 3/s refill plus a margin)
until it has nothing left to send, so a long backlog drains at about the refill rate.

`sync` MUST be the first REQ, once per connection. Other REQs before its RES → `bad_request`.

For every write op the server delivers the resulting EVENT to the caller's
session **before** the RES. The `seq` in a RES is informational: clients advance
`last_seq` only by applying EVENT/SNAPSHOT frames.

| op | args | data |
|---|---|---|
| `sync` | `{since: u64, server_id?: bin16, inc?: bin16}` | `{head: u64, reset: bool, inc?: bin16}` (see §6; `inc`: cap `incarnation`) |
| `send` | `{chan, body: str, nonce: bin16, thread?: u64, enc?: bin, files?: [File]}` | `{msg: u64}` (`enc`: e2e channels, §13.5; `files`: cap `blob1`, §16.2) |
| `edit` | `{msg, body: str, enc?: bin}` | `{seq}` (`enc`: e2e channels, §13.5) |
| `delete` | `{msg, enc?: bin}` | `{seq}` (`enc`: e2e channels, §13.5) |
| `react` / `unreact` | `{msg, emoji: str, enc?: bin}` | `{seq}` (`enc`: e2e channels, §13.5) |
| `pin` / `unpin` | `{msg}` | `{seq}` (cap `pins`) |
| `pins.list` | `{chan}` | `{msgs: [Message]}` — current pins, newest pin first (cap `pins`) |
| `history` | `{chan, before: u64 (0 = latest), limit ≤ 200, thread?: u64}` | `{msgs: [Message], more: bool}` — with `thread`, that thread's replies only |
| `search` | `{q: str, chan?: u64, from?: u64, before?: i64, after?: i64, link?: bool, limit ≤ 50}` | `{msgs: [Message]}` (`from`/`before`/`after`/`link`: cap `search_filters`, below) |
| `read` | `{chan, seq}` | `{}` |
| `chan.create` | `{name, private: bool, topic?: str, e2e?: bool}` | `{chan: Channel}` (`e2e`: §13.3) |
| `chan.join` / `chan.leave` | `{chan}` | `{}` |
| `chan.add` | `{chan, user, bundle?: Signed}` | `{}` (`bundle`: e2e channels, §13.5) |
| `chan.remove` | `{chan, user, bundle?: Signed}` | `{}` (`bundle`: e2e channels, §13.5) |
| `chan.topic` | `{chan, topic: str}` | `{seq}` |
| `dm.open` | `{users: [u64]}` (0–7 others; 0 = your private notes) | `{chan: Channel}` |
| `users.list` | `{}` | `{users: [User], invited_by?: {u64: u64}}` — `invited_by` (admin callers only; omitted when empty) maps a user id to who made the invite the account was created with (0 = the server host); accounts with no record (created by older servers, bots) are absent |
| `invite.create` | `{user?: u64, uses?: int, ttl_ms?: i64, keys?: [bin], key_src?: str}` (admin; `uses` 1–100, `ttl_ms` 60 000–30 days, else `bad_request`; `uses` > 1 with `user` or `keys` → `bad_request`; members with cap `member_invites`: `uses` 1–10, `ttl_ms` ≤ 7 days, any `user` → `forbidden`, ≤ 5 live else `conflict`) | `{code: str, uses?: int, expires?: i64, keys?: int}` (cap `team_invites` for `uses`/`ttl_ms`, cap `key_invites` for `keys`/`key_src`, §4.1) |
| `invite.list` | `{}` (admin: all; member with cap `member_invites`: own only) | `{invites: [{id: str, kind: "user"\|"admin"\|"key", user?: u64, uses_left: int, expires: i64, created: i64, created_by: u64, keys?: int, key_src?: str}]}` — live invites only, soonest to expire first; `created_by` 0 = made on the server host; `keys` = how many SSH keys it is bound to; never the token (cap `invite_manage`, §4.1) |
| `invite.revoke` | `{id: str}` (admin; member with cap `member_invites`: own only, others' → `not_found`; 12 lowercase hex, else `bad_request`) | `{}` — no open (unused, unexpired) invite with that id → `not_found`; an id matching two invites → `conflict` (cap `invite_manage`) |
| `user.disable` | `{user}` (admin) | `{}` — closes their sessions with BYE `revoked` |
| `user.update` | `{display: str}` (self) | `{seq}` — emits `user.update`; unchanged → `{seq: 0}` |
| `hook.create` | `{chan, name}` | `{id: u64, name: str, url: str, pin: str}` (cap `hooks`, §12) |
| `hook.list` | `{}` | `{hooks: [{id, chan, name, created_by: u64, created: i64}]}` |
| `hook.delete` | `{id}` | `{}` |
| `group.set` | `{name, members: [u64]}` (admin) | `{seq}` (cap `groups`) |
| `groups.list` | `{}` | `{groups: [Group]}` (cap `groups`) |
| `remind.create` | `{at: i64, text: str, chan?: u64}` | `{id: u64}` (cap `remind`) |
| `remind.list` | `{}` | `{reminders: [{id, at, text, chan?}]}` — the caller's, soonest first (cap `remind`) |
| `remind.delete` | `{id}` | `{}` (cap `remind`) |

Rules:
- **send idempotency**: `(author, nonce)` is permanently unique. A repeat returns
  the original `{msg}` (even if since deleted). Same nonce with different
  `chan`/`body`/`enc`/`thread` → `conflict`. Clients retry from their outbox freely.
  This lookup comes before every other check except argument validation, so
  a repeat is found even if the channel's epoch moved on since (§13.5).
- **thread** must be a top-level message in the same `chan`; no nested threads.
- **edit**: author, while a member of the channel (else `not_found`). **delete**: the author (even after
  leaving) or any admin; deleted messages keep their
  id with `body = ""`, no `enc`/`edit_enc`, `deleted = true` (and `del_enc`, §13.5). Edit or react on a deleted message → `not_found`.
  A plaintext `edit` in an encrypted channel, or of a message with `enc`, is `bad_request`;
  encrypted channels use `edit`/`delete`/`react` with `enc` (§13.5).
- **react/unreact/delete** are set-semantics: a no-op returns ok `{seq: 0}` and emits nothing.
- **read** only moves forward (server keeps the max) and is clamped to the channel's newest message id.
- **pin/unpin** are set-semantics like react: a no-op returns ok `{seq: 0}` and emits nothing. The caller
  must currently be a member of the message's channel and the message must exist and not be deleted
  (else `not_found`). At most 50 pins per channel; pinning a 51st → `conflict` (re-pinning an existing
  pin is still a no-op). Deleting a pinned message unpins it: `pin.remove` is emitted in the same
  transaction, right after `msg.delete`. `pin` and `unpin` count as write ops for rate limits.
  **pins.list** works for public channels and channels where the caller is a member (like `history`;
  others → `forbidden`) and omits deleted messages.
- **react**: at most 32 distinct emoji per message and 10 reactions per user per message (`bad_request`), and 256 reactions per message in all (`conflict`; a repeat of an existing one is still a no-op).
- **history/search** cover public channels and channels where the caller is
  currently a member; `history` on others → `forbidden`, `search` filters silently.
  Responses stop at `limit` or ~768 KiB of encoded messages, whichever comes first, but always hold at least one message: one too big on its own loses `renc` entries (from the end) until it fits.
- **search filters** (cap `search_filters`): `from` keeps messages by that user, `before` those
  with `time` < it, `after` those with `time` ≥ it (unix ms), `link` those whose body contains
  `http://` or `https://` (ASCII case-insensitive). With at least one of them set, `q` may be
  empty (no terms); `chan` alone isn't enough, and an empty `q` without one returns no messages.
  Such a search (no terms) takes from the shared write-op bucket (§9). Older servers ignore
  the fields, so clients apply the filters to the result as well.
- **chan.join** works on public channels only (private → `forbidden`).
  **chan.add**: any member of a public channel; members of a private channel.
  Adding a current member is ok and emits nothing; a disabled or unknown user → `not_found`.
  **chan.remove** (private channels only; public → `bad_request`, DMs → `forbidden`,
  unknown channel → `not_found`): removing yourself is `chan.leave`; anyone else may be removed
  by the channel's creator while a member, or by an admin (else `forbidden`). Removing a
  non-member is ok and emits nothing. It emits `chan.leave {user}` with actor = the remover.
  In encrypted channels both ops carry the next epoch bundle (§13.5).
  DMs can't be joined, added to, or left.
- **hook.create**: caller must be a member of `chan` (else `forbidden`); DMs → `bad_request`.
  `name` names the hook's **bot user**. Bot names always end in `-bot`: the server appends
  it unless `name` already ends in it (`ci` → `ci-bot`); the result must follow the
  user-name rule (§9, so at most 32 bytes including `-bot`) or → `bad_request`. People can't
  register names ending in `-bot` (§4), so bots never squat a person's name. An existing bot
  with that name is reused only by its owner (the user whose `hook.create` created it) or an
  admin; anyone else → `conflict`. Otherwise a new bot is created (`user.new`) and owned by
  the caller; a human with that name → `conflict`. If the bot isn't a member of `chan` it is
  added (`chan.join`, actor = caller). The result's `name` is the bot's name. Caps
  (`conflict` with a message saying which): at most 10 hooks per creator, 20 per channel,
  and 100 **active** bots per server and 10 per owner. A bot is *active* while it has at
  least one hook; reusing an active bot doesn't take a slot. A *retired* bot (below) counts
  toward no cap, but creating a hook under its name reactivates it — by its owner or an
  admin only, and only if a slot is free (the caps are checked against the bot's owner).
  `url` is secret and returned only here. **hook.list** returns hooks in channels the caller
  currently belongs to (admins: all), filtered in the query. **hook.delete**: the creator, an admin, or any current
  member of the hook's channel (anyone else → `not_found`); the URL stops working at once. The
  bot user and its messages stay. When a bot's last hook is deleted the bot is *retired*:
  the user keeps its id and name (so old messages still render, and nobody else can take the
  name) and its owner, but frees its slots. Retirement is server state only — no event, and
  `User` is unchanged. Disabling a user (`user.disable`) deletes the hooks they
  created (and any posting as them) in the same transaction, retiring bots left without hooks. `hook.create`, `hook.list` and
  `hook.delete` count as write ops for rate limits.
- **dm.open** returns the existing DM for that exact member set (caller included)
  or creates it. DMs have `name = ""`.
- **group.set** replaces a group's members (sorted, duplicates dropped) and emits `group.update`;
  non-admins get `forbidden`. `name` follows the user/channel name rule (§9), must not end in
  `-bot` and, unless `members` is empty (a delete), must not be `me` (`bad_request`); it must not be a user's name (`conflict`), and registering a user whose
  name is a group's fails with BYE `name_taken`. Members must be existing, enabled, non-bot users
  (`not_found` / `bad_request`) and number at most 50 (`bad_request`); at most 200 groups
  (`conflict`). **Empty `members` deletes** the group. Setting what is already stored, or deleting
  a group that doesn't exist, is a no-op: ok `{seq: 0}`, no event. `group.set` counts as a write op
  for rate limits.
- **Mentions of a group are decided by clients.** A message containing `@<group>` as a whole word
  (the same rule as `@<user>`: not inside a longer name or an email address, case-insensitive)
  counts as a mention for every member, in every channel the member is in. Like any mention, a
  bot's message and one's own never count. The server neither parses bodies nor notifies.
- **remind.create** schedules a reminder for the caller. `at` is absolute Unix milliseconds, in
  `(0, now + 366 days]` (else `bad_request`; a time already past is delivered at once). `text` is
  validated like a message body (non-empty, no control characters; `bad_request`) and is at most
  4 KiB (`too_large`). `chan`, if set, must be readable by the caller (`forbidden`). At most 100
  pending reminders per user (`conflict`). The server owns delivery (§6.1): it works with no client
  connected. **remind.list** returns the caller's pending reminders; **remind.delete** removes one
  of the caller's (anyone else's or an unknown id → `not_found`). `remind.create` and
  `remind.delete` count as write ops for rate limits.

## 6. Events & sync

The server keeps one **global, monotonically increasing `seq`** (u64) over an
append-only event log (see *Edited and deleted text* for the one exception).

```
Event = {seq: u64, kind: str, chan?: u64, time: i64, actor: u64, data: map}
```

| kind | data |
|---|---|
| `msg.new` | `Message` |
| `msg.edit` | `{msg, body, edited: i64, enc?: bin}` |
| `msg.delete` | `{msg, enc?: bin}` |
| `react.add` / `react.remove` | `{msg, emoji, enc?: bin}` |
| `pin.add` / `pin.remove` | `{msg}` (cap `pins`; visible like reactions: members at that seq) |
| `chan.new` / `chan.update` | `Channel` |
| `chan.join` | `{user, chan: Channel}` |
| `chan.leave` | `{user}` |
| `user.new` / `user.update` | `User` |
| `group.update` | `Group` (cap `groups`; visible to everyone; no members = deleted) |
| `read.update` | `{chan, seq}` (visible only to the actor) |

### Visibility

An event on channel C is visible to user U iff U is a member of C **at that
event's seq**. Exceptions: `chan.join`/`chan.leave` about U are always visible
to U; `chan.new`/`chan.update` of public channels and all `user.*` are visible
to everyone, as is `group.update` (and, to `e2e1` sessions, `device.*` and `key.endorse`, §13.2). Live fan-out checks membership at send time; after U's `chan.leave`
commits, no more events for C reach U's sessions. A new member gets the full
Channel in their `chan.join` event and fetches older messages with `history`.

Seq values a client sees are therefore **not contiguous**; gaps are normal.

### Edited and deleted text

Edits and deletes rewrite the log so replay never resurrects replaced text
(events keep their seq and kind; only `data` changes):
- the message's `msg.new` (seq = message id) always carries its **current**
  state — latest `body` (or original `enc` and latest `edit_enc`) and
  `edited`, or `body = ""`, `deleted = true` (no `enc`/`edit_enc`; `del_enc`
  if the author signed the delete), without reactions;
- every superseded `msg.edit` of it (all of them once it is deleted) carries
  `body = ""` and no `enc`. A real edit never has an empty body without
  `enc`, so clients ignore such a `msg.edit`.

### Sync algorithm

After WELCOME the client sends `sync {since: last_seq, server_id, inc?}`.

1. The server registers the session as a live subscriber, then records
   H = current head. Live events with seq > H are buffered.
2. **Snapshot path** — if `since == 0`, `server_id` differs from the server's,
   `inc` is non-empty and differs from the server's incarnation (below),
   `since > H`, or `H − since > 10,000`: send SNAPSHOT parts (each ≤ 1 MiB) with
   users, groups, visible channels, read markers and the last 50 messages per channel,
   then RES `{head: H, reset: true}`. With `reset` the client discards its local
   cache (but **not** its outbox) before applying the snapshot.
3. **Replay path** — otherwise replay visible events with since < seq ≤ H in
   order, then RES `{head: H, reset: false}`.
4. Then flush the buffer and stream live events in seq order.

Each session's outbound queue is bounded (1024 frames). On overflow the server
sends BYE `slow_consumer`; the client reconnects and syncs.

Clients apply events idempotently (`seq ≤ last_seq` → ignore) and persist
`last_seq` only after applying.

**Incarnation** (cap `incarnation`, server-advertised). Seqs, and so message ids, are
unique only within one unbroken history of the log. A server restored from a backup
hands out the seqs after the backup point again, so a cursor from the lost history
that the restored log has since passed would replay into reused ids (a `since > H`
cursor is reset anyway). The server therefore has a 16-byte **incarnation** id,
returned as `inc` in every sync RES, and it starts a new one when it finds its
database is not the history it last ran on. A client with the cap stores `inc`
with `last_seq` (in the transaction that applies the sync RES) and sends it back
as `sync.inc`; a different `inc` takes the snapshot path. A client without a
stored `inc` (a cache synced before the cap, or against a server without it)
omits it and is treated as before; it only sends `inc` to servers advertising
the cap and stores it only from them. `inc` is opaque: compare bytes, nothing else
(servers send 16 bytes; a server doesn't check the length of `sync.inc`, any other value
just doesn't match).

How the server notices (implementation, not wire contract): next to the database
it keeps a file `incarnation` holding the id, the server_id, the newest seq it
has seen in the log (recorded at start, every second while it runs, and at
shutdown) and a hash of that event's seq, kind, time and actor, which never
change (§6 *Edited and deleted text* rewrites only `data`). At start, if the
file is missing or malformed, names another server_id, or the log lacks that
event or holds a different one at that seq, it starts a new random incarnation
(every client resyncs once). This catches restoring the database alone, however
it was copied (`sqlite3 .backup`, `cp`, `VACUUM INTO`), even if an older server
wrote past the recorded seq in between. It cannot catch restoring the database
**together with** the `incarnation` file from the same moment (a whole-directory
or VM snapshot), nor a backup taken less than a second before a crash; deleting
the file after such a restore forces a new incarnation.

### 6.1 Reminders

Pending reminders live in the server's database, not in the event log. A scheduler owned by the
server sleeps until the earliest `at` (and wakes when a new reminder could be earlier); it does not
poll on a short tick. When a reminder is due it is posted, as if sent by its user, into the user's
private notes (the DM with only themselves, created if the user never opened it; not encrypted, the
server writes it): a `msg.new` (preceded by `chan.new` if the notes were created) whose `body` is
`⏰ ` + `text`, followed by ` (from #name)` if `chan` was set and the user can still read it
(` (from a DM)` for a DM; nothing otherwise). The message's `time` is the delivery time.

Delivery is exactly once: the pending row is deleted in the same transaction that inserts the
message (and the message nonce is derived from the reminder id as a second guard), so a crash or
restart can neither lose nor repeat it. A reminder that fell due while the server was down is
delivered as soon as the server starts. A reminder whose user is disabled is dropped.

A delivered reminder is an ordinary message by the user, so ordinary rules would skip it for
notifications and unread counts. Clients identify one as: authored by me, in my notes, body starting
with `⏰ `, and then notify and count it as unread like a DM from someone else.

## 7. Ephemeral

| kind | fields | notes |
|---|---|---|
| `typing` | `{chan, user}` | C→S at most every 3 s while typing; dropped unless sender is a member, and from passive sessions (§4.3); fan-out to members |
| `presence` | `{user, state: "online"\|"away"\|"offline", status?: str}` | S→C on change; C→S sets own away/status (dropped from passive sessions, §4.3) |
| `huddle` | `{chan, parts: [Part]}` | S→C only, cap `voice1` (§14.2) |
| `agent` | `{chan, thread?, user, agent, state, status?, text?, enc?}` | cap `agent1`: an agent's live status and reply preview (§15.5) |
| `agent.presence` | `{user, state: "online"\|"offline"}` | S→C only, cap `agent1` (§15.5) |

The server overwrites `user` in every C→S EPHEMERAL with the authenticated user.

## 8. Objects

```
User    = {id, name, display, admin: bool, disabled: bool, created: i64, bot?: bool}
Channel = {id, name, kind: "public"|"private"|"dm", topic, members: [u64], created,
           e2e?: bool, epoch?: u32, creator?: u64, pins?: [u64]}   (e2e/epoch/creator: §13.3)
Message = {id, chan, author, body, thread: u64 (0 = top level), time,
           edited: i64 (0 = never), deleted: bool, reactions: {emoji: [u64]}, enc?: bin,
           edit_enc?: bin, del_enc?: bin, renc?: [{user: u64, emoji: str, enc: bin}], mid?: bin16,
           agent?: str, via?: str, files?: [File]}   (agent, via: §15.3; files: §16.2)
```

`Message.enc` (omitted when absent) is the encrypted payload of a message in an
encrypted channel (§13.4); `body` is `""` then. Clients without `e2e1` see an
empty body. `edit_enc` (latest encrypted edit), `del_enc` (the author's
signed delete) and `renc` (one signed enc per encrypted reaction; `reactions`
then maps tags, not emoji) are §13.4's, as is `mid` (the server's record of the `enc`'s mid, kept after a delete; a claim, not proof); all omitted when absent.

`Channel.pins` (cap `pins`; omitted when empty) lists the ids of the channel's pinned messages, newest pin
first; snapshots and `chan.*` events carry it, and `pin.add`/`pin.remove` keep it current. The server
advertises cap `pins` in WELCOME; older servers simply lack the ops and the field.

`User.bot` (omitted when false) marks a webhook bot user (§12). Bots have no keys, never
log in (add-key invites can't target them) and never have presence. Clients MUST NOT treat a
bot's message as a mention or DM notification (its text comes from outside tc); it still
counts as unread.

```
Group = {name: str, members: [u64]}
```

A `Group` (cap `groups`) is a named set of users that `@name` mentions at once (§5 rules). The
server advertises caps `groups`, `remind`, `team_invites`, `invite_manage` (§4.1), `key_endorse`
(§13.2) and `agent_key_proof` (§15.2) in WELCOME; older servers lack the ops (or, for
`agent_key_proof`, the `agent.key` proof). These are server-advertised only (§3): clients don't
send them in HELLO.

`Message.id` is the seq of its `msg.new` event, so ids order chronologically
and map directly onto read markers.

Times are Unix milliseconds.

## 9. Limits & liveness

All sizes are UTF-8 bytes.

| Field | Limit |
|---|---|
| message body | ≤ 64 KiB |
| user/channel `name` | `^[a-z0-9][a-z0-9_-]{0,31}$`; new user and group names also not `me` or `*-bot` (§4.1, §5) |
| `display` | ≤ 64 B |
| `topic` | ≤ 256 B |
| `status` | ≤ 128 B |
| `emoji` | ≤ 64 B, no whitespace |

- Rate limits (token buckets per user, `rate_limited` beyond): `send` burst 30, refill 3/s; `read`
  has its own bucket of burst 60, refill 5/s (agent sessions: their write bucket, §15.1) (so read markers in a busy channel never starve other
  writes; clients send at most one per channel per second); all other write ops share a bucket of
  burst 60, refill 5/s (a `search` with filters and no terms takes from it too, §5). The bucket that refuses a request spends no token from it; with cap `retry_after` its error says
  when a token is back (`retry_after_ms`, §5).
- `search.q` ≤ 256 B; only the first 8 terms are used.
- Presence updates: at most 1/s per session, and only broadcast when state or status changes.
- Each session's unsent output is capped at 8 MiB (sync output excluded); beyond that → BYE `slow_consumer`.
- Sync output (§6) is paced by the client instead: the server produces it only while less
  than 1 MiB of it waits unsent, and reads nothing else from that client meanwhile (requests,
  PINGs and EPHEMERALs wait until the sync's RES). A client may take its time to read a
  catch-up, within two rules, either → BYE `slow_consumer`: one frame write that sees no
  progress for 45 s during sync; and less than 512 B/s on average reaching the transport over
  each 2-minute window in which the server was waiting on the client throughout (checked every
  5 s; a check finding nothing being written starts a new window, as does a passing one). Live
  events for the client that arrive before its sync completes wait for it, at most 1024 frames
  and 8 MiB of payload; beyond → BYE `slow_consumer`.
- At most 32 concurrent sessions per account (passive sessions included), and 32 more for its
  agent, counted apart so an agent can't use up its owner's; one more → BYE
  `too_many_sessions` after authentication.
- `huddle.join` takes from the shared write-op bucket; `huddle.leave` doesn't. Datagrams have
  their own per-session bucket (burst 100, refill 60/s), and a shared pane's screen datagrams
  another (burst 96, refill 48/s, §14.5). `huddle.share`/`huddle.watch` with `on: true` take from
  the write-op bucket; with `false` they don't. Voice limits (datagram size, relay queue, huddle
  sizes) are in §14.
- Keepalive: the client sends PING after 20 s without sending anything. Either
  side closes after 45 s without receiving a frame. QUIC `MaxIdleTimeout` = 60 s.
  While a session is in a huddle the server also PINGs it every 2 s and ends its participation
  (not the connection; roster as in §14.2) after 10 s (checked every 2 s) without receiving a
  frame from it (datagrams don't count). The PING queues behind the session's other output, so
  more than ~10 s of queued output on a slow link can drop a healthy client too.
- On QUIC, BYE is followed by `CloseWithError(0, code)`.
- Reconnect: exponential backoff 0.25 s → 30 s with jitter, reset on success.

## 10. Content safety

All user-controlled text is **untrusted terminal input**. The server rejects
(`bad_request`) any body, display name, topic, status or emoji that is invalid
UTF-8 or contains control characters other than `\n` and `\t` in bodies (C0,
DEL, C1, ESC). Display names, topics, status and emoji additionally reject bidi
controls (U+202A–U+202E, U+2066–U+2069). Display names must also come through rendering
unchanged (below), and not start or end with a space or be blank, so one person can't pose
as another with invisible differences (`bad_request`; names set earlier stay, rendered
cleaned). Clients MUST still sanitize everything on render (`internal/sanitize`): defense in
depth, so a buggy or old server can never drive a terminal. Rendering drops controls, bidi
controls and marks (U+200E/F, U+061C), private-use characters, format characters (Unicode
Cf: zero-width space, word joiner, BOM, soft hyphen, tag characters…) except a zero-width
joiner between emoji, a zero-width non-joiner between letters of a script that uses it
(Arabic, Indic…) and tag characters in an emoji flag sequence, Hangul filler letters,
variation selectors past one per character, and combining marks past 3 per character.

## 11. Versioning rules

- Breaking change → new ALPN (`tc/2`). Server may speak both.
- Additive change → new `caps` string, optional fields, new ops/kinds/frame types.
- Clients ignore unknown event kinds, fields and frame types.
- Servers return `unknown_op` for unknown ops and never close the connection for it.
- **Deliberate exception — `agent.key` `proof` (cap `agent_key_proof`, v0.6.3):** the server
  requires a field older clients (v0.6.2 and before) don't send, because without it a member
  could register anyone's public key as their agent's and lock that person out (§15.2). An old
  client's `agent.key` gets `bad_request` with a message telling the user to run `tc update`;
  agents set up before keep working. New clients check the cap first and, against an older
  server, say to update the server.

## 12. Webhooks (HTTP)

Cap `hooks`. Lets scripts, CI jobs and agents post into a channel with a plain HTTPS
request — no tc install, no SSH key.

**URL.** `https://<public addr>/hooks/<token>`. The server's public address is validated
at startup as `host:port` (DNS name, IPv4 or bracketed IPv6 without zone, numeric port;
anything else, e.g. quotes or spaces, refuses to start). An empty host (`:7443`) becomes
`localhost` in URLs, with a warning in the log.

**Endpoint.** The TLS-over-TCP listener offers ALPN `tc/1` and `http/1.1` (in that
order of preference). Connections that negotiate `http/1.1` — or no ALPN at all, which a
tc client never does — are served by an HTTP/1.1 server; `tc/1` gets the frame protocol;
any other offer fails the TLS handshake. QUIC stays `tc/1` only, and tc clients offer only `tc/1`.

```
POST https://<host>:<port>/hooks/<token>
```

`token` = 16 random bytes, lowercase base32 without padding (like invites); the server
stores only its SHA-256. The URL **is** the credential.

HTTP clients are served a second long-lived self-signed certificate, **ECDSA P-256**
(`https.key`/`https.crt` in the data dir), because common TLS stacks (e.g. LibreSSL in
macOS curl) can't verify Ed25519. The server picks it for any ClientHello that doesn't
offer `tc/1`. Callers pin it like tc clients pin theirs: curl
`-k --pinnedpubkey 'sha256//<b64>'`, where `<b64>` is the SPKI SHA-256 of the HTTP
certificate in standard base64 with padding (`-k` only skips CA/hostname checks; the pin
is still enforced). `hook.create` returns `url` and `pin` (the `sha256//<b64>` form) as
separate fields and no command: a client that offers one builds it itself, after checking
`url` matches `^https://[A-Za-z0-9.:\[\]-]+/hooks/[a-z2-7]+$` and `pin` is `sha256//` plus
standard base64 of 32 bytes, so a hostile server can't smuggle shell into it. tc's command
reads the URL from `$TC_HOOK_URL` (set by a commented `export` line) to keep the secret out
of shell history and `ps`.

**Request.** `Content-Type: application/json` → body `{"text": str}`; any other type →
the raw body is the text. Reads at most 128 KiB (→ 413). The text must be valid UTF-8
(→ 400); ANSI CSI/OSC sequences and `
` are stripped, other control characters removed
(`sanitize.StripANSI`), trailing whitespace trimmed; then the normal message rules apply
(empty → 400, > 64 KiB → 413). Optional `Idempotency-Key` header (≤ 256 B): the send
nonce becomes the first 16 bytes of `SHA-256(SHA-256(token) || key)` (the token hash is
unique forever; hook ids are never reused either), so retries return
the original message (send idempotency, §5); the same key with different text → 409.

**Effect.** Exactly a `send` by the hook's bot user into the hook's channel: a
`msg.new` with `author` = bot, same event log, fan-out and visibility. The send is
charged to both the bot's and the hook creator's per-user send bucket (§9), so more hooks
never mean more throughput for one person. Inside the send's write transaction the server
re-checks that the hook still exists, that its creator is enabled and still a member of
the channel, and that its bot is enabled and still a member; otherwise the request gets
the same 404 as an unknown token (a hook whose creator left is dormant until they rejoin
or someone deletes it).

**Encrypted channels.** `hook.create` in an encrypted channel (§13) is `forbidden`; a live
hook whose channel is encrypted (e.g. converted later) gets 403 and posts nothing. The
server never encrypts on anyone's behalf.

**Responses** (JSON, `Cache-Control: no-store`):

| status | body | when |
|---|---|---|
| 200 | `{"msg": u64}` | posted (or idempotent repeat) |
| 400 | `{"error": "bad_request", "msg": str}` | bad JSON, invalid UTF-8, empty |
| 403 | `{"error": "forbidden", "msg": str}` | the hook's channel is end-to-end encrypted |
| 404 | `{"error": "not_found"}` | anything but `POST /hooks/<live token>` — unknown and deleted tokens are indistinguishable |
| 409 | `{"error": "conflict"}` | Idempotency-Key reused with different text |
| 413 | `{"error": "too_large"}` | body or text over the limits |
| 429 | `{"error": "rate_limited"}` + `Retry-After: <s>` | per hook: burst 20, refill 1/s; all hooks on the server together: burst 50, refill 10/s; or the creator's/bot's send bucket (§9) |

Every HTTP request, whatever its path, first spends a token from a per-source bucket
(burst 30, refill 5/s; IPv6 sources grouped by /64) → 429 + `Retry-After`, before any
token lookup. The HTTP server sets header (10 s), read/write (30 s) and idle (10 s)
timeouts, caps headers at 16 KiB, and closes connections beyond 256 open ones, or beyond 16 open ones from one source (same
grouping as the bucket above), unserved.

## 13. End-to-end encryption (cap `e2e1`) *(implemented: steps 1–12 of docs/E2E.md)*

Design and threat model: `docs/E2E.md` ("Review r1 → r2" is authoritative).
Everything in this section exists only in sessions whose effective caps
(§3) include `e2e1`: without it the server answers the ops below with
`unknown_op`, never sends the events below, and omits the snapshot fields.
The server advertises `e2e1` in WELCOME.

**The server is not trusted for any of this.** It checks what it can (so an
honest server rejects garbage early), but clients verify every signed object
themselves against SSH keys they pinned; server-side checks are no evidence.

**Server identity and downgrade.** Clients key all trust state by
`server_id`, so they pin it: the first `server_id` seen after a successful
sync is recorded for the config's address and TLS pin, and a later WELCOME
with a different (or missing) `server_id` stops the client ("server
identity changed — log in again to trust it"); trust state is never reset
for it. `tc login` explicitly re-trusts (a new record for the invite's
address and pin). A client that ever saw a server with `e2e1` keeps that
fact; a later WELCOME without `e2e1` is a sticky alarm for the server and
every encrypted channel, and clients never send plaintext into
encrypted channels: queued messages for them fail instead (§13.4).

### 13.1 Signed objects

```
Signed = {b: bin, sig: bin}
```

`sig` is over `context || b`, where `context` is a NUL-terminated tag that
names the object type. Verify `sig` before decoding `b`; `b` is never
re-encoded (forward it byte for byte). `b` is a msgpack map in canonical form:
the exact encoding `internal/proto` produces (fields in the listed order,
smallest int encodings, no extra keys); anything else is rejected. In
particular an unknown field in `b` is rejected, not ignored (unlike the
additive frame fields of §11): a field one verifier ignores and another
honours would give one signature two meanings. Format extensions therefore
need a new `v` (e.g. `v: 2`), which older verifiers reject. H =
SHA-256; integers in binary layouts are big-endian. Ids are `bin16`, keys
`bin32`, times Unix ms.

SSH signatures use the §4 wire format and algorithm rules (no `ssh-rsa`/SHA-1;
`sk-*` signatures must have the user-presence flag).

### 13.2 Devices

Each device has its own X25519 and Ed25519 keys (the SSH agent can sign but
not do ECDH). The user's SSH key vouches for them:

```
DeviceCert.b   = {v: 1, server_id: bin16, user: u64, dev: bin16, x25519: bin32,
                  ed25519: bin32, ssh: bin, created: i64}
DeviceCert.sig = SSH signature by `ssh` (wire-encoded key), context "tc-device-v1\x00"

KeyEndorse.b   = {v: 1, server_id, user, new_ssh: bin, time: i64}
KeyEndorse.sig = SSH signature by an already-endorsed key of `user`, context "tc-endorse-v1\x00"

DeviceRevoke.b   = {v: 1, server_id, user, dev, time: i64}
DeviceRevoke.sig = SSH signature by an endorsed key of `user` ("tc-revoke-v1\x00"), or
                   Ed25519 by another non-revoked device of `user` ("tc-revoke-dev-v1\x00")
```

`Device = {cert: Signed, endorse?: Signed}` (`endorse` is a KeyEndorse for
`cert`'s `ssh`, for clients that pinned an older key of the user).

| op | args | data |
|---|---|---|
| `device.register` | `{cert: Signed, endorse?: Signed}` | `{seq}` |
| `device.revoke` | `{revoke: Signed}` | `{seq}` |
| `devices.list` | `{users?: [u64], after?: u64}` | `{certs: [Signed], endorse: [Signed], revoked: [Signed], next?: u64, revoked_seqs?: [u64]}` |
| `key.endorse` | `{endorse: Signed}` (cap `key_endorse`) | `{seq}` |

| event kind | data | visible to |
|---|---|---|
| `device.new` | `Device` | every `e2e1` session |
| `device.revoke` | `{revoke: Signed}` | every `e2e1` session |
| `key.endorse` | `{endorse: Signed}` | every `e2e1` session |

Server rules (honest case):
- **device.register** (write op, rate limited): `cert` and `endorse` are
  each ≤ 4 KiB (`len(b) + len(sig)`, else `too_large`). The cert must verify
  under one of the caller's registered SSH keys (§4.1) — not signed by one →
  `forbidden`; cert for another `user` → `forbidden`; other `server_id`,
  bad signature or malformed → `bad_request`. An `endorse` must verify
  under one of the caller's registered keys other than `new_ssh`, with
  `user` = caller and `new_ssh` = the cert's `ssh` (else `bad_request`); the
  server stores and forwards it but does not register `new_ssh` as a login key.
  `dev` already registered → `conflict`, except an exact repeat of the
  same cert and endorse by the same user, which is ok `{seq: 0}` and
  emits nothing. A low-order `x25519` point (any encoding; its shared secret with every
  key is zero) is malformed → `bad_request`. An `x25519` or `ed25519` key already used by any device →
  `conflict` (clients must check this too: a shared X25519 key would reuse
  key and nonce in epoch boxes). A user may have at most 8 non-revoked devices and register
  at most 32 ever (`bad_request`). Emits `device.new`.
- **device.revoke** (write op, rate limited): `revoke` ≤ 4 KiB (`too_large`).
  It must verify under a registered SSH key of the caller, or under the
  Ed25519 key of a different, non-revoked device of the caller (else
  `forbidden`); `user` must be the caller (`forbidden`); other `server_id`
  → `bad_request`; unknown `dev` or a device of someone else → `not_found`.
  Revoking a revoked device is ok `{seq: 0}` and emits nothing. Revocation
  is permanent. Emits `device.revoke`.
- **devices.list**: devices of `users` (absent/empty = everyone; at most
  4096 entries, else `bad_request`), including
  revoked ones, with every distinct `endorse` attached to them and every
  revoke, ordered by user, and `revoked_seqs[i]`, the seq of `revoked[i]`'s
  `device.revoke` event (§13.3 "Revocation vs epochs"). A user's `key.endorse`
  endorsements are in `endorse` too, with that user's devices (a user with no
  device gets none listed). Whole users only; when the next user would push
  the result past ~768 KiB the server stops and sets `next`: call again with
  the same `users` and `after = next`.
- **key.endorse** (cap `key_endorse`, write op, rate limited; `forbidden` for
  agent sessions): publishes a KeyEndorse after the fact, e.g. for a login key
  an add-key invite (§4.1) added, so that clients that pinned another key of
  the user trust it (#146). `endorse` ≤ 4 KiB (`too_large`); malformed or
  other `server_id` → `bad_request`; `user` ≠ caller → `forbidden`; `new_ssh`
  not one of the caller's registered login keys (agent keys don't count) →
  `bad_request`; not signed by another of the caller's registered login keys
  (a key never endorses itself) → `forbidden`. The server keeps one per
  (user, `new_ssh`, signing key): a repeat for a pair it already has — an
  exact repeat, or a client's retry after a lost RES, which signs a new
  `time` — is ok `{seq: 0}`, stores nothing and emits nothing; at most 32
  per user (`bad_request`). Emits
  `key.endorse`. Servers without the cap answer `unknown_op`; clients check
  the cap first.
- **Snapshot** (§6) adds `devs: [Device]` (every device, revoked ones too),
  `revoked: [Signed]` (every DeviceRevoke), `revoked_seqs: [u64]` (same
  length: each revoke's event seq) and `endorse: [Signed]` (every
  `key.endorse` endorsement), possibly over several parts.
- **Compatibility:** older clients ignore the `key.endorse` event kind and the
  snapshot's `endorse` field, but they already verify KeyEndorse chains in
  `devices.list`. They call it for their own user on every connection, so
  they trust their own endorsed keys after reconnecting; for other users only
  after a cache reset or a refresh of that user's devices (until then the key
  stays a pending change there, as before).

Clients store what they receive and decide trust locally: a cert counts only
if it verifies under an SSH key pinned for its `user` (directly or via a
KeyEndorse chain from a pinned key), and a revoke only if it verifies under a
pinned key or a verified device of that user (not revoked before it), and
names a device the client knows to be that user's. Unverifiable objects are
kept but ignored. Pinning: a client pins its own login key; for anyone else
the key of the first valid (self-consistent) cert it sees for that user is
pinned on first use; a valid cert under any other key that no pinned key
endorses is a pending key change, not a verified device, until the user
acknowledges it. Users whose pins are only first-use (or endorsed by a
first-use key) are reported as unverified until confirmed out of band
(`docs/E2E.md` "Threat model"). A pending key of the client's **own** user is
never acknowledged on a prompt (the server could invent the key and prompt
for it); it counts only once a KeyEndorse from a key the client pinned for
itself vouches for it. Clients make one (`tc devices endorse SHA256:…`,
`/endorse-key SHA256:…`) only for a fingerprint the user typed, read off the
computer that holds the key.

Limits: `Signed` objects here ≤ 4 KiB; ≤ 8 non-revoked devices per user;
≤ 32 device registrations per user, ever.

### 13.3 Epoch bundles *(implemented: format, server rules, client checks)*

An encrypted channel (`Channel.e2e`) has a chain of epochs. **Epoch = roster
version**: each epoch fixes the members and a fresh 32-byte key K, sealed to
every device of the roster.

```
EpochBundle.b   = {v: 1, server_id: bin16, chan: u64, epoch: u32 (first = 1),
                   prev: bin32, roster: [u64], by: bin16, time: i64, kc: bin32,
                   eph: bin32, boxes: [{dev: bin16, ct: bin48}], back?: bin72}
EpochBundle.sig = Ed25519 by device `by`, context "tc-epoch-v1\x00"
eh = H(b)[:16]        ChainHash = H(b) (the next bundle's prev)
```

- `prev` = ChainHash of the previous epoch's `b`; all zero for epoch 1.
  `roster` is sorted ascending with no duplicates and non-empty; `boxes` is
  non-empty, at most 128, with distinct `dev`. `back` is REQUIRED for epoch
  > 1 and MUST be absent for epoch 1 (every e2e channel shares history).
  Anything else (including non-canonical msgpack or an unknown field,
  §13.1) is malformed; extending the bundle format needs `v: 2`.
- `kc = HMAC-SHA256(K, "tc-kc-v1" || server_id || chan || epoch)`; one
  ephemeral X25519 key `eph` per bundle; per box
  `ss = X25519(eph_priv, d.x25519)`,
  `bk = HKDF-SHA256(ss, salt = eph || d.x25519, info "tc-box-v1")`,
  `ct = XChaCha20-Poly1305(bk, nonce 0^24, K, AD = server_id || chan || epoch || d.dev || by)`.
- `back = nonce24 || XChaCha20-Poly1305(HKDF(K, "tc-back-v1"), nonce, K_prev, AD = server_id || chan || epoch)`.
- Two boxes to devices with the same X25519 key would reuse key and nonce:
  the server refuses to register such devices (§13.2) and clients MUST
  reject such bundles.

`Channel` gains `e2e: bool` and `epoch: u32` (both omitted when false/0;
`epoch` is 0 until the first `key.rotate`), `creator: u64`, the user
who created it (omitted when 0: `#general`, and channels whose `chan.new`
predates the field get it from that event's actor), and `legacy: u64`, the
newest message id when `chan.encrypt` converted the channel (omitted when 0,
e.g. channels encrypted from birth; §13.4 "Plaintext in encrypted channels").
The fields are present in every session's Channel objects; clients without
`e2e1` ignore them (§11).

Server rules (honest case) for **key.rotate** `{chan, bundle}` (write op,
rate limited), checked in this order inside the write transaction (the
bundle is decoded only after the channel, membership and encryption checks,
so non-members can't make the server parse 16 KiB):

| check | error |
|---|---|
| `len(b) + len(sig)` ≤ 16 KiB | `too_large` |
| channel exists | `not_found` |
| caller is a current member | `forbidden` |
| channel is encrypted | `bad_request` |
| `b` well formed (canonical, §13.1) | `bad_request` |
| ≤ 128 boxes | `too_large` |
| `server_id` is this server's; `chan` equals the arg | `bad_request` |
| `by` is a registered, non-revoked device **of the caller** | `forbidden` |
| `sig` verifies under `by`'s Ed25519 key | `bad_request` |
| CAS: `epoch == current + 1` and `prev == ChainHash(current b)` | `stale_epoch` |
| epoch > 1: the caller (`by`'s user) is in the current bundle's roster; epoch 1: the caller is `Channel.creator` (DMs: any member) | `forbidden` |
| `roster` == current members that aren't disabled | `stale_epoch` |
| the caller is in `roster` (re-checked under the write lock: a user disabled while their rotation was in flight is refused) | `forbidden` (disabled: `unauthorized`) |
| every box goes to a registered device of a roster user, each at most once | `bad_request` |
| no box goes to a device revoked after the current epoch's `key.epoch` seq (any revoked device at epoch 0): the rotator couldn't have seen that revoke | `stale_epoch` |
| no box goes to any other revoked device (its revoke came before the head the rotator built on) | `bad_request` |
| no two boxes share an X25519 key | `bad_request` |
| at least one box for every roster user who has an active device ("every member with a device needs at least one box") | `bad_request`; `stale_epoch` when each such user's active devices were all registered after the current epoch's `key.epoch` seq (any device at epoch 0): the rotator may not have seen their `device.new` yet (devices registered before the server recorded that seq count as seen) |
| rate cap, below | `rate_limited` |

Rate cap: with each epoch the server stores `state = H("tc-epoch-state-v1\x00"
|| u32 len(roster) || roster ids as u64 || sorted active device ids of the
roster users)` as of that rotation. When the state now equals the current
epoch's stored state (nothing changed), a rotation is refused if the
channel's last rotation was < 2 s ago (whoever made it) or the caller's last
rotation of this channel was < 10 s ago. When it differs (a member joined,
left or was disabled, or one of their devices was registered or revoked),
neither cap applies; nor when a device of a current non-disabled member was revoked
after the current epoch's `key.epoch` (registered and revoked since, it
leaves the state as it was, yet may hold K by `key.share`). The comparison is with the server's record, not with
what the current bundle boxed, so never-boxed devices don't exempt
anyone. Epoch 1, and epochs stored before `state` existed, are uncapped.
With cap `retry_after` (§5) the refusal's `retry_after_ms` is the time until both caps let the caller rotate.

On success the server stores the bundle, sets `Channel.epoch`, appends a
`key.epoch` event (actor = caller) and answers `{seq}`. Writes are
serialized and each write's events are fanned out before its RES, so a
rotator always receives the event that made its bundle stale (the winner's
`key.epoch`, a `chan.join`/`chan.leave`, `device.new` or `device.revoke`)
before its own `stale_epoch` RES. `stale_epoch` means "your view of the
channel is behind": apply pending events (or `key.fetch`), rebuild, retry.
It is returned only for races (the CAS, a roster change, a boxed device
revoked after the head, a member left boxless whose devices all registered
after the head); a bundle that is wrong for the state the client
must already have seen is `bad_request`. Where the server can't tell (a
boxless member whose devices are all newer than the head), it answers
`stale_epoch`, so clients retry a `stale_epoch` at most once.
Boxes may be missing for some devices: clients seal only to devices they
verified, and the rest get the key via `key.share` (§13.7). But every roster
user who has an active device needs at least one box, so someone of theirs
can answer `key.need` for their other devices; a user with no devices yet
needs none. Such a user's first device therefore has no K until a member
answers its `key.need` or rotates: a sender that verified the device
rotates for it, best effort (§13.4 "Sending"), and `tc join` / `tc login` register the device right
away so that the common case (joined, written to before the first `tc`
run) gets a box in the first place.

**key.fetch** `{chan, from: u32, to: u32}`: current members only (else
`forbidden`, also for unknown channels); `1 ≤ from ≤ to` and `to − from < 256` (else `bad_request`).
Returns `{bundles: [Signed], seqs: [u64]}`: the stored bundles in that range in epoch
order, and (same length) the seq of each bundle's `key.epoch` event,
possibly stopping early at ~768 KiB: ask again from the last epoch + 1.

**Revocation vs epochs.** A `device.revoke` at seq r invalidates only
bundles whose `key.epoch` seq is after r (they should not have boxed that
device); bundles at or before r stay valid, and the revoked device's
earlier keys are expected history. Clients order the two by these seqs
(`key.fetch` `seqs`, snapshot `keys[].seq`, event seqs). A seq is never 0:
the server backfills it from the `device.revoke` event and, if that is
impossible, leaves the revoke out of `devices.list` and the snapshot (and
logs it) rather than send 0. A client that has a revoke without a seq
(missing or 0 in `revoked_seqs`) treats the seq as **unknown**, not as
"before everything": it applies only the time rule below until a real seq
arrives, and an unknown seq never wins the "earliest" comparison.

A *client* additionally rejects a bundle (an alarm, §13.3 client validity)
whose own signed `time` is more than 5 minutes (allowed clock skew between
devices) after the signed `time` of a verified `DeviceRevoke` of its `by`
device, whatever the seqs say: a bundle is invalid if either the server's
seq order or the signed times put it after the revoke. This defends against
a server acting alone, which can misorder seqs but can't re-sign times; a
revoked device colluding with the server can still backdate its bundles.
With several valid revokes of one device the earliest known seq and the
earliest known time apply. (Boxes to revoked devices are still judged by seq alone.)

A channel's current bundle is **stale** (encrypted sends will need a
rotation first, §13.4) when there is none yet, its roster isn't the current
non-disabled members, it boxes a revoked device, or a device of a roster
user (a current non-disabled member) was revoked after the bundle's
`key.epoch` seq (that device may hold K without a box: it got it via
`key.share`, §13.7). A newly registered device doesn't make it stale (it
gets K via `key.share`). Clients judge the last rule by seqs, which a
stolen device colluding with the server can misorder (the revoking client
doesn't rely on them: docs/E2E.md, "Stolen device"): a revoke whose seq
they don't know counts only through the boxes, a revoke seq past the
client's sync cursor counts as unknown until the cursor reaches it, and
for an epoch whose seq they don't know every revoke with a known seq
counts (the rotation gives the new epoch a known seq).

Creating encrypted channels: `chan.create {…, e2e: true}` requires `e2e1`
and `private: true` (else `bad_request`). `dm.open` creates a new DM with
`e2e = true` if and only if the caller's session has `e2e1`; an existing DM
is returned unchanged, whoever reopens it. So a legacy caller (no `e2e1`)
creates a plaintext DM even when every other member speaks `e2e1`; it stays
plaintext until converted with `chan.encrypt` (§13.5). Neither op creates
an epoch. A plaintext `send` (or `edit`) into an e2e channel is
`bad_request` "upgrade tc" (§13.5), so legacy clients can read channel
metadata but not post into encrypted DMs or channels.

Client validity: bundles are checked in epoch order, from epoch 1 (or the
epoch after the pinned head), fetching gaps with `key.fetch`. A client
can't rely on seeing every `key.epoch` event (an event delivered after a
later seq is skipped and never replayed), so it also asks `key.fetch` for
the epochs above its head when a message waits for an epoch above every
bundle it holds (once per epoch per connection) and when a send or
rotation comes back `stale_epoch`. Each must:
decode (canonical, `server_id` and `chan` match, the epoch is the next one);
be signed by `by`, a device the client verified (§13.2) whose revoke, if
any, has a seq not before the bundle's seq; have `by`'s user in the previous
bundle's roster (epoch 1: `Channel.creator`, or for a DM any member) and in
its own roster (the rotator holds K); have `prev` = ChainHash of the previous bundle; box no device
the client knows to belong to a non-roster user or revoked before the
bundle's seq, and no two boxes to one X25519 key among devices it knows.
Boxes to devices the client hasn't verified are allowed (the rotator may
have verified them). A failure, a second valid bundle for an epoch, or a
current epoch below the pinned head is an **alarm** for the channel: the
head doesn't move and the alarm is kept in the trust store. A bundle whose
rotator the client can't verify (yet) stops the walk without an alarm.

**Accepting an older chain** (a server restored from a backup; no wire
change). A restore loses the epochs committed after the backup, so a device
that verified one sees its current epoch below the pinned head (and, once
another member has recovered and rotated, a fork). Nothing moves the pinned
head down by itself. A client MAY offer the user an explicit, audited
acceptance, which it MUST refuse unless, fetching the server's bundles with
`key.fetch` (one per epoch; two different ones for an epoch is a refusal):

- some epoch A ≥ 1 below the pinned head H is served with exactly the bundle
  the client verified for A (same ChainHash, hence the same chain up to A),
  and A is the newest such epoch; and
- either the server has no epoch above A (a **strict prefix**), or its
  epochs A+1…top all verify by the rules above on top of the verified epoch
  A, the rotator of A+1 is in the roster of H (no one the discarded
  epochs removed can author the branch), top boxes no device the client
  knows is revoked (whatever the seqs), and no branch epoch boxes a revoked
  device with a signed `time` more than 5 minutes after the revoke's; and
- the user is in the roster of H.

The alarm must be a rollback or fork (other alarms are evidence, not a
restore), and A at most 1024 epochs below H. The user sees, before
confirming, which epochs are discarded and everyone who holds a key of an
accepted epoch that H's roster didn't include, and the client re-checks that
the server shows exactly that when the user confirms. The head never rests
on A, whose roster may include members the discarded epochs removed: for a
branch the client pins exactly the previewed epochs A+1…top together with
the rewind; for a strict prefix it first commits its own `key.rotate` for
epoch A+1 on A with exactly the previewed roster (the server refuses it
with `stale_epoch` if the members changed) and pins that epoch together with
the rewind. Both are one trust-store transaction. The first pinned epoch
keeps the earlier of its own seq and the seq of the discarded epoch A+1 this
device verified, so the server can't move the "sealed under A after A+1"
cutoff for messages later.

The chain link is about the signed bundle, not its keys: a bundle that
verifies and whose `prev` is the pinned head is accepted and becomes the
new head even if its box to this device is missing, fails to open or
fails `kc`. The client then has no K for that epoch and recovers it via
`key.need` / `key.share` (§13.7); it MUST NOT treat this as a fork. Until
it has K the client keeps the bundle (e.g. its device keys weren't loaded
yet) and retries its box on later passes. Only a
second, different bundle for the same epoch (or one that doesn't chain to
the pinned head) is a fork. If the client's own box is in the bundle but
doesn't yield a K matching `kc` (provably the rotator's fault: the box is
inside the signed `b`) and no `key.share` arrives within 2 minutes, a
member may rotate past that epoch with `back` sealing a random key instead
of K_prev: that epoch's history is lost to it, but a rotator who poisoned
every box can't wedge the channel. (The backlink check fails for whoever
walks back through it; clients treat that as a missing key, not a fork.)

Clients verify devices as §13.2 and also refuse a device whose X25519 or
Ed25519 key another device already has. A device-signed `DeviceRevoke`
from a device that is itself revoked counts only if both revokes' seqs are
known and both the seq order and the signed times (±5 min) put it first.

Epoch 1 must be created by the channel's creator (any member of a DM).
Clients rotate epoch 1 right after `chan.create`; an e2e channel whose
creator leaves before that can't be keyed.

### 13.4 Encrypted payload *(implemented)*

Messages in an encrypted channel carry `enc` instead of `body`:

```
enc   = 0x01 || epoch(u32) || eh(16) || dev(16) || nonce(24) || ct || sig(64)
mk    = HKDF-SHA256(K_epoch, info "tc-msg-v1" || server_id || chan || epoch)
ct    = XChaCha20-Poly1305(mk, nonce, pad256(msgpack Plain), AD = "tc-msg-v1" || server_id || chan || enc[0:61])
sig   = Ed25519(dev, "tc-sig-v1\x00" || server_id || chan || enc[0:61] || ct)
mid   = H(enc)[:16]
pad256(p) = p || 0x80 || 0x00* up to a multiple of 256
Plain = {t: "msg",   ts: i64, body: str, thread_ref?: bin16, files?: [File]}   // files: §16.2
      | {t: "edit",  ts: i64, body: str, ref: bin16, v: u32}
      | {t: "del",   ts: i64, ref: bin16}
      | {t: "react", ts: i64, ref: bin16, emoji: str, add: bool}
rk    = HKDF-SHA256(mk, info "tc-react-v1")
tag   = "~" || base64url(HMAC-SHA256(rk, "tc-react" || mid || emoji)[:12])   // 17 chars, no padding
```

`eh` is the eh (§13.3) of the epoch's bundle, `dev` the sending device,
`nonce` 24 random bytes, `ts` the sender's clock (Unix ms). `thread_ref` is
present exactly when the message is a thread reply: the `mid` of the thread
root's `enc`, or 16 zero bytes if the root has no `enc` (a legacy plaintext
root, below). `ref` is the `mid` of the message an edit, delete or
reaction is about; `v` is an edit's version (the last applied version + 1);
`emoji` is a reaction's real emoji (§9 emoji rules) and `add` whether it adds
or removes it. An edit is sealed like a message, with the newest verified
epoch. A delete or reaction is sealed under the **message's own epoch**
(the `epoch` and `eh` of its `enc`), whose `mk` (via `rk`) also makes the reaction
`tag` the server stores instead of the emoji: equal emoji on one message
give equal tags, so set semantics and the §5 caps keep working without the
server learning the emoji.

**Sending.** A client encrypts a message once, with the K of the newest
epoch it verified, and keeps the resulting `enc` (with the plaintext) in its
outbox; every retry sends the identical bytes, so `(author, nonce)`
idempotency (§5) holds across reconnects and rotations. Before encrypting it
catches up on the channel's chain, and rotates first (§13.3) when the
current bundle is stale as far as it can tell: there is none yet (epoch 1:
only the creator, or any DM member), its roster isn't the current
non-disabled members, or a device the client now knows to be revoked may
hold its K: one it boxed, or any device of a roster user revoked after its
`key.epoch` (clients don't rely on the server's `stale_epoch` for devices
they know of). Before a message or edit it also tries one rotation, best
effort, when a roster user other than itself has a verified, non-revoked
device but the current bundle boxed none of the devices it verified for
that user (typically their first device, registered after the bundle):
the new bundle boxes it, and its `back` opens what was sealed before.
Unlike the cases above this one never holds a message back: if that
rotation fails (other than by going offline), the message is sealed under
the current epoch (still safe; the new device gets K by `key.share`), and
the client doesn't try again for that epoch for a while. Bundles whose boxed
devices the client didn't record don't count. Once the channel has a verified epoch, the roster of
a new bundle (and who a sender seals to) is only the members the verified
head's roster includes: a verified epoch is signed by a previous-roster
member, while the member list is the server's word, so a user who appears
only through a `chan.join` without such an epoch (honest servers never do
that: adds carry the next epoch, §13.5) is **unconfirmed**: never sealed
to, and once the client has caught up on the chain the channel shows an
alarm ("membership not confirmed by a member") and sends fail. Before
epoch 1 the member list is all there is (the creator builds epoch 1 from
it). Only a `stale_epoch` RES (proof the message wasn't
stored) makes it encrypt again: it applies the events that came before the
RES, fetches missing bundles, rotates if it holds the current epoch yet the
server calls it stale (e.g. it boxes a revoked device), and re-encrypts the
same plaintext and `ts` with the **same send nonce and the same enc nonce**
(safe: the epoch key differs) — at most twice in a row, then it waits and
tries again later. If the channel still needs a rotation after its last
try, the message fails: it is never sealed to the old K. An entry encrypted
while queued and not yet handed to the server is re-encrypted if the
verified head or the members changed meanwhile, or the head now calls
for a rotation (including the best-effort one above). A client that can't get K for the epoch (no box, no
share yet, can't rotate) marks the message failed ("no key yet — waiting for
a member"), sends `key.need`, and requeues it when the key arrives; a failed
message the user retries is encrypted afresh. A message failed locally
after it was handed to the server (e.g. held for a key change after a lost
RES) may have been stored, so its retry can get `conflict` (same nonce,
other bytes): the client then counts it as delivered if it holds that
message verified as its own (same channel, thread, Plain `ts` and body,
not edited or deleted, id above the last seq it had applied when it first
tried to send it; a copy sent in the clear before the channel was encrypted
matches on channel, thread and body), and otherwise leaves it failed (fail-safe: an
unmatched copy, e.g. one still waiting for its key, needs another retry). It never
sends plaintext into a channel that is, or that it once saw as, encrypted
(also not after a downgrade alarm, §13), refuses to send into (or flush
queued messages into) a channel with an alarm, never sends a plaintext
`edit` there (nor any edit of a message it hasn't cached), and refuses reminders
(`remind.create` `chan`) that point into one.

**Receiving.** A client accepts a message with `enc` only if: the enc
parses; it holds the verified K of `enc.epoch` and `enc.eh` is that epoch's
eh; `enc.dev` is a device it verified that belongs to `Message.author` (and
wasn't revoked before the message's id, nor — for a revoke whose seq it
doesn't know — signed with a Plain `ts` more than 5 minutes after the
revoke's signed time); the signature and AEAD check out;
`Message.author` is in the roster of `enc.epoch` and (when the message's
id is known) the id is not after the `key.epoch` seq of the next verified
epoch (a removed member can't keep posting under the last key it holds);
Plain decodes with `t = "msg"`; `body` passes §10 (valid UTF-8, no control
characters but `\n`/`\t`, not blank, ≤ 64 KiB); `thread_ref` matches
`Message.thread` as above; and no message with a lower id carries the same
`mid` (the lowest id wins whatever arrives first: a later-id copy is a
replay and becomes invalid when the lower one shows up). Anything that fails is
kept and shown as invalid, never as text. A message it can't judge yet (no
K for the epoch, the sending device or the thread root not known yet) is
stored as ciphertext, still advances `last_seq`, shows as "waiting for
key", and is decrypted when what it lacked arrives. Once verified, a
message's channel, author, thread and bytes are fixed: a refetched copy
(history, snapshot) that differs is invalid and the stored one stays; so
does a copy without `enc` (it never replaces a cached encrypted message).
Only a verified edit (below) changes its shown text and edited time; the
server's `edited` and `reactions` are not shown for encrypted messages.
`Message.time` stays the server's claim; when it differs from the verified
Plain `ts` by more than 5 minutes the client shows `ts` and marks the
message ("⚠ server time differs").

**Edits, deletes, reactions.** Each `enc` below is checked like a message's
(parses, K of its epoch and its `eh`, signature by a device the client
verified that wasn't revoked before the event's seq or — seq unknown, as in
a refetched copy — by the Plain `ts` rule, AEAD) and then:

- **edit** (`msg.edit.enc`, `Message.edit_enc`): signed by a device of the
  **original** message's author, who is in the roster of the edit's epoch
  (and, seq known, not after the next epoch's `key.epoch`, as for messages); `t = "edit"`; `ref` = the original's `mid`;
  `body` passes §10; `v ≥ 1`; and the edit is **newer** than the applied
  one: the higher `(v, ts, mid of the edit's enc)` wins, compared in that
  order (mid as bytes), and an equal tuple is the same edit. Every client
  thus ends on the same edit whatever order concurrent edits (e.g. two
  devices both sending `v = 2`) arrive in. Then the text changes and the
  edited time shown is the edit's signed `ts` (never the server's
  `edited`); otherwise nothing changes. The original must be
  verified; an edit of a message still waiting is kept and judged once it
  opens (same for an edit whose own key or device is missing).
- **delete** (`msg.delete.enc`, `Message.del_enc`): the text goes in any
  case (the server can always delete). Signed by a device of the author,
  `t = "del"` and `ref` = the message's `mid` → "message deleted". The
  `mid` is the one the client computed from the `enc`; a message first seen
  deleted has only the server's claim `Message.mid`, used for this check
  alone (never for threads) and only if no other cached message has that
  mid; with no mid at all the delete can't be the author's. No `enc`, or
  one that fails → **"removed (not by author)"** (an admin or the server
  deleted it); so does an unauthenticated (legacy or inserted) plaintext
  message, whose delete no one can sign. A delete not judged yet (no key or
  device) shows "deleted (unverified)". A deleted message keeps its `mid`
  locally (replies name it).
- **react** (`react.add.enc`, `Message.renc`): signed by a device of the
  **reacting** user (the event's actor / `renc.user`); sealed under the
  message's epoch and `eh`; `t = "react"`, `add`; `ref` = the message's
  `mid`; `emoji` passes §9; and `tag(emoji)` equals the tag the server
  stored. Only such reactions show, by their emoji; tags without a verified
  `enc` are ignored. A `react.remove` (or a refetch without the reaction)
  removes it without proof: the server can always withhold a reaction.

Anything rejected changes nothing and is logged locally (`E2ERejects`).
A client sends an encrypted edit only of its own verified message, signs
its own deletes (an admin's delete of someone else's message has no `enc`),
and reacts only to verified messages. Like sends and edits, it refuses
deletes and reactions in a channel with an alarm, and refuses them for a
message it hasn't cached (its channel is unknown). Local search follows edits and
deletes (it searches the current decrypted text of undeleted messages).
What waits for a key or device is bounded: at most 16 pending reactions
per message and 1000 per channel (pending edits: one per message, 1000 per
channel), the newest dropped beyond that; reactions of deleted or invalid
messages aren't kept; a message keeps at most 256 reactions.

**Plaintext in encrypted channels.** DMs created as encrypted before
encrypted sends existed, and channels converted by `chan.encrypt`, may hold
plaintext messages. When a client first sees a channel as encrypted it
records, once, a **legacy cutoff**: the newest message id it had cached in
it, or, if it had none cached (e.g. it joined after the conversion), the
server's `Channel.legacy` — recorded as a claim, and counted only while it
is ≤ the seq of the channel's verified epoch 1 (an honest conversion's
last plaintext precedes its epoch 1); above that, or before epoch 1 is
verified, the cutoff is 0. Plaintext legacy only by such a claim is shown
as "⚠ unauthenticated (legacy, server-claimed)". A client that watched the conversion knows the
cutoff itself: events apply in order, so every earlier `msg.new` came before
the `chan.update`. A message without `enc` at or below
the cutoff is shown as "⚠ unauthenticated (legacy)"; any other can only have
been inserted by the server (honest servers refuse plaintext sends there)
and is shown as "⚠ inserted by server". Neither is authenticated: neither
notifies nor counts as a mention. The client's cache keeps decrypted
bodies (and the outbox plaintext): it is as sensitive as the conversation.
Search in encrypted channels is local, over the decrypted cache: a search
scoped to one never reaches the server, and a global search drops any
server result from an encrypted channel (the server never returns them).

### 13.5 Ops

Implemented: `device.register`, `device.revoke`, `devices.list`, `key.endorse` (§13.2),
`key.rotate`, `key.fetch` (§13.3), `key.share` (§13.7), `chan.create + e2e?`,
`dm.open` (e2e DMs; a DM with no other members — private notes — is never e2e, because the server
posts reminders into it), `send + enc`, `edit/delete/react/unreact + enc`, `chan.add + bundle`,
`chan.remove + bundle`, `chan.encrypt` (below).

The `enc` fields of `send`, `edit`, `delete` and `react`/`unreact` are
**not** gated on `e2e1` (the ops exist for every session): a session
without the cap that sends one gets the same checks as below. Only the
e2e-specific ops and events of this section are cap-gated.

| op | args | data |
|---|---|---|
| `send` | `{chan, nonce, thread?, enc: bin, body: ""}` (exactly one of `body`/`enc`) | `{msg}` |
| `edit` | `{msg, enc: bin, body: ""}` (exactly one of `body`/`enc`) | `{seq}` |
| `delete` | `{msg, enc?: bin}` (`enc`: the author's signed delete) | `{seq}` |
| `react` / `unreact` | `{msg, emoji: tag, enc: bin}` | `{seq}` |
| `key.rotate` | `{chan, bundle: Signed}` | `{seq}` |
| `key.fetch` | `{chan, from: u32, to: u32}` | `{bundles: [Signed], seqs: [u64]}` |
| `key.share` | `{chan, epoch: u32, dev: bin16, eph: bin32, ct: bin48}` | `{}` |
| `chan.add` | `{chan, user, bundle?: Signed}` | `{}` |
| `chan.remove` | `{chan, user, bundle?: Signed}` | `{}` |
| `chan.encrypt` | `{chan, bundle: Signed}` (cap `e2e1`) | `{seq}` (of its `key.epoch`) |

**Membership changes in encrypted channels.** Every membership change
rotates (epoch = roster version, §13.3). In an encrypted channel with an
epoch (`Channel.epoch` ≥ 1), `chan.add` and `chan.remove` must carry
`bundle`: the channel's next epoch, whose roster is the members after the
change (the current non-disabled members plus the new one, or without the
removed one), signed by the caller's device, boxed to at least one device
of every roster user who has one (so adding someone requires a verified
device of theirs), with the backlink to the current key (so the joiner can
walk back through every earlier epoch: all encrypted channels share
history). The server applies the membership change and then the
`key.rotate` checks of §13.3 from "channel is encrypted" on, against the
new members, **in the same write**: either both commit or neither does. So
no message can be stored under the old key once the change is visible,
and the events are, in this order:

- add: `chan.join`, then `key.epoch` — the joiner sees both (it is a member
  at the `key.epoch`'s seq), live and on replay;
- remove: `chan.leave`, then `key.epoch` — the removed user sees their
  `chan.leave` but never the new `key.epoch` (nor can they `key.fetch` it).

Errors, besides those of the op itself (§5) and of `key.rotate` (§13.3;
`stale_epoch` when the roster isn't exactly the new members, e.g. the
bundle doesn't include the joiner, someone rotated meanwhile, or a member's
devices changed meanwhile; the change is then not applied either):

| case | error |
|---|---|
| `len(b) + len(sig)` > 16 KiB | `too_large` |
| `bundle` given for a plaintext channel | `bad_request` |
| encrypted channel with an epoch, no `bundle`, caller a member ("needs a key bundle — upgrade tc") | `bad_request` |
| `chan.remove` with `bundle` by a non-member (e.g. an admin outside the channel) | `forbidden` |
| removing yourself with `bundle` (leaving needs none) | `bad_request` |
| `chan.remove` of the channel's creator while the channel is at epoch 0 (only they can make epoch 1) | `bad_request` |
| `chan.add` of a user whose last leave of the channel was by someone else (a removal), by anyone but the creator or an admin | `forbidden` |

`bundle` is optional at epoch 0 (no key exists; the creator's epoch 1 will
have the new roster), for removing a disabled user (in no roster already;
the channel's bundle is stale if it still boxes their devices, and the
next sender rotates), and for an admin who isn't a member: only a member
of the current roster can make the bundle, so an outside admin's
`chan.remove` goes without one and is handled like a leave (below). A
no-op (adding a member, removing a non-member) ignores `bundle`. **Leaving** (`chan.leave`, or `chan.remove` of yourself) carries
no bundle: the leaver would know the next key. The channel's bundle is
then stale (§13.3), the server refuses sends under it (`stale_epoch`), and
the next sender rotates first (§13.4), so nothing sent after the leave is
sealed to a key the leaver holds. `user.disable` likewise makes the bundles
of the disabled user's channels stale; the disabling admin's client rotates
those it is a member of right away (best effort).

**chan.encrypt** `{chan, bundle}` (cap `e2e1`, write op) converts a
plaintext channel: channel exists (`not_found`); caller is a member
(`forbidden`); not public (`bad_request`); not already encrypted
(`conflict`); a DM must have other members (private notes stay plaintext:
the server posts reminders there; `bad_request`); a private channel only by
its creator (`forbidden`; any member of a DM). Then, in one write: the
channel becomes encrypted with `legacy` = its newest message id (0 if
none), a `chan.update` (the new Channel) is emitted, and `bundle` must pass
the `key.rotate` checks as epoch 1 (creator, or any DM member; roster = all
current non-disabled members), emitting `key.epoch`; any failure leaves the
channel plaintext. The same write deletes the channel's webhooks (§12) and
retires bots left without one, as `hook.delete` does (the bots stay
members; they can't post or register devices). Existing messages stay as
they are (plaintext, "legacy", §13.4); from then on plaintext sends are
refused.

Server rules (honest case) for **send**, in this order:

| check | error |
|---|---|
| `nonce` is 16 bytes | `bad_request` |
| with `enc`: `body` is empty | `bad_request` |
| `len(enc)` ≤ 64 KiB + 1 KiB | `too_large` |
| `enc` framing parses (version, sizes, whole pad blocks) | `bad_request` |
| without `enc`: the §9/§10 body rules | `bad_request` / `too_large` |
| `(author, nonce)` already stored: same `chan`, `thread` and `body`/`enc` bytes (unless since edited or deleted) → the original `{msg}`, else | `conflict` |
| caller is a member | `forbidden` |
| a webhook into an encrypted channel (§12) | `forbidden` |
| encrypted channel without `enc` ("this channel is end-to-end encrypted — upgrade tc") | `bad_request` |
| `enc` into a plaintext channel | `bad_request` |
| `enc.epoch` is the channel's current epoch (epoch 0: never) | `stale_epoch` |
| the current bundle isn't stale (§13.3) | `stale_epoch` |
| `enc.eh` is the eh of the current bundle | `bad_request` |
| `enc.dev` is a registered, non-revoked device of the caller | `bad_request` |
| `enc`'s signature verifies under that device's Ed25519 key | `bad_request` |
| no message in the channel has the same `mid` (a replay under a new nonce) | `conflict` |
| then the usual thread and rate-limit checks (§5, §9) | |

The stored message and its `msg.new` carry `enc` byte for byte with
`body = ""`; `history`, thread history, `pins.list` and snapshots return it
as is. `enc` is never indexed for search, and `search` skips encrypted
channels altogether. `delete` clears `enc` with the body (and in the
`msg.new` event, §6).

Server rules (honest case) for **edit** with `enc`, in this order: `body`
empty (`bad_request`), `len(enc)` ≤ 64 KiB + 1 KiB (`too_large`), framing
parses (`bad_request`); the message exists, isn't deleted and the caller is
a member (`not_found`); the caller is its author (`forbidden`); the channel
is encrypted and the message has `enc` (`bad_request`; a plaintext edit
there is `bad_request` "upgrade tc"); `enc` equal to the stored `edit_enc`
→ ok `{seq: 0}` (a retry, found before any epoch check); then the send
rules from `enc.epoch` on (`stale_epoch` for another epoch or a stale
bundle, `eh`, signer = an active device of the caller, signature). The
server stores it as `Message.edit_enc` next to the original `enc`, sets
`edited`, emits `msg.edit {msg, body: "", edited, enc}` and scrubs the
previous edit's `enc` from the log (§6). It stores the latest edit it
received; it can't read `v`, so clients order
edits.

**delete** with `enc`: only the author may sign (`forbidden` for anyone
else, e.g. an admin, who deletes without `enc`); then `len(enc)` ≤ 397 bytes, one padding block (`too_large`),
framing (`bad_request`), the message has `enc` and `enc` names its `epoch`
and `eh` (`bad_request`), signer = an active device of the caller with a
valid signature (`bad_request`). Stored as `Message.del_enc`; `msg.delete`
carries it; `enc` and `edit_enc` are cleared.

**react/unreact** in an encrypted channel: `emoji` must be a tag (`~` and 16
base64url characters) and `enc` present (else `bad_request` "upgrade tc");
`enc` in a plaintext channel is `bad_request`; then the delete's `enc` checks
(message's epoch and `eh`, caller's active device, signature). Set semantics
and the caps (32 distinct tags per message, 10 per user) apply to tags. A
reaction's `enc` is stored with it (`Message.renc`) and carried by
`react.add`/`react.remove`. The server can check none of the contents.

### 13.6 Events

Implemented: `device.new`, `device.revoke`, `key.endorse` (§13.2), and:

| event kind | chan | data | visible to |
|---|---|---|---|
| `key.epoch` | the channel | `{bundle: Signed}` | `e2e1` sessions of users who are members at its seq (§6): after `chan.join` the joiner sees it, after `chan.leave` the leaver doesn't — identically live and on replay |
| `key.share` | the channel | the `key.share` args (actor = the sharer) | same as `key.epoch` |

A `key.epoch` committed with a membership change (§13.5) directly follows
its `chan.join` / `chan.leave` (and `chan.encrypt`'s `chan.update`). A
client removed by someone else (`chan.leave` about it, actor ≠ itself) may
keep the channel and the history it had; it gets nothing newer.

Snapshot (§6) adds `keys: [{bundle: Signed, seq: u64}]` for `e2e1` sessions: the current
bundle of every encrypted channel the user is a member of, with the seq of its
`key.epoch` event (channels at epoch 0 have none), possibly over several parts.
`msg.new` (and snapshot messages) carry `Message.enc` (and `edit_enc`,
`del_enc`, `renc`) in encrypted channels (§13.4); `msg.edit`, `msg.delete`
and `react.*` carry the op's `enc` (§13.5).

### 13.7 Key requests

A device that has no K for an epoch it verified (no box for it, a box that
doesn't open, or `kc` doesn't match) asks the channel's members:

```
Ephemeral key.need = {kind: "key.need", chan, epoch: u32, dev: bin16}   // + user, set by the server
```

Clients send at most one per channel per 30 s. The server (honest case)
relays it to the `e2e1` sessions of the channel's current members, the
sender's other sessions included but not the sending one, and silently
drops it unless the session sent no `key.need` for the channel in the last
30 s (checked first, before any database lookup: a dropped `key.need` still
counts), the sender has `e2e1`, `dev` is an active device of the sender,
the channel is encrypted, `1 ≤ epoch ≤` its current epoch and the sender is
a member.

A member that holds K for `epoch` answers only if `dev` is a device it
verified (§13.2), not revoked, of the `key.need`'s `user`, and that user is
both a current member of the channel (as the client knows it) and in the
roster of that epoch's bundle (never seal K to a non-member, nor to a former
member asking for an epoch they once belonged to). It
answers at most once per (chan, epoch, dev) per 30 s, with
**key.share** `{chan, epoch, dev, eph, ct}`:

```
eph = fresh X25519 key per share
ss  = X25519(eph_priv, d.x25519);  bk = HKDF-SHA256(ss, salt = eph || d.x25519, info "tc-share-v1")
ct  = XChaCha20-Poly1305(bk, nonce 0^24, K, AD = "tc-share-v1" || server_id || chan || epoch || d.dev)
```

Anyone can build a share, so the recipient accepts K only if it matches
the `kc` of the epoch's verified bundle; a share for an epoch it hasn't
verified yet is kept until it has. Clients bound what they keep: only
shares to their own device from a current member, at most one per
(chan, epoch, device, sharer) (the newest event wins), and a global cap that
evicts the oldest share of whichever sharer holds the most, so junk from
one sharer never displaces another's legitimate share. Server rules (write op, rate limited):
`dev`, `eph`, `ct` of the right sizes and `epoch ≥ 1` (else `bad_request`);
channel exists (`not_found`); caller is a member (`forbidden`); channel is
encrypted and `epoch ≤` its current epoch (`bad_request`); `dev` is a
registered device (`not_found`), not revoked, of a current member
(`bad_request`). It appends a `key.share` event (§13.6).

### 13.8 Errors & limits

- `stale_epoch` (RES error code): the bundle doesn't build on the channel's
  current epoch, roster or devices; for `send`, the `enc` isn't for the
  channel's current epoch or that epoch's bundle is stale (§13.5); for
  `chan.add`/`chan.remove`/`chan.encrypt`, the bundle's roster isn't the
  members after the change, someone rotated first, or a member's devices
  changed meanwhile (the change isn't applied either). Nothing was stored. Retryable after catching up: a
  sender re-encrypts with the same nonces (§13.4); a membership change
  rebuilds its bundle.
- Limits: `enc` ≤ 64 KiB + 1 KiB (Plain ≤ the padded capacity), a delete's or reaction's `enc` ≤ 397 bytes (one padding block); EpochBundle `len(b) + len(sig)` ≤ 16 KiB and ≤ 128 boxes;
  `key.fetch` ≤ 256 epochs per call; ≤ 1 `key.rotate` per channel per user
  per 10 s and ≤ 1 per channel per 2 s, both waived when the roster or its
  active devices changed since the current epoch (§13.3; plus the §9 write bucket).
  Signed device objects ≤ 4 KiB (§13.2).
- Client-side bounds (what a server can make a client store or compute):
  ≤ 16 pending key changes per user (least recently seen dropped); a cert
  that fails verification is remembered by hash and not checked again;
  device verification triggered by `key.need` for an unknown device runs at
  most once per 10 s; unverified bundles and shares are kept only for
  channels cached as encrypted with the client as a member, only for epochs
  ≤ verified head + 64, and under per-channel and global caps. An unverified
  bundle never changes the cached `Channel.epoch` (only the server's
  Channel object or a verified bundle does).

## 14. Voice (cap `voice1`)

Design, rationale and threat model: `docs/VOICE.md`. Everything here exists only in sessions
whose effective caps include `voice1`: without it the server answers the ops with `unknown_op`,
sends no `huddle` ephemerals and drops the session's datagrams. Clients advertise `voice1`
whether or not their build can play audio (rosters are useful on their own).

### 14.1 Ops

| op | args | data |
|---|---|---|
| `huddle.join` | `{chan, dev?: bin16, stream?: bin16}` | `{src: u32}` |
| `huddle.leave` | `{}` | `{}` |

- **huddle.join** joins the channel's huddle, creating it if empty. Checks, in order: the
  session isn't passive (`forbidden`, §4.3); the session can carry voice: QUIC with datagrams
  negotiated, or `voice_tcp` in effect (§14.4) (else `bad_request`, "voice needs UDP"); the channel
  exists (`not_found`); the caller is a current member (`forbidden`). In an encrypted channel
  `dev` and `stream` are required (`bad_request`) and `dev` must be a registered, non-revoked
  device of the caller (`forbidden`); elsewhere both are ignored and not relayed. Joining
  ends the caller's previous participation, if any, from any session of theirs (so a user is in
  at most one huddle); rejoining the same huddle gives a new `src`. At most 16 participants per
  huddle and 1024 huddles per server (`conflict`). `src` is non-zero and never reused while the
  server runs (once the u32 space is spent, joins fail with `conflict` until a restart).
- **huddle.leave** ends this session's participation; not being in a huddle is ok (no-op).
- The server queues the `huddle` roster containing the new `src` before the RES. Clients should
  still wait briefly (≤ 1 s) for a roster with their `src` before concluding they were dropped
  while joining.
- `huddle.join` counts as a write op for rate limits (§9). `huddle.leave` is exempt: refusing a
  cleanup would leave a listener the client no longer plays to.
- A participation also ends when its session closes or has sent no frame for 10 s (§9
  keepalive; the user, still a member, gets the roster without their `src`, which clients treat
  as being dropped); when the user stops being a member of the
  channel (`chan.leave`, `chan.remove`) or is disabled; when its `dev` is revoked
  (`device.revoke`); and when the channel becomes encrypted (`chan.encrypt`: everyone rejoins
  with device keys). This happens in the same critical section that applies the event, and
  datagrams already queued for an ended participation are discarded, so none is relayed to or
  from it afterwards.

### 14.2 Ephemeral `huddle`

```
EPHEMERAL {kind: "huddle", chan: u64, parts: [Part]}     S→C only
Part = {user: u64, src: u32, dev?: bin16, stream?: bin16, live?: bool, watch?: bool}   (live, watch: §14.5)
```

The full roster of `chan`'s huddle, in join order; `parts` absent or empty = the huddle ended
(servers omit the key). Sent, only to sessions with `voice1`:
- after every change, to every session of the channel's current members;
- to the sessions of a user whose participation just ended and who is no longer a member: an
  **empty** roster (they learn they're out, not who is still talking);
- to a user who joins the channel (`chan.join`) while a huddle runs, right after that event;
- after `sync`'s RES, one per live huddle in channels the user is a member of.

`dev`/`stream` are present exactly in encrypted channels. C→S `huddle` ephemerals are ignored.

The server queues the post-sync rosters before it reads the client's next frame, and answers a
PING in order, so a client that sends a PING right after `sync`'s RES gets its PONG after every
roster the sync brought: clients use this to tell "already running" (baseline, no ring) from
"just started" (§14 notifications are client-side; no new fields).

### 14.3 Datagrams

Voice travels in QUIC datagrams (RFC 9221) on the session's QUIC connection; both peers enable
datagram support. A session without datagrams (TLS over TCP) carries the same bytes in VOICE
frames instead (§14.4).
Byte layout (integers big-endian):

```
off len field
0   1   kind   0x01 = audio (plaintext Opus), 0x02 = encrypted audio
1   1   flags  bit 0 = last frame of a talk spurt; other bits 0 on send, ignored on receive
2   4   src    the sender's src (huddle.join)
6   4   seq    per participation, 0, 1, 2, … (one per 20 ms frame)
--- kind 0x01:
10  n   opus   one Opus packet (n ≥ 1)
--- kind 0x02:
10  4   epoch  the channel epoch whose K keys this frame
14  4   ts     sender's Unix time, seconds
18  n   ct     ChaCha20-Poly1305 ciphertext of one Opus packet, tag included (n ≥ 17)
```

- Total size ≤ 512 bytes; Opus packets are 20 ms, 48 kHz, mono.
- Kinds 0x03 and 0x04 are a shared pane's chunks (cap `watch1`, §14.5): relayed by its rules, never
  to an audio decoder. Other `kind` values are reserved: servers drop them, receivers ignore them.
- **Server relay**, per datagram from a session: drop it unless the session is in a huddle,
  the header parses, `src` is the session's own, the kind is 0x02 in an encrypted channel and
  0x01 otherwise, the size is within limits and the session's token bucket (burst 100, refill
  60/s) has a token. Otherwise forward the **unchanged bytes** to every other participant of
  that huddle (never back to the sender), as a datagram to a QUIC session and as a VOICE frame
  to a `voice_tcp` session (§14.4), so QUIC and TCP participants hear each other. Per receiving
  session at most 64 datagrams wait to be sent; more are dropped, as are queued ones whose
  participation has ended. The server never parses past byte 10.
- **Encrypted frames** (kind 0x02), with `K` the channel's epoch key for `epoch` (§13.3),
  `dev` and `stream` from the sender's `Part`:

  ```
  vk    = HKDF-SHA256(K, salt = none, info "tc-voice-v1" || server_id || u64be(chan) || u32be(epoch))
  sk    = HKDF-SHA256(vk, salt = none, info "tc-voice-send-v1" || dev || stream)
  nonce = 0x00000000 || u64be(seq)
  ct    = ChaCha20-Poly1305-Seal(sk, nonce, opus, AD = datagram[0:18])
  ```

  **Whether a huddle is encrypted is the client's trust state's call** (§13 "Server identity
  and downgrade"), never the server's `Channel.e2e` alone: a client sends kind 0x01 only in a
  channel it has never known as encrypted and that isn't in alarm, and joins an encrypted one
  only while it holds the current key (else it refuses: "voice waits for the channel's keys").
  A participation whose channel changes encryption state ends.

  **Senders** seal under the newest verified epoch, and only while it is fresh by §13.4's
  sending rule (its roster is who they'd seal to now, no device revoked since may hold its K, no
  rotation owed for their own revoke); clients check this about once a second, so a stale epoch
  may still be used for ~1 s. When it isn't fresh, they stop sending, rotate as a text send
  would (§13.4), and resume under the new epoch. A short silence during a rotation is expected.

  **Receivers** MUST drop a frame unless: its kind matches the channel (no plaintext in
  encrypted channels); `src` is in the roster; for kind 0x02: `epoch` is the newest epoch the
  receiver verified, or the one before it but only within 10 s of the receiver seeing the head
  move to the newer one (never on first sight, e.g. at join); every user in that epoch's roster
  is still a live member and no device revoked since may hold its K (frame keys are
  group-symmetric, so anyone holding K could speak as any member); the sender's user is in that
  epoch's roster **and** a current member; `dev` is a verified, non-revoked device of that user;
  the AEAD opens; then `|ts − now| ≤ 60 s` (checked after opening); `seq` passes a 64-frame
  sliding replay window kept per `src` for the receiver's whole participation (roster changes
  don't reset it). The window advances only on frames that open.

### 14.4 Voice on the frame stream (cap `voice_tcp`)

When UDP is blocked the client falls back to TLS over TCP (§2) and has no datagrams. With cap
`voice_tcp` in effect (both HELLO and WELCOME list it, and `voice1` is in effect too: `voice_tcp`
without `voice1` is not in effect; servers advertise it unconditionally) voice uses VOICE frames
on the session's stream whenever the session has **no datagrams negotiated**, whatever the
transport (in practice TLS over TCP):

```
VOICE (0x40) payload = one datagram, byte for byte as in §14.3 (≤ 512 bytes)
```

- **Only on a session without datagrams.** A server relays VOICE frames only from a session
  that negotiated `voice_tcp` and has no datagram support; it ignores them from any other
  session (QUIC sessions use datagrams). Relay rules are exactly §14.3's (participation, own
  `src`, kind, size, the same token bucket); the bytes are forwarded unchanged, so encryption
  (§14.3) is the same end to end: the stream is only a carrier.
- **Fan-out.** To a QUIC participant the server sends a datagram, to a stream participant a
  VOICE frame: mixed huddles just work.
- **Late, not lost.** TCP can't drop late audio, so every hop bounds it instead, and drops:
  - Server, per stream session: at most 8 VOICE frames wait (the oldest are dropped first),
    none is written more than 150 ms after it was queued, and none is queued while 64 KiB or more
    of other output waits or a write has been blocked for 100 ms (full socket). Queued chat and
    other frames are always written before queued voice. (Implementation advice, not wire
    contract: tc sets `TCP_NOTSENT_LOWAT` = 8 KiB on TCP sockets, both ends, so a slow link
    backs up into this queue rather than the kernel's, and both ends skip a voice frame while the
    socket already holds more than a few KiB unsent: `TCP_INFO` notsent bytes on Linux, `SO_NWRITE`
    on macOS, which ignores the low-water mark for writes.) A stream-voice session whose write (of
    any frame) has been blocked for 10 s, the socket not draining between two 5 s checks, is
    closed as `slow_consumer`: voice isn't counted in the 8 MiB cap (§9). These 8 frames are a second stage after the 64-datagram
    relay queue of §14.3, which applies to stream receivers too.
  - Client: a VOICE frame that would wait for the stream (another write in progress) is
    dropped; at most 4 frames wait for the sender, none longer than 60 ms. Clients ignore
    VOICE frames larger than 512 bytes or on a session where `voice_tcp` isn't in effect.
  - Receivers' jitter buffers drop frames beyond their target + 80 ms instead of playing them
    late (docs/VOICE.md "Jitter buffer").
- VOICE frames count as frames received for liveness (§9); they are not REQs (no rate limit
  but the datagram bucket, no RES).
- Clients without `voice_tcp`, or talking to a server without it, behave as before: no voice on
  TCP, `huddle.join` → `bad_request` "voice needs UDP". Old peers skip frame type 0x40 (§3).

### 14.5 Pane sharing (cap `watch1`)

While in a huddle, one participant may stream a terminal pane, read-only, to the participants who
ask to watch it (design: docs/VOICE.md "Pane sharing"). Everything here exists only in sessions
whose effective caps include `watch1` **and** `voice1` (`watch1` without `voice1` is not in
effect): without it the server answers the ops with `unknown_op` and never relays screen kinds to
or from the session. Servers advertise it unconditionally; clients advertise it whether or not
they can capture a pane (anyone can watch).

| op | args | data |
|---|---|---|
| `huddle.share` | `{on: bool}` | `{}` |
| `huddle.watch` | `{on: bool}` | `{}` |

- **huddle.share** `on` makes this session's participation the huddle's **live** one (the
  streamer); `false` ends that. At most one per huddle: `on` while another participant is live →
  `conflict`. Not in a huddle: `on` → `bad_request`, `false` → ok (no-op). Already in the asked
  state → ok, nothing changes.
- **huddle.watch** `on` asks for the live participant's screen datagrams (it may come before
  anyone is live, and stays across streams until `false` or the participation ends). Not in a
  huddle: `on` → `bad_request`, `false` → ok.
- Both with `on: true` count as write ops for rate limits (§9); with `false` they never do, so
  stopping a stream or a view is never refused.
- Both end with the participation (§14.1: leave, disconnect, membership, revoke, liveness).
- A change sends the huddle roster (§14.2) as any roster change does. `Part` gains two optional
  flags, omitted when false:

  ```
  Part = {user, src, dev?, stream?, live?: bool, watch?: bool}
  ```

  `live`: the participant is streaming; `watch`: it asked to watch. Streamers use `watch` to send
  a keyframe as soon as someone new watches; viewers use `live` to know who streams and under
  which `src`. Clients without `watch1` ignore both fields (§3).

**Screen datagrams.** Kinds 0x03 (plaintext channel) and 0x04 (encrypted channel) use §14.3's
header byte for byte (`flags` 0 on send, ignored on receive; `seq` its own counter per
participation, 0, 1, 2, …, separate from audio's; for 0x04 `epoch` and `ts` as in §14.3). They
travel exactly like voice: QUIC datagrams, or VOICE frames (§14.4) on a session without datagrams,
≤ 512 bytes. The payload (plaintext for 0x03, the AEAD plaintext for 0x04) is one **chunk**:

```
off len field
0   4   update   update id: increases for the sender's whole participation (never reset when a
                 stream stops and starts again); a resend of an update gets a new one
4   1   index    0 … count−1
5   1   count    1 … 255: chunks in this update
6   n   data     1–472 bytes; every chunk but the last carries exactly 472
```

- **Server relay**, per screen datagram: drop it unless the sender's session has `watch1`, is in
  a huddle and is that huddle's **live** participant, the header parses, `src` is its own, the
  kind is 0x04 in an encrypted channel and 0x03 otherwise, the size is within limits and the
  session's **screen** token bucket (burst 96, refill 48/s; apart from the voice bucket) has a
  token. Otherwise forward the unchanged bytes to every other participant that asked to watch
  (only those), never back to the sender. Per receiving session at most 128 screen datagrams wait
  (apart from voice's 64), more are dropped; queued ones are discarded when the stream stops, the
  viewer stops watching or either participation ends. On a stream session at most 64 wait, each
  for at most 2 s, written after chat and after voice, and none is queued while 64 KiB or more of
  other output waits or a write has been blocked 100 ms (§14.4's rules otherwise). The server
  never parses past byte 10 and stores nothing.
- **Encrypted chunks** (0x04) use the huddle's frame keys (§14.3) with a key of their own, so
  their `seq` (the nonce) never meets the audio stream's:

  ```
  ssk   = HKDF-SHA256(vk, salt = none, info "tc-screen-send-v1" || dev || stream)
  nonce = 0x00000000 || u64be(seq)
  ct    = ChaCha20-Poly1305-Seal(ssk, nonce, chunk, AD = datagram[0:18])
  ```

  Senders seal under the newest verified, fresh epoch exactly as for audio (§14.3: stop while it
  isn't, rotate, resume). Receivers apply every §14.3 receiver rule (kind matches the channel,
  so no plaintext chunk in an encrypted channel; epoch window; roster and membership; verified,
  unrevoked `dev`; AEAD; `|ts − now| ≤ 60 s`; a 64-entry replay window per `src`, kept apart
  from that `src`'s audio window, since the two `seq`s are independent, and kept for the whole
  participation: not reset when a stream restarts or a view reopens) and also drop
  chunks whose `src` isn't the roster's `live` participant they watch.
- **Updates.** Reassembled chunks form one update: a raw DEFLATE (RFC 1951) stream of at most
  255 × 472 bytes, inflating to at most 2 MiB:

  ```
  u8  version (1)   u8 type (1 keyframe, 2 diff)   u32 key id   u32 diff number (0 in a keyframe)
  u16 cols (1–400)  u16 rows (1–200)   u8 label length (≤ 64)   label (UTF-8)
  u16 span count (≤ rows)   spans, rows strictly increasing
  span = u16 row | u16 x | u16 cells (1 … cols − x) | u16 run count (≤ cells) | runs
  run  = u8 attr | u24 fg if attr & 0x20 | u24 bg if attr & 0x40 | u16 text length | text (UTF-8)
  attr bits: 0x01 bold, 0x02 faint, 0x04 italic, 0x08 underline, 0x10 reverse, 0x20 fg set,
             0x40 bg set (0x80 must be 0)
  ```

  A keyframe is the whole grid (rows it omits are blank) and starts key id `k`; key ids, like
  update ids and `seq`, keep increasing for the sender's whole participation, across streams.
  Diffs of a keyframe are numbered from 1. An update with bytes after its last span, an unknown
  `version` or any field out of range is malformed; a new update format therefore needs a new cap
  (`watch2`), not just a version byte. A run's text is at most 32 bytes per cell of its span (senders replace a longer grapheme with U+FFFD).
  A diff `n` of key `k` lists, per row that differs from keyframe `k`, the cells from the
  first to the last difference, never splitting a wide character; diffs are cumulative
  against their keyframe, never chained, so a lost diff costs nothing once a later one arrives.
  A run's text is laid out from the span's `x` for the cells it fills (grapheme widths as a
  terminal measures them), cut at the span's end; cells no text reaches are blank. Receivers
  apply a keyframe newer than the newest one they applied from that `src` (also after its stream
  restarts), and a diff only for their keyframe with a
  number above the last one applied; anything else is ignored, and a malformed update dropped.
  **Every cell's text is untrusted**: receivers sanitize it (§10) before laying it out, so no
  escape sequence or control character can reach a terminal; senders do too.
- **Pacing (sender's choice, not wire contract):** tc captures at most 10 times a second while
  the pane changes, backing off to once a second when it doesn't, sends nothing while nobody
  watches, a keyframe when someone starts watching, the current state again 1 s after the last
  change and every 5 s after; at most 40 chunks a second (burst 80).
- Sharing a pane is read-only: there is no op or datagram that sends input to the streamer.

## 15. Personal agents (cap `agent1`)

A user may run one **agent**: a device on their own account with its own handle (`@rocky`),
driven by a program on the owner's machine. Everything here exists only in sessions where both
sides advertise `agent1`. Older clients see no agents: an agent's messages show there as its
owner's, like any message of the owner's.

### 15.1 Agent sessions and keys

An agent logs in with **its own SSH key**. The owner's session registers it with
`agent.key {pubkey, proof}` (§15.2; the agent's current key replaces any earlier one; `agent.retire` deletes
it). Such an **agent key** is never its owner: any HELLO signed by it (with cap `agent1`; else
`BYE protocol_error`) is a session of the owner's current agent, whatever `HELLO.agent` says;
`BYE auth_failed` once the agent is retired. A client that didn't ask for an agent session MUST
refuse a WELCOME carrying `agent`.

For migration, `HELLO {…, agent: "<handle>"}` signed by one of the owner's own keys also opens an
agent session, but only while the agent has no key of its own. `handle` may be the agent's
current handle or any it had before (a rename made while the agent was offline); otherwise
`BYE auth_failed`. In every case `WELCOME.agent` is the `Agent` with its **current** handle; a
client that asked for an agent session MUST refuse a WELCOME without `agent` (an older server
would log it in as the owner), and adopts the handle WELCOME names.

**Devices.** The agent registers its own e2e device (§13.2) with a cert signed by its agent key
and, as `endorse`, an **AgentEndorse** signed by one of the owner's own keys:

```
AgentEndorse b = {v: 1, server_id: bin16, user: u64, agent_ssh: bin, time: i64}   context "tc-agent-endorse-v1\0"
```

The server checks it like a KeyEndorse (§13.2) and stores it with the device. Clients pin an
endorsed agent key as an **agent key** of the user, not as one of the user's keys: devices
certified by it are the agent's devices, verified without a key-change warning; an agent key
never endorses keys or signs revokes, an agent's device never signs a device revoke for its
owner, a key some AgentEndorse names is never a user's first (TOFU) key, and /verify never turns
an agent key into a verified key of the user. A KeyEndorse of a key that some AgentEndorse names
is ignored, whichever the server sends first; a key that a KeyEndorse already pinned as the
user's (the AgentEndorse withheld until then) becomes an agent key once a valid AgentEndorse
for it arrives. The owner's client that sets the agent up keeps the AgentEndorse it signs
itself, and `key.endorse` is never signed for a key an AgentEndorse of the user's names. Older
clients don't know AgentEndorse and show the agent's key as a key change of its owner.

An agent session is the owner (`user` is the owner's id) with these differences:
- it never counts toward the owner's presence (no `presence` changes; its `typing` and `presence`
  ephemerals are dropped); `agent.presence` (§15.5) says whether it is connected;
- it has its own rate buckets (same sizes as §9), so a busy agent never slows its owner;
- it holds none of the owner's admin powers;
- it can't join huddles (no `voice1` rosters reach it);
- `read` is accepted and ignored (read markers are the owner's);
- `edit` and `delete` only of messages an agent sent (`Message.agent` set), never its owner's;
- refused with `forbidden`: `react`, `unreact`, `pin`, `unpin` (the owner's reactions are its
  approvals, and an agent's would look like the owner's tap), `remind.*`, `agent.register`,
  `agent.retire`, `agent.key`, `agent.dm`, changing `agent.access` (it may read its own list with
  an empty `agent.access`), `invite.*`, `user.disable`, `user.update`, `group.set`, `hook.*`,
  `device.revoke`, `key.endorse`, `chan.create`, `chan.join`, `chan.leave`, `chan.add`, `chan.remove`,
  `chan.topic`, `chan.encrypt`, `dm.open`, `huddle.join`;
- `agent.update` is allowed (it renames itself when its owner asks it to, §15.2);
- `key.rotate` stays allowed in the channels it may read, so its sends can re-key like any member
  device's (§13.4 "Sending").

Clients reject, as defence in depth, encrypted reactions signed by an agent's device and
encrypted edits or deletes an agent's device signed for a message that isn't an agent's.

### 15.2 Ops

| op | args | result | notes |
|---|---|---|---|
| `agent.register` | `{handle, icon?}` | `{agent: Agent}` | owner sessions; one active agent per user (`conflict`); `handle` a §9 name, not `me` or `*-bot`, unique across user names, group names and every handle any other user's agent ever had, and the handles of retired agents (`conflict`) |
| `agent.update` | `{handle?, icon?, clear_icon?: bool}` | `{agent: Agent}` | caller's active agent (`not_found`); absent = unchanged, `clear_icon` removes the icon; from the owner's sessions or the agent's own; the handle may change 5 times per 24 h (`rate_limited`) |
| `agent.retire` | `{}` | `{agent: Agent}` | owner sessions; closes its sessions (BYE `revoked`), deletes its key and empties the access list (a new agent starts from nothing); the handle stays taken |
| `agents.list` | `{}` | `{agents: [Agent]}` | retired ones included; `online` filled in |
| `agent.access` | `{add?: [u64], remove?: [u64], temp?: [u64]}` | `{chans: [u64], expires?: {u64: i64}}` | owner sessions; the agent access list (§15.4) after the change: `add` grants until removed, `temp` for 7 days (a lasting grant stays lasting), `expires` gives each temporary grant's end; `{}` reads it |
| `agent.key` | `{pubkey: bin, proof: bin}` | `{}` | owner sessions with an active agent; the agent's own SSH key (§15.1); closes agent sessions logged in otherwise. Errors, checked in this order: agent session → `forbidden`; `pubkey` not an accepted SSH key, or `proof` (below) missing or not verifying → `bad_request`; no active agent → `not_found`; the key registered to anyone already → `conflict` (re-registering the agent's current key is ok `{}`) |
| `agent.dm` | `{}` | `{chan: Channel}` | the owner's agent DM, created on the first call (`not_found` without an active agent); encrypted when the caller has `e2e1` |

```
Agent = {handle, icon?: str, owner: u64, online?: bool, created: i64, retired?: i64}
```

`agent.key`'s `proof` is an SSH signature (§4 algorithm rules) by `pubkey` itself over
`"tc-agent-key-v1\0" || server_id (16 bytes) || owner (the caller's user id, u64 big-endian) ||
pubkey (wire)`: only the key's holder can register it (public keys are public, e.g.
`github.com/<user>.keys`, and a key registered as someone's agent key could never join as
itself). The agent key is local to the owner's machine (`tc agent login` makes it), so the
client signs with it directly. Servers that require `proof` advertise cap `agent_key_proof`
(server-advertised only); a client checks it before `agent.key` and, without it, tells the user
to update the server. Clients from before `proof` existed (v0.6.2 and older) send none and get
`bad_request` whose message says to run `tc update`; agents set up earlier keep working. This is
a deliberate break of the additive-only rule (§11).

`icon` is one short line (≤ 32 B; an emoji or a tc Symbols glyph). Events: `agent.update` (data
`Agent`, never with `online`) on register, update and retire, to every `agent1` session;
`agent.access` (data as the op's result) to the owner's `agent1` sessions. Leaving or being
removed from a channel ends the agent's grant for it. Both replay through sync. `Snapshot.agents` and
`UsersRes.agents` (to `agent1` sessions) carry every agent. Agent names share the `@` namespace
with users and groups: `user.new` and `group.set` refuse a name an agent has or had. A renamed
agent's old handles stay reserved to its owner (it may take them back), so old messages and
`@old` mentions never point at someone else; `Message.agent` keeps the handle it was sent under,
and clients resolve it through the author's agent.

### 15.3 Messages

`Message.agent` (omitted for people) is the handle of the agent session that sent it, set by the
server from the session (its current handle) and stored with the message. In encrypted channels
the agent device also signs it inside Plain (`{t: "msg", …, agent?: str}`). Attribution only
ever leans toward the agent: clients treat a message as the agent's when the signed Plain names
an agent (its value wins), when the server alone says so, or when an agent's device signed it
(then under the agent's current handle). A message from an agent is never its owner's ask,
approval or own words; it counts as unread and notifies the owner like anyone else's. Older
clients show agent messages as the owner's.

`Message.via` (omitted when empty; ≤ 16 B, a §9 name) says what posted the message for its
author: `"mcp"` marks an outside Claude session posting as its user through `tc mcp`. It is the
sender's claim, not the server's: `send {…, via?}` sets it (kept only from `agent1` sessions;
`bad_request` if malformed) and the server stores and relays it. In encrypted channels the
sender also signs it in Plain (`{…, via?: str}`) and clients use only the signed one.

### 15.4 What an agent session sees

Channel objects (snapshot `chans`, `chan.*` events, `key.epoch` events and snapshot `keys`) reach
an agent session as they reach its owner. Message content — `msg.*`, `react.*` and `pin.*` events, snapshot `msgs`,
`history`, `search` (which must name a channel), `pins.list`, `send`, `edit`, `delete` — and
channel key material — `key.share` events, `key.fetch`, `key.share` — only for its **agent DM** and the channels in its owner's **access list**; elsewhere
events are skipped and requests answer `forbidden`. Channel-scoped ephemerals follow the same
rule (`key.need` from or to an agent session included). (Epoch bundles still box K to every
member device, the agent's included, so the agent's device can open the current key of
every encrypted channel its owner is in: docs/E2E.md "Agents".)

An agent session may have **one** active device: `device.register` from an agent session while
an agent device of its owner is still active → `conflict` (the owner revokes it first). When
the owner gives the agent a new key or retires it, the owner's client revokes the agent's old
devices (signed with the owner's key; the server can't sign a revoke). The access list is only the owner's to change (channels the owner can read, not agent
DMs, at most 256).

**Calls.** The server can't read encrypted text, so mentions grant access client-side: an
owner's (non-agent) client that sees a verified message from the last 24 h that @mentions its
agent's handle, in a channel not on the list, grants that channel with `agent.access {temp}`
(7 days). Only people's messages call: never a bot's or an agent's. In public channels anyone's
call grants; in private channels and DMs only the owner's own. The agent's client, on
`agent.access` adding a channel, fetches its history and treats recent messages that mention its
handle as calls. So an agent can be called only where its owner is a member.

**Agent DM.** Channel kind `agent_dm`: one per owner, the owner its sole member, so only the
owner's sessions (person and agent devices) can read or post; no adds, joins, leaves, topics or
webhooks. It has no name (the server keeps a unique internal one so older releases' channel-name
index still builds on a rolled-back database). Older clients list it as a channel of unknown
kind. Retiring an agent keeps the DM and its history; a new agent of the same owner uses it.

### 15.5 Ephemerals

```
EPHEMERAL {kind: "agent", chan, thread?: u64, user, agent, state, status?: str, text?: str, enc?: bin}
EPHEMERAL {kind: "agent.presence", user, state: "online"|"offline"}     S→C only
```

`agent` is an agent's live status in a thread (`thread` 0 = top level): `state` one of `thinking,
working, streaming, done, asleep, error`, `status` a line (≤ 128 B), `text` the reply streamed
so far, never stored. C→S only from agent sessions, in channels its owner is a member of and it
may read (§15.4), at most 4/s per session (beyond: dropped); the server sets `user` (the owner)
and `agent` (the current handle) and relays it to the `agent1` sessions of the channel's members
that may read it. Clients also drop an agent's statuses when it goes offline, is retired or is
renamed. In an encrypted channel `text` must be absent and `enc` carries the preview:
an enc (§13.4) sealed under the channel's current epoch over Plain
`{t: "agent", ts, body, agent, thread?}`. Receivers open it like a message (verified device of
`user`, in the epoch's roster), check `agent` and `thread` match the ephemeral and `ts` is within
5 minutes, and never show plaintext `text` in an encrypted channel. Clients drop a status after
90 s without a refresh (`done` and `error` after 5 s).

`agent.presence` goes to every `agent1` session when a user's first agent session connects or
the last one goes, and after `sync` for each agent online.

### 15.6 Limits

`icon` ≤ 32 B · `text` ≤ 16 KiB · `enc` ≤ 17 KiB · access list ≤ 256 channels · `status` ≤ 128 B ·
`agent` ephemerals ≤ 4/s per session · 1 active agent device (it counts toward the owner's 8).

## 16. Files and images (cap `blob1`)

Server-advertised (§3): a server that stores files lists `blob1` in WELCOME and says how large
a file may be in `WELCOME.max_upload` (plaintext bytes; the operator's `--max-upload`, default
25 MiB). Clients don't send it in HELLO. A file is uploaded as a **blob** (opaque bytes the
client sealed, §16.3) tied to one channel, then attached to one message; the message carries
what it takes to read it. Deleting the message deletes the blob.

### 16.1 Ops

| op | args | data |
|---|---|---|
| `blob.put` | `{blob: bin16, chan: u64, size: u64, off: u64, data: bin}` | `{have: u64}` |
| `blob.get` | `{blob: bin16, off: u64, len?: u32}` | `{size: u64, data: bin}` |

**blob.put** uploads part of one of the caller's blobs. `blob` is an id the client picks (16
random bytes), `size` the blob's total size, `data` ≤ 256 KiB (`too_large`). `size` must be what
a file of at most `max_upload` bytes seals to (§16.3; a larger one → `too_large`, one no file
seals to → `bad_request`), and `off + len(data) > size` → `bad_request`. Every put requires the
caller to be a current member of `chan` (`forbidden`; a member removed mid-upload can't finish).
The first put of an unknown id creates the blob: `off` must be 0 (else `not_found`, e.g. a resumed
upload the server collected meanwhile — start again); the caller may hold at most 20 blobs not
attached yet, together at most 10 × the sealed size of `max_upload` (`conflict`); the caller's
blobs, attached or not, must fit the per-user quota (`--user-quota`, default 1 GiB; `too_large`),
and all blobs together the server's (`--blob-quota`, default 10 GiB; `too_large`). Quotas count
each blob as at least 4096 bytes. A put of a known id must come from its uploader (else
`not_found`) with the same `chan` and `size` (`conflict`). `data` is written only when `off`
equals how far the blob got; either way the result's `have` is how far the blob is now, so a
client resumes after a reconnect by sending a put without data and continuing from `have`, and a
retried chunk whose RES was lost writes nothing twice. A server that lost the end of a blob in a
crash reports the shorter `have`. Puts of an attached blob change nothing.

**blob.get** reads up to `len` bytes (default and at most 256 KiB) of a blob from `off`. The
blob must be complete and attached to a message that isn't deleted, in a public channel or one
the caller is currently a member of (like `history`); anything else — unknown, pending, deleted,
another private channel's — is `not_found`. `off > size` → `bad_request`; `off = size` gives
empty `data`. `size` is the blob's size.

Agent sessions (§15) can't use either op (`forbidden`). Neither op is a write op for the shared
bucket (§9); transfers have their own per-user buckets (§16.4, `rate_limited`, checked before
anything else). Clients wait and retry a `rate_limited` or `internal` chunk.

### 16.2 Attaching

`send` takes `files: [File]` (≤ 10, each blob once; `bad_request`):

```
File = {blob: bin16, name?: str, size?: u64, mime?: str, key?: bin32, hash?: bin32,
        thumb?: bin, w?: u32, h?: u32}
```

`name` is the file's name (1–255 B, one line, §10 rules, no leading or trailing space; clients
send a safe name, §16.5), `size` its plaintext size (absent: 0, an empty file; over
`max_upload` → `too_large`), `mime` its type as the sender sniffed it (a bare `type/subtype`,
both parts non-empty, ≤ 127 B of `[a-z0-9.+_-]` and the one `/`; advisory only), `key` the file
key (§16.3), `hash` SHA-256 of the plaintext, `thumb` a JPEG preview of an image (all of a
message's thumbnails together ≤ 32 KiB, else `too_large`), `w`/`h` the image's size in pixels.
`File` is closed under `blob1`: a field added later needs a new cap (servers store the fields
above and drop others).

- **Plaintext channel:** `Message.files` carries every field; `name`, `mime`, `key` and `hash`
  are required (`bad_request`). The file is still sealed with its key (uniform, and the blob
  store only ever holds ciphertext), but the server can read the key.
- **Encrypted channel (§13):** each `File` in `send` and `Message.files` carries `blob` only
  (anything else → `bad_request`); the full `File`s travel in the sealed, signed Plain:
  `{t: "msg", ts, body, thread_ref?, files?: [File]}` (§13.4), which must still fit `enc`
  (senders drop thumbnails first). The server learns the blob ids, their sizes and which message
  holds them, nothing else.

Inside `send`'s transaction each blob must be the sender's, uploaded for this `chan`, complete
and not attached yet (`bad_request`; a blob the server no longer has at all → `not_found`, and the
client uploads it again); in a plaintext channel its size must be what `size` seals to. Webhook
and agent sends can't attach (`forbidden`). `body` stays required: a client sends a caption or,
without one, `"📎 " + names` so clients without `blob1` show something. Send idempotency (§5)
covers `files` too (same nonce, other files → `conflict`). `edit` never changes files (an
encrypted edit's Plain carries none). Deleting the message deletes its blobs (their rows in the
same transaction as `msg.delete`, their bytes right after; a crash in between leaves bytes
without a row, removed by the hourly sweep), drops `files` from the stored message and scrubs
them from its `msg.new` event; `history`, snapshots and `search` return `files` as stored. Blobs
never attached are collected 24 h after their last `blob.put`.

Receivers accept a message's files only if each has a 16-byte `blob`, 32-byte `key` and `hash`,
a non-empty one-line `name`, a `mime` as above and `size` ≤ 2 GiB, thumbnails within 32 KiB
together, at most 10 files; in an encrypted channel only from a verified Plain whose blob ids
equal `Message.files`' (same order: the server attaches, serves and deletes exactly those), and
an invalid or waiting message shows none. Files that fail are dropped; the text stays.

### 16.3 File encryption

Every file, in every channel, is sealed by its sender with its own random 32-byte key `fk`
(never reused) as a chunked XChaCha20-Poly1305 stream:

```
n       = max(1, ceil(size / 65536))
nonce_i = 0^15 || i (u64 BE) || final (1 for chunk n-1, else 0)
ct_i    = XChaCha20-Poly1305(fk, nonce_i, pt_i, AD = "tc-file-v1")   // pt_i: 65536 B, the last 0..65536 B
blob    = ct_0 || ct_1 || … || ct_{n-1}                               // size + 16·n bytes
```

A receiver fetches the blob, checks `blob.get`'s `size` against `size + 16·n`, opens the chunks
in order and fails on any chunk that doesn't open in its place (a swapped, reordered or altered
chunk), a stream that ends before a chunk marked final or goes on after it (truncation,
extension), more plaintext than `size`, or a SHA-256 other than `hash`. A server can withhold a
file, never change one.

### 16.4 Limits

blob id 16 B · `data`/`len` ≤ 256 KiB · file ≤ `max_upload` (default 25 MiB) · ≤ 10 files per
message · thumbnails ≤ 32 KiB per message · `name` ≤ 255 B · `mime` ≤ 127 B · ≤ 20 pending
blobs per user, ≤ 10 × the largest blob pending · per user ≤ `--user-quota` (default 1 GiB) ·
all blobs ≤ `--blob-quota` (default 10 GiB) · each blob counts ≥ 4096 B · pending blobs collected
24 h after their last put · transfer buckets per user, in chunks: `blob.put` burst 400
(100 MiB), refill 40/s; `blob.get` burst 400, refill 80/s.

### 16.5 Client rules

Clients treat everything in a `File` as hostile: names are made safe before they are shown or
used (directories, control, bidi, invisible and unassigned characters, leading dots and dashes
removed; never empty), a download is saved under that name in the user's downloads folder, never
over an existing file (`name (1).ext`), never executable, only after its checks pass; nothing is
opened or run by itself, and a type is never trusted to decide that something may run. Images
are decoded only after their header says they have at most 40 MP (received thumbnails: 1 MP).

