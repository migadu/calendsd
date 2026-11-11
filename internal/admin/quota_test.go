package admin

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"strings"
	"testing"

	"github.com/migadu/calendsd/internal/quota"
	"github.com/migadu/calendsd/internal/storage"
)

// fakeQuota answers the principal page from fixed figures and records what
// the set-quota endpoint asks for.
type fakeQuota struct {
	report storage.QuotaReport
	set    []string // "scope name maxBytes"
	unset  []string // "scope name"
	// has says whether an override exists to remove.
	has  bool
	fail error
}

func (f *fakeQuota) Report(ctx context.Context, limits quota.Limits, principalURI string) (*storage.QuotaReport, error) {
	if f.fail != nil {
		return nil, f.fail
	}
	r := f.report
	r.Principal = principalURI
	if r.LimitBytes == 0 && !r.Unlimited {
		r.LimitBytes, r.LimitSource = limits.MaxUserBytes, quota.FromDefault.String()
		r.AvailableBytes = quota.Limit{MaxBytes: r.LimitBytes}.Available(r.UsedBytes)
	}
	return &r, nil
}

func (f *fakeQuota) SetOverride(ctx context.Context, scope, name string, maxBytes int64) error {
	if f.fail != nil {
		return f.fail
	}
	f.set = append(f.set, fmt.Sprintf("%s %s %d", scope, name, maxBytes))
	return nil
}

func (f *fakeQuota) UnsetOverride(ctx context.Context, scope, name string) (bool, error) {
	if f.fail != nil {
		return false, f.fail
	}
	f.unset = append(f.unset, scope+" "+name)
	return f.has, nil
}

// The principal page shows what the user stores against their limit and
// where the limit comes from: the default of the panel's own config when
// nothing overrides it, the override when one does.
func TestPrincipalPageShowsQuota(t *testing.T) {
	a := testApp()
	fq := &fakeQuota{report: storage.QuotaReport{UsedBytes: 3 << 20, Objects: 12, Calendars: 2, AddressBooks: 1}}
	a.Quota = fq
	h := a.Handler()

	d := getJSON[PrincipalDetail](t, h, "/api/principal?path=principals/alice")
	if d.Quota == nil {
		t.Fatal("principal JSON has no quota")
	}
	if d.Quota.UsedBytes != 3<<20 || d.Quota.Objects != 12 || d.Quota.LimitBytes != quota.DefaultMaxUserBytes ||
		d.Quota.LimitSource != "default" || d.Quota.AvailableBytes != quota.DefaultMaxUserBytes-3<<20 || d.Quota.Overridden {
		t.Errorf("quota = %+v, want 3 MiB of the default 100 MiB", *d.Quota.QuotaReport)
	}
	page := get(t, h, "/principal?path=principals/alice").Body.String()
	for _, want := range []string{"<h2>Storage</h2>", "3.0 MiB", "100.0 MiB", "from: default", "97.0 MiB", "/api/set-quota"} {
		if !strings.Contains(page, want) {
			t.Errorf("principal page missing %q", want)
		}
	}

	// A user override is named as such, and prefilled in the form.
	fq.report = storage.QuotaReport{UsedBytes: 300 << 20, LimitBytes: 200 << 20, LimitSource: "user override"}
	d = getJSON[PrincipalDetail](t, h, "/api/principal?path=principals/alice")
	if !d.Quota.Overridden || d.Quota.AvailableBytes != 0 {
		t.Errorf("overridden quota = %+v", *d.Quota.QuotaReport)
	}
	page = get(t, h, "/principal?path=principals/alice").Body.String()
	for _, want := range []string{"from: user override", "at or over the limit", `value="209715200"`} {
		if !strings.Contains(page, want) {
			t.Errorf("over-quota page missing %q", want)
		}
	}

	// Unlimited has no "available" row.
	fq.report = storage.QuotaReport{Unlimited: true, LimitSource: "domain override"}
	page = get(t, h, "/principal?path=principals/alice").Body.String()
	if !strings.Contains(page, "unlimited") || strings.Contains(page, "<th>available</th>") {
		t.Errorf("unlimited page:\n%s", page)
	}

	// Without quota access wired the section is absent, and a failing read
	// fails the page rather than showing nothing.
	a.Quota = nil
	if page := get(t, a.Handler(), "/principal?path=principals/alice").Body.String(); strings.Contains(page, "Storage") {
		t.Error("principal page shows a storage section without quota access")
	}
	a.Quota = &fakeQuota{fail: errors.New("boom")}
	if w := get(t, a.Handler(), "/api/principal?path=principals/alice"); w.Code != http.StatusInternalServerError {
		t.Errorf("principal page with the quota read failing = %d, want 500", w.Code)
	}
}

// set-quota writes a user-scope override for an existing principal, reads
// sizes the way calctl does, and removes the override on an empty size.
func TestSetQuota(t *testing.T) {
	a := testApp()
	fq := &fakeQuota{has: true}
	a.Quota = fq
	a.ReadOnly = false
	h := a.Handler()
	post := func(form url.Values) (int, string) {
		w := postForm(t, h, "/api/set-quota", form, true)
		return w.Code, w.Body.String()
	}

	if code, body := post(url.Values{"principal": {"principals/alice"}, "size": {"200M"}}); code != http.StatusOK ||
		!strings.Contains(body, "200.0 MiB") {
		t.Errorf("set 200M = %d %s", code, body)
	}
	if code, body := post(url.Values{"principal": {"principals/alice"}, "size": {"0"}}); code != http.StatusOK ||
		!strings.Contains(body, "unlimited") {
		t.Errorf("set 0 = %d %s", code, body)
	}
	if want := []string{"user principals/alice 209715200", "user principals/alice 0"}; strings.Join(fq.set, "|") != strings.Join(want, "|") {
		t.Errorf("SetOverride calls = %v, want %v", fq.set, want)
	}

	if code, _ := post(url.Values{"principal": {"principals/alice"}, "size": {""}}); code != http.StatusOK {
		t.Errorf("unset = %d, want 200", code)
	}
	if len(fq.unset) != 1 || fq.unset[0] != "user principals/alice" {
		t.Errorf("UnsetOverride calls = %v", fq.unset)
	}
	fq.has = false
	if code, _ := post(url.Values{"principal": {"principals/alice"}}); code != http.StatusNotFound {
		t.Errorf("unset with no override = %d, want 404", code)
	}

	for name, form := range map[string]url.Values{
		"no principal":      {"size": {"1M"}},
		"unknown principal": {"principal": {"principals/nobody"}, "size": {"1M"}},
		"bad size":          {"principal": {"principals/alice"}, "size": {"lots"}},
		"negative size":     {"principal": {"principals/alice"}, "size": {"-5"}},
	} {
		if code, _ := post(form); code != http.StatusBadRequest {
			t.Errorf("%s = %d, want 400", name, code)
		}
	}
	if len(fq.set) != 2 {
		t.Errorf("a refused request reached SetOverride: %v", fq.set)
	}

	// Not wired: refused, like the other write endpoints without their
	// backend. A storage failure is a generic 500.
	a.Quota = nil
	if w := postForm(t, a.Handler(), "/api/set-quota", url.Values{"principal": {"principals/alice"}, "size": {"1M"}}, true); w.Code != http.StatusForbidden {
		t.Errorf("set-quota without quota access = %d, want 403", w.Code)
	}
	a.Quota = &fakeQuota{fail: errors.New("boom")}
	if w := postForm(t, a.Handler(), "/api/set-quota", url.Values{"principal": {"principals/alice"}, "size": {"1M"}}, true); w.Code != http.StatusInternalServerError {
		t.Errorf("set-quota with storage failing = %d, want 500", w.Code)
	}
}
