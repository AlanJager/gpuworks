package pushstate

import (
	"slices"
	"strings"

	"gpuworks.ai/gpuworks/internal/server/store/pstate"
	"gpuworks.ai/gpuworks/pkg/extapi"
)

// tableKind describes one kind of pushed table: everything the framework
// of this package knows about the kind (ADR 0084 decision 5). The kind's
// descriptor and the code only it uses are in its own kind_<name>.go file;
// every other file reads kinds through descriptors alone and names none
// (the budget pushstate_kind_refs_outside_descriptors). Adding a kind is a
// descriptor, its typed rows in package pstate and the hook that enforces
// it.
//
// Strict decoding, the row limits and the class of a kind are the wire
// contract's, in pkg/extapi (extapi.DecodeTable, extapi.ClassOf); the
// descriptor states the class again and TestEveryKindHasADescriptor holds
// the two equal.
type tableKind struct {
	// name is the kind, as pushed and persisted.
	name string
	// class is how owners' tables combine and lapse (ADR 0071 decision 8).
	class extapi.Class
	// access is who may push the kind at all.
	access access

	// owns checks every row of t names only what the pusher answers for
	// (o); nil when access alone decides.
	owns func(o *ownership, t extapi.Table) *extapi.WireError
	// count is the number of entries in t (EntriesOf).
	count func(t extapi.Table) int

	// normalize returns t in the one form the core keeps (normalize).
	normalize func(t extapi.Table) extapi.Table
	// entries maps each entry of t to the value compared to tell whether
	// it changed; a push writes only the entries that did.
	entries func(t extapi.Table) map[string]any
	// whole is set for a kind whose table is one entry, written whole on
	// every push.
	whole bool
	// rows appends t's typed rows to r, of the entries keep accepts; a
	// kind's header row always.
	rows func(owner string, t extapi.Table, keep func(entry string) bool, params paramRows, r *pstate.Rows)
	// empty is a table of the kind with no rows, which load fills.
	empty func() extapi.Table
	// load fills the tables in l from the typed rows of r.
	load func(r *pstate.Rows, l *loader)
}

// access is who may push a kind at all, before its rows are checked.
type access uint8

const (
	// accessByRow lets every pusher push; owns checks each row.
	accessByRow access = iota + 1
	// accessGranted is a privileged kind: the pusher's certificate grants
	// the table (grants.tables).
	accessGranted
	// accessAuthority is the namespace authority's alone
	// (grants.authority_id).
	accessAuthority
	// accessApproved needs the administrator's approved push:<kind>.
	accessApproved
)

// allows reports whether p may push kind, and what it needs when not.
func (a access) allows(p *Pusher, kind string) (ok bool, needs string) {
	switch a {
	case accessByRow:
		return true, ""
	case accessGranted:
		return slices.Contains(p.Grants.Tables, kind), "grants.tables:" + kind
	case accessAuthority:
		return p.Grants.AuthorityID != "" && p.Grants.AuthorityID == p.ID, "grants.authority_id"
	}
	needs = "push:" + kind
	return p.hasPermission(needs), needs
}

// kindList is every kind, sorted by name; kindsByName indexes it. Both are
// filled once at init from the descriptors and never changed.
var (
	kindList    []*tableKind
	kindsByName map[string]*tableKind
)

func init() {
	kindList = []*tableKind{attestationsKind, availabilityKind, bannersKind, fleetCapacityKind, nodeHoldsKind}
	slices.SortFunc(kindList, func(a, b *tableKind) int { return strings.Compare(a.name, b.name) })
	kindsByName = make(map[string]*tableKind, len(kindList))
	for _, k := range kindList {
		kindsByName[k.name] = k
	}
}

// kindNamed is the descriptor of kind, or nil for a kind this build does
// not define.
func kindNamed(kind string) *tableKind { return kindsByName[kind] }

// kindOf is the descriptor of t's kind, or nil.
func kindOf(t extapi.Table) *tableKind {
	if t == nil {
		return nil
	}
	return kindNamed(t.TableKind())
}

// ownership answers, for one push, whether the pusher answers for what a
// row names.
type ownership struct {
	// code refuses a notice whose code the pusher does not list.
	code func(field, row string, n *extapi.Notice) *extapi.WireError
	// key refuses a feature key the pusher does not answer for; "" names
	// none.
	key func(field, row, k string) *extapi.WireError
}

// loader rebuilds tables from stored rows: tables holds one empty table per
// owner record, keyed by owner and kind.
type loader struct {
	tables map[ownerKind]extapi.Table
	params map[noticeKey]extapi.Params
}

// table is owner's table of kind, or nil when owner has no record of it.
func (l *loader) table(owner, kind string) extapi.Table { return l.tables[ownerKind{owner, kind}] }

// notice is a stored optional notice; nil without a code.
func (l *loader) notice(owner, kind, entry, slot, code string) *extapi.Notice {
	if code == "" {
		return nil
	}
	return &extapi.Notice{Code: code, Params: l.params[noticeKey{owner, kind, entry, slot}]}
}

// noticeValue is a stored required notice; a missing code leaves it empty,
// which the table's validation then refuses.
func (l *loader) noticeValue(owner, kind, entry, slot, code string) extapi.Notice {
	if n := l.notice(owner, kind, entry, slot, code); n != nil {
		return *n
	}
	return extapi.Notice{}
}
