package caldav_test

import (
	"context"
	"fmt"
	"strings"
	"testing"

	"github.com/migadu/calendsd/internal/acl"
	"github.com/migadu/calendsd/internal/caldav"
)

// lookupCounting counts the lookups of a group's members past the first
// 500 (principals/m0500 on).
type lookupCounting struct {
	*acl.MemoryBackend
	lateLookups int
}

func (b *lookupCounting) PrincipalByPath(ctx context.Context, path string) (*acl.Principal, error) {
	if strings.HasPrefix(path, "principals/m") && path >= "principals/m0500" {
		b.lateLookups++
	}
	return b.MemoryBackend.PrincipalByPath(ctx, path)
}

// Expanding a big group reads only as many members as an event can invite
// (and as many again for ones invited directly); the rest are left out and
// the placeholder says so. Before, a group of 50,000 cost 50,000 principal
// lookups per PUT, for 250 attendees (review-2026-12 S7).
func TestBigGroupExpansionReadsABoundedNumberOfMembers(t *testing.T) {
	const size = 3000
	mem := &acl.MemoryBackend{Principals: []acl.Principal{
		emailPrincipal("user1", "user1@example.org"),
		emailPrincipal("group1", "group1@example.org"),
	}, Groups: map[string][]string{}}
	for i := range size {
		name := fmt.Sprintf("m%04d", i)
		mem.Principals = append(mem.Principals, emailPrincipal(name, name+"@example.org"))
		mem.Groups["principals/group1"] = append(mem.Groups["principals/group1"], "principals/"+name)
	}
	principals := &lookupCounting{MemoryBackend: mem}
	backend := &caldav.MockSchedulingBackend{}
	backend.Calendars = []caldav.CalendarInfo{ownCalendar("1", "user1")}
	backend.Objects = map[caldav.CalendarID]map[string]*caldav.ObjectInfo{}
	srv := itipServer("principals/user1", principals, backend, &caldav.SchedulePlugin{ExpandGroups: true})

	body := vcalendar(vevent("g", oneHour, "SUMMARY:All hands",
		"ORGANIZER:mailto:user1@example.org",
		"ATTENDEE;PARTSTAT=ACCEPTED:mailto:user1@example.org",
		"ATTENDEE:mailto:group1@example.org"))
	if w := putICS(t, srv, "/calendars/user1/default/g.ics", body); w.Code != 201 {
		t.Fatalf("PUT = %d: %s", w.Code, w.Body.String())
	}
	if principals.lateLookups > 0 {
		t.Errorf("%d lookups of members past the first 500, of a group of %d", principals.lateLookups, size)
	}
	stored := strings.ReplaceAll(string(backend.Objects[calID("1")]["g.ics"].CalendarData), "\r\n ", "")
	if n := strings.Count(stored, "MEMBER="); n != 250 {
		t.Errorf("%d members invited, want 250", n)
	}
	if !strings.Contains(stored, "CUTYPE=X-SERVER-GROUP;") || !strings.Contains(stored, "SCHEDULE-STATUS=5.3") {
		t.Errorf("the placeholder does not say members were left out:\n%.600s", stored)
	}
}
