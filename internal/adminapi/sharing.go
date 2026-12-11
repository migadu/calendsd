package adminapi

// The sharing endpoints: a recipient domain's cross-domain sharing policy,
// read, replaced and forgotten by the web apps, and listed for their
// reconciler.

import (
	"encoding/json"
	"errors"
	"net/http"
	"strings"

	"github.com/migadu/calendsd/internal/storage"
)

// sharingJSON is the body of GET and PUT and the answer of both. Stored is
// in the listing only.
type sharingJSON struct {
	Domain      string   `json:"domain"`
	ShareFrom   string   `json:"share_from"`
	ShareNotify string   `json:"share_notify"`
	Partners    []string `json:"partners"`
	Stored      *bool    `json:"stored,omitempty"`
}

func sharingToJSON(p storage.SharingPolicy) sharingJSON {
	partners := p.Partners
	if partners == nil {
		partners = []string{}
	}
	return sharingJSON{Domain: p.Domain, ShareFrom: p.ShareFrom, ShareNotify: p.ShareNotify, Partners: partners}
}

// domain reads the {domain} path value, lower-cased.
func (h *handler) domain(r *http.Request) (string, bool) {
	d := strings.ToLower(r.PathValue("domain"))
	return d, storage.ValidDomainName(d)
}

// getSharing never answers 404: a domain without a row has the defaults.
func (h *handler) getSharing(w http.ResponseWriter, r *http.Request) int {
	d, ok := h.domain(r)
	if !ok {
		return writeError(w, http.StatusBadRequest, "invalid domain")
	}
	p, err := h.sharing.SharingPolicy(r.Context(), d)
	if err != nil {
		return h.fail(w, r, err)
	}
	return writeJSON(w, http.StatusOK, sharingToJSON(p))
}

// putSharing replaces the domain's whole policy. Every field but partners is
// required, so that a body missing one is not taken as a reset to the
// default; domain, when given, must be the one in the path.
func (h *handler) putSharing(w http.ResponseWriter, r *http.Request) int {
	d, ok := h.domain(r)
	if !ok {
		return writeError(w, http.StatusBadRequest, "invalid domain")
	}
	var body struct {
		Domain      *string  `json:"domain"`
		ShareFrom   *string  `json:"share_from"`
		ShareNotify *string  `json:"share_notify"`
		Partners    []string `json:"partners"`
	}
	dec := json.NewDecoder(http.MaxBytesReader(w, r.Body, maxPolicyBody))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&body); err != nil {
		var tooLarge *http.MaxBytesError
		if errors.As(err, &tooLarge) {
			return writeError(w, http.StatusRequestEntityTooLarge, "body too large")
		}
		return writeError(w, http.StatusBadRequest, "body is not a sharing policy: "+err.Error())
	}
	if dec.More() {
		return writeError(w, http.StatusBadRequest, "body holds more than one JSON value")
	}
	switch {
	case body.Domain != nil && strings.ToLower(*body.Domain) != d:
		return writeError(w, http.StatusBadRequest, "domain in the body differs from the path")
	case body.ShareFrom == nil:
		return writeError(w, http.StatusBadRequest, "share_from is required")
	case body.ShareNotify == nil:
		return writeError(w, http.StatusBadRequest, "share_notify is required")
	}
	stored, err := h.sharing.SetSharingPolicy(r.Context(), storage.SharingPolicy{
		Domain: d, ShareFrom: *body.ShareFrom, ShareNotify: *body.ShareNotify, Partners: body.Partners,
	})
	if err != nil {
		return h.fail(w, r, err)
	}
	h.log.Info("admin api write", "action", "sharing_put", "domain", d, "client", r.RemoteAddr,
		"share_from", stored.ShareFrom, "share_notify", stored.ShareNotify, "partners", stored.Partners)
	return writeJSON(w, http.StatusOK, sharingToJSON(stored))
}

// forgetSharing removes the domain's policy and every partner row naming it.
// 200 also when there was nothing to remove.
func (h *handler) forgetSharing(w http.ResponseWriter, r *http.Request) int {
	d, ok := h.domain(r)
	if !ok {
		return writeError(w, http.StatusBadRequest, "invalid domain")
	}
	if err := h.sharing.ForgetDomain(r.Context(), d); err != nil {
		return h.fail(w, r, err)
	}
	h.log.Info("admin api write", "action", "sharing_forget", "domain", d, "client", r.RemoteAddr)
	return writeJSON(w, http.StatusOK, map[string]string{"message": "domain forgotten"})
}

// listSharing pages through every domain with a policy or named as a
// partner, by name.
func (h *handler) listSharing(w http.ResponseWriter, r *http.Request) int {
	limit, offset, after, msg := paging(r.URL.Query(), 253)
	if msg != "" {
		return writeError(w, http.StatusBadRequest, msg)
	}
	policies, total, err := h.sharing.ListSharingPolicies(r.Context(), limit, offset, after)
	if err != nil {
		return h.fail(w, r, err)
	}
	out := make([]sharingJSON, 0, len(policies))
	for _, p := range policies {
		j := sharingToJSON(p)
		stored := p.Stored
		j.Stored = &stored
		out = append(out, j)
	}
	return writeJSON(w, http.StatusOK, map[string]any{"domains": out, "total": total})
}
