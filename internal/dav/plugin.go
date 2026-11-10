package dav

import (
	"context"
	"encoding/xml"
	"iter"
	"net/http"
)

// Plugin extends the server. The core WebDAV
// behavior is itself a plugin (CorePlugin), so CalDAV, ACL, Sync and Auth all
// hang off the same mechanism.
type Plugin interface {
	// PluginName returns a unique name for the plugin.
	PluginName() string
	// Init is called when the plugin is registered on a server.
	Init(s *Server)
}

// Hooks yields the registered plugins that implement T, in registration
// order.
func Hooks[T any](s *Server) iter.Seq[T] {
	return func(yield func(T) bool) {
		for _, p := range s.plugins {
			if hook, ok := p.(T); ok && !yield(hook) {
				return
			}
		}
	}
}

// FeatureProvider contributes tokens to the DAV response header
// (e.g. "1", "3", "extended-mkcol", "calendar-access").
type FeatureProvider interface {
	// Features returns DAV header compliance tokens.
	Features() []string
}

// MethodProvider contributes HTTP methods to the Allow header and receives a
// chance to handle them.
type MethodProvider interface {
	// Methods returns the HTTP methods this plugin can handle for the node
	// at path. Called for Allow headers; path may not exist.
	Methods(ctx context.Context, path string) []string
	// HandleMethod handles the request if it can. It returns true if the
	// request was handled and the response written.
	HandleMethod(w http.ResponseWriter, r *http.Request) (handled bool, err error)
}

// PropFindHook lets a plugin contribute property values during PROPFIND.
type PropFindHook interface {
	// PropFind may resolve properties on the PropFind object.
	PropFind(pf *PropFind, node Node) error
}

// BeforeMethodHook runs before method dispatch (and before precondition
// checks). Auth lives here.
type BeforeMethodHook interface {
	// BeforeMethod returns proceed=false to stop processing (having
	// written the response itself), or an error to abort.
	BeforeMethod(w http.ResponseWriter, r *http.Request) (proceed bool, err error)
}

// WriteInterceptor inspects (and may rewrite) a file body before PUT writes
// it. The scheduling broker lives here.
type WriteInterceptor interface {
	InterceptWrite(r *http.Request, path string, data []byte, isNew bool) ([]byte, error)
}

// CopyValidator checks the file a COPY or MOVE is about to create at
// destination, before anything is written or removed there. Write
// interceptors only see PUT bodies, so without it a copy stored whatever the
// source held: a collection that restricts what a PUT may store (a calendar)
// validates copies into it here. data is the source's content, which the
// copy stores unchanged; unlike a WriteInterceptor the hook cannot rewrite
// it, and it must have no side effects, since the operation can still fail.
type CopyValidator interface {
	ValidateCopy(r *http.Request, destination string, data []byte) error
}

// BeforeUnbindHook fires before a DELETE removes a node (scheduling sends
// CANCELs from it).
type BeforeUnbindHook interface {
	BeforeUnbind(r *http.Request, path string) error
}

// AfterWriteHook fires after a PUT body has been persisted. Auto-scheduling
// delivers queued REPLYs here, once the written object is visible to tree
// lookups.
type AfterWriteHook interface {
	AfterWrite(r *http.Request, path string)
}

// GetHandlerHook lets a plugin take over serving a resolved GET target
// (e.g. content-type transforms).
type GetHandlerHook interface {
	HandleGet(node Node, w http.ResponseWriter, r *http.Request) (handled bool, err error)
}

// PrePropPatchHook runs before the node's own PROPPATCH handlers, so a
// plugin can claim mutations first (per-user property storage keeps a
// delegate's writes away from shared state).
type PrePropPatchHook interface {
	PrePropPatch(ctx context.Context, path string, node Node, pp *PropPatch) error
}

// PropPatchHook lets a plugin claim PROPPATCH mutations after the node's own
// handlers ran (property storage lives here).
type PropPatchHook interface {
	PropPatch(ctx context.Context, path string, pp *PropPatch) error
}

// LatePropFindHook runs after node-supplied dead properties (property
// storage lives here).
type LatePropFindHook interface {
	PropFindLate(pf *PropFind, node Node) error
}

// PrefetchHook lets a plugin load what it will need for a set of paths in
// one go before the property hooks run for each of them: the server calls
// it with every path of a Depth:1 listing or a multi-object report
// (Server.PrefetchPaths). A plugin that cannot prefetch simply answers per
// node as before.
type PrefetchHook interface {
	Prefetch(ctx context.Context, paths []string) error
}

// ChildFilterHook lets a plugin drop children from a Depth:1 listing before
// they are enumerated into the multistatus, so a collection can hide the very
// existence of siblings the requester may not see. It backs domain-scoped principal and home-collection listings
// (property-level gating alone still leaks child hrefs). Filters run in plugin
// registration order and compose.
type ChildFilterHook interface {
	FilterChildren(ctx context.Context, parentPath string, children []Node) []Node
}

// ChildScope is a requester a listing can be narrowed to up front: the
// principal, which always sees itself, and its email domain, "" when it has
// none. See ChildScopeHook and ScopedLister.
type ChildScope struct {
	Principal string
	Domain    string
}

// ChildScopeHook is a ChildFilterHook that can state what its filter keeps
// before the children are listed. ChildScope returns false for a path the
// hook does not filter, or a requester it would not narrow (an admin); with a
// scope, VisibleChildren lets a ScopedLister collection list only the
// children in it and skips this hook's FilterChildren. With one child per
// user under the roots, that is the difference between a scan of every
// principal plus one lookup per child and a single indexed query
// (docs/slow-queries.md, item 2).
type ChildScopeHook interface {
	ChildFilterHook
	ChildScope(ctx context.Context, parentPath string) (ChildScope, bool)
}

// ScopedLister is a collection that can list only the children the
// requester may see, instead of listing all of them for ChildFilterHook to
// prune. ChildrenScoped must return exactly what Children followed by the
// scoping hook's FilterChildren would.
type ScopedLister interface {
	ChildrenScoped(ctx context.Context, scope ChildScope) ([]Node, error)
}

// AfterUnbindHook fires after a node was removed.
type AfterUnbindHook interface {
	AfterUnbind(ctx context.Context, path string) error
}

// AfterMoveHook fires after a MOVE completed (before AfterUnbind, so
// listeners can transfer state).
type AfterMoveHook interface {
	AfterMove(ctx context.Context, source, destination string) error
}

// ReportSetProvider advertises the REPORTs a plugin supports on a node, for
// {DAV:}supported-report-set.
type ReportSetProvider interface {
	SupportedReports(node Node, path string) []xml.Name
}

// ReportHandler lets a plugin implement REPORT methods.
type ReportHandler interface {
	// Report handles the named report if it can; body is the full request
	// body. handled=false passes the report to the next plugin.
	Report(name xml.Name, body []byte, path string, w http.ResponseWriter, r *http.Request) (handled bool, err error)
}

// TaggedURIGate is implemented by the ACL plugin: it decides whether the
// current principal may read a resource named in an If header's tagged list
// (or in a sync-token condition). Those URIs are client-chosen and were
// resolved without any privilege check, which made the If header an ETag
// and sync-token equality oracle on any path in the tree (audit 6.4). A URI
// the principal may not read fails its condition outright, Not or no Not,
// so negation cannot re-open the oracle.
type TaggedURIGate interface {
	MayReadTaggedURI(ctx context.Context, path string) bool
}

// Concealer is implemented by the plugin that decides whether a resource
// must look absent to the current principal (the ACL plugin: a resource of
// another email domain the principal holds no privilege on). Concealed
// returns the error to answer with, the one a path that does not exist
// would get, or nil.
//
// Refusing such a request with 403 told the requester the resource exists:
// an account, a calendar, an event by its name. Listings never showed them,
// but asking for one by path did.
type Concealer interface {
	Concealed(ctx context.Context, path string) error
}

// ListingGate is implemented by the plugin that decides whether the current
// principal may see what a collection contains (the ACL plugin: {DAV:}read
// on it). PROPFIND is not refused on a node the principal cannot read; its
// properties come back 403 instead. Without this gate a Depth:1 PROPFIND
// went on to list the children of such a node, so any user could read the
// names of another user's calendars, events and contacts. A collection a
// gate refuses is answered as if it were empty.
type ListingGate interface {
	MayListChildren(ctx context.Context, node Node) bool
}
