# Plan: calendsd's own names on the wire

## 0. Purpose

calendsd started as a port of sabre/dav and still answers with sabre's
names: the `{http://sabredav.org/ns}` namespace, `Sabre\…\Exception\…`
class names, `X-Sabre-*` headers and the `SabreDAV` auth realm. We never
told clients that we offer sabre/dav, so none of this is a promise. calweb
is the one client that depends on any of it, and calweb is ours. This plan
replaces the sabre names with calendsd's own, in four steps:

1. Error bodies and headers, see §1.
2. The auth realm. A config change, see §2.
3. The `{http://sabredav.org/ns}` properties. Server and calweb together,
   see §3.
4. The `urn:x-calserver` names. Server, calweb and alps together, see §4.

The new namespace is `urn:calendsd` (`davxml.NSCalendsd`, prefix `cd`).
The server is called calendsd, not calserver, so `urn:calendsd` is its one
namespace, and the older `urn:x-calserver` names move to it as well (§4).

Status: all four steps are implemented in calendsd (merged into `main`),
the ansible role and alps, up to the transition state of §3.3 and §4.3
(both names accepted). Nothing is deployed. The "next release" steps (§3.3
step 3, §4.3 step 3) are not done. §6 lists what is left.

## 1. Error bodies and headers

| Before | After |
|---|---|
| `<s:exception>Sabre\DAV\Exception\NotAuthenticated</s:exception>` in `http://sabredav.org/ns` | `<exception xmlns="urn:calendsd">NotAuthenticated</exception>` |
| `<s:message>` in the sabre namespace | `<message xmlns="urn:calendsd">` |
| `X-Sabre-Temp: true` | `X-Calendsd-Temp: true` |
| `X-Sabre-Real-Status: 501` (HEAD without a GET handler) | `X-Calendsd-Real-Status: 501` |
| `X-Sabre-Status: everything-went-well` (sharing POSTs) | removed |
| `{http://sabredav.org/ns}tempFile` (PROPFIND on a temporary file) | `{urn:calendsd}tempFile` |
| "SabreDAV supports only VFREEBUSY (REQUEST) on this endpoint" | "Only VFREEBUSY (REQUEST) is supported on this endpoint" |

Exception names keep sabre's class name without its PHP namespace
(`NotFound`, `NeedPrivileges`, `InvalidComponentType`). That way the corpus
replay can still compare them with sabre's recorded bodies:
`errorException` in `internal/corpus/runner_test.go` strips the prefix from
the sabre side. When that stripping is disabled, 50 corpus error cases fail,
so the comparison is still live.

The corpus does not cover the header renames: the runner compares only
`ETag` and `Content-Disposition`. `X-Calendsd-Temp` and `{urn:calendsd}tempFile`
are checked in `tempfilefilter_test.go`, `X-Calendsd-Real-Status` in
`TestHeadWithoutGetHandler` (`dav/core_test.go`).

Nothing reads the exception name. calweb (`quotaProblem`) and DAV clients go
by the status code and the precondition elements (`{DAV:}quota-not-exceeded`,
`{caldav}valid-calendar-data`, …), which are unchanged.

Deploy: calendsd. calclient changes only in a unit-test fixture.

## 2. Auth realm

The realm shows up in `WWW-Authenticate: Basic realm="SabreDAV"`.

**Why it was said to be fixed forever.** `users.digesta1` stores
`md5(user:realm:password)`. The Digest backend, and the users-table Basic
backend, verify against that hash, so changing the realm breaks every login
in those modes. That is why `server.DefaultRealm` and `calserver_realm` carry
"must never change" comments.

**Why it doesn't apply in production.** The ansible role sets
`calserver_rcptd_url` (`http://127.0.0.1:8090`), and no inventory overrides
it or `calserver_realm`. In rcptd mode (and with `passwd_file`) logins are
Basic only and rcptd checks them against the Dovecot hashes. Digest is off
and `digesta1` is not read: auto-provisioned users even get
`storage.BlockedDigestA1()`. The realm is only a label there.

**Change.**

- `roles/calserver/defaults/main.yml`: set `calserver_realm: "calendsd"`.
  Rewrite its comment to say the realm is bound to `digesta1` only without
  rcptd. The same "forever" comment is in `config.toml.example` and on
  `server.Config.Realm`; rewrite those too.
- Keep `server.DefaultRealm = "SabreDAV"` in the code. Setups without rcptd
  still depend on it: the dev database, `scripts/caldavtester/run.sh` and
  `run-full.sh` (`-realm SabreDAV`), and the e2e digest in
  `cross-domain-sharing.spec.js`. Its comment should say that it binds
  `digesta1` and is not a protocol name.
- Not done: refusing to start when a realm other than `DefaultRealm` is
  configured without `[server.rcptd]` or `passwd_file`. A new Digest
  deployment with no sabre history may pick any realm, and calendsd cannot
  tell it from an old database whose realm was changed. The comments carry
  the warning instead.

**Effect on clients.**

- calweb: none. calclient strips the challenge header.
- DAVx5 and other clients that send credentials up front: none.
- Clients that key saved credentials by protection space (host, port, realm,
  scheme), notably Apple's: they *may* ask for the password once. This is
  untested. Try it with macOS Calendar and iOS against a staging host before
  rolling out.

**Side effect.** `calctl principal add/edit/auth` and the admin pages'
create-user, set-password and check-credentials (`admin/writes.go`,
`admin/pages_principals.go`) mint and check `digesta1` under the configured
realm. With the new realm, a credentials check reports a realm mismatch for
hashes minted under `SabreDAV`. That is harmless in rcptd mode, because
those hashes are unused, but the operator should know why it happens.

Deploy: `playbooks/calserver.yml --tags calserver`. That skips the build
(its tasks carry only `calserver-build` and `calserver-copy-exec`),
re-renders `config.toml` and restarts calendsd, and calclient too where
`calclient_admin_addr` is set. `[calserver]` has one host today
(`extra2.migadu.com`), so clients never see two realms at once. With more
hosts the play's `serial: 1` would give a window where they do.

## 3. The `{http://sabredav.org/ns}` properties

### 3.1 Inventory

| Property | Where it is served | Used inside calendsd | Used by calweb |
|---|---|---|---|
| `email-address` | principals (from `principals.email`), searchable in `principal-property-search` and listed in its `principal-search-property-set` | key for a principal's email in scheduling, sharing, conceal, admin pages (`acl/*`, `caldav/schedule_principals.go`, `caldav/share_notify.go`, `storage/principals.go` incl. `searchColumns`, `admin/pages_principals.go`) | `store/proxy.js:82`: delegate search |
| `read-only` | calendars shared read-only (`storage/postgres.go`) | `caldav/nodes.go` `readOnly()` | `store/calendars.js:14,32`: marks a share read-only in the UI |
| `sync-token` | calendars and address books, as an alias of `{DAV:}sync-token` (`dav/server.go:108`) | carries the token from storage to `SyncToken()` (`caldav/nodes.go`, `carddav/nodes.go`, `storage/carddav.go`, `storage/postgres.go`) | not used: calweb uses `d:sync-token` and `cs:getctag` |
| `tempFile` | moved in §1 | — | — |

Everything else calweb calls `s:` is `cs:` (calendarserver.org). `NS.s` in
`shared/dav.js` is only used for `read-only` and `email-address`.

These are not stored under the sabre name. Email, read-only and sync-token
are columns that storage turns into properties. The only way a sabre-named
property could be in the database is a client PROPPATCHing one into
`propertystorage`. Check before switching:

```sql
SELECT name, count(*) FROM propertystorage
 WHERE name LIKE '{http://sabredav.org/ns}%' GROUP BY 1;
```

Expected: no rows. If there are rows, they are dead properties a client set
and will read back under the same name. Leave them alone: they are the
client's data, not ours.

### 3.2 Target names

- **`sync-token`**: drop the alias. `{DAV:}sync-token` (RFC 6578) is
  standard and already served. Internally, replace the props-map key with a
  plain `SyncToken` field on `CalendarInfo` and `AddressBookInfo`. Not a
  `{urn:calendsd}` key: everything in the props map is served, so that would
  be a client-visible replacement.
- **`email-address`**: `{urn:calendsd}email-address`. The standard way to
  name a user's addresses is `{caldav}calendar-user-address-set` (mailto:
  URIs), which is already served. calweb could search that instead, but only
  if the search backend learns to match it; that is more work and not needed
  here.
- **`read-only`**: `{urn:calendsd}read-only`. The standard signal is
  `{DAV:}current-user-privilege-set` (no `write`). calweb could switch to it
  later; the marker is cheaper for now and keeps the PROPFIND small.

Define the names once in `internal/dav/xml/name.go` (`PropEmailAddress`,
`PropReadOnly`), and replace every literal `"http://sabredav.org/ns"` and
`davxml.NSSabreDAV` use with them. About 20 places in 13 production files
and about 55 in 35 test files. Then delete `NSSabreDAV` and its prefix in
`multistatus.go` so new uses can't creep back. Three literals stay, each
reading sabre's name rather than serving it: the corpus runner's
`errorException` (sabre's recorded error bodies), `seedPrincipals` (sabre's
principal fixtures, §3.4) and `sabreEmailAddress` in `acl/plugin.go` (the
search alias of §3.3, removed in its step 3).

In calweb, `NS.s` (`shared/dav.js:20`) is declared on every request body
through `XMLNS` (`dav.js:99`). Add the new prefix next to it, and remove
`s` in step 3 of §3.3.

### 3.3 Rollout

calweb ships inside calclient and calendsd is a separate binary. One
`calserver-build` run deploys both, but they restart separately, so there is
a short window with mismatched versions. Each mismatch fails in a visible,
low-impact way:

- New calendsd with old calweb: a read-only share looks writable. Writes are
  still refused by the server's ACL, so the user just gets an error. The
  delegate search finds nobody.
- Old calendsd with new calweb: the same in reverse.

To avoid even that, let calweb use both names during the transition, in a
way that works against the old and the new calendsd:

1. calweb:
   - Request `cd:read-only` as well as `s:read-only` and treat either as
     read-only. A PROPFIND for a property that isn't served just returns it
     in the 404 propstat.
   - Search with `test="anyof"` over both `s:email-address` and
     `cd:email-address`. Under `anyof` a property the server doesn't know
     contributes nothing (`searchWhere` in `storage/principals.go`). Under
     the default `allof` it makes the whole search match nobody, so naming
     only `cd:email-address` would break the delegate search against the old
     calendsd.
2. calendsd: serve only the `urn:calendsd` names, and list only
   `cd:email-address` in `principal-search-property-set`. For one release,
   keep accepting `{sabredav}email-address` in `principal-property-search`
   as an alias of the new name, for calweb tabs opened before step 1 and for
   any third-party client that copied sabre. The alias is applied where the
   report is parsed (`principalPropertySearchReport`), so every search
   backend sees only the new name; a search naming both under `anyof` then
   collapses into one term.
3. Next release: remove the `s:` fallbacks from calweb and the search alias
   from calendsd.

Steps 1 and 2 can ship in one build, because the step 1 calweb works with
either server and the restart order doesn't matter. Shipping step 1 a
release earlier only gives open tabs time to reload. A tab still running
pre-step-1 calweb after step 2 keeps its delegate search (the alias) but
shows a read-only share as writable until it is reloaded; the server still
refuses the write. calclient serves its assets `no-cache`, so a reload always
gets the current calweb.

### 3.4 Tests

- Go: update the ~55 test literals (mechanical; `rg 'sabredav.org/ns'`). Add
  a test that a PROPFIND for `{sabredav}read-only` and `{sabredav}sync-token`
  now returns 404 propstats, so the old names don't come back. Add one for
  the search alias while it exists, and for an `anyof` search that names an
  unknown property.
- Corpus (154 records): no recorded request or response names
  `email-address`, `read-only` or `sync-token` as a property. 92 files
  declare the namespace on a root element or carry error bodies (§1). 71
  files name `{http://sabredav.org/ns}email-address` (142×) and `vcard-url`
  (71×) in their principal fixtures. Map `email-address` to the new name in
  `seedPrincipals` (`internal/corpus/seed.go`) rather than editing the
  recorded JSON. `vcard-url` needs nothing: no calendsd code reads it.
- calweb unit: new tests for `store/calendars` read-only detection under
  either name and for the delegate-search body. Nothing in
  `cmd/calclient/tests` covers them today.
- e2e: `shared-readonly-delete.spec.js`, `delegation.spec.js` and
  `sharing.spec.js` already cover read-only shares and the delegate search.
  They must pass unchanged.

### 3.5 Third-party clients

There is no inventory of what connected clients request. Before step 2:

- Enable the request log (`[logging] request_dir`,
  `calserver_request_log_dir` in the role) for a few days. The access log
  won't do: it records no bodies. The request log dumps calendar and contact
  data to disk, so turn it off and delete the directory when done.
- Grep the PROPFIND and REPORT bodies for `sabredav.org`.
- Hits from user agents other than calweb are the clients the §3.3 step 2
  alias protects. If any matter beyond one release, keep the alias longer.

## 4. The `urn:x-calserver` names

calendsd's own extensions were named when the server was still calserver.

### 4.1 Inventory

| Name | Where it is served | Read by |
|---|---|---|
| `quota-limit-bytes` property | `dav/quota.go` (`QuotaLimitName`) | calweb `store/quota.js:50,91` |
| `calendar-name` element in a share invite notification | `caldav/notifications.go:181` | calweb `store/sharing.js:93`; alps `plugins/caldav/share_invitations.go:332` (`alps-wt-share` is a worktree of a branch already merged into alps `main`, so it needs nothing) |
| `free-busy-visibility` property with its `audience` and `allow` children | `caldav/schedule_visibility.go` (the constant is already called `nsCalendsd`) | clients PROPFIND and PROPPATCH it on the schedule inbox; calweb does not use it |
| `same-domain`, `free-busy-audience` pseudo-principals | `acl/principal.go`, in the ACLs calendsd reports | nobody found |

Nothing is stored under the namespace. The quota limit and the free-busy
visibility are columns and a table (`free_busy_visibility`), notifications
are rendered on each read, and the pseudo-principals are constants in code.
So there is no data migration.

### 4.2 Change

- Replace the four literals and `nsCalendsd`'s value with
  `davxml.NSCalendsd`. Two test files name the namespace.
- calweb: the new names use the `cd` prefix of §3. `NS.srv` in
  `shared/dav.js:25` stays `urn:x-calserver` while calweb reads both names
  (§4.3 step 1), and goes with the fallbacks in step 3, as `NS.s` does.
- Update `docs/cross-domain-sharing.md` and
  `docs/design/VAVAILABILITY-PLAN.md`, which document the old names.

### 4.3 Rollout

Clients first, as in §3.3, because each can accept both names:

1. calweb: request both `quota-limit-bytes` properties and read either;
   read `calendar-name` in either namespace. alps: add a second
   `calendar-name` field for `urn:calendsd` and use whichever is set.
   Deploy them.
2. calendsd: serve only `urn:calendsd`. For one release, keep accepting
   `{urn:x-calserver}free-busy-visibility` in PROPFIND and PROPPATCH, since
   there is no list of the clients that set it. Under the old name the
   `audience` and `allow` children stay in `urn:x-calserver` too, in both
   directions, so an old client reads and writes exactly what it did. Check
   with the request log as in §3.5.
3. Next release: remove the fallbacks.

A mismatch is mild here too. Without `quota-limit-bytes` calweb falls back
to the standard quota properties, and without `calendar-name` an invitation
is shown without the calendar's name.

The pseudo-principal names change with no alias. A client can only have
seen them in a `{DAV:}acl` it read, and calendsd marks the
`free-busy-audience` ACE protected.

### 4.4 Tests

- Go: `storage/quota_dav_test.go` and `caldav/schedule_visibility_test.go`
  under the new name, plus a PROPPATCH through the old
  `free-busy-visibility` name while the alias exists.
- calweb: `tests/quota.test.js` names the property in two places; add a
  case for the old name during the transition.
- alps: `share_invitations_test.go`, one case per namespace.

## 5. Out of scope

- Database names (`sabredav` database, sabre-compatible tables, the
  `parity_test`/corpus tooling and the vendored `dav/` checkout). None of
  them reach clients.
- `{http://calendarserver.org/ns/}` (`cs:`) properties. They are Apple's
  de-facto standard (getctag, sharing, proxy) and real clients depend on them.
- The recorded corpus (`testdata/corpus`). It is sabre's output and keeps
  sabre's names, `X-Sabre-*` headers included.

## 6. Left to do

Code:

- calendsd: §1 to §4 and their tests, merged into `main`.
- ansible: `roles/calserver/defaults/main.yml` (§2), committed on its own.
- alps: `plugins/caldav/share_invitations{,_test}.go` (§4.3 step 1), on
  branch `calendsd-names`. It has to reach alps `main` and be deployed
  before calendsd.

The calclient e2e specs of §3.4 pass. In the full e2e suite 10 tests in
`dst.spec.js`, `tasks.spec.js` and `edit-dialog.spec.js` fail on the dev
database: the DST ones PUT to `/calendars/bob/default/`, which that
database no longer has. Not compared against a run without this change.
Not run: `make parity` and CalDAVTester.
The parity test compares only `{DAV:}sync-token`, which is unchanged.

Before deploying:

1. Run the `propertystorage` query of §3.1.
2. Enable the request log for a few days and grep it (§3.5); it covers the
   aliases of §3.3 and §4.3 at once.
3. Try the new realm with macOS Calendar and iOS on a staging host (§2).

Deploy order: alps first (§4.3 step 1). Then calendsd and calclient in one
`calserver-build` run, which carries §1, §3 and §4 (§3.3 says why one build
is enough). The realm (§2) is a separate config-only run and can go before
or after.

Next release: §3.3 step 3 and §4.3 step 3. In calendsd that is
`sabreEmailAddress` in `acl/plugin.go` and `legacyFreeBusyVisibilityName`
in `caldav/schedule_visibility.go`. In calweb it is `NS.s`, `NS.srv` and
their uses in `store/calendars.js`, `proxy.js`, `quota.js` and `sharing.js`.
In alps it is `OldName` in `share_invitations.go`.
