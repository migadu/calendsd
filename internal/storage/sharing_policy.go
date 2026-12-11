package storage

// The cross-domain sharing policy as the admin API reads and writes it
// (docs/calserver-sharing-api-plan.md in the ansible repo, §3.4): a domain's
// share_from and share_notify on its domain_scheduling_policy row, and its
// rows in domain_share_partners. AdmitsInvitation and ShareNotify
// (domain_policy.go) read the same rows, behind one-minute caches, so a
// change here takes effect within that minute.

import (
	"context"
	"database/sql"
	"fmt"
	"slices"
	"strings"
)

// SharingPolicy is one recipient domain's sharing settings. A domain with no
// row has the defaults: same_domain, off, no partners.
type SharingPolicy struct {
	Domain      string
	ShareFrom   string // same_domain or partners
	ShareNotify string // off or email
	Partners    []string
	// Stored is set by ListSharingPolicies: the domain has a policy row or
	// partner rows of its own. A domain that is only named as someone's
	// partner is listed with Stored false and the defaults.
	Stored bool
}

// MaxSharePartners bounds the partner list of one domain.
const MaxSharePartners = 50

// InvalidPolicyError is a sharing policy the API refuses; Reason is for the
// admin who typed it.
type InvalidPolicyError struct{ Reason string }

func (e *InvalidPolicyError) Error() string { return e.Reason }

func defaultSharingPolicy(domain string) SharingPolicy {
	return SharingPolicy{Domain: domain, ShareFrom: "same_domain", ShareNotify: "off", Partners: []string{}}
}

// ValidDomainName reports whether s, already lower-cased, is a domain name
// as the web apps store one: ASCII (IDNs as xn-- labels), at least two
// labels of letters, digits, '-' and '_', each 1 to 63 bytes, 253 in all.
//
// It is deliberately looser than the web apps' own checks (no TLD rule, a
// hyphen anywhere): a name they accept and calserver refused could never be
// forgotten.
func ValidDomainName(s string) bool {
	if len(s) > 253 {
		return false
	}
	labels := strings.Split(s, ".")
	if len(labels) < 2 {
		return false
	}
	for _, l := range labels {
		if len(l) == 0 || len(l) > 63 {
			return false
		}
		for i := 0; i < len(l); i++ {
			c := l[i]
			if !(c >= 'a' && c <= 'z' || c >= '0' && c <= '9' || c == '-' || c == '_') {
				return false
			}
		}
	}
	return true
}

// NormalizeSharingPolicy lower-cases the domain and the partners, sorts and
// deduplicates the partners, and checks the result against the table's
// CHECK constraints and the API's limits. A same_domain policy may keep a
// partner list: it admits nobody in that mode, and switching back to
// partners finds it again.
func NormalizeSharingPolicy(p SharingPolicy) (SharingPolicy, error) {
	p.Domain = strings.ToLower(p.Domain)
	if !ValidDomainName(p.Domain) {
		return p, &InvalidPolicyError{"domain is not a valid domain name"}
	}
	switch p.ShareFrom {
	case "same_domain", "partners":
	default:
		return p, &InvalidPolicyError{"share_from must be same_domain or partners"}
	}
	switch p.ShareNotify {
	case "off", "email":
	default:
		return p, &InvalidPolicyError{"share_notify must be off or email"}
	}
	partners := make([]string, 0, len(p.Partners))
	for _, d := range p.Partners {
		d = strings.ToLower(d)
		if !ValidDomainName(d) {
			return p, &InvalidPolicyError{fmt.Sprintf("partner %q is not a valid domain name", d)}
		}
		if d == p.Domain {
			return p, &InvalidPolicyError{"a domain cannot be its own partner"}
		}
		partners = append(partners, d)
	}
	slices.Sort(partners)
	partners = slices.Compact(partners)
	if len(partners) > MaxSharePartners {
		return p, &InvalidPolicyError{fmt.Sprintf("at most %d partners", MaxSharePartners)}
	}
	p.Partners = partners
	p.Stored = false
	return p, nil
}

// SharingPolicy returns the domain's settings, the defaults when it has no
// row. Partners are sorted.
func (d *DomainPolicy) SharingPolicy(ctx context.Context, domain string) (SharingPolicy, error) {
	return sharingPolicy(ctx, d.DB, strings.ToLower(domain))
}

func sharingPolicy(ctx context.Context, q queryer, domain string) (SharingPolicy, error) {
	p := defaultSharingPolicy(domain)
	err := q.QueryRowContext(ctx,
		`SELECT share_from, share_notify FROM domain_scheduling_policy WHERE domain = $1`,
		domain).Scan(&p.ShareFrom, &p.ShareNotify)
	if err != nil && err != sql.ErrNoRows {
		return p, err
	}
	rows, err := q.QueryContext(ctx, `
SELECT partner_domain FROM domain_share_partners
 WHERE domain = $1 ORDER BY partner_domain COLLATE "C"`, domain)
	if err != nil {
		return p, err
	}
	defer rows.Close()
	for rows.Next() {
		var s string
		if err := rows.Scan(&s); err != nil {
			return p, err
		}
		p.Partners = append(p.Partners, s)
	}
	return p, rows.Err()
}

// SetSharingPolicy replaces the domain's settings in one transaction: the
// policy row's share_from and share_notify (local_notify is left alone) and
// the whole partner list. It returns what was stored. A refused policy is an
// *InvalidPolicyError.
func (d *DomainPolicy) SetSharingPolicy(ctx context.Context, p SharingPolicy) (SharingPolicy, error) {
	p, err := NormalizeSharingPolicy(p)
	if err != nil {
		return p, err
	}
	var stored SharingPolicy
	err = withTx(ctx, d.DB, func(tx *sql.Tx) error {
		// The upsert locks the domain's row first, so two concurrent
		// replacements of the same domain run one after the other and the
		// partner list is that of the last.
		if _, err := tx.ExecContext(ctx, `
INSERT INTO domain_scheduling_policy (domain, share_from, share_notify)
     VALUES ($1, $2, $3)
ON CONFLICT (domain) DO UPDATE
        SET share_from = EXCLUDED.share_from,
            share_notify = EXCLUDED.share_notify,
            updated_at = now()`, p.Domain, p.ShareFrom, p.ShareNotify); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx,
			`DELETE FROM domain_share_partners WHERE domain = $1`, p.Domain); err != nil {
			return err
		}
		if len(p.Partners) > 0 {
			if _, err := tx.ExecContext(ctx, `
INSERT INTO domain_share_partners (domain, partner_domain)
SELECT $1, unnest(string_to_array($2, ','))`, p.Domain, strings.Join(p.Partners, ",")); err != nil {
				return err
			}
		}
		var err error
		stored, err = sharingPolicy(ctx, tx, p.Domain)
		return err
	})
	return stored, err
}

// ForgetDomain removes everything calserver holds for the domain: its policy
// row, its partner rows, and every partner row in another domain that names
// it. It is not an error when there is nothing to remove. Invitations it
// already sent stay until they are answered or expire.
func (d *DomainPolicy) ForgetDomain(ctx context.Context, domain string) error {
	domain = strings.ToLower(domain)
	return withTx(ctx, d.DB, func(tx *sql.Tx) error {
		if _, err := tx.ExecContext(ctx,
			`DELETE FROM domain_scheduling_policy WHERE domain = $1`, domain); err != nil {
			return err
		}
		_, err := tx.ExecContext(ctx,
			`DELETE FROM domain_share_partners WHERE domain = $1 OR partner_domain = $1`, domain)
		return err
	})
}

// AdmittedBy returns the domains that list domain as a partner, by name.
// People in domain may invite the users of each of them that is on
// partners. For the admin panel, which shows both sides of a domain.
func (d *DomainPolicy) AdmittedBy(ctx context.Context, domain string) ([]string, error) {
	rows, err := d.DB.QueryContext(ctx, `
SELECT s.domain FROM domain_share_partners s
 WHERE s.partner_domain = $1 ORDER BY s.domain COLLATE "C"`, strings.ToLower(domain))
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []string{}
	for rows.Next() {
		var n string
		if err := rows.Scan(&n); err != nil {
			return nil, err
		}
		out = append(out, n)
	}
	return out, rows.Err()
}

// ListSharingPolicies pages through every domain that has a policy row,
// partner rows of its own, or is named as a partner, sorted by name: limit
// of them from offset on, or, with after set, those that sort after it. The
// count is the number in all (with after: the number still to come, this
// page included).
func (d *DomainPolicy) ListSharingPolicies(ctx context.Context, limit, offset int, after string) ([]SharingPolicy, int, error) {
	const names = `
WITH names AS (
    SELECT domain FROM domain_scheduling_policy
     UNION SELECT domain FROM domain_share_partners
     UNION SELECT partner_domain FROM domain_share_partners)
`
	where, args := "", []any{}
	if after != "" {
		args = append(args, strings.ToLower(after))
		where = ` WHERE n.domain COLLATE "C" > $1`
	}
	var total int
	if err := d.DB.QueryRowContext(ctx, names+`SELECT count(*) FROM names n`+where, args...).Scan(&total); err != nil {
		return nil, 0, err
	}
	args = append(args, limit, offset)
	rows, err := d.DB.QueryContext(ctx, names+fmt.Sprintf(`
SELECT n.domain,
       p.domain IS NOT NULL OR EXISTS (SELECT 1 FROM domain_share_partners s WHERE s.domain = n.domain),
       coalesce(p.share_from, 'same_domain'), coalesce(p.share_notify, 'off'),
       coalesce((SELECT string_agg(s.partner_domain, ',' ORDER BY s.partner_domain COLLATE "C")
                   FROM domain_share_partners s WHERE s.domain = n.domain), '')
  FROM names n LEFT JOIN domain_scheduling_policy p ON p.domain = n.domain%s
 ORDER BY n.domain COLLATE "C"
 LIMIT $%d OFFSET $%d`, where, len(args)-1, len(args)), args...)
	if err != nil {
		return nil, 0, err
	}
	defer rows.Close()
	out := []SharingPolicy{}
	for rows.Next() {
		var p SharingPolicy
		var partners string
		if err := rows.Scan(&p.Domain, &p.Stored, &p.ShareFrom, &p.ShareNotify, &partners); err != nil {
			return nil, 0, err
		}
		p.Partners = []string{}
		if partners != "" {
			p.Partners = strings.Split(partners, ",")
		}
		out = append(out, p)
	}
	return out, total, rows.Err()
}
