package admin

// The cross-domain calendar sharing policies (docs/cross-domain-sharing.md
// §7), at /calendar-sharing: who may invite a recipient domain's users to a
// shared calendar. Address books have no such policy. The web apps set them
// through the admin API; this page shows them, both sides of a domain, and
// lets an operator set or forget one without SQL.

import (
	"context"
	"errors"
	"net/http"
	"strings"

	"github.com/migadu/calendsd/internal/storage"
)

// Sharing is the sharing policy access the page needs;
// *storage.DomainPolicy implements it, tests fake it.
type Sharing interface {
	SharingPolicy(ctx context.Context, domain string) (storage.SharingPolicy, error)
	SetSharingPolicy(ctx context.Context, p storage.SharingPolicy) (storage.SharingPolicy, error)
	ForgetDomain(ctx context.Context, domain string) error
	ListSharingPolicies(ctx context.Context, limit, offset int, after string) ([]storage.SharingPolicy, int, error)
	AdmittedBy(ctx context.Context, domain string) ([]string, error)
}

var _ Sharing = (*storage.DomainPolicy)(nil)

// sharingPageSize is how many domains the list shows at once.
const sharingPageSize = 100

// SharingPage is the list of every domain with a policy or named as a
// partner, or (Domain set) one domain's policy.
type SharingPage struct {
	Domains []storage.SharingPolicy `json:"domains,omitempty"`
	Total   int                     `json:"total"`
	// After is the domain this page starts after ("" for the first);
	// Total then counts the domains from there on.
	After string `json:"after,omitempty"`
	// Next is the last domain of this page, for the next one; "" at the end.
	Next string `json:"next,omitempty"`

	Domain *SharingDetail `json:"domain,omitempty"`
}

// SharingDetail is one domain seen from both sides.
type SharingDetail struct {
	storage.SharingPolicy
	// AdmittedBy are the domains that list this one as a partner.
	AdmittedBy []string `json:"admitted_by"`
	// PartnersText is the partner list for the form, one per line.
	PartnersText string `json:"-"`
}

func (a *App) sharingData(r *http.Request) (any, error) {
	if a.Sharing == nil {
		return nil, errors.Join(errNotFound, errors.New("sharing policies are not wired in this deployment"))
	}
	ctx := r.Context()
	page := &SharingPage{}
	if d := strings.ToLower(strings.TrimSpace(r.URL.Query().Get("domain"))); d != "" {
		if !storage.ValidDomainName(d) {
			return nil, errors.Join(errBadRequest, errors.New("not a domain name: "+d))
		}
		p, err := a.Sharing.SharingPolicy(ctx, d)
		if err != nil {
			return nil, err
		}
		by, err := a.Sharing.AdmittedBy(ctx, d)
		if err != nil {
			return nil, err
		}
		page.Domain = &SharingDetail{SharingPolicy: p, AdmittedBy: by, PartnersText: strings.Join(p.Partners, "\n")}
		return page, nil
	}
	after := r.URL.Query().Get("after")
	if len(after) > 253 {
		return nil, errors.Join(errBadRequest, errors.New("after is not a domain name"))
	}
	list, total, err := a.Sharing.ListSharingPolicies(ctx, sharingPageSize, 0, after)
	if err != nil {
		return nil, err
	}
	page.Domains, page.Total, page.After = list, total, after
	if len(list) == sharingPageSize && total > len(list) {
		page.Next = list[len(list)-1].Domain
	}
	return page, nil
}

// sharingGate is mutationGate for the sharing endpoints, which must also be
// wired.
func (a *App) sharingGate(w http.ResponseWriter, r *http.Request) bool {
	if !a.mutationGate(w, r) {
		return false
	}
	if a.Sharing == nil {
		refused(r, http.StatusForbidden, "sharing actions not wired")
		http.Error(w, "sharing actions not wired in this deployment", http.StatusForbidden)
		return false
	}
	return true
}

// sharingDomain reads the form's domain, lower-cased, or answers 400.
func sharingDomain(w http.ResponseWriter, r *http.Request) (string, bool) {
	d := strings.ToLower(strings.TrimSpace(r.PostFormValue("domain")))
	if !storage.ValidDomainName(d) {
		http.Error(w, "domain is not a domain name", http.StatusBadRequest)
		return "", false
	}
	return d, true
}

// setSharing replaces a domain's whole policy, as the admin API's PUT does.
// The web apps check that each partner is a domain they host; an operator
// here is trusted to know. Running servers apply it within a minute.
func (a *App) setSharing(w http.ResponseWriter, r *http.Request) {
	if !a.sharingGate(w, r) {
		return
	}
	d, ok := sharingDomain(w, r)
	if !ok {
		return
	}
	partners := strings.FieldsFunc(r.PostFormValue("partners"), func(c rune) bool {
		return c == ',' || c == ' ' || c == '\n' || c == '\r' || c == '\t'
	})
	stored, err := a.Sharing.SetSharingPolicy(r.Context(), storage.SharingPolicy{
		Domain: d, ShareFrom: r.PostFormValue("share_from"), ShareNotify: r.PostFormValue("share_notify"), Partners: partners,
	})
	var invalid *storage.InvalidPolicyError
	if errors.As(err, &invalid) {
		refused(r, http.StatusBadRequest, invalid.Reason)
		http.Error(w, invalid.Reason, http.StatusBadRequest)
		return
	}
	if err != nil {
		internalError(w, r, err)
		return
	}
	audit(r, "set-calendar-sharing", "domain", d, "share_from", stored.ShareFrom, "share_notify", stored.ShareNotify, "partners", stored.Partners)
	detail := d + ": " + stored.ShareFrom + ", email " + stored.ShareNotify
	if len(stored.Partners) > 0 {
		detail += ", partners " + strings.Join(stored.Partners, " ")
	}
	writeJSON(w, writeResult{OK: true, Detail: detail + " (applies within a minute)"})
}

// forgetSharing forgets a domain, as the admin API's DELETE does: its
// policy and partner rows, and every partner row naming it.
func (a *App) forgetSharing(w http.ResponseWriter, r *http.Request) {
	if !a.sharingGate(w, r) {
		return
	}
	d, ok := sharingDomain(w, r)
	if !ok {
		return
	}
	if err := a.Sharing.ForgetDomain(r.Context(), d); err != nil {
		internalError(w, r, err)
		return
	}
	audit(r, "forget-calendar-sharing", "domain", d)
	writeJSON(w, writeResult{OK: true, Detail: d + " forgotten (applies within a minute)"})
}
