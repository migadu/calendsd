# Plan: Account API for mailbox deletion from migadu_web3

## 0. Purpose

When a mailbox is deleted in migadu_web3, its calendars and contacts stay in
calserver forever. Nothing tells calserver the account is gone. Because
calserver auto-provisions on first login, a person who later re-creates the
same address would find the previous owner's data.

This plan adds a small machine-to-machine HTTP API to calendsd, shaped like
the Sora admin API that migadu_web3 already talks to, and a matching client
and worker in migadu_web3. Deleting a mailbox then soft-deletes the calserver
account, and the existing retention sweep purges it once the window elapses.

Almost no new deletion logic is written. The API is a thin transport over
what `storage.AdminWrites` already does (docs/design/SOFT-DELETE-PLAN.md):

| Operation | Existing primitive |
|---|---|
| Soft delete | `AdminWrites.ScheduleDelete` (tombstone in `deleted_principals`, login refused with 403) |
| Restore | `AdminWrites.CancelDelete` |
| Purge now | `AdminWrites.DeleteUserCascade`, plus removal of the tombstone (new, §3.4) |
| Purge when due | `AdminWrites.PurgeExpired` (`calctl principal purge-expired`) |

The one addition is in "purge now". `DeleteUserCascade` used to leave a
tombstone in place. If the address was then re-created inside the window,
the new account was refused with 403 and the sweep later deleted the new
owner's data, because the tombstone is matched by principal name alone.

## 1. Current state

- **calserver.** The delete operations are reachable only through `calctl`
  and through `calctl panel` (`internal/admin`). The panel is a human
  debugging UI: htpasswd Basic auth, an `X-Admin-Request` header, read-only
  unless started with `-readonly=false`, and it also exposes set-password,
  proppatch and provisioning. It is not deployed by `roles/calserver`.
- **Purge.** No cron runs `calctl principal purge-expired` on the hosts, so a
  tombstone would never be purged today.
- **migadu_web3.** `Core.Email.delete_mailbox/4` deletes the row and, for
  Sora domains, queues `Workers.SoraDeletion`. There is no calserver call
  anywhere. A mailbox address cannot change after creation
  (`Mailbox.maybe_update_local_part/1` drops the change), so there is no
  rename case.
- **Hosts.** migadu_web3 and calserver run on different machines, so the API
  cannot be loopback-only.

## 2. Which addresses have a calserver account

calserver has no notion of a mailbox. `auth.RcptdBackend.Check`
(`internal/auth/rcptd.go:308`) asks rcptd for the password hashes of the
login exactly as typed, lowercased, and on success provisions
`principals/<login>`. It reads only `password_hashes` from rcptd's answer.

The passwd data behind `/auth` is keyed by field 1 of the Dovecot passwd
lines that migadu_web3 generates in `lib/core/email/config.ex`. Only fields 1
and 2 (login and hash) survive; `destuser` is dropped in both places that
build the table:

- `source = "cdb"` or `"shadow"`: the awk step in the rcptd role's `build.sh`.
- `source = "authservice"`: `passwdLine` in authservice's
  `internal/transform/transform.go`.

The `/auth` handler itself is shared code (`rcptengine/api`), used by rcptd
and by authservice.

The passwd lines come in three kinds, so three kinds of login can end up with
a calserver account:

| Login | passwd entry written at | calserver account |
|---|---|---|
| Mailbox address | `config.ex:554` | `principals/<mailbox address>` |
| Identity with `password_use` `"mailbox"` or `"custom"` | `config.ex:597`, with `destuser=<mailbox address>` | `principals/<identity address>`, separate from the mailbox's |
| Master access, `<address>@<token>` | `config.ex:547`, with `destuser=<address>` | `principals/<address>@<token>`, separate again |

### 2.1 How identities behave for mail

An identity is not an account. In migadu_web3 it is a sub-address of one
mailbox (`Core.Email.Identity`, `belongs_to :mailbox`), and what it can do
depends on its own fields:

| Field | Effect |
|---|---|
| `password_use: "none"` | No login anywhere. The identity is only a sender or receiving address. No passwd entry. |
| `password_use: "mailbox"` | Logs in with the mailbox's password, into the mailbox. |
| `password_use: "custom"` | Logs in with its own password, into the mailbox. Used for app-specific passwords and shared access. |
| `may_access_imap`, `_pop3`, `_managesieve` | Per-identity service switches, enforced through the `deny.*` maps (`config.ex:691`). |
| `may_access_webmail`, `may_access_cdav` | Switches on mailboxes and identities (default true) that the changesets accept but nothing enforces. The `deny.cdav` line at `config.ex:687` is commented out, and so are the form controls for the mailbox flag in the admin templates. |

An identity whose address collides with a mailbox or another identity on the
domain is left out of the generated config, so it cannot log in either.

Both mail backends treat a login identity as a second credential for the
same storage, never as storage of its own:

- Dovecot: the passwd entry carries `destuser=<mailbox address>`.
- Sora: `Workers.SoraAccount` adds the identity as a credential of the
  mailbox's account (`SoraApi.add_credential/3`). Sora's schema has one
  `accounts` row and many `credentials` rows pointing at it, one of them
  flagged `primary_identity`, and authentication resolves any credential
  address to the account id (`sora/db/auth.go`).

Master access is the same shape: its passwd entry also carries
`destuser=<address>`. For this case `/auth` already knows the mailbox without
`destuser`: `login.Split` cuts `<address>@<token>` at the second `@`, and the
handler uses the base address for everything except the hash lookup.

### 2.2 calserver is the outlier, and the target behaviour

calserver gives a login identity, and a master login, an empty account of
its own, because `/auth` does not return the mailbox and calserver would
ignore it anyway. That contradicts both mail backends. The target is the mail
behaviour:

- A login resolves to the mailbox it belongs to. The principal is
  `principals/<mailbox address>` whichever credential was used.
- Every login of a suspended organization is refused, as for IMAP.
- An identity with `password_use: "none"` cannot log in, as today.

There is one exception, because identity accounts are in real use today
(§3.7): a login whose own account already exists keeps that account. New
identity logins get the mailbox's account from the first day; the existing
identity accounts that hold data stay as they are until the identity is
deleted. Nothing is merged. So identities still need the deletion hooks in
§4.3.
§3.6 describes the login change and §3.7 what happens to the existing
accounts.

## 3. calserver: the account API

### 3.1 Why not expose the panel

The panel's write endpoints would work, but handing its credentials to
migadu_web3 also hands over password resets and raw property writes. The new
API exposes account lifecycle only, uses a bearer token instead of a human
login, and runs inside calendsd, so there is no second process to deploy.

### 3.2 Listener and authentication

A new listener in calendsd, separate from the DAV listener and from the
contacts API (`api_addr`), in the same way those two are separate today.

```toml
[server.admin_api]
addr = ""            # e.g. "10.0.0.5:8094". Empty disables the API.
api_key = ""         # Bearer token. Also read from $CALSERVER_ADMIN_API_KEY.
allowed_hosts = []   # Client addresses allowed to connect. Empty = loopback only.
```

- Every request must carry `Authorization: Bearer <api_key>`. The comparison
  is constant-time. A missing or wrong token is 401.
- If `addr` is set and `api_key` is empty, calendsd refuses to start. The API
  never runs unauthenticated.
- A client address outside `allowed_hosts` is 403, checked before the token.
  The address is the TCP peer; forwarding headers are ignored.
- Plain HTTP, like Sora's admin API. Because migadu_web3 is on another host,
  it listens on the private network address, never on a public one.
- It needs a database. With `addr` set and no DSN, log a warning and do not
  start it, as the contacts API does.

### 3.3 Endpoints

Paths, verbs and the error body follow Sora's admin API so the migadu_web3
client can be a near copy of `Core.Sora.SoraApi`. `{email}` is a mailbox
address, percent-encoded; it is the calserver username, and the principal is
`principals/{email}`.

| Method and path | Effect | Success body |
|---|---|---|
| `GET /admin/accounts/{email}/exists` | Report whether the account exists and whether it is soft-deleted. Never 404. | `{"exists": true, "deleted": false}` |
| `GET /admin/accounts/{email}` | Account detail. | `{"email", "principal", "deleted", "deleted_at", "purge_after", "reason", "calendars", "address_books"}` |
| `GET /admin/accounts?status=deleted&limit=&offset=&after=` | List accounts by name. `status` is `active`, `deleted` or absent for both. `after` is the last address of the previous page and replaces `offset`: it stays in place when accounts leave the listing between two pages. With it, `total` counts what is still to come. | `{"accounts": [...], "total": n}` |
| `GET /admin/domains/{domain}/accounts` | List the accounts of one domain. | `{"accounts": [...], "total": n}` |
| `DELETE /admin/accounts/{email}` | Soft delete. Optional `?days=N` overrides `[retention] deleted_days`; optional `?reason=`. | `{"message", "purge_after"}` |
| `DELETE /admin/accounts/{email}?purge=true` | Delete the account and all its data now, and its tombstone if one exists, in one transaction. | `{"message"}` |
| `POST /admin/accounts/{email}/restore` | Remove the tombstone; the account can log in again. | `{"message"}` |
| `GET /admin/health` | Database reachable. | `{"status": "ok"}` |

Errors are `{"error": "<message>"}` with these statuses:

| Status | When |
|---|---|
| 400 | Invalid address (`storage.ErrInvalidUsername`), bad `days`. The handler checks `days` itself: `ScheduleDelete` reports a non-positive value with an untyped error, which would otherwise map to 500. |
| 401 | Missing or wrong bearer token. |
| 403 | Client address not in `allowed_hosts`. |
| 404 | No such account (`storage.ErrNoPrincipal`). |
| 409 | Restore of an account that is not soft-deleted (`storage.ErrNotScheduled`). |
| 500 | Storage failure. The message is generic; the cause goes to the log. |

Soft-deleting an account that is already soft-deleted is a 200 and renews the
window, because `ScheduleDelete` is an upsert. Sora answers 400 in that case;
the difference is deliberate and the worker in §4.2 handles both.

Soft-deleting an address that has no account is a 404 and leaves no
tombstone. Nothing then stops that address from being provisioned by a login
that still succeeds, for example from calserver's credential cache or from
passwd data that has not been rebuilt yet. The window is short and the
reconciliation in §4.5 picks up what slips through.

### 3.4 Code

- `internal/adminapi/` (new): the handler, the bearer and host checks, the
  JSON encoding, and the error mapping. It depends on a small interface that
  `*storage.AdminWrites` satisfies, so tests can fake it.
- `internal/storage`: one changed write, and two new reads in
  `accounts.go`.
  - `DeleteUserCascade` now deletes the tombstone in the same transaction
    as the cascade. It reports `ErrNoPrincipal` only when neither a
    principal nor a tombstone existed. `calctl principal remove --cascade`
    and the panel's cascade delete call it too, so they are fixed with it.
  - `AccountStatus(ctx, username)` returns existence, tombstone fields and
    the collection counts, for `exists` and the detail endpoint.
  - `Accounts(ctx, filter, limit, offset)` for the two list endpoints. It
    returns one row per account, not the `calendar-proxy-*` sub-principals.
    The domain filter matches the domain of `principals.email`, which is
    what the index from `0005_principal_domain_index.sql` covers. For a
    master-access account that is the token, not the mail domain; those
    accounts are only found through the unfiltered list.
- `internal/config/config.go`, `internal/config/shared.go`,
  `config.toml.example`: the `[server.admin_api]` section.
- `cmd/calendsd/main.go`: start the listener next to the contacts API, with
  the same shutdown handling.
- Every write logs one audit line (`admin api write`, with action, account
  and client address), and every refusal logs a warning, matching
  `internal/admin/writes.go`.
- Metrics: a request counter by endpoint and status class.

### 3.5 Tests

- Handler tests against a fake store: each endpoint, each error status, the
  token check, the host check, percent-encoded addresses.
- A storage test for `AccountStatus`, `Accounts` and the cascade delete against
  Postgres, including: purge of a soft-deleted account leaves no tombstone.
- One end-to-end test: soft delete through the API, confirm DAV login is 403,
  restore, confirm login works, purge, confirm the principal is gone.

### 3.6 Resolving a login to its mailbox

This is separate from the account API. It uses the same passwd data Dovecot
uses: the `destuser=` word that migadu_web3 already writes into the passwd
line of a login identity and of a master login. Nothing changes in
migadu_web3.

- **rcptengine** (`tables`, `api`, `sqlstore`): a `destuser` table maps a
  login to the mailbox it logs into, and `/auth` reports it as `account`: the
  mailbox for a login identity or a master login, the login itself for a
  mailbox. The field appears only where the table is configured, so the reply
  Mizu gets is unchanged. In the SQLite store it is a key-value kind that only
  the `auth_only` profile has.
- **The two table builders** fill it from the passwd lines: the rcptd role's
  `build.sh` (`rcptd_serve_destuser`, on for the calserver group), and
  authservice's `transform.go` (`destuserLine`), which tests itself against
  the same awk. authservice's shrink gate is loose for the kind, since it
  falls by most of itself when a large organization switches master access
  off; only a fall to nothing from a large baseline is held.
- **rcptd**: the `destuser` entry in `[tables]`.
- **calserver**, `auth.RcptdBackend`: the principal is built from `account`
  instead of the typed login. A login identity whose own account exists
  keeps it (§3.7); a master login always leads to the mailbox. The resolved
  account is cached with the credential. If the existence check cannot be
  made, the login fails rather than guess. A soft-deleted account of its own
  is not kept: the identity works in the mailbox's account instead of being
  refused with 403, and goes back to its own if that is restored. The passwd-file backend reads
  `destuser` from the extra fields for the same result.

A `/auth` reply without `account` leaves calserver behaving as before, except
that a master login already leads to its mailbox: every rcptd names that as
`identity`.

**No calendar deny list.** `deny.cdav` was planned and dropped:

- A suspended organization's domains are left out of the auth data entirely
  (`o.suspended_at IS NULL`, in the agent's query and in authservice), so its
  logins fail everywhere, the calendar included.
- `may_access_cdav` is off for nobody and has no control in the UI. If one
  is added, enforcement can follow the route `destuser` takes.

**Deployment.**

- Deploy authservice and rebuild each instance's store once (`/rebuild`, one
  instance at a time): a store built before has no `destuser` rows for a
  domain until that domain is read again.
- Deploy rcptd on the calserver hosts. `rcptctl auth <login identity>` then
  shows the account.
- Deploy calserver last. Before that, and while a store is only partly
  rebuilt, an identity login gets an account of its own, as it always did.

**Invitations from an identity login work.** Invitations are submitted with
the Basic credential of the request (`internal/caldav/imip.go`). An identity
login now acts as the mailbox's principal, so the submission authenticates as
the identity and sends as the mailbox address. The generator allows exactly
that: for a mailbox with login identities it writes
`postfix/sender_login|<mailbox address> <mailbox address>, <identity address>, ...`
("any authenticated identity may send as mailbox address"), which `/auth`
serves inverted as the identity's `allowed_from`. Checked on 2026-11-20 by
running the generator on a mailbox with two login identities.

Two cases do not send, both as they should:

- An identity with `may_send` off is in `deny.smtp`, so its submission is
  refused and the organizer gets a scheduling status. It cannot send mail
  either.
- An identity whose address collides with a mailbox or another identity has
  no login at all.

A master login may also send as the mailbox, so support access can send
invitations in the user's name.

### 3.7 Existing identity and master-access accounts

Counted on 2026-11-17, of about 63,000 accounts:

| Kind | Accounts | With data | Events | Contacts |
|---|---|---|---|---|
| Mailbox | 60,923 | 52,500 | 311,914 | 1,797,395 |
| Identity | 459 | 380 | 8,366 | 12,317 |
| Master access | 4 | 0 | 0 | 0 |
| Orphan | 1,627 | 963 | 35,422 | 26,494 |

Of the 380 identity accounts with data, 321 are address books carried over
from the old webmail and not written to since (8,895 contacts against 8,893
imported cards). The old webmail kept contacts per login, so an identity has
always had an address book of its own. 32 accounts hold events; 6 of them
were written to in November 2026 and 3 more since August.

The change applies to new logins only (decided):

| Identity accounts | Count | Action |
|---|---|---|
| With data | 380 (32 with events) | Keep as they are. 168 belong to identities with `password_use: "mailbox"`, 212 to `"custom"`. |
| Empty | 79 | Soft-delete once §3.6 is live. The next login resolves to the mailbox. |

The master-access accounts are empty and go the same way.

Nothing is merged. A merge of the 168 same-password accounts was considered
and dropped: it would move calendars to a new URL, cannot be undone without
a backup, and buys only a shorter exception list. Since calserver keeps two
behaviours anyway, the list being 380 instead of 212 costs nothing.

The removal of the empty accounts is a one-time step: list the identity and
master-access accounts, check each still holds no events and no contacts,
and soft-delete with `calctl principal delete`. A soft delete rather than a
purge: "empty" only counts events and contacts, and an account without any
can still hold an accepted share or a subscription. A soft-deleted account of
its own does not keep an identity out (§3.6), so the effect for the user is
the same, and `calctl principal restore` brings the account back inside the
retention window.

Done on 2026-11-19 on extra2. The candidates were the principals named in the
first column of rcptd's `destuser.orig` (identity logins, one `@`) and the
principals with a second `@` (master access); `calctl quota show` gave the
object count of each.

| Kind | Accounts | With data, kept | Empty, soft-deleted |
|---|---|---|---|
| Identity | 435 | 360 | 75 |
| Master access | 9 | 0 | 9 |

The 435 are the identity accounts whose identity is in the passwd data; the
rest of the 459 belong to identities that cannot log in at present and were
left alone. The lists are in `/root/calserver-identity-cleanup-20261119` on
extra2. The daily sweep purges the 84 on 2026-12-03.

## 4. migadu_web3

### 4.1 `Core.Calserver.CalserverApi`

`lib/core/calserver/calserver_api.ex`, modelled on
`lib/core/sora/sora_api.ex`: Finch through `MyFinch`, a bearer header, a
shared `request/5` wrapper that decodes JSON and returns `{:ok, map}`,
`{:error, {:http_error, status, reason}}` or
`{:error, {:request_error, reason}}`, and telemetry under
`[:migadu, :calserver, :request]`.

```elixir
CalserverApi.account_exists?(email)       # GET    /admin/accounts/:email/exists
CalserverApi.get_account(email)           # GET    /admin/accounts/:email
CalserverApi.list_accounts(opts)          # GET    /admin/accounts
CalserverApi.get_domain_accounts(domain)  # GET    /admin/domains/:domain/accounts
CalserverApi.delete_account(email)        # DELETE /admin/accounts/:email
CalserverApi.purge_account(email)         # DELETE /admin/accounts/:email?purge=true
CalserverApi.restore_account(email)       # POST   /admin/accounts/:email/restore
CalserverApi.enabled?()                   # base_url is configured
```

### 4.2 `Workers.CalserverAccount`

`lib/workers/calserver_account.ex`, an Oban worker on a new
`calserver_accounts` queue, with the backoff of `Workers.SoraDeletion`. Jobs
are unique per type and address while queued, so the overlapping hooks in
§4.3 do not pile up duplicates. Two job types:

**`account_delete`**, args `address`. It first checks that no mailbox and
no login identity with that address exists locally. If the address exists
again, the job is cancelled, the same guard `Workers.SoraAccount` uses for a
creation that raced a deletion. It then asks `account_exists?/1`:

- No account: done. The address never used the calendar, the common case.
- Already soft-deleted: done. A second delete would renew the window (§3.3).
- Otherwise it calls `CalserverApi.delete_account/1`, and afterwards checks
  the address once more: if it was created again meanwhile, the delete is
  taken back with a restore.

Failures of any call:

| Response | Job result |
|---|---|
| 404 on the delete | `:ok` |
| 400 | `{:cancel, …}`. An address calserver will never accept. |
| 401, 403, 5xx, connection error | `{:error, …}`, retried. A refused token or client address is a configuration fault someone will fix; a cancelled job would leave the account behind for the next owner of the address. |

**`account_restore`**, args `address`. It calls
`CalserverApi.account_exists?/1` and, only when the answer is
`exists: true, deleted: true`, calls `CalserverApi.restore_account/1`. A 409
from the restore is `:ok`. There is no password to update: under rcptd
authentication calserver stores none.

The restore is unconditional, as it is for Sora (decided). Whoever re-creates
an address inside the retention window gets its calendars and contacts back,
the same as its mail. That includes the case of a domain deleted by one
organization and added by another inside the window; calserver is no
stricter there than the mail store.

Both enqueue helpers return `:ok` without queuing when
`CalserverApi.enabled?/0` is false, which takes both the base URL and the
key. A job that runs after the integration was switched off is cancelled.

### 4.3 Where jobs are queued

All in `lib/core/email.ex` unless noted. Mailboxes and identities are both
hooked, because some identities keep an account of their own (§3.7). Queuing
a delete for an address that never had an account costs one 404, so the
hooks do not need to know whether the address ever used the calendar, or
whether an identity is one of the kept ones. The local check in
`account_delete` (§4.2) covers both: the job is cancelled if a mailbox or an
identity with that address exists again.

Deletion:

| Function | Line | Change |
|---|---|---|
| `delete_mailbox/4` | 1675 | Read the addresses of the mailbox's identities before the delete. After a successful `@repo.delete`, queue `account_delete` for the mailbox address and for each identity address. Do this whatever the domain's activation state: `make_delete_request!/1` and the per-identity deletion only act for an active domain, but an account created while it was active still exists. |
| `delete_mailbox_identity/4` | 441 | After a successful delete, queue `account_delete` for the identity address. |
| `delete_user_accessible_mailbox_identity/3` | | Same. |
| `delete_domain/2` | 2705 | Nothing for an active domain: it calls `delete_mailbox/4` per mailbox. For an inactive domain the mailboxes go with the database cascade, so read the mailbox and identity addresses before `@repo.delete(domain)` and queue `account_delete` for each. |
| `cleanup_expired_objects!/1` | 3281 | It uses `delete_all` and bypasses the functions above. Next to its existing Sora queries, queue `account_delete` for each expired mailbox, each of its identities, and each expired identity. Unlike the Sora queries, do not filter on `dovecot_tag`. |
| `Core.Accounts.terminate_organization/2` | `accounts.ex:859` | Nothing. It calls `delete_domain/2` per domain; `delete_all_blocked_organizations/1` goes through it too. |
| `update_mover_state(domain, "Delete", _)` | 4438 | Nothing. A domain move changes the mail backend, not the address. |

Creation, to undo a soft delete when an address comes back inside the
retention window. This follows what migadu_web3 already does for Sora, where
`Workers.SoraAccount` restores a soft-deleted account on re-creation:

| Function | Line | Change |
|---|---|---|
| `insert_mailbox/4` | 1520 | Queue `account_restore` for the mailbox address, where `enqueue_sora_mailbox_creation/1` is called. |
| Registration activation | 1597 | Same, next to the Sora creation job. |
| `insert_mailbox_identity/4`, `insert_user_accessible_mailbox_identity/2` | 322 | Queue `account_restore` for the identity address, if the identity can log in. |
| `update_mailbox_identity/4`, `update_user_accessible_mailbox_identity/3` | 389 | When `password_use` changes from `"none"`, queue `account_restore`; when it changes to `"none"`, queue `account_delete`. Nothing otherwise. |
| `InternalApi.MoverController` | `lib/admin_web/controllers/internal_api/mover_controller.ex:206` | Nothing. It creates the Sora account of a mailbox that already exists. |

Without the restore, a re-created address would authenticate against rcptd
and then get 403 from calserver until the purge.

### 4.4 Configuration and metrics

- `config/config.exs:83`: add `calserver_accounts: 5` to the Oban queues.
- `config/releases.exs`, next to `Core.Sora` at line 85:
  ```elixir
  config :migadu, Core.Calserver,
    base_url: System.get_env("CALSERVER_HTTP_BASE_URL"),
    api_key: System.get_env("CALSERVER_HTTP_API_KEY")
  ```
  `get_env`, not the `fetch_env!` used for Sora: a release without these
  boots with the integration off.
- `config/dev.exs`: a local URL and key. `config/test.exs`: a closed port, as
  for Sora at line 89.
- `lib/core/telemetry.ex:386`: a `migadu.calserver.request.duration.seconds`
  distribution next to the Sora one.

### 4.5 Reconciliation

`Core.Calserver.Reconcile.run/1`, run from a remote console of the release
(`service migadu_web_<colour> remote`); there is no mix task. It reads the
whole of `CalserverApi.list_accounts(status: "active")` first and queues the
deletes only then, so its own soft deletes cannot shift the pages it reads
by offset. (`after` exists for a caller that deletes while it pages.) A real
run that would delete more than a tenth of the accounts refuses unless
forced. It sorts every account whose
address is not a mailbox address into one of three groups:

| Group | How it is recognised | Action |
|---|---|---|
| Identity account | The address is an identity's with `password_use` other than `"none"`. | None. It is a kept account (§3.7). Report the count. |
| Master-access account | The username has a second `@`. Created before §3.6. | Queue `account_delete`. |
| Orphan | Anything else, including an identity switched to `password_use: "none"`. | Queue `account_delete`. |

Only usernames that are addresses are considered. A principal whose name has
no `@` (a resource such as a room, or a group) is not a mailbox's account and
is left alone, although the API lists it.

An identity account is recognised by what the address is today. An account
left behind by a deleted mailbox whose address was later given to a login
identity looks the same and is kept, and that identity then works in the
previous owner's data. That is left as it is (decided): it is the same
rule as for a re-created mailbox, a deleted account comes back when its
address does.

The removal of empty identity accounts in §3.7 is a separate, one-time step,
not part of the reconciliation.

Run on 2026-11-19. Before it, a query confirmed that no mailbox or identity
has an `address` other than `local_part@domain`: the reconciliation matches
on the stored address, the passwd data builds the login from the two parts.

| | Dry run | After the real run |
|---|---|---|
| Accounts | 63,275 | 61,612 |
| Mailbox | 61,226 | 61,224 |
| Identity (kept) | 387 | 387 |
| Not an address | 1 | 1 |
| Master access | 0 | 0 |
| Orphan | 1,661 | 0 |

The 1,661 orphans are soft-deleted and are purged on 2026-12-03.

The orphans hold data (963 of 1,627, with 35,422 events). They were checked
on 2026-11-17 and look like what this plan expects, leftovers of deleted
addresses:

- About 1,035 are on a domain that no longer exists, about 620 on a domain
  that does, and one is not an address at all (empty).
- Their last event writes are spread evenly from 2020 to today, two to ten
  accounts a month, with no cluster. That is the pattern of mailboxes being
  deleted over the years.

The reconciliation only soft-deletes, so each of them stays restorable for
the retention window.

It serves two purposes:

- the one-time backfill for addresses deleted before this integration, and
- a safety net for a deletion path that §4.3 missed.

`--dry-run` only prints what it would delete, and the first production run is
a dry run. Whether it then runs on a schedule (an entry in the Oban crontab
in `config/config.exs`) is decided after the backfill shows how many accounts
it finds.

### 4.6 Tests

Under `test/unit/`, following the existing `sora/` and `workers/`
directories:

- `CalserverApi` against a local stub server: each function, the error
  tuples, percent-encoding of addresses.
- `Workers.CalserverAccount`: each row of the response table, the
  cancelled-because-re-created guard, restore only when soft-deleted, nothing
  queued when disabled.
- `Core.Email`: each hook in §4.3 queues the expected jobs, using
  `Oban.Testing`, including the inactive-domain and expired-object cases.
- The reconcile task with a stubbed account list.

### 4.7 Not in scope

- Admin panel pages showing an address's calserver state, like the
  `mailbox_sora` pages. Useful later; nothing depends on them.
- Enforcing `may_access_webmail`.

## 5. Deployment (ansible-freebsd3)

- `roles/calserver`: `[retention] deleted_days = 14` in `config.toml.j2`.
- `roles/calserver`: `calserver_admin_api_addr`, `calserver_admin_api_key`
  (from `vault_calserver_admin_api_key`) and `calserver_admin_api_allowed_hosts`
  in the defaults and in `config.toml.j2`; a TCP connect check in
  `service_check.sh.j2` (a request from the host itself would be a logged
  and counted 403).
- `roles/calserver`: a daily cron entry for
  `calctl principal purge-expired`, logging to `purge.log` in the calserver
  log directory.
  With more than one calserver host the sweep is safe to run on each:
  `PurgeExpired` claims a tombstone by deleting it, so only one run purges it.
- `roles/web`: `CALSERVER_HTTP_BASE_URL` and `CALSERVER_HTTP_API_KEY` in
  `web.env.j2`, next to the Sora pair.
- The API address is the calserver host's `wg0` address, and
  `calserver_admin_api_allowed_hosts` lists the web hosts' `wg0` addresses.
  The firewall lets the web hosts reach that port over `wg0`.
- The base URL names one calserver host. All calserver hosts share one
  database, so any of them can serve the API; a second host is a manual
  failover, not something the client balances over.
- `roles/rcptd` (§3.6): `rcptd_serve_destuser`, on for the calserver group,
  with the `build.sh` step that fills `auth/destuser.cdb`.

## 6. Related schema fix

`deleted_principals` already matches the widened principal columns (320 for
the URI, 255 for the username). Six other columns that hold a principal URI or a
calendar-user-address do not:

| Column | Width |
|---|---|
| `calendarinstances.principaluri` | 100 |
| `calendarinstances.share_href` | 100 |
| `calendarsubscriptions.principaluri` | 100 |
| `notifications.principaluri`, `notifications.organizer` | 100 |
| `share_declines.principaluri` | 100 |
| `schedulingobjects.principaluri` | 255 |

A principal URI is `principals/` plus the address, so an address over 89
characters overflows the 100-wide columns. A `0009` migration widens all of
them to 320 with the same conditional block as `0002_extension.sql`, and the
width list in `internal/schema/check.sql` gains the same rows. It is
independent of the API and can ship first.

## 7. Order of work

1. Migration `0009` (§6).
2. calserver: the cascade-delete fix and the storage reads, `internal/adminapi`, config,
   listener, tests.
3. Ansible: API variables, purge cron. Deploy with the API enabled and no
   caller yet; check it with `curl` from a web host.
4. migadu_web3: `CalserverApi`, `Workers.CalserverAccount`, config, metrics,
   tests. Deploy with the environment variables unset, so nothing is queued.
5. migadu_web3: the hooks in §4.3. Set the environment variables.
6. Login resolution (§3.6): rcptengine, authservice, rcptd and its role,
   then calserver. Deployed in the order §3.6 gives. It must be live before
   steps 7 and 8, or identity logins keep creating accounts.
7. Existing identity accounts (§3.7): soft-delete the empty ones.
8. Reconciliation: dry run in production, review the list, real run.

All eight steps were done by 2026-11-19. What is left runs by itself: the
daily sweep, which purges that day's soft deletes on 2026-12-03.

## 8. Decisions

No questions are open.

- **Restore on re-creation** is unconditional, as for Sora (§4.2).
- **Suspended organizations** lose calendar access along with mail access.
  Nothing had to be built: their domains are left out of the auth data
  (§3.6).
- **Existing identity accounts** with data are kept; only new identity
  logins resolve to the mailbox, and nothing is merged (§3.7).
- **`may_access_cdav` is not enforced.** The flag is off for 0 of 1,077,930
  mailboxes and 0 of 9,314 login identities (2026-11-17) and has no control
  in the UI, so a deny list would be empty (§3.6).
- **Orphans** are leftovers of deleted addresses, and the reconciliation
  soft-deletes them (§4.5).
- **Retention** is 14 days, the grace period Sora uses, set as
  `[retention] deleted_days = 14` in calserver's config. migadu_web3 does
  not pass `days`.
- **Listen address** is the calserver host's address on the `wg0` mesh, and
  `allowed_hosts` lists the web hosts' `wg0` addresses (§5).
- **Purge trigger** is a daily cron entry running
  `calctl principal purge-expired` (§5), not a ticker inside calendsd.
