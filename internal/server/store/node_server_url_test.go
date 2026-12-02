package store

import "testing"

// A dial that reached the node fills in its address only when it has none:
// an address an operator set while the dial was in flight stands.
func TestFillNodeServerDialAddress(t *testing.T) {
	s := newTestStore(t)
	n, _, err := s.CreateNodePending("dialed", "server_dial")
	if err != nil {
		t.Fatal(err)
	}
	address := func() string {
		t.Helper()
		got, err := s.NodeByUUID(n.UUID)
		if err != nil {
			t.Fatal(err)
		}
		return got.ServerDialAddress
	}
	if err := s.FillNodeServerDialAddress(n.UUID, "10.0.0.5:18800"); err != nil {
		t.Fatal(err)
	}
	if got := address(); got != "10.0.0.5:18800" {
		t.Fatalf("empty address filled with %q", got)
	}
	if err := s.SetNodeServerDialAddress(n.UUID, "10.0.0.6:18800"); err != nil {
		t.Fatal(err)
	}
	if err := s.FillNodeServerDialAddress(n.UUID, "10.0.0.5:18800"); err != nil {
		t.Fatal(err)
	}
	if got := address(); got != "10.0.0.6:18800" {
		t.Fatalf("an in-flight dial overwrote the operator's address: %q", got)
	}
	if err := s.FillNodeServerDialAddress("no-such-node", "10.0.0.5:18800"); err != nil {
		t.Fatalf("unknown node: %v", err)
	}
}
