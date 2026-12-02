package pushstate

import (
	"slices"
	"testing"

	"gpuworks.ai/gpuworks/internal/server/fleetcap"
	"gpuworks.ai/gpuworks/pkg/extapi"
)

// Every kind the wire contract defines has exactly one descriptor, of the
// same class, and the descriptor fills everything the framework reads; a
// kind without one would be decoded yet persisted and enforced by nobody.
func TestEveryKindHasADescriptor(t *testing.T) {
	var names []string
	for _, k := range kindList {
		names = append(names, k.name)
		if k.class == 0 || k.class != extapi.ClassOf(k.name) {
			t.Errorf("%s: class %d, the wire contract says %d", k.name, k.class, extapi.ClassOf(k.name))
		}
		if k.access == 0 || k.count == nil || k.normalize == nil || k.entries == nil || k.rows == nil || k.empty == nil || k.load == nil {
			t.Errorf("%s: the descriptor leaves a function the framework calls unset", k.name)
		}
		// A merge only tightens (ADR 0071 decision 8): the rule a kind
		// follows is one its class allows, and only a kind that is
		// combined has a combine.
		if !slices.Contains(mergesOf[k.class], k.merge) {
			t.Errorf("%s: a %d kind may not merge by %d", k.name, k.class, k.merge)
		}
		if (k.merge == mergeNone) != (k.combine == nil) || (k.compile == nil) != (k.combine == nil) {
			t.Errorf("%s: compiled and combined exactly when it merges", k.name)
		}
		// Only a restriction is overridden, only a grant sets a grace.
		if (k.override != nil || k.entryValue != nil) && k.class != extapi.Restrict || (k.override == nil) != (k.entryValue == nil) {
			t.Errorf("%s: an override rule needs a restriction and both of its functions", k.name)
		}
		if k.grace != nil && k.class != extapi.Grant {
			t.Errorf("%s: only a grant narrows after a down grace", k.name)
		}
		if got := k.empty().TableKind(); got != k.name {
			t.Errorf("%s: its empty table is of kind %s", k.name, got)
		}
		if kindNamed(k.name) != k {
			t.Errorf("%s is not indexed by its name", k.name)
		}
	}
	if want := extapi.TableKinds(); !slices.Equal(names, want) {
		t.Fatalf("descriptors %v, the wire contract defines %v", names, want)
	}
	if kindNamed("quotas") != nil || kindOf(nil) != nil {
		t.Fatal("a kind this build does not define has no descriptor")
	}
}

// The access a descriptor picks is the permission the refusal names.
func TestAccessNamesWhatThePusherLacks(t *testing.T) {
	bare := &Pusher{ID: "acme_fake"}
	full := &Pusher{ID: "acme_fake", Grants: extapi.CertGrants{Tables: []string{"fleet_capacity"}, AuthorityID: "acme_fake"},
		Permissions: []string{"push:node_holds"}}
	for _, c := range []struct {
		access     access
		kind       string
		bare, full bool
		needs      string
	}{
		{accessByRow, "availability", true, true, ""},
		{accessGranted, "fleet_capacity", false, true, "grants.tables:fleet_capacity"},
		{accessAuthority, "attestations", false, true, "grants.authority_id"},
		{accessApproved, "node_holds", false, true, "push:node_holds"},
		{accessApproved, "banners", false, false, "push:banners"},
	} {
		ok, needs := c.access.allows(bare, c.kind)
		if ok != c.bare || needs != c.needs {
			t.Errorf("%s by a bare pusher = %v %q, want %v %q", c.kind, ok, needs, c.bare, c.needs)
		}
		if ok, _ := c.access.allows(full, c.kind); ok != c.full {
			t.Errorf("%s by a granted pusher = %v, want %v", c.kind, ok, c.full)
		}
	}
	// Another package that is the authority of its namespace is not this
	// one's.
	other := &Pusher{ID: "acme_fake", Grants: extapi.CertGrants{AuthorityID: "acme_other"}}
	if ok, _ := accessAuthority.allows(other, "attestations"); ok {
		t.Fatal("a pusher that is not the named authority pushed attestations")
	}
}

// The merge helpers tighten: the first owner keeps an entry two name, and a
// cap only ever moves down.
func TestMergeHelpersOnlyTighten(t *testing.T) {
	held := map[uint]Hold{}
	unionFirst(held, 7, Hold{Code: "ACME_FIRST"})
	unionFirst(held, 7, Hold{Code: "ACME_SECOND"})
	if held[7].Code != "ACME_FIRST" {
		t.Fatalf("a later owner replaced the first one's entry: %+v", held[7])
	}
	none, five, three := fleetcap.Limit{}, fleetcap.Limit{Limited: true, Max: 5}, fleetcap.Limit{Limited: true, Max: 3}
	for _, c := range []struct {
		cur, next fleetcap.Limit
		want      bool
	}{{none, five, true}, {five, three, true}, {three, five, false}, {five, five, false}, {five, none, false}, {none, none, false}} {
		if got := tighter(c.cur, c.next); got != c.want {
			t.Errorf("tighter(%+v, %+v) = %v", c.cur, c.next, got)
		}
	}
}
