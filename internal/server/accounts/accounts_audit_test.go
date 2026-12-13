package accounts

import "testing"

// Every write names the extension that asks, for the audit event the store
// appends with it (ADR 0104 decision 2).
func TestEveryAccountWriteNamesItsExtension(t *testing.T) {
	st := &fakeStore{linked: map[string]User{"corp:1": {ID: 1, Username: "erin"}}}
	r := NewRegistry(st, "", nil)
	if err := r.Declare("acme_sso", "acme"); err != nil {
		t.Fatal(err)
	}
	a := r.For("acme_sso")
	_, _ = a.Upsert("acme", "corp:2", Profile{Username: "frank"})
	_, _ = a.Upsert("acme", "corp:1", Profile{Username: "erin2"})
	_, _ = a.Upsert("acme", "corp:1", Profile{Username: "erin2", DisplayName: "Erin E."})
	_ = a.Disable("acme", "corp:1")
	_ = a.Enable("acme", "corp:1")
	_ = a.Lock("acme", "corp:1", nil, "policy")
	_ = a.Unlock("acme", "corp:1")
	_, _ = a.RevokeSessions("acme", "corp:1")
	if len(st.by) != 8 {
		t.Fatalf("%d writes named their extension, want 8: %v", len(st.by), st.calls)
	}
	for i, by := range st.by {
		if by != "acme_sso" {
			t.Fatalf("write %d named %q", i, by)
		}
	}
}
