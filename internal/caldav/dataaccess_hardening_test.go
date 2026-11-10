package caldav_test

// Tests for the limits and checks on reading and writing calendar objects:
// report and export size bounds, COPY and PUT validation, the ETag of a
// redacted view, and what a multiget may load.

import (
	"context"
	"fmt"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/migadu/calendsd/internal/acl"
	"github.com/migadu/calendsd/internal/auth"
	"github.com/migadu/calendsd/internal/caldav"
	"github.com/migadu/calendsd/internal/dav"
	"github.com/migadu/calendsd/internal/dav/mock"
	davxml "github.com/migadu/calendsd/internal/dav/xml"
)

// meteredBackend is the mock backend with the payload-free listings the
// Postgres backend has, counting every object that leaves it with its
// payload. A request that must not read payloads leaves the count at zero.
type meteredBackend struct {
	*caldav.MockSchedulingBackend
	payloadReads int
}

func (b *meteredBackend) CalendarObjects(ctx context.Context, id caldav.CalendarID) ([]caldav.ObjectInfo, error) {
	objs, err := b.MockSchedulingBackend.CalendarObjects(ctx, id)
	b.payloadReads += len(objs)
	return objs, err
}

func (b *meteredBackend) CalendarObject(ctx context.Context, id caldav.CalendarID, uri string) (*caldav.ObjectInfo, error) {
	obj, err := b.MockSchedulingBackend.CalendarObject(ctx, id, uri)
	if obj != nil {
		b.payloadReads++
	}
	return obj, err
}

func (b *meteredBackend) CalendarObjectsByURI(ctx context.Context, id caldav.CalendarID, uris []string) ([]caldav.ObjectInfo, error) {
	var out []caldav.ObjectInfo
	for _, uri := range uris {
		obj, err := b.MockSchedulingBackend.CalendarObject(ctx, id, uri)
		if err != nil {
			return nil, err
		}
		if obj != nil {
			b.payloadReads++
			out = append(out, *obj)
		}
	}
	return out, nil
}

func (b *meteredBackend) meta(obj caldav.ObjectInfo) caldav.ObjectInfo {
	obj.ETag = obj.QuotedETag()
	obj.Size = int64(len(obj.CalendarData))
	obj.CalendarData = nil
	return obj
}

func (b *meteredBackend) CalendarObjectsMeta(ctx context.Context, id caldav.CalendarID) ([]caldav.ObjectInfo, error) {
	objs, err := b.MockSchedulingBackend.CalendarObjects(ctx, id)
	for i := range objs {
		objs[i] = b.meta(objs[i])
	}
	return objs, err
}

func (b *meteredBackend) CalendarObjectsMetaByURI(ctx context.Context, id caldav.CalendarID, uris []string) ([]caldav.ObjectInfo, error) {
	var out []caldav.ObjectInfo
	for _, uri := range uris {
		obj, err := b.MockSchedulingBackend.CalendarObject(ctx, id, uri)
		if err != nil {
			return nil, err
		}
		if obj != nil {
			out = append(out, b.meta(*obj))
		}
	}
	return out, nil
}

var (
	_ caldav.MetaLister   = (*meteredBackend)(nil)
	_ caldav.BatchFetcher = (*meteredBackend)(nil)
	_ caldav.MetaFetcher  = (*meteredBackend)(nil)
)

var (
	propReadOnly     = xmlNM{Space: "http://sabredav.org/ns", Local: "read-only"}
	propComponentSet = xmlNM{Space: davxml.NSCalDAV, Local: "supported-calendar-component-set"}
)

// hardeningBackend: user1 owns "default" (calendar 1, any component),
// "events" (calendar 2, VEVENT only) and nothing else; user2 holds a
// read-only shared view "shared" of calendar 1's objects (calendar 3, kept in
// step by share()); user3 is in another domain and owns nothing.
func hardeningBackend() *meteredBackend {
	backend := &meteredBackend{MockSchedulingBackend: &caldav.MockSchedulingBackend{}}
	backend.Calendars = []caldav.CalendarInfo{
		{ID: caldav.CalendarID{Calendar: "1"}, URI: "default", PrincipalURI: "principals/user1"},
		{ID: caldav.CalendarID{Calendar: "2"}, URI: "events", PrincipalURI: "principals/user1",
			Props: map[xmlNM]any{propComponentSet: davxml.Raw(`<cal:comp name="VEVENT"/>`)}},
		{ID: caldav.CalendarID{Calendar: "3"}, URI: "shared", PrincipalURI: "principals/user2",
			Props: map[xmlNM]any{propReadOnly: "1"}},
	}
	backend.Objects = map[caldav.CalendarID]map[string]*caldav.ObjectInfo{}
	return backend
}

// store writes an object straight into the backend, past PUT validation.
func (b *meteredBackend) store(t testing.TB, calendar, name, data string) {
	t.Helper()
	if _, err := b.MockSchedulingBackend.CreateCalendarObject(context.Background(),
		caldav.CalendarID{Calendar: calendar}, name, []byte(data)); err != nil {
		t.Fatal(err)
	}
}

// share stores an object in calendar 1 and in user2's read-only view of it.
func (b *meteredBackend) share(t testing.TB, name, data string) {
	t.Helper()
	b.store(t, "1", name, data)
	b.store(t, "3", name, data)
}

func hardeningServer(backend caldav.Backend, loggedIn string) *dav.Server {
	sd := "http://sabredav.org/ns"
	principals := &acl.MemoryBackend{Principals: []acl.Principal{
		{URI: "principals/user1", Props: map[xmlNM]any{{Space: sd, Local: "email-address"}: "user1@example.org"}},
		{URI: "principals/user2", Props: map[xmlNM]any{{Space: sd, Local: "email-address"}: "user2@example.org"}},
		{URI: "principals/user3", Props: map[xmlNM]any{{Space: sd, Local: "email-address"}: "user3@elsewhere.example"}},
	}}
	root := mock.NewCollection("root")
	root.Attach(acl.NewPrincipalCollection(principals, "principals"))
	root.Attach(caldav.NewCalendarRoot(principals, backend, "calendars"))
	srv := dav.NewServer("/", root)
	srv.AddPlugin(auth.NewLoggedInPlugin(loggedIn))
	srv.AddPlugin(&acl.Plugin{AdminPrincipals: []string{"principals/admin"}})
	srv.AddPlugin(&caldav.Plugin{})
	srv.AddPlugin(&caldav.SchedulePlugin{})
	return srv
}

func vcal(components ...string) string {
	return "BEGIN:VCALENDAR\r\nVERSION:2.0\r\nPRODID:-//t//t//EN\r\n" + strings.Join(components, "") + "END:VCALENDAR\r\n"
}

func plainVEvent(uid, props string) string {
	return "BEGIN:VEVENT\r\nUID:" + uid + "\r\nDTSTAMP:20260101T000000Z\r\n" +
		"DTSTART:20260901T100000Z\r\nDTEND:20260901T110000Z\r\n" + props + "END:VEVENT\r\n"
}

func vtodo(uid string) string {
	return "BEGIN:VTODO\r\nUID:" + uid + "\r\nDTSTAMP:20260101T000000Z\r\nDUE:20260901T100000Z\r\nEND:VTODO\r\n"
}

func multigetBody(props string, hrefs ...string) string {
	var b strings.Builder
	b.WriteString(`<?xml version="1.0"?><C:calendar-multiget xmlns:D="DAV:" xmlns:C="urn:ietf:params:xml:ns:caldav"><D:prop>` + props + `</D:prop>`)
	for _, href := range hrefs {
		b.WriteString("<D:href>" + href + "</D:href>")
	}
	b.WriteString(`</C:calendar-multiget>`)
	return b.String()
}

func queryBody(props string) string {
	return `<?xml version="1.0"?><C:calendar-query xmlns:D="DAV:" xmlns:C="urn:ietf:params:xml:ns:caldav"><D:prop>` + props + `</D:prop>` +
		`<C:filter><C:comp-filter name="VCALENDAR"><C:comp-filter name="VEVENT"/></C:comp-filter></C:filter></C:calendar-query>`
}

const calendarDataProp = `<D:getetag/><C:calendar-data/>`

func expandProp(start, end string) string {
	return `<C:calendar-data><C:expand start="` + start + `" end="` + end + `"/></C:calendar-data>`
}

// TestMultigetAnswersARepeatedHrefOnce: the same resource named many times,
// in whatever spelling, is one response, not one copy of the object each.
func TestMultigetAnswersARepeatedHrefOnce(t *testing.T) {
	backend := hardeningBackend()
	backend.store(t, "1", "busy.ics", vcal(plainVEvent("busy", "SUMMARY:Only once\r\n")))
	srv := hardeningServer(backend, "principals/user1")

	hrefs := []string{"/elsewhere/x.ics", "/elsewhere/x.ics"}
	for range 50 {
		hrefs = append(hrefs, "/calendars/user1/default/busy.ics", "/calendars/user1/default/./busy.ics",
			"/calendars/user1/events/../default/busy.ics")
	}
	w := davRequest(t, srv, "REPORT", "/calendars/user1/default/", multigetBody(calendarDataProp, hrefs...), "Depth", "1")
	if w.Code != 207 {
		t.Fatalf("REPORT = %d:\n%s", w.Code, w.Body.String())
	}
	if n := strings.Count(w.Body.String(), "Only once"); n != 1 {
		t.Errorf("the object was returned %d times, want once", n)
	}
	if n := strings.Count(w.Body.String(), "/elsewhere/x.ics"); n != 1 {
		t.Errorf("the unresolvable href was answered %d times, want once", n)
	}
}

// TestMultigetCapsDistinctHrefs: a multiget may name a bounded number of
// resources; one more is refused outright.
func TestMultigetCapsDistinctHrefs(t *testing.T) {
	srv := hardeningServer(hardeningBackend(), "principals/user1")
	hrefs := make([]string, 0, 5001)
	for i := range 5001 {
		hrefs = append(hrefs, fmt.Sprintf("/calendars/user1/default/%d.ics", i))
	}
	w := davRequest(t, srv, "REPORT", "/calendars/user1/default/", multigetBody(`<D:getetag/>`, hrefs[:5000]...), "Depth", "1")
	if w.Code != 207 {
		t.Fatalf("multiget of 5000 hrefs = %d, want 207", w.Code)
	}
	w = davRequest(t, srv, "REPORT", "/calendars/user1/default/", multigetBody(`<D:getetag/>`, hrefs...), "Depth", "1")
	if w.Code != 403 || !strings.Contains(w.Body.String(), "number-of-matches-within-limits") {
		t.Fatalf("multiget of 5001 hrefs = %d, want 403 number-of-matches-within-limits:\n%s", w.Code, w.Body.String())
	}
}

// TestExpandWindowIsBounded: calendar-data <expand> is refused over more
// than 366 days, in a calendar-query and in a multiget, and still answered
// at the bound.
func TestExpandWindowIsBounded(t *testing.T) {
	backend := hardeningBackend()
	backend.store(t, "1", "daily.ics", vcal(plainVEvent("daily", "RRULE:FREQ=DAILY\r\n")))
	srv := hardeningServer(backend, "principals/user1")

	year := expandProp("20260901T000000Z", "20270902T000000Z") // 366 days
	wide := expandProp("20260901T000000Z", "20270903T000000Z")
	for name, body := range map[string]func(string) string{
		"calendar-query": queryBody,
		"calendar-multiget": func(props string) string {
			return multigetBody(props, "/calendars/user1/default/daily.ics")
		},
	} {
		w := davRequest(t, srv, "REPORT", "/calendars/user1/default/", body(year), "Depth", "1")
		if w.Code != 207 || strings.Count(w.Body.String(), "BEGIN:VEVENT") != 366 {
			t.Errorf("%s expanded over 366 days = %d with %d instances, want 207 with 366",
				name, w.Code, strings.Count(w.Body.String(), "BEGIN:VEVENT"))
		}
		w = davRequest(t, srv, "REPORT", "/calendars/user1/default/", body(wide), "Depth", "1")
		if w.Code != 403 || !strings.Contains(w.Body.String(), "366 days") {
			t.Errorf("%s expanded over 367 days = %d, want 403:\n%.300s", name, w.Code, w.Body.String())
		}
	}
}

// bigEvents stores n events of about size bytes each in calendar 1.
func bigEvents(t testing.TB, backend *meteredBackend, n, size int) []string {
	t.Helper()
	filler := "DESCRIPTION:" + strings.Repeat("x", size) + "\r\n"
	var hrefs []string
	for i := range n {
		name := fmt.Sprintf("big%d.ics", i)
		backend.store(t, "1", name, vcal(plainVEvent(fmt.Sprintf("big%d", i), filler)))
		hrefs = append(hrefs, "/calendars/user1/default/"+name)
	}
	return hrefs
}

// TestCalendarDataBudget: no single multiget, calendar-query or export
// gathers more than 64 MiB of calendar data; past that it is a 507.
func TestCalendarDataBudget(t *testing.T) {
	backend := hardeningBackend()
	hrefs := bigEvents(t, backend, 8, 9<<20) // 72 MiB in all
	srv := hardeningServer(backend, "principals/user1")

	for name, w := range map[string]*httptest.ResponseRecorder{
		"calendar-multiget": davRequest(t, srv, "REPORT", "/calendars/user1/default/",
			multigetBody(calendarDataProp, hrefs...), "Depth", "1"),
		"calendar-query": davRequest(t, srv, "REPORT", "/calendars/user1/default/",
			queryBody(calendarDataProp), "Depth", "1"),
		"export":          davRequest(t, srv, "GET", "/calendars/user1/default/?export", ""),
		"filtered export": davRequest(t, srv, "GET", "/calendars/user1/default/?export&componentType=VEVENT", ""),
	} {
		if w.Code != 507 {
			t.Errorf("%s over the budget = %d, want 507 (%d bytes returned)", name, w.Code, w.Body.Len())
		}
	}

	// Under the budget the same requests are answered: without the data a
	// multiget of all eight is small, and seven of them fit.
	w := davRequest(t, srv, "REPORT", "/calendars/user1/default/", multigetBody(`<D:getetag/>`, hrefs...), "Depth", "1")
	if w.Code != 207 {
		t.Errorf("multiget of the etags alone = %d, want 207", w.Code)
	}
	w = davRequest(t, srv, "REPORT", "/calendars/user1/default/", multigetBody(calendarDataProp, hrefs[:7]...), "Depth", "1")
	if w.Code != 207 {
		t.Errorf("multiget of 63 MiB = %d, want 207", w.Code)
	}
}

// TestExpansionBudget: expansion multiplies an object by its occurrences. A
// 300 KB daily event over a year is more than 100 MB of instances; it is
// refused before they are built, in a report and in an export.
func TestExpansionBudget(t *testing.T) {
	backend := hardeningBackend()
	backend.store(t, "1", "daily.ics", vcal(plainVEvent("daily",
		"RRULE:FREQ=DAILY\r\nDESCRIPTION:"+strings.Repeat("x", 300<<10)+"\r\n")))
	srv := hardeningServer(backend, "principals/user1")

	year := expandProp("20260901T000000Z", "20270901T000000Z")
	for name, w := range map[string]*httptest.ResponseRecorder{
		"calendar-query": davRequest(t, srv, "REPORT", "/calendars/user1/default/", queryBody(year), "Depth", "1"),
		"calendar-multiget": davRequest(t, srv, "REPORT", "/calendars/user1/default/",
			multigetBody(year, "/calendars/user1/default/daily.ics"), "Depth", "1"),
		// 2026-09-01 to 2027-09-01 as Unix time.
		"export": davRequest(t, srv, "GET", "/calendars/user1/default/?export&expand=1&start=1788220800&end=1819756800", ""),
	} {
		if w.Code != 507 {
			t.Errorf("%s expanding past the budget = %d, want 507 (%d bytes returned)", name, w.Code, w.Body.Len())
		}
	}
	// A month of it fits.
	w := davRequest(t, srv, "REPORT", "/calendars/user1/default/",
		queryBody(expandProp("20260901T000000Z", "20261001T000000Z")), "Depth", "1")
	if w.Code != 207 || strings.Count(w.Body.String(), "BEGIN:VEVENT") != 30 {
		t.Errorf("a month of the same event = %d with %d instances, want 207 with 30",
			w.Code, strings.Count(w.Body.String(), "BEGIN:VEVENT"))
	}
}

// TestExportLimitsHoldBeforePayloadsAreRead: an export over the object or
// byte limit is refused from the listing, without reading a single payload.
func TestExportLimitsHoldBeforePayloadsAreRead(t *testing.T) {
	t.Run("objects", func(t *testing.T) {
		backend := hardeningBackend()
		for i := range 50001 {
			backend.store(t, "1", fmt.Sprintf("%d.ics", i), vcal(plainVEvent(fmt.Sprintf("u%d", i), "")))
		}
		srv := hardeningServer(backend, "principals/user1")
		backend.payloadReads = 0
		w := davRequest(t, srv, "GET", "/calendars/user1/default/?export", "")
		if w.Code != 403 || !strings.Contains(w.Body.String(), "too many objects") {
			t.Fatalf("export of 50001 objects = %d, want 403:\n%.300s", w.Code, w.Body.String())
		}
		if backend.payloadReads != 0 {
			t.Errorf("the refused export read %d payloads, want 0", backend.payloadReads)
		}
	})
	t.Run("bytes", func(t *testing.T) {
		backend := hardeningBackend()
		bigEvents(t, backend, 8, 9<<20)
		srv := hardeningServer(backend, "principals/user1")
		backend.payloadReads = 0
		w := davRequest(t, srv, "GET", "/calendars/user1/default/?export", "")
		if w.Code != 507 {
			t.Fatalf("export of 72 MiB = %d, want 507", w.Code)
		}
		if backend.payloadReads != 0 {
			t.Errorf("the refused export read %d payloads, want 0", backend.payloadReads)
		}
	})
	t.Run("an export within the limits still works", func(t *testing.T) {
		backend := hardeningBackend()
		for i := range 1200 {
			backend.store(t, "1", fmt.Sprintf("%d.ics", i), vcal(plainVEvent(fmt.Sprintf("u%d", i), "")))
		}
		backend.store(t, "1", "todo.ics", vcal(vtodo("todo")))
		srv := hardeningServer(backend, "principals/user1")
		w := davRequest(t, srv, "GET", "/calendars/user1/default/?export", "")
		if w.Code != 200 || strings.Count(w.Body.String(), "BEGIN:VEVENT") != 1200 || strings.Count(w.Body.String(), "BEGIN:VTODO") != 1 {
			t.Errorf("export = %d with %d events and %d todos, want 200 with 1200 and 1", w.Code,
				strings.Count(w.Body.String(), "BEGIN:VEVENT"), strings.Count(w.Body.String(), "BEGIN:VTODO"))
		}
		w = davRequest(t, srv, "GET", "/calendars/user1/default/?export&componentType=VTODO", "")
		if w.Code != 200 || strings.Contains(w.Body.String(), "BEGIN:VEVENT") || strings.Count(w.Body.String(), "BEGIN:VTODO") != 1 {
			t.Errorf("filtered export = %d:\n%.300s", w.Code, w.Body.String())
		}
	})
}

// TestMultigetDoesNotLoadUnreadableCalendars: hrefs into a calendar the
// requester may not read are answered as before (403 for an object that
// exists, 404 for one that does not) without the object's payload being
// read.
func TestMultigetDoesNotLoadUnreadableCalendars(t *testing.T) {
	backend := hardeningBackend()
	backend.store(t, "1", "busy.ics", vcal(plainVEvent("busy", "SUMMARY:Not for user3\r\n")))
	body := multigetBody(calendarDataProp,
		"/calendars/user1/default/busy.ics", "/calendars/user1/default/missing.ics")

	backend.payloadReads = 0
	w := davRequest(t, hardeningServer(backend, "principals/user3"), "REPORT", "/calendars/user3/", body, "Depth", "1")
	if w.Code != 207 {
		t.Fatalf("REPORT = %d:\n%s", w.Code, w.Body.String())
	}
	out := w.Body.String()
	if strings.Contains(out, "Not for user3") || strings.Contains(out, "BEGIN:VCALENDAR") {
		t.Fatalf("a foreign object was served:\n%s", out)
	}
	responseFor := func(href string) string {
		i := strings.Index(out, href)
		if i < 0 {
			t.Fatalf("no response for %s:\n%s", href, out)
		}
		rest := out[i:]
		return rest[:strings.Index(rest, "response>")]
	}
	if r := responseFor("/calendars/user1/default/busy.ics"); !strings.Contains(r, "403") || strings.Contains(r, "404") {
		t.Errorf("the existing foreign object should be answered 403:\n%s", r)
	}
	if r := responseFor("/calendars/user1/default/missing.ics"); !strings.Contains(r, "404") {
		t.Errorf("the missing foreign object should be answered 404:\n%s", r)
	}
	if backend.payloadReads != 0 {
		t.Errorf("the multiget read %d payloads from a calendar its user may not read, want 0", backend.payloadReads)
	}

	// The owner's multiget of the same hrefs is served, payload and all.
	w = davRequest(t, hardeningServer(backend, "principals/user1"), "REPORT", "/calendars/user1/default/", body, "Depth", "1")
	if w.Code != 207 || !strings.Contains(w.Body.String(), "Not for user3") {
		t.Errorf("the owner's multiget = %d:\n%s", w.Code, w.Body.String())
	}
}

// etagOf GETs path and returns the ETag header, checking that a PROPFIND
// and a multiget report the same tag.
func etagOf(t *testing.T, srv *dav.Server, path string) string {
	t.Helper()
	w := davRequest(t, srv, "GET", path, "")
	if w.Code != 200 {
		t.Fatalf("GET %s = %d", path, w.Code)
	}
	etag := w.Header().Get("ETag")
	if etag == "" {
		t.Fatalf("GET %s has no ETag", path)
	}
	quoted := strings.ReplaceAll(etag, `"`, "&#34;")
	w = davRequest(t, srv, "PROPFIND", path,
		`<?xml version="1.0"?><d:propfind xmlns:d="DAV:"><d:prop><d:getetag/></d:prop></d:propfind>`, "Depth", "0")
	if !strings.Contains(w.Body.String(), etag) && !strings.Contains(w.Body.String(), quoted) {
		t.Errorf("PROPFIND getetag of %s differs from the GET ETag %s:\n%s", path, etag, w.Body.String())
	}
	w = davRequest(t, srv, "REPORT", path[:strings.LastIndex(path, "/")+1], multigetBody(`<D:getetag/>`, path), "Depth", "1")
	if !strings.Contains(w.Body.String(), etag) && !strings.Contains(w.Body.String(), quoted) {
		t.Errorf("multiget getetag of %s differs from the GET ETag %s:\n%s", path, etag, w.Body.String())
	}
	return etag
}

// TestReadOnlyViewETagFollowsWhatTheShareeSees: on a read-only shared view
// the ETag of a private event is that of the redacted object. It stays put
// when the owner edits something the sharee is not shown, and moves when
// the visible part changes.
func TestReadOnlyViewETagFollowsWhatTheShareeSees(t *testing.T) {
	backend := hardeningBackend()
	private := func(summary, start string) string {
		return vcal("BEGIN:VEVENT\r\nUID:dentist\r\nDTSTAMP:20260101T000000Z\r\n" +
			"DTSTART:" + start + "\r\nDURATION:PT1H\r\nCLASS:PRIVATE\r\nSUMMARY:" + summary + "\r\nEND:VEVENT\r\n")
	}
	owner := hardeningServer(backend, "principals/user1")
	sharee := hardeningServer(backend, "principals/user2")
	const ownerPath, shareePath = "/calendars/user1/default/dentist.ics", "/calendars/user2/shared/dentist.ics"

	backend.share(t, "dentist.ics", private("Dentist", "20260901T100000Z"))
	ownerTag, shareeTag := etagOf(t, owner, ownerPath), etagOf(t, sharee, shareePath)
	if ownerTag == shareeTag {
		t.Errorf("the sharee's ETag %s is the stored object's, not the redacted view's", shareeTag)
	}
	if w := davRequest(t, sharee, "GET", shareePath, "", "If-None-Match", shareeTag); w.Code != 304 {
		t.Errorf("conditional GET with the view's own ETag = %d, want 304", w.Code)
	}
	if w := davRequest(t, sharee, "GET", shareePath, "", "If-None-Match", ownerTag); w.Code != 200 {
		t.Errorf("conditional GET with the stored ETag = %d, want 200: the view must not confirm the stored tag", w.Code)
	}

	// The owner rewrites the hidden summary.
	backend.share(t, "dentist.ics", private("Root canal, bring X-rays", "20260901T100000Z"))
	if got := etagOf(t, owner, ownerPath); got == ownerTag {
		t.Fatalf("the owner's ETag did not change with the object")
	}
	if got := etagOf(t, sharee, shareePath); got != shareeTag {
		t.Errorf("the sharee's ETag changed (%s to %s) though nothing they can see did", shareeTag, got)
	}

	// The owner moves the event: the sharee sees a new busy block.
	backend.share(t, "dentist.ics", private("Root canal, bring X-rays", "20260902T100000Z"))
	if got := etagOf(t, sharee, shareePath); got == shareeTag {
		t.Errorf("the sharee's ETag did not change with the visible start time")
	}

	// An event that is not redacted keeps its stored ETag on the view.
	backend.share(t, "public.ics", vcal(plainVEvent("public", "SUMMARY:Standup\r\n")))
	if o, s := etagOf(t, owner, "/calendars/user1/default/public.ics"), etagOf(t, sharee, "/calendars/user2/shared/public.ics"); o != s {
		t.Errorf("a public event has ETag %s for the owner and %s for the sharee", o, s)
	}
}

// TestCopyIntoCalendarIsValidatedLikePut: COPY and MOVE into a calendar
// refuse what a PUT of the same object refuses, before the destination is
// touched.
func TestCopyIntoCalendarIsValidatedLikePut(t *testing.T) {
	backend := hardeningBackend()
	srv := hardeningServer(backend, "principals/user1")
	backend.store(t, "1", "todo.ics", vcal(vtodo("todo")))
	backend.store(t, "1", "event.ics", vcal(plainVEvent("event", "SUMMARY:Source\r\n")))
	backend.store(t, "2", "kept.ics", vcal(plainVEvent("kept", "SUMMARY:Keep me\r\n")))
	backend.store(t, "2", "twin.ics", vcal(plainVEvent("event", "SUMMARY:Same UID\r\n")))

	transfer := func(method, from, to string) *httptest.ResponseRecorder {
		t.Helper()
		return davRequest(t, srv, method, "/calendars/user1/"+from, "", "Destination", "/calendars/user1/"+to)
	}
	body := func(path string) string {
		return davRequest(t, srv, "GET", "/calendars/user1/"+path, "").Body.String()
	}

	// The control: a PUT of the VTODO into the events-only calendar is a 403.
	if w := davRequest(t, srv, "PUT", "/calendars/user1/events/put.ics", vcal(vtodo("put"))); w.Code != 403 {
		t.Fatalf("PUT of a VTODO into an events-only calendar = %d, want 403", w.Code)
	}
	for _, method := range []string{"COPY", "MOVE"} {
		if w := transfer(method, "default/todo.ics", "events/todo.ics"); w.Code != 403 {
			t.Errorf("%s of a VTODO into an events-only calendar = %d, want 403:\n%s", method, w.Code, w.Body.String())
		}
		// Onto an existing object: refused, and the object is still there.
		if w := transfer(method, "default/todo.ics", "events/kept.ics"); w.Code != 403 {
			t.Errorf("%s of a VTODO over an event = %d, want 403", method, w.Code)
		}
		if got := body("events/kept.ics"); !strings.Contains(got, "Keep me") {
			t.Errorf("a refused %s removed its destination:\n%s", method, got)
		}
		// The UID is already in the destination calendar under another name.
		w := transfer(method, "default/event.ics", "events/copy.ics")
		if w.Code != 403 || !strings.Contains(w.Body.String(), "no-uid-conflict") {
			t.Errorf("%s of a UID the calendar already holds = %d, want 403 no-uid-conflict:\n%s", method, w.Code, w.Body.String())
		}
		if got := body("default/todo.ics"); !strings.Contains(got, "UID:todo") {
			t.Errorf("a refused %s lost its source:\n%s", method, got)
		}
	}
	// A second copy inside the same calendar would be a second object with
	// the UID.
	if w := transfer("COPY", "default/event.ics", "default/event2.ics"); w.Code != 403 || !strings.Contains(w.Body.String(), "no-uid-conflict") {
		t.Errorf("COPY inside a calendar = %d, want 403 no-uid-conflict:\n%s", w.Code, w.Body.String())
	}

	// Valid transfers still work: onto the object holding the UID, and of an
	// object the destination does not have.
	if w := transfer("COPY", "default/event.ics", "events/twin.ics"); w.Code != 204 {
		t.Errorf("COPY over the object with the same UID = %d, want 204:\n%s", w.Code, w.Body.String())
	}
	if got := body("events/twin.ics"); !strings.Contains(got, "SUMMARY:Source") {
		t.Errorf("the overwrite did not take:\n%s", got)
	}
	backend.store(t, "1", "fresh.ics", vcal(plainVEvent("fresh", "")))
	if w := transfer("MOVE", "default/fresh.ics", "events/fresh.ics"); w.Code != 201 {
		t.Errorf("MOVE of a new event between calendars = %d, want 201:\n%s", w.Code, w.Body.String())
	}
	if got := body("events/fresh.ics"); !strings.Contains(got, "UID:fresh") {
		t.Errorf("the moved event is not at its destination:\n%s", got)
	}
}

// TestPutValidatesObjectResource: what RFC 4791 §4.1 requires of a calendar
// object beyond being parseable.
func TestPutValidatesObjectResource(t *testing.T) {
	backend := hardeningBackend()
	srv := hardeningServer(backend, "principals/user1")
	put := func(path, body string) *httptest.ResponseRecorder {
		t.Helper()
		return davRequest(t, srv, "PUT", "/calendars/user1/"+path, body, "Content-Type", "text/calendar")
	}
	noUID := "BEGIN:VEVENT\r\nDTSTAMP:20260101T000000Z\r\nDTSTART:20260901T100000Z\r\nEND:VEVENT\r\n"
	withMethod := "BEGIN:VCALENDAR\r\nVERSION:2.0\r\nPRODID:-//t//t//EN\r\nMETHOD:REQUEST\r\n" + plainVEvent("m", "") + "END:VCALENDAR\r\n"
	for _, tc := range []struct {
		name, path, body, precondition string
	}{
		{"two UIDs", "default/two.ics", vcal(plainVEvent("a", ""), plainVEvent("b", "")), "valid-calendar-object-resource"},
		{"an event and a todo", "default/mixed.ics", vcal(plainVEvent("a", ""), vtodo("a")), "valid-calendar-object-resource"},
		{"a todo behind an event, in an events-only calendar", "events/mixed.ics", vcal(plainVEvent("a", ""), vtodo("b")), "valid-calendar-object-resource"},
		{"no UID", "default/nouid.ics", vcal(noUID), "valid-calendar-object-resource"},
		{"an override without UID", "default/nouid2.ics", vcal(plainVEvent("a", "RRULE:FREQ=DAILY\r\n"), noUID), "valid-calendar-object-resource"},
		{"METHOD", "default/method.ics", withMethod, "valid-calendar-object-resource"},
		{"a UID of 201 bytes", "default/longuid.ics", vcal(plainVEvent(strings.Repeat("u", 201), "")), "valid-calendar-object-resource"},
		{"a name of 201 bytes", "default/" + strings.Repeat("n", 197) + ".ics", vcal(plainVEvent("longname", "")), "at most 200 bytes"},
	} {
		w := put(tc.path, tc.body)
		if w.Code != 403 || !strings.Contains(w.Body.String(), tc.precondition) {
			t.Errorf("PUT with %s = %d, want 403 %s:\n%s", tc.name, w.Code, tc.precondition, w.Body.String())
		}
	}

	// At the limits, and with what recurring events legitimately carry.
	series := vcal(plainVEvent("series", "RRULE:FREQ=DAILY\r\n"),
		"BEGIN:VEVENT\r\nUID:series\r\nDTSTAMP:20260101T000000Z\r\nRECURRENCE-ID:20260902T100000Z\r\n"+
			"DTSTART:20260902T120000Z\r\nDTEND:20260902T130000Z\r\nEND:VEVENT\r\n")
	for name, w := range map[string]*httptest.ResponseRecorder{
		"a UID of 200 bytes":       put("default/uid200.ics", vcal(plainVEvent(strings.Repeat("u", 200), ""))),
		"a name of 200 bytes":      put("default/"+strings.Repeat("n", 196)+".ics", vcal(plainVEvent("name200", ""))),
		"a master and an override": put("default/series.ics", series),
	} {
		if w.Code != 201 {
			t.Errorf("PUT with %s = %d, want 201:\n%s", name, w.Code, w.Body.String())
		}
	}
}

// TestPutRefusesASecondObjectWithTheSameUID: one UID, one object per
// calendar. Overwriting the object that has it is fine, another calendar is
// fine, and duplicates that already exist can still be edited.
func TestPutRefusesASecondObjectWithTheSameUID(t *testing.T) {
	backend := hardeningBackend()
	srv := hardeningServer(backend, "principals/user1")
	put := func(path, body string) *httptest.ResponseRecorder {
		t.Helper()
		return davRequest(t, srv, "PUT", "/calendars/user1/"+path, body, "Content-Type", "text/calendar")
	}
	if w := put("default/a.ics", vcal(plainVEvent("same", ""))); w.Code != 201 {
		t.Fatalf("first PUT = %d", w.Code)
	}
	w := put("default/b.ics", vcal(plainVEvent("same", "")))
	if w.Code != 403 || !strings.Contains(w.Body.String(), "no-uid-conflict") {
		t.Errorf("PUT of the same UID under a second name = %d, want 403 no-uid-conflict:\n%s", w.Code, w.Body.String())
	}
	if w := put("default/a.ics", vcal(plainVEvent("same", "SUMMARY:Edited\r\n"))); w.Code != 204 {
		t.Errorf("PUT over the object that has the UID = %d, want 204", w.Code)
	}
	if w := put("events/a.ics", vcal(plainVEvent("same", ""))); w.Code != 201 {
		t.Errorf("PUT of the UID into another calendar = %d, want 201", w.Code)
	}
	// An update may not take over a UID another object holds either.
	if w := put("default/c.ics", vcal(plainVEvent("other", ""))); w.Code != 201 {
		t.Fatalf("PUT of c.ics = %d", w.Code)
	}
	if w := put("default/c.ics", vcal(plainVEvent("same", ""))); w.Code != 403 {
		t.Errorf("update changing the UID to one in use = %d, want 403", w.Code)
	}

	// Duplicates from before the rule: both stay editable.
	backend.store(t, "1", "old1.ics", vcal(plainVEvent("legacy", "")))
	backend.store(t, "1", "old2.ics", vcal(plainVEvent("legacy", "")))
	for _, name := range []string{"old1.ics", "old2.ics"} {
		if w := put("default/"+name, vcal(plainVEvent("legacy", "SUMMARY:Edited\r\n"))); w.Code != 204 {
			t.Errorf("update of pre-existing duplicate %s = %d, want 204:\n%s", name, w.Code, w.Body.String())
		}
	}
}

// TestCalendarPropertiesAreValidated: a calendar the backend could not store
// is refused by MKCALENDAR and extended MKCOL with a 403, and the same
// values are refused by PROPPATCH.
func TestCalendarPropertiesAreValidated(t *testing.T) {
	srv := hardeningServer(hardeningBackend(), "principals/user1")
	mkcalendar := func(name, props string) *httptest.ResponseRecorder {
		t.Helper()
		return davRequest(t, srv, "MKCALENDAR", "/calendars/user1/"+name+"/",
			`<?xml version="1.0"?><C:mkcalendar xmlns:D="DAV:" xmlns:C="urn:ietf:params:xml:ns:caldav" xmlns:A="http://apple.com/ns/ical/">`+
				`<D:set><D:prop>`+props+`</D:prop></D:set></C:mkcalendar>`)
	}
	comps := func(names ...string) string {
		var b strings.Builder
		b.WriteString("<C:supported-calendar-component-set>")
		for _, n := range names {
			b.WriteString(`<C:comp name="` + n + `"/>`)
		}
		return b.String() + "</C:supported-calendar-component-set>"
	}
	for name, props := range map[string]string{
		"a displayname of 101 characters": "<D:displayname>" + strings.Repeat("d", 101) + "</D:displayname>",
		"an unknown component":            comps("VEVENT", "BOGUS"),
		"a component that is not stored":  comps("VEVENT", "VFREEBUSY"),
		"a color of 11 characters":        "<A:calendar-color>#1234567890</A:calendar-color>",
		"an order that is not a number":   "<A:calendar-order>first</A:calendar-order>",
	} {
		if w := mkcalendar("bad", props); w.Code != 403 {
			t.Errorf("MKCALENDAR with %s = %d, want 403:\n%s", name, w.Code, w.Body.String())
		}
	}
	if w := mkcalendar(strings.Repeat("c", 201), ""); w.Code != 403 {
		t.Errorf("MKCALENDAR with a name of 201 bytes = %d, want 403", w.Code)
	}
	// Extended MKCOL creates calendars too.
	w := davRequest(t, srv, "MKCOL", "/calendars/user1/bad/",
		`<?xml version="1.0"?><D:mkcol xmlns:D="DAV:" xmlns:C="urn:ietf:params:xml:ns:caldav"><D:set><D:prop>`+
			`<D:resourcetype><D:collection/><C:calendar/></D:resourcetype>`+comps("BOGUS")+`</D:prop></D:set></D:mkcol>`)
	if w.Code != 403 {
		t.Errorf("extended MKCOL with an unknown component = %d, want 403:\n%s", w.Code, w.Body.String())
	}

	ok := "<D:displayname>" + strings.Repeat("d", 100) + "</D:displayname>" + comps("VEVENT", "VTODO", "VJOURNAL") +
		"<A:calendar-color>#12345678</A:calendar-color><A:calendar-order>3</A:calendar-order>"
	if w := mkcalendar("good", ok); w.Code != 201 {
		t.Fatalf("MKCALENDAR at the limits = %d, want 201:\n%s", w.Code, w.Body.String())
	}

	proppatch := func(prop string) string {
		t.Helper()
		w := davRequest(t, srv, "PROPPATCH", "/calendars/user1/good/",
			`<?xml version="1.0"?><D:propertyupdate xmlns:D="DAV:" xmlns:A="http://apple.com/ns/ical/"><D:set><D:prop>`+
				prop+`</D:prop></D:set></D:propertyupdate>`)
		if w.Code != 207 {
			t.Fatalf("PROPPATCH = %d:\n%s", w.Code, w.Body.String())
		}
		return w.Body.String()
	}
	if out := proppatch("<D:displayname>" + strings.Repeat("d", 101) + "</D:displayname>"); !strings.Contains(out, "403") {
		t.Errorf("PROPPATCH of a displayname of 101 characters was not refused:\n%s", out)
	}
	if out := proppatch("<A:calendar-order>first</A:calendar-order>"); !strings.Contains(out, "403") {
		t.Errorf("PROPPATCH of a calendar-order that is not a number was not refused:\n%s", out)
	}
	if out := proppatch("<D:displayname>Renamed</D:displayname>"); !strings.Contains(out, "200") {
		t.Errorf("PROPPATCH of a valid displayname failed:\n%s", out)
	}
}
