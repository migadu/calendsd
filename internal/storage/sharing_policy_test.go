package storage_test

// The sharing policy as the admin API reads and writes it. Postgres-only.

import (
	"errors"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/migadu/calendsd/internal/storage"
	"github.com/migadu/calendsd/internal/storage/storagetest"
)

func TestSharingPolicyReplaceAndForget(t *testing.T) {
	db := storagetest.NewDB(t, "calserver_sharing_policy")
	p := &storage.DomainPolicy{DB: db}
	ctx := t.Context()

	got, err := p.SharingPolicy(ctx, "Sub.Example")
	if err != nil {
		t.Fatal(err)
	}
	if got.Domain != "sub.example" || got.ShareFrom != "same_domain" || got.ShareNotify != "off" || len(got.Partners) != 0 || got.Partners == nil {
		t.Fatalf("a domain with no row = %+v, want the defaults", got)
	}

	// Partners are lower-cased, deduplicated and sorted; local_notify is
	// left alone.
	mustExec(t, db, `INSERT INTO domain_scheduling_policy (domain, local_notify) VALUES ('sub.example', 'email')`)
	stored, err := p.SetSharingPolicy(ctx, storage.SharingPolicy{
		Domain: "SUB.example", ShareFrom: "partners", ShareNotify: "email",
		Partners: []string{"Parent.Example", "brand.example", "parent.example", "xn--bcher-kva.example"},
	})
	if err != nil {
		t.Fatal(err)
	}
	want := []string{"brand.example", "parent.example", "xn--bcher-kva.example"}
	if stored.Domain != "sub.example" || stored.ShareFrom != "partners" || stored.ShareNotify != "email" || !slices.Equal(stored.Partners, want) {
		t.Fatalf("SetSharingPolicy stored %+v", stored)
	}
	var local string
	if err := db.QueryRow(`SELECT local_notify FROM domain_scheduling_policy WHERE domain = 'sub.example'`).Scan(&local); err != nil || local != "email" {
		t.Fatalf("local_notify = %q, %v; want it kept", local, err)
	}
	admits := func(recipient, sender string) bool {
		t.Helper()
		ok, err := p.AdmitsInvitation(ctx, recipient, sender)
		if err != nil {
			t.Fatal(err)
		}
		return ok
	}
	if !admits("sub.example", "parent.example") || !admits("sub.example", "xn--bcher-kva.example") {
		t.Fatal("a partner set through SetSharingPolicy is not admitted")
	}
	if n, err := p.ShareNotify(ctx, "sub.example"); err != nil || n != "email" {
		t.Fatalf("ShareNotify = %q, %v", n, err)
	}

	// A replacement drops what it does not name; same_domain keeps the list
	// and admits nobody.
	stored, err = p.SetSharingPolicy(ctx, storage.SharingPolicy{
		Domain: "sub.example", ShareFrom: "same_domain", ShareNotify: "off", Partners: []string{"parent.example"},
	})
	if err != nil || !slices.Equal(stored.Partners, []string{"parent.example"}) || stored.ShareFrom != "same_domain" {
		t.Fatalf("replacement = %+v, %v", stored, err)
	}
	if admits("sub.example", "parent.example") || admits("sub.example", "brand.example") {
		t.Fatal("same_domain admits a listed partner")
	}

	// Forget clears the domain's own rows and every row naming it.
	for _, d := range []string{"parent.example", "brand.example"} {
		if _, err := p.SetSharingPolicy(ctx, storage.SharingPolicy{
			Domain: d, ShareFrom: "partners", ShareNotify: "off", Partners: []string{"sub.example", "other.example"},
		}); err != nil {
			t.Fatal(err)
		}
	}
	if !admits("parent.example", "sub.example") {
		t.Fatal("parent does not admit sub before the forget")
	}
	if err := p.ForgetDomain(ctx, "Sub.Example"); err != nil {
		t.Fatal(err)
	}
	if admits("parent.example", "sub.example") || admits("brand.example", "sub.example") {
		t.Fatal("a forgotten domain is still admitted")
	}
	if !admits("parent.example", "other.example") {
		t.Fatal("the forget removed another domain's partner")
	}
	got, err = p.SharingPolicy(ctx, "sub.example")
	if err != nil || got.ShareFrom != "same_domain" || len(got.Partners) != 0 {
		t.Fatalf("after the forget = %+v, %v", got, err)
	}
	var left int
	if err := db.QueryRow(`SELECT (SELECT count(*) FROM domain_scheduling_policy WHERE domain = 'sub.example')
	                            + (SELECT count(*) FROM domain_share_partners WHERE 'sub.example' IN (domain, partner_domain))`).Scan(&left); err != nil || left != 0 {
		t.Fatalf("the forget left %d row(s), %v", left, err)
	}
	// Nothing to forget is not an error.
	if err := p.ForgetDomain(ctx, "sub.example"); err != nil {
		t.Fatal(err)
	}

	// A cached answer outlives a change until its entry expires.
	cached := &storage.CachedInvitationPolicy{Source: p, TTL: 50 * time.Millisecond}
	if ok, err := cached.AdmitsInvitation(ctx, "brand.example", "other.example"); err != nil || !ok {
		t.Fatalf("cached before the change = %v, %v", ok, err)
	}
	if _, err := p.SetSharingPolicy(ctx, storage.SharingPolicy{Domain: "brand.example", ShareFrom: "same_domain", ShareNotify: "off"}); err != nil {
		t.Fatal(err)
	}
	if ok, err := cached.AdmitsInvitation(ctx, "brand.example", "other.example"); err != nil || !ok {
		t.Fatalf("cached right after the change = %v, %v; want the old answer", ok, err)
	}
	time.Sleep(60 * time.Millisecond)
	if ok, err := cached.AdmitsInvitation(ctx, "brand.example", "other.example"); err != nil || ok {
		t.Fatalf("cached after expiry = %v, %v; want the new answer", ok, err)
	}
}

func TestSharingPolicyRefusals(t *testing.T) {
	db := storagetest.NewDB(t, "calserver_sharing_refusals")
	p := &storage.DomainPolicy{DB: db}
	many := make([]string, storage.MaxSharePartners+1)
	for i := range many {
		many[i] = fmt.Sprintf("d%d.example", i)
	}
	for name, sp := range map[string]storage.SharingPolicy{
		"share_from":      {Domain: "a.example", ShareFrom: "everyone", ShareNotify: "off"},
		"share_notify":    {Domain: "a.example", ShareFrom: "partners", ShareNotify: "push"},
		"bad partner":     {Domain: "a.example", ShareFrom: "partners", ShareNotify: "off", Partners: []string{"not a domain"}},
		"single label":    {Domain: "a.example", ShareFrom: "partners", ShareNotify: "off", Partners: []string{"localhost"}},
		"itself":          {Domain: "a.example", ShareFrom: "partners", ShareNotify: "off", Partners: []string{"A.example"}},
		"too many":        {Domain: "a.example", ShareFrom: "partners", ShareNotify: "off", Partners: many},
		"bad domain":      {Domain: "a..example", ShareFrom: "partners", ShareNotify: "off"},
		"unicode partner": {Domain: "a.example", ShareFrom: "partners", ShareNotify: "off", Partners: []string{"bücher.example"}},
	} {
		_, err := p.SetSharingPolicy(t.Context(), sp)
		var invalid *storage.InvalidPolicyError
		if !errors.As(err, &invalid) {
			t.Errorf("%s: err = %v, want an InvalidPolicyError", name, err)
		}
	}
	// Duplicates are counted after they are folded.
	dup := append(slices.Clone(many[:storage.MaxSharePartners]), strings.ToUpper(many[0]))
	if _, err := p.SetSharingPolicy(t.Context(), storage.SharingPolicy{Domain: "a.example", ShareFrom: "partners", ShareNotify: "off", Partners: dup}); err != nil {
		t.Errorf("%d partners and a duplicate: %v", storage.MaxSharePartners, err)
	}
}

func TestListSharingPolicies(t *testing.T) {
	db := storagetest.NewDB(t, "calserver_sharing_list")
	p := &storage.DomainPolicy{DB: db}
	ctx := t.Context()
	if _, err := p.SetSharingPolicy(ctx, storage.SharingPolicy{
		Domain: "b.example", ShareFrom: "partners", ShareNotify: "email", Partners: []string{"d.example", "a.example"},
	}); err != nil {
		t.Fatal(err)
	}
	// A partner row without a policy row, as hand-written SQL may leave.
	mustExec(t, db, `
		INSERT INTO domain_scheduling_policy (domain) VALUES ('c.example');
		INSERT INTO domain_share_partners (domain, partner_domain) VALUES ('e.example', 'b.example');`)

	all, total, err := p.ListSharingPolicies(ctx, 100, 0, "")
	if err != nil {
		t.Fatal(err)
	}
	var lines []string
	for _, sp := range all {
		lines = append(lines, fmt.Sprintf("%s %v %s %s %v", sp.Domain, sp.Stored, sp.ShareFrom, sp.ShareNotify, sp.Partners))
	}
	want := []string{
		"a.example false same_domain off []",
		"b.example true partners email [a.example d.example]",
		"c.example true same_domain off []",
		"d.example false same_domain off []",
		"e.example true same_domain off [b.example]",
	}
	if total != 5 || !slices.Equal(lines, want) {
		t.Fatalf("list = %d\n%s\nwant\n%s", total, strings.Join(lines, "\n"), strings.Join(want, "\n"))
	}

	page, total, err := p.ListSharingPolicies(ctx, 2, 1, "")
	if err != nil || total != 5 || len(page) != 2 || page[0].Domain != "b.example" || page[1].Domain != "c.example" {
		t.Fatalf("limit 2 offset 1 = %d %+v, %v", total, page, err)
	}
	page, total, err = p.ListSharingPolicies(ctx, 2, 0, "c.example")
	if err != nil || total != 2 || len(page) != 2 || page[0].Domain != "d.example" || page[1].Domain != "e.example" {
		t.Fatalf("after c.example = %d %+v, %v", total, page, err)
	}

	// The other side: who lists a domain as a partner.
	for d, want := range map[string][]string{"B.example": {"e.example"}, "a.example": {"b.example"}, "c.example": {}} {
		got, err := p.AdmittedBy(ctx, d)
		if err != nil || !slices.Equal(got, want) {
			t.Errorf("AdmittedBy(%s) = %v, %v; want %v", d, got, err, want)
		}
	}
}
