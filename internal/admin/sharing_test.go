package admin

import (
	"context"
	"errors"
	"maps"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"testing"

	"github.com/migadu/calendsd/internal/storage"
)

// fakeSharing holds policies by domain with the storage's replace and
// forget semantics.
type fakeSharing struct {
	policies map[string]storage.SharingPolicy
	fail     error
}

func newFakeSharing() *fakeSharing {
	return &fakeSharing{policies: map[string]storage.SharingPolicy{
		"sub.example":   {Domain: "sub.example", ShareFrom: "partners", ShareNotify: "email", Partners: []string{"parent.example"}},
		"brand.example": {Domain: "brand.example", ShareFrom: "partners", ShareNotify: "off", Partners: []string{"sub.example"}},
	}}
}

func (f *fakeSharing) SharingPolicy(_ context.Context, d string) (storage.SharingPolicy, error) {
	if p, ok := f.policies[d]; ok {
		return p, f.fail
	}
	return storage.SharingPolicy{Domain: d, ShareFrom: "same_domain", ShareNotify: "off", Partners: []string{}}, f.fail
}

func (f *fakeSharing) SetSharingPolicy(_ context.Context, p storage.SharingPolicy) (storage.SharingPolicy, error) {
	if f.fail != nil {
		return p, f.fail
	}
	p, err := storage.NormalizeSharingPolicy(p)
	if err != nil {
		return p, err
	}
	p.Stored = true
	f.policies[p.Domain] = p
	return p, nil
}

func (f *fakeSharing) ForgetDomain(_ context.Context, d string) error {
	if f.fail != nil {
		return f.fail
	}
	delete(f.policies, d)
	for k, p := range f.policies {
		p.Partners = slices.DeleteFunc(slices.Clone(p.Partners), func(n string) bool { return n == d })
		f.policies[k] = p
	}
	return nil
}

func (f *fakeSharing) ListSharingPolicies(_ context.Context, limit, offset int, after string) ([]storage.SharingPolicy, int, error) {
	names := map[string]bool{}
	for d, p := range f.policies {
		names[d] = true
		for _, n := range p.Partners {
			if _, ok := names[n]; !ok {
				names[n] = false
			}
		}
	}
	var out []storage.SharingPolicy
	for _, n := range slices.Sorted(maps.Keys(names)) {
		if n <= after {
			continue
		}
		p, _ := f.SharingPolicy(context.Background(), n)
		p.Stored = names[n]
		out = append(out, p)
	}
	return out, len(out), f.fail
}

func (f *fakeSharing) AdmittedBy(_ context.Context, d string) ([]string, error) {
	out := []string{}
	for k, p := range f.policies {
		if slices.Contains(p.Partners, d) {
			out = append(out, k)
		}
	}
	slices.Sort(out)
	return out, f.fail
}

func TestSharingPages(t *testing.T) {
	a := testApp()
	a.Sharing = newFakeSharing()
	h := a.Handler()

	list := get(t, h, "/calendar-sharing").Body.String()
	for _, want := range []string{"Calendar sharing policies", `href="/calendar-sharing?domain=sub.example"`, "parent.example", "only named as a partner", `href="/calendar-sharing"`} {
		if !strings.Contains(list, want) {
			t.Errorf("list page missing %q", want)
		}
	}
	page := getJSON[SharingPage](t, h, "/api/calendar-sharing")
	if page.Total != 3 || len(page.Domains) != 3 {
		t.Errorf("list JSON = %+v", page)
	}

	// One domain, from both sides.
	d := getJSON[SharingPage](t, h, "/api/calendar-sharing?domain=Sub.Example")
	if d.Domain == nil || d.Domain.ShareFrom != "partners" || !slices.Equal(d.Domain.AdmittedBy, []string{"brand.example"}) {
		t.Fatalf("detail JSON = %+v", d.Domain)
	}
	detail := get(t, h, "/calendar-sharing?domain=sub.example").Body.String()
	for _, want := range []string{"Calendar sharing: sub.example", "admitted by", "brand.example", "/api/set-calendar-sharing", "/api/forget-calendar-sharing", ">parent.example</textarea>"} {
		if !strings.Contains(detail, want) {
			t.Errorf("detail page missing %q", want)
		}
	}
	// A domain without a policy has the defaults.
	if d := getJSON[SharingPage](t, h, "/api/calendar-sharing?domain=new.example"); d.Domain.ShareFrom != "same_domain" || len(d.Domain.Partners) != 0 {
		t.Errorf("unknown domain = %+v", d.Domain)
	}
	if w := get(t, h, "/calendar-sharing?domain=not_a/domain"); w.Code != http.StatusBadRequest {
		t.Errorf("bad domain = %d", w.Code)
	}

	// Not wired: no page.
	a.Sharing = nil
	if w := get(t, a.Handler(), "/calendar-sharing"); w.Code != http.StatusNotFound {
		t.Errorf("unwired page = %d, want 404", w.Code)
	}
}

func TestSetAndForgetSharing(t *testing.T) {
	a := testApp()
	fs := newFakeSharing()
	a.Sharing = fs
	h := a.Handler()

	// Read-only by default, and the CSRF header is required.
	if w := postForm(t, h, "/api/set-calendar-sharing", url.Values{"domain": {"sub.example"}}, true); w.Code != http.StatusForbidden {
		t.Errorf("read-only set = %d, want 403", w.Code)
	}
	a.ReadOnly = false
	h = a.Handler()
	if w := postForm(t, h, "/api/forget-calendar-sharing", url.Values{"domain": {"sub.example"}}, false); w.Code != http.StatusForbidden {
		t.Errorf("forget without the header = %d, want 403", w.Code)
	}

	w := postForm(t, h, "/api/set-calendar-sharing", url.Values{"domain": {"Sub.Example"}, "share_from": {"partners"},
		"share_notify": {"off"}, "partners": {"Other.example\nparent.example, other.example"}}, true)
	if w.Code != http.StatusOK || !strings.Contains(w.Body.String(), "partners other.example parent.example") {
		t.Fatalf("set = %d %s", w.Code, w.Body.String())
	}
	if p := fs.policies["sub.example"]; p.ShareNotify != "off" || !slices.Equal(p.Partners, []string{"other.example", "parent.example"}) {
		t.Errorf("stored %+v", p)
	}

	for name, form := range map[string]url.Values{
		"bad share_from": {"domain": {"sub.example"}, "share_from": {"everyone"}, "share_notify": {"off"}},
		"itself":         {"domain": {"sub.example"}, "share_from": {"partners"}, "share_notify": {"off"}, "partners": {"sub.example"}},
		"bad domain":     {"domain": {"nope"}, "share_from": {"partners"}, "share_notify": {"off"}},
	} {
		if w := postForm(t, h, "/api/set-calendar-sharing", form, true); w.Code != http.StatusBadRequest {
			t.Errorf("%s = %d %s, want 400", name, w.Code, w.Body.String())
		}
	}

	if w := postForm(t, h, "/api/forget-calendar-sharing", url.Values{"domain": {"sub.example"}}, true); w.Code != http.StatusOK {
		t.Fatalf("forget = %d %s", w.Code, w.Body.String())
	}
	if _, ok := fs.policies["sub.example"]; ok || len(fs.policies["brand.example"].Partners) != 0 {
		t.Errorf("after forget: %+v", fs.policies)
	}

	fs.fail = errors.New("boom")
	if w := postForm(t, h, "/api/forget-calendar-sharing", url.Values{"domain": {"x.example"}}, true); w.Code != http.StatusInternalServerError {
		t.Errorf("storage failing = %d, want 500", w.Code)
	}
	a.Sharing = nil
	if w := postForm(t, a.Handler(), "/api/forget-calendar-sharing", url.Values{"domain": {"x.example"}}, true); w.Code != http.StatusForbidden {
		t.Errorf("unwired = %d, want 403", w.Code)
	}
}
