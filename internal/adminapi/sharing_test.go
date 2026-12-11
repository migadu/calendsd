package adminapi_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"

	"github.com/prometheus/client_golang/prometheus/testutil"

	"github.com/migadu/calendsd/internal/adminapi"
	"github.com/migadu/calendsd/internal/metrics"
	"github.com/migadu/calendsd/internal/storage"
	"github.com/migadu/calendsd/internal/storage/storagetest"
)

// fakeSharing is an in-memory SharingStore that checks a policy the way the
// real one does.
type fakeSharing struct {
	policies  map[string]storage.SharingPolicy
	forgotten []string
	listArgs  string
	failWith  error
}

func newFakeSharing() *fakeSharing {
	return &fakeSharing{policies: map[string]storage.SharingPolicy{}}
}

func (f *fakeSharing) SharingPolicy(_ context.Context, domain string) (storage.SharingPolicy, error) {
	if f.failWith != nil {
		return storage.SharingPolicy{}, f.failWith
	}
	if p, ok := f.policies[domain]; ok {
		return p, nil
	}
	return storage.SharingPolicy{Domain: domain, ShareFrom: "same_domain", ShareNotify: "off"}, nil
}

func (f *fakeSharing) SetSharingPolicy(_ context.Context, p storage.SharingPolicy) (storage.SharingPolicy, error) {
	if f.failWith != nil {
		return storage.SharingPolicy{}, f.failWith
	}
	p, err := storage.NormalizeSharingPolicy(p)
	if err != nil {
		return p, err
	}
	f.policies[p.Domain] = p
	return p, nil
}

func (f *fakeSharing) ForgetDomain(_ context.Context, domain string) error {
	if f.failWith != nil {
		return f.failWith
	}
	f.forgotten = append(f.forgotten, domain)
	delete(f.policies, domain)
	return nil
}

func (f *fakeSharing) ListSharingPolicies(_ context.Context, limit, offset int, after string) ([]storage.SharingPolicy, int, error) {
	if f.failWith != nil {
		return nil, 0, f.failWith
	}
	f.listArgs = fmt.Sprintf("limit=%d offset=%d after=%s", limit, offset, after)
	return []storage.SharingPolicy{
		{Domain: "a.example", ShareFrom: "same_domain", ShareNotify: "off", Stored: false},
		{Domain: "b.example", ShareFrom: "partners", ShareNotify: "email", Partners: []string{"a.example"}, Stored: true},
	}, 7, nil
}

// send is call with a body.
func send(t *testing.T, h http.Handler, method, target, body string) (int, map[string]any) {
	t.Helper()
	r := httptest.NewRequest(method, target, strings.NewReader(body))
	r.RemoteAddr = "127.0.0.1:50000"
	r.Header.Set("Authorization", "Bearer "+testKey)
	r.Header.Set("Content-Type", "application/json")
	w := httptest.NewRecorder()
	h.ServeHTTP(w, r)
	out := map[string]any{}
	if err := json.Unmarshal(w.Body.Bytes(), &out); err != nil {
		t.Fatalf("%s %s: body is not a JSON object: %q", method, target, w.Body.String())
	}
	return w.Code, out
}

func partnersOf(body map[string]any) []string {
	var out []string
	list, _ := body["partners"].([]any)
	for _, p := range list {
		out = append(out, p.(string))
	}
	return out
}

func TestSharingGetPut(t *testing.T) {
	sharing := newFakeSharing()
	h := newAPI(t, newFakeStore(), adminapi.Options{Sharing: sharing})

	// Never 404, and the partner list is [] rather than null.
	code, body := call(t, h, "GET", "/admin/domains/Sub.Example/sharing", nil)
	if code != 200 || body["domain"] != "sub.example" || body["share_from"] != "same_domain" ||
		body["share_notify"] != "off" || body["partners"] == nil || len(partnersOf(body)) != 0 || body["stored"] != nil {
		t.Fatalf("GET of a domain with no row = %d %v", code, body)
	}

	code, body = send(t, h, "PUT", "/admin/domains/sub.example/sharing",
		`{"domain":"Sub.Example","share_from":"partners","share_notify":"email","partners":["Parent.example","brand.example","parent.example"]}`)
	if code != 200 || body["share_from"] != "partners" || body["share_notify"] != "email" ||
		!slices.Equal(partnersOf(body), []string{"brand.example", "parent.example"}) {
		t.Fatalf("PUT = %d %v", code, body)
	}
	code, body = call(t, h, "GET", "/admin/domains/sub.example/sharing", nil)
	if code != 200 || !slices.Equal(partnersOf(body), []string{"brand.example", "parent.example"}) {
		t.Fatalf("GET after PUT = %d %v", code, body)
	}
	// The domain may be left out of the body, and same_domain keeps a list.
	code, body = send(t, h, "PUT", "/admin/domains/sub.example/sharing",
		`{"share_from":"same_domain","share_notify":"off","partners":["parent.example"]}`)
	if code != 200 || body["share_from"] != "same_domain" || !slices.Equal(partnersOf(body), []string{"parent.example"}) {
		t.Fatalf("PUT of same_domain with partners = %d %v", code, body)
	}

	many := make([]string, storage.MaxSharePartners+1)
	for i := range many {
		many[i] = fmt.Sprintf("%q", fmt.Sprintf("d%d.example", i))
	}
	for name, c := range map[string]struct{ target, body string }{
		"share_from":       {"sub.example", `{"share_from":"all","share_notify":"off"}`},
		"share_notify":     {"sub.example", `{"share_from":"partners","share_notify":"push"}`},
		"no share_from":    {"sub.example", `{"share_notify":"off","partners":[]}`},
		"no share_notify":  {"sub.example", `{"share_from":"partners","partners":[]}`},
		"bad partner":      {"sub.example", `{"share_from":"partners","share_notify":"off","partners":["not a domain"]}`},
		"itself":           {"sub.example", `{"share_from":"partners","share_notify":"off","partners":["SUB.example"]}`},
		"too many":         {"sub.example", `{"share_from":"partners","share_notify":"off","partners":[` + strings.Join(many, ",") + `]}`},
		"other domain":     {"sub.example", `{"domain":"else.example","share_from":"partners","share_notify":"off"}`},
		"unknown field":    {"sub.example", `{"share_from":"partners","share_notify":"off","partner":["a.example"]}`},
		"not JSON":         {"sub.example", `share_from=partners`},
		"two values":       {"sub.example", `{"share_from":"partners","share_notify":"off"}{}`},
		"bad path":         {"localhost", `{"share_from":"partners","share_notify":"off"}`},
		"partners as text": {"sub.example", `{"share_from":"partners","share_notify":"off","partners":"a.example"}`},
	} {
		code, body := send(t, h, "PUT", "/admin/domains/"+c.target+"/sharing", c.body)
		if code != http.StatusBadRequest || body["error"] == nil {
			t.Errorf("%s: PUT = %d %v, want 400 with a reason", name, code, body)
		}
	}
	// The reason is the store's, word for word.
	_, body = send(t, h, "PUT", "/admin/domains/sub.example/sharing", `{"share_from":"partners","share_notify":"off","partners":["sub.example"]}`)
	if body["error"] != "a domain cannot be its own partner" {
		t.Errorf("reason = %v", body["error"])
	}
	if p := sharing.policies["sub.example"]; p.ShareFrom != "same_domain" || !slices.Equal(p.Partners, []string{"parent.example"}) {
		t.Errorf("a refused PUT changed the policy: %+v", p)
	}

	code, _ = send(t, h, "PUT", "/admin/domains/sub.example/sharing",
		`{"share_from":"partners","share_notify":"off","partners":["`+strings.Repeat("a", 70<<10)+`.example"]}`)
	if code != http.StatusRequestEntityTooLarge {
		t.Errorf("an oversized body = %d, want 413", code)
	}

	for _, target := range []string{"/admin/domains/localhost/sharing", "/admin/domains/a%2Fb.example/sharing", "/admin/domains/b%C3%BCcher.example/sharing"} {
		if code, _ := call(t, h, "GET", target, nil); code != http.StatusBadRequest {
			t.Errorf("GET %s = %d, want 400", target, code)
		}
	}
	if code, _ := call(t, h, "GET", "/admin/domains/xn--bcher-kva.example/sharing", nil); code != 200 {
		t.Errorf("GET of an xn-- domain = %d, want 200", code)
	}
}

func TestSharingForget(t *testing.T) {
	sharing := newFakeSharing()
	h := newAPI(t, newFakeStore(), adminapi.Options{Sharing: sharing})
	for range 2 {
		code, body := call(t, h, "DELETE", "/admin/domains/Sub.Example/sharing", nil)
		if code != 200 || body["message"] == nil {
			t.Fatalf("DELETE = %d %v", code, body)
		}
	}
	if !slices.Equal(sharing.forgotten, []string{"sub.example", "sub.example"}) {
		t.Errorf("forgotten = %q", sharing.forgotten)
	}
	if code, _ := call(t, h, "DELETE", "/admin/domains/localhost/sharing", nil); code != http.StatusBadRequest {
		t.Errorf("DELETE of a non-domain = %d, want 400", code)
	}
}

func TestSharingList(t *testing.T) {
	sharing := newFakeSharing()
	h := newAPI(t, newFakeStore(), adminapi.Options{Sharing: sharing})
	for target, want := range map[string]string{
		"/admin/sharing":                       "limit=100 offset=0 after=",
		"/admin/sharing?limit=1000&offset=5":   "limit=1000 offset=5 after=",
		"/admin/sharing?limit=10&after=b.exam": "limit=10 offset=0 after=b.exam",
	} {
		code, body := call(t, h, "GET", target, nil)
		if code != 200 || body["total"] != float64(7) || sharing.listArgs != want {
			t.Errorf("GET %s = %d %v, store got %q, want %q", target, code, body, sharing.listArgs, want)
		}
		domains := body["domains"].([]any)
		a, b := domains[0].(map[string]any), domains[1].(map[string]any)
		if a["stored"] != false || a["partners"] == nil || b["stored"] != true || b["share_from"] != "partners" {
			t.Errorf("GET %s entries = %v", target, domains)
		}
	}
	for _, q := range []string{"limit=0", "limit=1001", "offset=-1", "after=a.example&offset=1", "after=" + strings.Repeat("a", 254)} {
		if code, _ := call(t, h, "GET", "/admin/sharing?"+q, nil); code != http.StatusBadRequest {
			t.Errorf("GET /admin/sharing?%s = %d, want 400", q, code)
		}
	}
}

func TestSharingNeedsTokenAndStore(t *testing.T) {
	h := newAPI(t, newFakeStore(), adminapi.Options{Sharing: newFakeSharing()})
	for _, c := range []struct{ method, target string }{
		{"GET", "/admin/domains/a.example/sharing"}, {"PUT", "/admin/domains/a.example/sharing"},
		{"DELETE", "/admin/domains/a.example/sharing"}, {"GET", "/admin/sharing"},
	} {
		if code, _ := call(t, h, c.method, c.target, func(r *http.Request) { r.Header.Del("Authorization") }); code != http.StatusUnauthorized {
			t.Errorf("%s %s without a token = %d, want 401", c.method, c.target, code)
		}
	}
	// Without a sharing store the endpoints do not exist.
	h = newAPI(t, newFakeStore(), adminapi.Options{})
	if code, _ := call(t, h, "GET", "/admin/sharing", nil); code != http.StatusNotFound {
		t.Errorf("GET /admin/sharing without a store = %d, want 404", code)
	}
}

func TestSharingStorageFailure(t *testing.T) {
	sharing := newFakeSharing()
	set := metrics.New("test")
	h := newAPI(t, newFakeStore(), adminapi.Options{Sharing: sharing, Metrics: set})
	sharing.failWith = errors.New("pq: connection to 10.0.0.5 refused")
	for _, c := range []struct{ method, target, body string }{
		{"GET", "/admin/domains/a.example/sharing", ""},
		{"PUT", "/admin/domains/a.example/sharing", `{"share_from":"partners","share_notify":"off"}`},
		{"DELETE", "/admin/domains/a.example/sharing", ""},
		{"GET", "/admin/sharing", ""},
	} {
		code, body := send(t, h, c.method, c.target, c.body)
		if code != http.StatusInternalServerError || body["error"] != "internal error" {
			t.Errorf("%s %s = %d %v, want a generic 500", c.method, c.target, code, body)
		}
	}
	want := `# HELP calserver_admin_api_requests_total Admin API requests (accounts and sharing policy) by endpoint and status class; 4xx on auth means a caller with a wrong token or address.
# TYPE calserver_admin_api_requests_total counter
calserver_admin_api_requests_total{endpoint="sharing_forget",status="5xx"} 1
calserver_admin_api_requests_total{endpoint="sharing_get",status="5xx"} 1
calserver_admin_api_requests_total{endpoint="sharing_list",status="5xx"} 1
calserver_admin_api_requests_total{endpoint="sharing_put",status="5xx"} 1
`
	if err := testutil.GatherAndCompare(set.Registry(), strings.NewReader(want), "calserver_admin_api_requests_total"); err != nil {
		t.Error(err)
	}
}

// TestSharingAgainstPostgres: the endpoints on the real store, and their
// effect on what the invitation check answers.
func TestSharingAgainstPostgres(t *testing.T) {
	db := storagetest.NewDB(t, "calserver_d_adminapi_sharing")
	policy := &storage.DomainPolicy{DB: db}
	h := newAPI(t, newFakeStore(), adminapi.Options{Sharing: policy})
	admits := func(recipient, sender string) bool {
		t.Helper()
		ok, err := policy.AdmitsInvitation(t.Context(), recipient, sender)
		if err != nil {
			t.Fatal(err)
		}
		return ok
	}

	for _, c := range []struct{ domain, partner string }{{"sub.example", "parent.example"}, {"parent.example", "sub.example"}} {
		if code, body := send(t, h, "PUT", "/admin/domains/"+c.domain+"/sharing",
			`{"share_from":"partners","share_notify":"email","partners":["`+c.partner+`","xn--bcher-kva.example"]}`); code != 200 {
			t.Fatalf("PUT %s = %d %v", c.domain, code, body)
		}
	}
	if !admits("sub.example", "parent.example") || !admits("parent.example", "sub.example") {
		t.Fatal("the PUT partners are not admitted")
	}

	code, body := call(t, h, "GET", "/admin/sharing?limit=2", nil)
	if code != 200 || body["total"] != float64(3) || len(body["domains"].([]any)) != 2 {
		t.Fatalf("list = %d %v", code, body)
	}
	last := body["domains"].([]any)[1].(map[string]any)["domain"].(string)
	code, body = call(t, h, "GET", "/admin/sharing?limit=2&after="+last, nil)
	if code != 200 || body["total"] != float64(1) {
		t.Fatalf("second page = %d %v", code, body)
	}

	if code, _ := call(t, h, "DELETE", "/admin/domains/sub.example/sharing", nil); code != 200 {
		t.Fatalf("DELETE = %d", code)
	}
	if admits("parent.example", "sub.example") || admits("sub.example", "parent.example") {
		t.Fatal("the forgotten domain is still admitted, or still admits")
	}
	code, body = call(t, h, "GET", "/admin/domains/parent.example/sharing", nil)
	if code != 200 || !slices.Equal(partnersOf(body), []string{"xn--bcher-kva.example"}) {
		t.Fatalf("parent after the forget = %d %v", code, body)
	}
}
