package pushstate

import (
	"slices"
	"testing"

	"gpuworks.ai/gpuworks/pkg/extapi"
)

// Every kind the wire contract defines has exactly one descriptor, of the
// same class, and the descriptor fills everything the framework reads; a
// kind without one would be refused at decode yet persisted by nobody.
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
