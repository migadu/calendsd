# Plan: sharing a calendar with someone in another domain

Checked against the code at commit 67824aa (reviewed again on 2026-12-11).
Section 1 describes the code as it was before this plan.

**Status (2026-12-11): built**, except the parts marked *not built* below:
blocking a sender (3.7), the `anyone` policy (dropped, see 3.3) and a
`calctl` command for the policy. Section 7 says how an admin opts a domain in.

## 0. Purpose

A user can only share a calendar with an account in their own email domain.
Colleagues often sit in a different domain on the same server (a parent
company and a subsidiary, two brands of one firm), and today they cannot
share with each other at all. Worse, the attempt looks like it worked: the
server answers 200 and leaves the address off the roster. calclient now
says "wasn't added" (commit 67824aa), but that is only an explanation.

This plan lets a user share across domains without opening the abuse paths
the same-domain rule was written to close.

Scope: both accounts live on **this** server. An address that has no
account here still cannot use a share, because there is no one to sign in
as. Sharing with people on other servers (a public subscription link, or
federated sharing) is a separate feature and is not covered here.

## 1. Current state

- `SharingPlugin.admitSharees` (`internal/caldav/sharing.go:375`) resolves
  each address with `principalForAddress`. That matches only the account's
  primary email (`principals.email`, `internal/storage/lookups.go:28`), and
  the result must be in the owner's domain (`principalEmailDomain`). Anything
  else becomes "an address that names nobody" and is dropped unless it is
  already on the roster. An owner whose own address has no domain can add
  nobody. A request made by an admin principal is exempt.
- `applyShareeChanges` (`internal/storage/sharing.go:188`) **auto-accepts** a
  resolved sharee (`share_invitestatus = 2`), so the calendar appears in their
  home at once. The one exception is a sharee who once declined this calendar
  (`share_declines`): they get status 1 (no response) and wait.
- The status is computed again on **every** set, also for a row that already
  exists: changing a sharee's access writes status 2 (or 1 with a decline on
  record) over whatever the row had.
- An address with no principal is never stored as a new row
  (`internal/storage/sharing.go:312`). Old unresolved rows (status 4,
  `{cs}invite-invalid`) are still matched, and `matchSharee` binds such a row
  to its principal when the owner sets the address again and it now resolves.
- Two unique indexes bound the rows: `(principaluri, uri)` and
  `(principaluri, calendarid)`. A principal has at most one row per calendar;
  rows with a NULL principal do not collide with each other.
- Storage does not know about domains. `Sharee` carries an address and a
  principal, nothing more; the domain rule lives only in the plugin.
- `CalendarsForUser` (`internal/storage/postgres.go:111`) hides a pending
  sharee row **only if** a decline is on record. A plain pending row is
  listed. The calendar home's children come from this query
  (`internal/caldav/nodes.go:183`), and the home is its only caller besides
  the admin principal page, so a hidden row is also unreachable by URL.
- The invitation side already exists: `AddNotification` puts a
  `{cs}invite-notification` in the sharee's notification collection, the
  sharee answers with an `{cs}invite-reply` POST (`ShareReply`), and
  calclient's invitations panel (`cal/js/invites.js`) and Apple Calendar show
  it with Accept and Decline. Details that matter below:
  - Every resolved sharee gets a notification, the auto-accepted ones too.
    The only case skipped is a pending row that was merely changed, not
    created (`internal/caldav/sharing.go:307`).
  - `ShareReply` finds the sharee's row by calendar and principal, not
    through the home listing, so it works on a hidden row. Accept sets
    status 2 and clears the decline.
  - **Decline deletes the sharee's row**, deletes the notification and
    records the decline. The owner sees the address leave the roster. The
    next share of that calendar to that person therefore makes a new row,
    hidden and pending, and **a new notification**.
  - A sharee who **removes the calendar from their own home** is treated the
    same way (`DeleteCalendar`, `internal/storage/postgres.go:320`): the row
    and the notification are deleted and a decline is recorded. An admin or a
    delegate deleting the instance records no decline.
  - The notification stores the owner's calendar path (`hosturl`), the
    owner's principal, the access level and the capped comment. It does not
    store the calendar's name; `OrganizerName` is never set. calclient shows
    the last segment of the path as the title, which is often a UUID.
- Share emails (`docs/share-invite-email.md`, `internal/caldav/share_notify.go`)
  go only to newly accepted local sharees, under the recipient domain's
  `share_notify` policy, through a per-owner rate limit (`shareLimiter`: one
  notice per owner, sharee and calendar in 24 hours, 100 a day per owner,
  held in process memory). They are skipped for pending shares
  (`internal/caldav/sharing.go:340`). The link is
  `/cal/calendar?cal=<sharee's instance uri>`.
- calclient's `?cal=` handler (`cal/js/main.js`, `applyCalTarget`) looks the
  URI up in the loaded calendar list. A calendar that is not in the list gets
  the toast "This calendar isn't available to this account" and the
  invitations panel is **not** opened.
- `MaxSharees` (100) caps the roster of one calendar, counted under the
  calendar's sharing lock.
- Nothing expires share rows. The only periodic sweep is the change-log
  pruner (`storage.RunChangeLogPruner`, started in `cmd/calendsd/main.go`).
  `calendarinstances` has no creation time.
- Purging an account (`deleteUserCascadeRows`,
  `internal/storage/adminwrites.go:207`) deletes every share row bound to it
  and its declines. The rows leave their owners' rosters.
- The newest migration is `0009_principaluri_widths.sql`; this plan's schema
  goes into `0010`.
- calserver has no table of aliases or login identities. A login identity is
  resolved to its mailbox's account by rcptd at sign-in
  (`internal/auth/rcptd.go`, commit 7173ce2), and only for a login.

## 2. The threats the domain rule guards against

1. **Calendar planting.** Because shares are auto-accepted, anyone could put a
   calendar into anyone's home, with a name, events and alarms of their
   choosing.
2. **Re-planting.** After the sharee removes it, the sender shares it again.
3. **Account probing.** Whether an address shows up on the roster, and how its
   entry changes, tells the sender whether it is an account here.
4. **Mail abuse.** A share email is sent from the server's own address with
   text the sender controls (display name, calendar name, comment).
5. **Storage growth.** Rows stored for addresses that are not accounts, with no
   limit.
6. **Invitation spam.** A notification carries the sender's comment into the
   recipient's inbox. Decline, share again, and it is back; or one sender
   invites one person to many calendars.

Every design choice below answers one of these.

## 3. Design

### 3.1 Cross-domain shares are invitations, never auto-accepted

A **new** share whose sharee is outside the owner's domain is stored with
`share_invitestatus = 1` (no response), whatever the history. It does not
appear in the sharee's calendar list, and it cannot be opened by URL, until
the sharee accepts it. This answers threat 1.

Storage has to be told, because it cannot see domains. The plugin sets a
flag on the entry (`Sharee.Invitation bool`), and the row records it in a
new column:

```sql
ALTER TABLE calendarinstances ADD COLUMN share_invited_at bigint;  -- unix seconds
```

It is set when a cross-domain row is created and never cleared. It marks the
row as a cross-domain invitation, and it is the clock for expiry (3.5).

"Cross-domain" is decided by the **address the owner typed**: its domain is
not the owner's. It does not depend on whether the address resolves, so the
decision itself tells the sender nothing.

`CalendarsForUser` hides a pending row that is marked, next to the ones with
a decline:

```sql
WHERE principaluri = $1
  AND NOT (access IN (2, 3) AND share_invitestatus = 1
           AND (share_invited_at IS NOT NULL
                OR EXISTS (SELECT 1 FROM share_declines d ...)))
```

This leaves every existing row as it is, so no data has to be migrated.
(Hiding all pending rows would be a shorter clause, but it would also hide
pending rows from sabre-era data that are visible today. To see whether any
exist: `SELECT count(*) FROM calendarinstances i WHERE access IN (2, 3) AND
share_invitestatus = 1 AND NOT EXISTS (SELECT 1 FROM share_declines d WHERE
d.calendarid = i.calendarid AND d.principaluri = i.principaluri)`.)

**An accepted row keeps its status.** Today a set rewrites the status of an
existing row (section 1). With "cross-domain is always 1", changing an
accepted colleague's access from read to read-write would take the calendar
out of their home again. So for a row marked as an invitation, a set changes
access and display name only; the status moves only through `ShareReply`.

### 3.2 A decline sticks, and stays quiet

Today a decline only half sticks: the calendar stays out of the home, but a
new share makes a new notification each time (section 1), and the row
vanishing from the roster tells the owner that the address is an account.
For a row marked as an invitation:

- Decline **unbinds** the row instead of deleting it: `principaluri` becomes
  NULL, status stays 1, `share_invited_at` stays. The notification is deleted
  and the decline recorded, as today. On the roster nothing changes, and the
  row expires when it would have anyway.
- While a decline is on record, a new cross-domain share of that calendar to
  that person is stored unbound, with no notification and no email.

- This holds for a row that is already there, too. Today a set on an
  unresolved row binds it as soon as the address resolves (`matchSharee`), so
  the owner sending the same address again after a decline would bind the row
  and notify the recipient again. The rule in 3.4 ("when a row is bound")
  stops that.
- A recipient who **accepted** and later removes the calendar from their home
  is handled as today: the row is deleted and a decline recorded. The owner
  sees them leave the roster, which reveals nothing new, because the
  acceptance already showed that the address is an account. The next share is
  then stored unbound and silent, like after a decline.

Answers threats 2 and 6, and the decline half of threat 3. The price: someone
who declined or removed the calendar cannot be invited to it again (see
section 6).

Same-domain behaviour is unchanged.

### 3.3 The recipient's domain decides

A new setting per domain in `domain_scheduling_policy`, keyed on the
**recipient's** domain, because the recipient is the one exposed to abuse:

```sql
ALTER TABLE domain_scheduling_policy
  ADD COLUMN share_from text NOT NULL DEFAULT 'same_domain'
    CHECK (share_from IN ('same_domain', 'partners'));

CREATE TABLE domain_share_partners (
  domain         text NOT NULL,   -- the recipient domain
  partner_domain text NOT NULL,   -- a domain allowed to invite it
  PRIMARY KEY (domain, partner_domain)
);
```

- `same_domain` (the default, and what a domain with no row gets): today's
  behaviour. Nothing changes until an admin opts in.
- `partners`: accept invitations from the domains listed in
  `domain_share_partners`.
- `anyone`: accept invitations from any domain on the server. *Not built*:
  the first open question below suggested shipping without it, and the
  CHECK constraint leaves it out. Adding it is one value in the constraint
  and one branch in `DomainPolicy.AdmitsInvitation`.

For two domains that work together, each one lists the other. The policy is
read through a cache like `CachedSharePolicy` (60 s TTL). Rows are managed by
SQL at first, like `share_notify`; a `calctl` command can follow. Both new
objects go into `internal/schema/check.sql` with the migration.

A request made by an admin stays exempt from the domain rule, as today, and
its shares across domains are still auto-accepted.

### 3.4 Every cross-domain address looks the same to the sender

`admitSharees` today drops an address that names nobody. If it now kept
cross-domain addresses that resolve to an allowed account and dropped the
rest, the roster would again tell the sender which addresses are accounts in
which domains (threat 3), and also which domains allow them.

So **every** cross-domain address the owner enters is stored as a pending
invitation, whether or not:

- it resolves to an account,
- the recipient domain allows invitations from the owner's domain,
- it is an alias rather than the primary address,
- its domain is hosted on this server at all.

Only the ones that resolve and are allowed are bound to a principal and get a
notification. The others are stored with a NULL principal, and with status 1,
not 4: the roster XML says `invite-noresponse` for one and `invite-invalid`
for the other, and only calclient shows both as "pending"
(`shared/store/sharing.js:41`).

The sender learns that an address is a real, willing account only when it is
**accepted**, which the recipient chose to reveal.

What is left is timing: a bound row costs a notification insert and perhaps
a mail job more than an unbound one. The mail is already sent by a worker.
The difference of one insert is small next to the request's own variance,
and the per-owner cap (3.5) limits how many samples a sender gets.

Rule changes:

- `admitSharees`: a cross-domain address is let through with `Principal` set
  only if it resolves, is in a domain whose policy admits the owner's domain,
  and is not the owner. Otherwise it is let through with `Principal = ""`
  rather than dropped. Either way `Invitation` is set. Same-domain behaviour
  is unchanged.
- `applyShareeChanges`: an unresolved entry with `Invitation` set is stored
  (status 1, NULL principal) instead of skipped at `sharing.go:312`.
  Same-domain unresolved addresses are still not stored, so nothing changes
  inside a domain (there the roster can already be read through the
  directory search).
- **One row per address.** Today entries are merged by principal
  (`finalSharees`, `matchSharee`), so two addresses of one account make one
  row and two addresses of nobody make two. For invitations an entry is
  matched by its address only. If the principal already has a row on this
  calendar under another address, the new entry is stored unbound. One
  principal still has at most one bound row per calendar (the unique index
  on `(principaluri, calendarid)` enforces it).
- **When a row is bound.** One function decides it, for a new row and for a
  set that matches an unbound invitation row alike. The row is bound, and the
  recipient notified, only if all of these hold: the address resolves; the
  recipient domain's policy admits the owner's domain; the principal is not
  the owner; no decline of this calendar is on record for the principal
  (3.2); the principal has no other row on this calendar; the owner has
  fewer than 3 outstanding bound invitations to the principal (3.5); the
  principal has not blocked the owner (3.7). Otherwise the row is stored, or
  stays, unbound. A bound row is never unbound by a set.
- **Account purge.** A pending invitation row bound to a purged account is
  unbound, not deleted (section 1 has today's behaviour). Otherwise the row
  leaving the roster would say that the address was an account. An accepted
  row is deleted as today.
- An existing roster entry keeps today's exemption: it can be changed and
  removed whatever the policy says now. A policy that is withdrawn does not
  take away shares that were accepted.

Aliases: with the rules above an alias is simply an address that does not
resolve, and looks like any other. Resolving it would need a lookup in rcptd,
because calserver has no alias table (section 1). That is a separate change
(section 6).

### 3.5 Limits on stored invitations

Storing addresses that are not accounts brings back threat 5. Bounds:

- `MaxSharees` per calendar, unchanged, and counted under the calendar lock as
  today.
- A per-owner cap on **outstanding cross-domain invitations** across all their
  calendars (rows with status 1 and `share_invited_at` set, bound or not),
  e.g. 100. Over the cap, the request is refused with a 403 and a clear
  message. This also stops spraying invitations through many small calendars.
  The calendar lock does not cover it, because two requests on two calendars
  of one owner run side by side: a request that adds an invitation first
  takes a per-owner lock (`pg_advisory_xact_lock` on the owner principal),
  then the calendar lock. `ShareReply` takes only the calendar lock, so the
  order cannot deadlock. A partial index on `calendarinstances (calendarid)
  WHERE share_invited_at IS NOT NULL AND share_invitestatus = 1` keeps the
  count cheap.
- At most 3 outstanding **bound** invitations from one owner to one
  recipient. A further one is stored unbound, not refused, because a refusal
  would say that the address is an account. Answers the second half of
  threat 6.
- Expiry: a pending invitation whose `share_invited_at` is older than 30 days
  is deleted, together with its notification. The roster shows it gone; the
  owner can invite again. There is no sweep for this today; add one next to
  `RunChangeLogPruner`, on the same hourly tick.

### 3.6 Where the invitation goes

The invitation **is** the notification in the recipient's notification
collection, answered in the calendar app. Accepting always happens while
signed in.

calclient and Apple Calendar show these notifications. A recipient whose
only client does not read the notification collection never sees the
invitation there and has to accept it in calclient; the email below is what
tells them to.

Email is only a pointer to it, under these rules:

- Only if the recipient domain has `share_notify = 'email'`, there is a mailer
  and a `-web-url`, and the `shareLimiter` lets it through. All of that
  already exists, and the worker's revalidation (`SharedInstance`) finds a
  pending row.
- Only for a bound row, sent to the recipient's canonical mailbox. Never to
  the address the owner typed, and never for an unbound row (that would turn
  the share form into "send mail to anyone").
- **No accept link, and no calendar in the link.** The existing deep link
  (`/cal/calendar?cal=…`) does not work here: the calendar is hidden, so
  calclient answers "isn't available to this account" and does not open the
  invitations panel (section 1). Use a link that only opens the panel after
  sign-in, e.g. `/cal/calendar?invites=1`, which needs a small addition to
  `router.js` and `main.js`. A forwarded or leaked email cannot accept
  anything.
- **Fixed content for cross-domain invitations.** No calendar name, no
  display name, no comment: those are free text the sender controls, and
  across domains they would let anyone send mail with their own text from the
  server's address (threat 4). The mail names the sender only by their
  verified primary address:

  ```
  From: "Calendar" <calendar@server-domain>
  To: bob@other.example
  Subject: You have a calendar invitation

  alice@example.org invited you to a shared calendar.
  Sign in to accept or decline it:
  https://calendar.example.com/cal/calendar?invites=1

  Nothing is added to your calendars unless you accept.
  ```

  No `Reply-To`, so a reply does not reach a sender the recipient does not
  know. `ShareMailer.frame` builds the same-domain text today; this is a
  second framing next to it, chosen by a field on the job.
- Today the plugin skips email for pending shares
  (`internal/caldav/sharing.go:340`), because the same-domain mail says "it's
  already in your list". Keep that skip for same-domain pending shares
  (re-shares after a decline), and add the cross-domain invitation mail as
  its own case, sent only when the change is `Created` (a new bound row, or
  an unbound row that was just bound).

The in-app notification keeps the capped comment: only the recipient sees
it, inside their own account, and Accept and Decline are next to it. For the
card to be readable it should also say who and what. Set the notification's
organizer name to the owner's primary address, and store the calendar's
display name with it (a new `notifications` column, capped at 80 runes like
the mail's names), since a recipient in another domain cannot read the
owner's calendar to look it up.

The iMIP route (a `text/calendar` email) is not used: it is for events, and
there is no standard way to invite someone to a whole calendar by it.

### 3.7 Block a sender (optional, phase 2, *not built*)

A "Block this person" action next to Decline, stored per recipient
(`share_blocks(principal, blocked_principal)`). An invitation from a blocked
owner is stored unbound (pending, no notification, no email), so the sender
still cannot tell. Decline already stops the same calendar; this stops new
calendars from the same person.

### 3.8 calclient

- The share dialog (`cal/js/main.js:413`): the "wasn't added" message from
  67824aa stays for the same-domain cases. A cross-domain address now always
  lands on the roster, so the message no longer fires for it. Change the
  wording near the field: "People in other domains get an invitation and see
  the calendar once they accept. They need an account on this server."
- The roster row (`main.js:375`): show "invited" instead of "pending". The
  client cannot tell a cross-domain entry from a same-domain re-share after
  a decline, and should not try; "invited" is right for both.
- The invitations panel: the existing Accept/Decline, with the calendar name
  and sender from 3.6. Add "Block" with 3.7.
- The `?invites=1` link from 3.6.
- After Accept the calendar appears: `replyShareInvite` already calls
  `loadCalendars` (`shared/store/sharing.js`).

## 4. Tests

- **Storage (dev Postgres):** a cross-domain resolved sharee gets status 1 and
  is absent from `CalendarsForUser` until `ShareReply` accepts, then present.
  Changing the access of an accepted invitation leaves it accepted and
  listed. An unresolved cross-domain address is stored with status 1 and NULL
  principal; a same-domain unresolved address is still not stored. A decline
  leaves the row on the roster, unbound, and a later share adds no
  notification; setting the same address again does not bind the row either.
  A recipient who accepted and then deletes the calendar leaves the roster,
  and a later share to them is stored unbound. Purging the recipient's
  account leaves a pending row on the roster, unbound. The per-owner cap refuses the request that would exceed it,
  also when the requests go to two calendars at once. The fourth invitation
  to one recipient is stored unbound. Expiry removes old pending rows and
  their notifications, and leaves accepted ones.
- **Plugin:** with recipient policy `same_domain`, `partners` (listed and
  unlisted) and `anyone`, the `{cs}invite` roster the owner reads is the same
  byte for byte for an existing account, a missing account, an alias, a
  disallowed domain, a domain not hosted here, a second address of an account
  already invited, and an account that declined. Only the allowed, resolved
  sharee gets a notification. The owner sharing with themselves is still
  dropped. Admins are unaffected.
- **Email framing:** a cross-domain notice has the fixed subject and body, no
  calendar name, no comment, no Reply-To, and a link with no calendar in it.
  Same-domain framing is unchanged. No email for unbound rows.
- **Hidden rows:** a pending row cannot be read by URL (PROPFIND/GET/REPORT on
  the instance return 404), cannot be written, and does not show in the
  recipient's free-busy.
- **calclient e2e:** bob in example.org shares with a user in a second dev
  domain whose policy is `partners`; the roster shows "invited"; the sharee
  sees nothing in the sidebar, opens `?invites=1`, accepts in the invitations
  panel, and the calendar appears. After a decline the owner's roster is
  unchanged and a new share shows the sharee nothing. Needs a second domain
  on the dev DB (the e2e accounts are all in example.org today).

## 5. Rollout

1. Schema (migration `0010`): `share_invited_at` and its partial index,
   `share_from`, `domain_share_partners`, the notification's calendar name;
   `check.sql`; the policy cache.
2. Storage: the `Invitation` flag, the `CalendarsForUser` clause, status kept
   on update, unbind on decline and on purge, one row per address, the
   binding rule, the caps and the per-owner lock.
3. `admitSharees`: cross-domain addresses let through under the policy.
4. The cross-domain invitation email and the `?invites=1` link.
5. calclient wording, roster label and the invitation card.
6. The expiry sweep.
7. Enable for one pair of domains (`partners`), check the flow end to end and
   mail placement, then document how admins opt in.

Steps 1 and 2 change nothing for existing rows: no row is marked as an
invitation until step 3 creates one. From step 3 on, an owner can store
pending cross-domain rows whatever the policy (that is the point of 3.4), so
the caps and the sweep (step 6) must be in before it ships. Nothing reaches a
recipient until their domain sets `share_from` to something other than
`same_domain`.

## 6. Open questions

- Should `anyone` exist at all, or only `partners`? `anyone` is convenient on
  a server where every domain is one organisation, and risky on a shared
  hosting server. Suggested: ship only `same_domain` and `partners`, and add
  `anyone` if someone asks for it.
- How does someone undo a decline, or get back a calendar they removed? With
  3.2 the owner cannot invite them to that calendar again. Options: let a decline of an invitation lapse after
  some months, or show the recipient a list of declined invitations with
  "Accept after all". Suggested: the list, in a later phase.
- Should an unbound invitation bind to the account later: when the address is
  first provisioned (sign-in), or when the recipient's domain starts to allow
  the owner's? Today `matchSharee` binds a row only when the owner shares
  again. Suggested: a later phase.
- Should an invitation reach a colleague by an alias or a login identity?
  That needs an address lookup in rcptd (the `/auth` answer names the account
  only for a login), with a cache, on the share path. It would help
  same-domain sharing too. Suggested: a separate plan.
- If a recipient domain withdraws its policy, should invitations that are
  still pending stop being acceptable? As written they stay acceptable until
  they expire.
- Should the owner's own domain also be able to restrict outgoing
  cross-domain shares (a `share_to` setting)? Not needed for abuse
  protection, but some organisations may want it.

## 7. As built

Where the code is:

- Schema: `internal/schema/migrations/0010_cross_domain_invitations.sql`,
  checked by `internal/schema/check.sql`. The index is
  `calendarinstances_pending_invitations`; the notification's calendar name
  is `notifications.calendarname`.
- Policy: `storage.DomainPolicy.AdmitsInvitation`, behind
  `storage.CachedInvitationPolicy` (one minute), wired as
  `SharingPlugin.Invitations` in `internal/server/server.go`.
- Plugin: `SharingPlugin.admitSharees` and `invitee`
  (`internal/caldav/sharing.go`). Whether an address is cross-domain is
  decided by the domain of the `mailto:` address typed, against the owner's
  primary address. A non-`mailto:` href is handled as before.
- Storage: `applyInvitation`, `mayBindInvitation`, `outstandingInvitations`,
  `lockOwnerInvitations` and the decline in `ShareReply`
  (`internal/storage/sharing.go`); the purge in `deleteUserCascadeRows`.
- Limits: `caldav.MaxOutstandingInvitations` (100),
  `caldav.MaxInvitationsPerRecipient` (3), `caldav.InvitationLifetime` (30
  days). The sweep is `storage.RunShareInvitationExpiry`, started hourly in
  `cmd/calendsd/main.go` whenever there is a database.
- Notification: every invite notification now carries the owner's primary
  address as the organizer's common name and the calendar's name as
  `{urn:calendsd}calendar-name` (`urn:x-calserver` before
  docs/design/CALENDSD-NAMES-PLAN.md §4), also for shares inside a domain.
- Email: `ShareMailer.frameInvitation` (`internal/caldav/share_notify.go`).
- calclient: `?invites=1` (`router.js`, `main.js`), the dialog wording, the
  "invited" roster label and the calendar name on the invitation card.
- Tests: `internal/storage/share_invitations_test.go`,
  `TestCrossDomainShareIsAnInvitation` and `TestShareKeepsExistingSharees`
  in `internal/caldav/sharing_scope_test.go`,
  `TestShareWorkerFramesInvitation`, and the e2e spec
  `cmd/calclient/web/e2e/tests/cross-domain-sharing.spec.js` (it seeds
  `xena@partner.example` and a `partners` policy into the dev DB).

Choices the plan left open, as made:

- A row from before this change (an admin's cross-domain share, or one made
  before the domain rule) that a cross-domain address matches keeps its
  principal and status; only its access and display name change.
- A decline unbinds only a row that is still pending. A decline sent for an
  accepted invitation deletes the row and records the decline, as removing
  the calendar from the home does.
- The per-recipient limit counts only invitations still pending, so once
  the recipient answers one, the next invitation to them is bound again.
- Removing an invitation matches by the typed address only, so it cannot
  remove a row stored under another address of the same person.
- When the owner deletes the calendar, invitation notifications stay in the
  recipients' inboxes, as notifications of same-domain shares always have
  (`deleteCalendarRows` does not touch `notifications`). Accepting one then
  does nothing.

### Opting a domain in

Nothing reaches a recipient until their domain admits the sender's. For two
domains that work together, each lists the other.

The web apps set the policy through the admin API (the same listener, key
and `allowed_hosts` as the account endpoints; the plan is
`docs/calserver-sharing-api-plan.md` in the ansible repo). Code:
`internal/adminapi/sharing.go` over `storage.DomainPolicy.SharingPolicy`,
`SetSharingPolicy`, `ForgetDomain` and `ListSharingPolicies`
(`internal/storage/sharing_policy.go`).

| Method and path | Effect |
|---|---|
| `GET /admin/domains/{domain}/sharing` | The domain's policy; the defaults (`same_domain`, `off`, `[]`) when it has none. Never 404. |
| `PUT /admin/domains/{domain}/sharing` | Replace the whole policy in one transaction; answers what was stored. `local_notify` is left alone. |
| `DELETE /admin/domains/{domain}/sharing` | Forget the domain: its policy row, its partner rows, and every partner row in another domain that names it. 200 also when there was nothing. |
| `GET /admin/sharing?limit=&offset=&after=` | Every domain with a policy row or partner rows of its own (`"stored": true`), or only named as a partner (`"stored": false`, the defaults), by name. At most 1000 a page; `after` as in the account listing. `{"domains": [...], "total": n}` |

The body of GET and PUT:

```json
{"domain": "subsidiary.example", "share_from": "partners",
 "share_notify": "email", "partners": ["parent.example", "brand.example"]}
```

PUT requires `share_from` and `share_notify`; `domain` may be left out and
must otherwise match the path; unknown fields are refused. Partners are
lower-cased, deduplicated and sorted. 400, with the reason, for a value
outside the CHECK constraints, a partner that is not a domain name, the
domain as its own partner, more than 50 partners. `same_domain` with
partners is stored: the list admits nobody in that mode. A domain name is
ASCII (IDNs as `xn--` labels), at least two labels of letters, digits, `-`
and `_`, looser than the web apps' own check so that every name they store
can be forgotten. Requests count under `sharing_get`, `sharing_put`,
`sharing_forget` and `sharing_list` in `calserver_admin_api_requests_total`.

By hand, as an operator: `calctl panel`'s calendar sharing page
(`/calendar-sharing`) lists every domain calserver holds, shows one domain
from both sides (its partners, and the domains that admit it), and behind
`-readonly=false` sets or forgets a policy with the API's rules
(`/api/set-calendar-sharing`, `/api/forget-calendar-sharing`,
audit-logged). Unlike the web apps it does not check that a partner is
hosted here. Or the same in SQL:

```sql
INSERT INTO domain_scheduling_policy (domain, share_from)
     VALUES ('subsidiary.example', 'partners')
ON CONFLICT (domain) DO UPDATE SET share_from = 'partners', updated_at = now();
INSERT INTO domain_share_partners (domain, partner_domain)
     VALUES ('subsidiary.example', 'parent.example');

-- and the other way round, if the parent's users should get invitations too
INSERT INTO domain_scheduling_policy (domain, share_from)
     VALUES ('parent.example', 'partners')
ON CONFLICT (domain) DO UPDATE SET share_from = 'partners', updated_at = now();
INSERT INTO domain_share_partners (domain, partner_domain)
     VALUES ('parent.example', 'subsidiary.example');
```

Domains are lower-case. A change takes effect within a minute. With
`share_notify = 'email'` on the recipient's domain, the recipient also gets
the fixed invitation email. To withdraw, set `share_from = 'same_domain'`
or delete the partner row; shares already accepted stay.

