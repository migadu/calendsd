// Package quota holds the storage limits of a user and decides whether a
// write fits them.
//
// The limits are an abuse ceiling, not a capacity plan: the median account
// stores under a kilobyte and all but a handful stay under a few megabytes,
// so the defaults sit far above ordinary use and exist to stop one account
// from filling the database. That shapes two decisions made here.
//
// Data stored before the limits existed is left alone. An account over a
// limit can still read, delete and rewrite what it has; it is refused only
// what would take it further over.
//
// Usage is not kept in a table. It is summed from the size columns when it
// is needed and remembered per principal for a minute, corrected by every
// write this process makes (see Enforcer).
//
// The package imports nothing of the server, so that storage, the DAV layer
// and the command-line tool can all use it.
package quota

import (
	"context"
	"errors"
	"fmt"
)

// Limits are the server-wide limits. A zero field means "no limit" for that
// setting.
type Limits struct {
	// MaxUserBytes is how much one user may store, calendars and contacts
	// together. An override row can replace it for a user or a domain.
	MaxUserBytes int64
	// MaxEventBytes and MaxContactBytes bound one calendar object and one
	// vCard.
	MaxEventBytes   int64
	MaxContactBytes int64
	// MaxCalendars and MaxAddressBooks bound the collections a user owns.
	MaxCalendars    int
	MaxAddressBooks int
	// MaxCollectionObjects bounds the objects of one calendar or address
	// book.
	MaxCollectionObjects int
	// MaxInboxItems bounds a user's scheduling inbox; a delivery past it
	// drops the oldest items.
	MaxInboxItems int
	// MaxContactSuggestions bounds the addresses a user's contact
	// suggestions (the webmail's autocomplete) keep; past it the least
	// recently used go.
	MaxContactSuggestions int
	// MaxDeadProperties and MaxDeadPropertyBytes bound the dead properties
	// one resource holds (PROPPATCH), which are outside MaxUserBytes.
	MaxDeadProperties    int
	MaxDeadPropertyBytes int
	// MaxExportObjects and MaxExportBytes bound one calendar export: the
	// objects it merges, and what an expanded export may build in memory.
	MaxExportObjects int
	MaxExportBytes   int
}

// The defaults, from what the largest real accounts hold: every limit is
// several times the largest value seen, except the size of one object, where
// the few larger ones are embedded attachments and photos.
const (
	DefaultMaxUserBytes         = 100 << 20
	DefaultMaxObjectBytes       = 1 << 20
	DefaultMaxCalendars         = 100
	DefaultMaxAddressBooks      = 20
	DefaultMaxCollectionObjects = 25000
	DefaultMaxInboxItems        = 500
	// Above the largest imported suggestion tables in production (15,000
	// rows, nearly all seeded from the old webmail); about 100 bytes a row.
	DefaultMaxContactSuggestions = 20000
	DefaultMaxDeadProperties     = 100
	DefaultMaxDeadPropertyBytes  = 64 << 10
	DefaultMaxExportObjects      = 50000
	DefaultMaxExportBytes        = 16 << 20
)

// DefaultLimits returns the limits a server applies when none are
// configured.
func DefaultLimits() Limits {
	return Limits{
		MaxUserBytes:          DefaultMaxUserBytes,
		MaxEventBytes:         DefaultMaxObjectBytes,
		MaxContactBytes:       DefaultMaxObjectBytes,
		MaxCalendars:          DefaultMaxCalendars,
		MaxAddressBooks:       DefaultMaxAddressBooks,
		MaxCollectionObjects:  DefaultMaxCollectionObjects,
		MaxInboxItems:         DefaultMaxInboxItems,
		MaxContactSuggestions: DefaultMaxContactSuggestions,
		MaxDeadProperties:     DefaultMaxDeadProperties,
		MaxDeadPropertyBytes:  DefaultMaxDeadPropertyBytes,
		MaxExportObjects:      DefaultMaxExportObjects,
		MaxExportBytes:        DefaultMaxExportBytes,
	}
}

// Validate refuses a negative limit: zero already means "no limit", so a
// negative value can only be a mistake.
func (l Limits) Validate() error {
	for _, f := range []struct {
		name  string
		value int64
	}{
		{"max_user_bytes", l.MaxUserBytes},
		{"max_event_bytes", l.MaxEventBytes},
		{"max_contact_bytes", l.MaxContactBytes},
		{"max_calendars", int64(l.MaxCalendars)},
		{"max_address_books", int64(l.MaxAddressBooks)},
		{"max_collection_objects", int64(l.MaxCollectionObjects)},
		{"max_inbox_items", int64(l.MaxInboxItems)},
		{"max_contact_suggestions", int64(l.MaxContactSuggestions)},
		{"max_dead_properties", int64(l.MaxDeadProperties)},
		{"max_dead_property_bytes", int64(l.MaxDeadPropertyBytes)},
		{"max_export_objects", int64(l.MaxExportObjects)},
		{"max_export_bytes", int64(l.MaxExportBytes)},
	} {
		if f.value < 0 {
			return fmt.Errorf("[limits] %s must not be negative (0 means no limit), got %d", f.name, f.value)
		}
	}
	return nil
}

// String renders the limits on one line, for the configuration echo.
func (l Limits) String() string {
	return fmt.Sprintf("user=%d,event=%d,contact=%d,calendars=%d,addressbooks=%d,objects=%d,inbox=%d,suggestions=%d,deadprops=%d,deadpropbytes=%d,exportobjects=%d,exportbytes=%d",
		l.MaxUserBytes, l.MaxEventBytes, l.MaxContactBytes, l.MaxCalendars, l.MaxAddressBooks,
		l.MaxCollectionObjects, l.MaxInboxItems, l.MaxContactSuggestions,
		l.MaxDeadProperties, l.MaxDeadPropertyBytes, l.MaxExportObjects, l.MaxExportBytes)
}

// ObjectTooLarge reports whether a body of size bytes is over the per-object
// limit max (zero: no limit). stored is the size of the object it replaces,
// zero for a new one: an object already over the limit may be saved again as
// long as it does not grow, or its owner could no longer edit it at all.
func ObjectTooLarge(size, stored, max int64) bool {
	return max > 0 && size > max && size > stored
}

// Kind tells calendars from address books; their ids are separate
// sequences.
type Kind int

const (
	Calendars Kind = iota
	Contacts
)

// Collection names one calendar (by its calendars row) or address book.
type Collection struct {
	Kind Kind
	ID   string
}

// noun is what the collection is called in a message.
func (c Collection) noun() string {
	if c.Kind == Contacts {
		return "address book"
	}
	return "calendar"
}

// Usage is what a principal stores in the collections it owns. A calendar
// shared with the principal counts for its owner, not for them; scheduling
// inbox items and notifications are not counted.
type Usage struct {
	Bytes   int64
	Objects int64
	// Calendars and AddressBooks count the collections, empty ones included.
	Calendars    int
	AddressBooks int
	// PerCollection is the object count of each owned collection.
	PerCollection map[Collection]int64
}

// Source says where the limit on a user's total comes from.
type Source int

const (
	FromDefault Source = iota
	FromDomain
	FromUser
)

func (s Source) String() string {
	switch s {
	case FromUser:
		return "user override"
	case FromDomain:
		return "domain override"
	}
	return "default"
}

// Limit is the limit on one user's total. MaxBytes zero means unlimited.
type Limit struct {
	MaxBytes int64
	Source   Source
}

// Unlimited reports whether no total applies.
func (l Limit) Unlimited() bool { return l.MaxBytes <= 0 }

// Available is what is left under the limit for a user storing used bytes:
// zero when they are at or over it. Meaningless for an unlimited user.
func (l Limit) Available(used int64) int64 {
	if left := l.MaxBytes - used; left > 0 {
		return left
	}
	return 0
}

// Error is a write refused because it would exceed the user's total, the
// number of collections, or the number of objects in a collection. The DAV
// layer answers it with 507 Insufficient Storage and the
// {DAV:}quota-not-exceeded precondition (RFC 4331); the message says which
// limit and what frees room under it.
type Error struct {
	Message string
}

func (e *Error) Error() string { return e.Message }

// IsExceeded reports whether err is a quota refusal.
func IsExceeded(err error) bool {
	var qe *Error
	return errors.As(err, &qe)
}

// Transfer describes the object a MOVE is carrying from one collection to
// another of the same owner. Storing it at the destination does not make
// the owner's total larger, since the source is removed in the same
// request, so the total is not held against it. The DAV layer records it on
// the request before the move; storage hands it to AddObject.
type Transfer struct {
	Owner string
	Bytes int64
}

// TransferKey is the request-value key the Transfer of a MOVE is kept under.
type TransferKey struct{}

type exemptKey struct{}

// Exempt marks ctx as a write the server makes on its own account, which is
// never refused for quota: an invitation delivered into an attendee's
// calendar, the delivery status written onto an organizer's event, the
// content put back after a failed overwrite. The user did not ask for these
// bytes, and refusing them would let anyone who fills an account cut it off
// from its invitations. What is written still counts toward the usage that
// the user's own later writes are held to.
func Exempt(ctx context.Context) context.Context {
	return context.WithValue(ctx, exemptKey{}, true)
}

// IsExempt reports whether ctx was marked by Exempt.
func IsExempt(ctx context.Context) bool {
	exempt, _ := ctx.Value(exemptKey{}).(bool)
	return exempt
}

// FormatBytes renders a byte count for a message: exact below a kibibyte,
// otherwise with one decimal in the largest binary unit that fits.
func FormatBytes(n int64) string {
	const unit = 1024
	if n < unit {
		return fmt.Sprintf("%d bytes", n)
	}
	div, exp := int64(unit), 0
	for v := n / unit; v >= unit; v /= unit {
		div *= unit
		exp++
	}
	return fmt.Sprintf("%.1f %ciB", float64(n)/float64(div), "KMGTPE"[exp])
}

// ParseSize reads a size as an operator types it: a plain byte count, or a
// number with a K, M or G suffix (binary multiples, an optional "B" or "iB"
// after it, any case). Negative sizes are refused.
func ParseSize(s string) (int64, error) {
	text := s
	for _, suffix := range []string{"iB", "ib", "IB", "B", "b"} {
		if len(text) > len(suffix) && text[len(text)-len(suffix):] == suffix {
			text = text[:len(text)-len(suffix)]
			break
		}
	}
	mult := int64(1)
	if n := len(text); n > 0 {
		switch text[n-1] {
		case 'k', 'K':
			mult, text = 1<<10, text[:n-1]
		case 'm', 'M':
			mult, text = 1<<20, text[:n-1]
		case 'g', 'G':
			mult, text = 1<<30, text[:n-1]
		}
	}
	var value int64
	if text == "" {
		return 0, fmt.Errorf("%q is not a size (want a byte count, or a number with a K, M or G suffix)", s)
	}
	for _, c := range text {
		if c < '0' || c > '9' {
			return 0, fmt.Errorf("%q is not a size (want a byte count, or a number with a K, M or G suffix)", s)
		}
		value = value*10 + int64(c-'0')
		// Checked against what the suffix leaves room for, so the product
		// below cannot wrap into a wrong (or negative) byte count.
		if value > (1<<60)/mult {
			return 0, fmt.Errorf("%q is too large a size", s)
		}
	}
	return value * mult, nil
}
