# Plan: one iCalendar/vCard parser and serializer in calweb

> **Superseded (2026-12-21).** calweb is to be replaced by alps
> (`../alps`), which already edits calendars and contacts in Go on go-ical
> and go-vcard. This plan is not being carried out. It is kept for its survey
> of the content-line bugs in calweb (§0), which stay open until alps takes
> over.

## 0. Purpose

calweb reads and writes iCalendar and vCard in three different ways:

1. **A tree parser**, `ical.parse`. Views and the store read the fields they
   show through it.
2. **Line surgery on unfolded text.** `unfold` produces the lines, and the
   edit helpers match them with regexes and splice in strings:
   `setPartstat`, `setOccurrencePartstat`, `addOverride`, `cancelOccurrences`,
   `setMasterProps`, `setMasterAlarms`, `dropForward`, `convertSeriesToZone`,
   `forceSendAttendees`, and in the store `rewriteMemberLines`, the group
   rename and the free-busy reader.
3. **Hand-built lines.** Template strings such as
   `` `ORGANIZER;CN=${icalEscape(x)}:mailto:${x}` `` appear in `ical.js`
   (`eventLines`, `buildTodo`, `buildVCard`, `buildFreeBusyRequest`),
   `cal/js/event-dialog.js`, `shared/store/tasks.js`, `contacts.js`,
   `dedup.js` and `events.js`. There are about 110 of them.

Each layer re-implements part of the content-line grammar (RFC 5545 §3.1,
RFC 6350 §3.3), and each gets a different part wrong. Most of the calweb
findings in review-2026-12 come from this:

- **W9:** the colon inside a quoted parameter.
- **W8:** lost N, ADR and URL parts; quoting dropped on preserved lines.
- **W4:** the import rebuilt components from the tree and lost VALARMs,
  VTIMEZONEs and quoting.
- **W1:** an edit wrote an ORGANIZER line it shouldn't have.
- **The W8 follow-up:** a comma list was quoted as one value.

The survey for this plan found more of the same class:

- **`rewriteMemberLines`** (dedup.js) and **the free-busy reader** split at
  the first `:`, so a quoted parameter holding a colon breaks them, as in W9.
- **`forceSendAttendees`** matches the address as a substring of the whole
  line. `a@x.org` therefore also matches `a@x.org.uk`, and matches a CN
  holding the address.
- **`eventLines` and the event dialog** write the organizer's `CN` with
  `icalEscape`. That is TEXT-value escaping, but a parameter value is quoted,
  not escaped, so `CN=Smith\, John` is invalid.
- **`foldLong` folds by UTF-16 code units.** A non-ASCII line can exceed 75
  octets, and an astral character such as an emoji can be split between its
  surrogates. The result is invalid UTF-8 on the wire.
- **`masterComponentRange`** decides that a component is an override by
  searching for `RECURRENCE-ID` in every line of the block, nested VALARMs
  included.

The goal is **one grammar**: a single parser producing a component tree, a
single serializer writing it, and edits done on the tree. Nothing outside the
core builds or splits content lines by hand.

## 1. Constraints

- **Round-trip fidelity.** A property the edit doesn't touch is written back
  exactly as it was read: the same name, group, parameters (their order,
  quoting and case) and value. Only folding may change. Clients store data
  calweb doesn't model (X- properties, Apple item groups, vCard 2.1 flags),
  and losing it is what W4 and W8 were about.
- **Same behaviour.** Every exported function keeps its outputs, except where
  the old output was a bug, and each such change is listed in its commit. The
  existing unit tests (`tests/ical.test.js` and others, 215 in all) and the
  e2e suite stay green throughout. The DST code (`convertSeriesToZone`,
  `shiftDate`, the split helpers) is the riskiest part, so it moves last and
  behind characterization tests.
- **Small steps.** Each phase below is one or a few commits that can ship on
  their own. Old helpers keep their signatures until their last caller has
  moved, so no step needs a flag day.
- **No dependency.** The grammar fits in a few hundred lines and calweb has no
  build step, so this is our own module, not a library.

## 2. Design

### 2.1 Data model

```
Component { name: 'VEVENT', props: Property[], children: Component[] }
Property  { name: 'ATTENDEE', group: '' | 'ITEM1',
            params: [[name, [values…]], …],  // ordered; each value unquoted
            value: 'mailto:a@x',            // raw, still escaped
            raw?: 'ATTENDEE;CN="Ops: EMEA":mailto:a@x' }  // unfolded source line
```

- **Parameters** keep their order and hold a list of values each.
  `TYPE=HOME,PREF` is `['HOME', 'PREF']`, which settles the comma-list
  question once.
- **The value is kept raw (still escaped).** Escaping depends on the value
  type: TEXT unescapes `\n`, `\,`, `\;` and `\\`; a vCard structured value (N,
  ADR) splits on `;` and then on `,`; URI, DATE-TIME and RECUR are taken
  literally. So decoding is done by accessors (§2.3), never by the parser.
- **`raw`** is the source line, kept for as long as the property is
  unchanged. The serializer writes `raw` when it is present, which is what
  guarantees round-trip fidelity. Every mutation through the API drops it.
- **Names** are upper-cased for matching. The original spelling stays in
  `raw`.

The tree replaces today's `{type, props, children}` shape. During the
migration, `parse` returns both `name` and a `type` alias, so existing readers
(`instanceFrom`, `parseContact`, `readReminders`, …) keep working until they
move.

### 2.2 Grammar (one place)

- **`parse(text)`:**
  - Unfolds CRLF or LF followed by a space or tab.
  - Splits each line at the first colon outside quotes, then splits the
    parameters at semicolons outside quotes, and each parameter's values at
    commas outside quotes.
  - Recognizes `group.NAME`.
  - Accepts valueless vCard 2.1 parameters (`TEL;HOME;VOICE:`), which `raw`
    keeps as written.
  - Builds the nesting from BEGIN and END lines.
  - Is lenient: it never throws. An unparsable line is kept in its component
    as `{raw}` and written back as it was. This is the server's job, as the
    old header of ical.js says.
- **`serialize(component)`:**
  - Writes CRLF line endings.
  - Folds at 75 **octets**, never inside a UTF-8 sequence or a surrogate
    pair.
  - Quotes a parameter value when it contains `;`, `:` or `,`. A comma
    *between* values is written bare.
  - Never writes a `"` inside a parameter value. RFC 5545 has no escape for
    it, so it is dropped (RFC 6868 `^'` encoding is not worth supporting
    here).
- **`splitObjects`** (the import) becomes a tree walk over `parse` and keeps
  its behaviour. The objects are serialized from the components, with `raw`
  preserved.

### 2.3 Typed accessors and constructors

These are the only way code outside the core reads or writes values.

- **Reading:**
  - `text(prop)` unescapes TEXT.
  - `structured(prop)` returns `string[][]` for N and ADR.
  - `param(prop, name)` returns the first value; `params(prop, name)` returns
    the list.
  - `date(prop)` returns `{allDay, date, tzid}`. This is today's
    `parseICalDate` with `TZID` taken from the parameters.
  - `address(prop)` returns the lowercased address without `mailto:`.
- **Constructors:**
  - `textProp(name, s)`.
  - `dateProp(name, date, {allDay, tz})`, which replaces `dtLine`,
    `occurrenceLine` and the `dt` closure in `eventLines`.
  - `calAddress(name, email, params)` for ORGANIZER and ATTENDEE. It quotes
    `CN`, and can't produce `CN=Smith\, John`.
  - `rawProp(name, value, params)` for RRULE, URL and the like.
- **Tree edits:**
  - `master(cal, type)` finds the component with no top-level
    `RECURRENCE-ID`.
  - `overrides(cal, type)` and `findOverride(cal, instant)` compare by
    instant, as `lineInstant` does today.
  - `setProps(comp, {NAME: Property | Property[] | null})` is today's
    `setMasterProps` semantics: replace at the first occurrence, drop
    duplicates, append before END, leave nested components alone.
  - `removeComponents(comp, pred)` and `addChild(comp, child)`.

The module stays `shared/ical.js` so imports don't churn. If it grows past
about 1500 lines, the grammar and accessors move to `shared/ical/core.js` and
the calendar operations stay in `ical.js`.

## 3. Phases

**Phase 0: characterization tests (no code change).**
- **A round-trip corpus** in `tests/fixtures/ical/`: real exports from Apple
  Calendar and Contacts, Google, Outlook ("Customized Time Zone", quoted
  CNs), Thunderbird, DAVx5/ez-vcard and vCard 2.1/3.0/4.0. They cover
  item-grouped properties, comma lists, colons and semicolons in quoted
  parameters, folded multi-byte UTF-8, and nested VALARMs. Fixtures are
  anonymised; no real addresses are committed.
- **One golden test per text-surgery function** over that corpus, recording
  today's output, so every later phase shows exactly what changed.

**Phase 1: the core.**
- The data model, parse, serialize, octet folding and accessors (§2.1–2.3),
  with unit tests. These include the round-trip property: `serialize(parse(x))`
  unfolds to `unfold(x)` for every fixture.
- `parse` returns the new tree, with the `type` alias. `splitObjects` moves
  onto it.
- `foldLong` and `vcardLine` become thin wrappers over the serializer.

**Phase 2: the edit helpers onto the tree, signatures unchanged.**
- **2a:** `setPartstat`, `setOccurrencePartstat`, `forceSendAttendees`
  (comparing exact addresses, which fixes the substring match).
- **2b:** `addExdate`, `addExdateLine`, `addOverride`, `cancelOccurrences`,
  `dropForward`.
- **2c:** `setMasterProps` and `setMasterAlarms`. While their callers still
  pass line strings, `setMasterProps` parses the replacement lines with the
  core.
- **2d (last, the DST code):** `convertSeriesToZone`, `convertAndMove`,
  `utcSeriesInfo`, and the split helpers (`splitSeriesRRules` and its
  callers). The golden tests from phase 0 and `dst.spec.js` gate this step.
  That spec's six seed failures must be fixed first (a separate item on the
  list) so it can gate at all.

Each sub-phase is one commit. Its message lists the golden outputs that
changed and why.

**Phase 3: builders produce trees.**
- `eventLines` returns Properties and `buildEvent` serializes a tree.
- `buildTodo`, `buildFreeBusyRequest`, `buildVCard`, `buildPhotoLine`, the
  group card (`contacts.js`) and `adrLine` (`dedup.js`) move the same way.
- `eventLines` callers in event-dialog (override creation) move with it.

**Phase 4: callers stop building lines.**
- `setMasterProps` takes Properties. The ~20 call sites in `event-dialog.js`,
  `tasks.js` and `events.js` switch to constructors such as
  `textProp('SUMMARY', s)` and `calAddress('ATTENDEE', …)`.
- `answerCopy` (invites.js) uses `overrides()` instead of a hand-written
  depth walk.
- `occurrencesOf` reads `RECURRENCE-ID` from the tree.
- The group rename, `rewriteMemberLines` and the free-busy reader all read
  and write Properties.

**Phase 5: remove the old surface and keep it removed.**
- Drop the exports `unfold`, `fold`, `foldLong`, `valueColon`, `vcardLine`,
  `icalEscape` and `icalUnescape` (moved into the accessors), and the line
  constructors (`dtLine`, `occurrenceLine`).
- A unit test (`tests/no-handbuilt-lines.test.js`) scans `web/` outside the
  core for template literals shaped like a content line (`` `[A-Z-]+[;:]${ ``)
  and for `/^NAME[;:]/` regexes, and fails on any. This is the guard that
  makes "one grammar" stay true.

## 4. Testing

- **Unit:** the core's grammar edge cases; the round-trip corpus; golden
  outputs per edit helper; and regression tests for each bug fixed on the way
  (the substring match, CN escaping, octet folding, `rewriteMemberLines` and
  the free-busy reader with a quoted colon).
- **e2e:** the full suite after every phase. The suites that cover the moved
  code most are `contacts-manage`, `dedup`, `ics-import`, `invitee-edit`,
  `tasks`, `recurrence-builder`, `description-attachments` and `dst`.
- **CalDAVTester** isn't affected (server only).

## 5. Out of scope

- **A shared recurrence-scope model** for RSVP, cancel and import (the other
  half of recurring weakness 7). It is easier once edits are tree operations,
  but it is its own change.
- **The protocol demo app's own code** (`web/app/`). It calls `buildEvent`
  and `eventLines` (in the scheduling, events and export panels) and keeps
  its UTC form through `eventLines(tz: undefined)`. It moves only as far as
  those shared builders move in phase 3. Its own panels aren't otherwise
  changed, but the phase 5 guard scans them too.
- **RFC 6868 parameter encoding, and vCard 4.0 output.** calweb writes vCard
  3.0 and keeps doing so.

## 6. Order and size

Phase 0 and 1 together are about 2 days. Phase 2a–2c is about 1 day, and 2d
about 1 day. Phase 3 is half a day, phase 4 one day, and phase 5 an hour.
Phases 0–2c are the ones that pay off, because they close the grammar bugs. 3–5
finish the job so the class can't come back. Phase 2d waits for the dst e2e
fixtures.
