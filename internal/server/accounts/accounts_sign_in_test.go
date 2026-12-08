package accounts

import (
	"errors"
	"strings"
	"testing"

	"gpuworks.ai/gpuworks/internal/server/messages"
	"gpuworks.ai/gpuworks/internal/server/serverconfig"
)

// A sign-in without provisioning asks the store for the link and a ticket
// only: an unlinked identity is IDENTITY_NOT_PROVISIONED naming the source
// even when the site provisions accounts, and nothing is created; a linked
// account is served, and refused, as SignIn serves it; the checks of SignIn
// come first (ADR 0135 decision 6).
//
//	go test -tags tenantguard ./internal/server/accounts -run TestASignInWithoutProvisioningOnlyAdmitsALinkedIdentity
func TestASignInWithoutProvisioningOnlyAdmitsALinkedIdentity(t *testing.T) {
	handle := strings.Repeat("a", 64)
	st := &fakeStore{linked: map[string]User{"corp:1": {ID: 1, Username: "alice", DisplayName: "Alice"},
		"corp:2": {ID: 2, Username: "bob", Disabled: true, SignInRefusal: messages.UserDisabled()},
		"boss":   {ID: 3, Username: "admin", Admin: true}}}
	r := NewRegistry(st, serverconfig.ProvisionAuto, nil)
	if err := r.Declare("m", "acme"); err != nil {
		t.Fatal(err)
	}
	a := r.For("m")

	var pe *messages.ProductError
	_, err := a.SignInWithoutProvisioning("acme", "corp:new", Profile{Username: "carol", DisplayName: "Carol"}, handle)
	if !errors.As(err, &pe) || pe.Code() != messages.ErrorIdentityNotProvisioned || pe.Params()["source"] != "acme" || strings.Join(st.calls, ",") != "linked" {
		t.Fatalf("an unlinked sign-in without provisioning = %v, calls %v", err, st.calls)
	}
	if out := a.OutcomeWithoutProvisioning("acme", "corp:new", Profile{Username: "carol"}, handle); out.Refusal() != messages.ErrorIdentityNotProvisioned || out.Params()["source"] != "acme" || out.Ticket() != "" || out.Source() != "acme" {
		t.Fatalf("its outcome = %+v", out)
	}
	if len(st.created) != 0 {
		t.Fatalf("an account was created: %v", st.created)
	}

	for _, subject := range []string{"corp:1", "boss"} {
		st.calls = nil
		if ticket, err := a.SignInWithoutProvisioning("acme", subject, Profile{Username: "renamed", DisplayName: "Renamed"}, handle); err != nil || ticket == "" ||
			strings.Join(st.calls, ",") != "linked,ticket" {
			t.Fatalf("a linked sign-in of %s = %q %v, calls %v; want no write but the ticket", subject, ticket, err, st.calls)
		}
	}
	if u := st.linked["corp:1"]; u.Username != "alice" || u.DisplayName != "Alice" {
		t.Fatalf("the linked account became %+v", u)
	}
	st.calls = nil
	if _, err := a.SignInWithoutProvisioning("acme", "corp:2", Profile{Username: "bob"}, handle); code(err) != messages.ErrorUserDisabled || strings.Join(st.calls, ",") != "linked" {
		t.Fatalf("a disabled account = %v, calls %v", err, st.calls)
	}

	st.calls = nil
	if _, err := a.SignInWithoutProvisioning("other", "corp:1", Profile{Username: "alice"}, handle); code(err) != messages.ErrorIdentitySourceConflict {
		t.Fatalf("another source = %v", err)
	}
	if _, err := a.SignInWithoutProvisioning("acme", "corp:1", Profile{Username: "alice"}, "short"); code(err) != messages.ErrorIdentityTicketInvalid {
		t.Fatalf("a bad handle = %v", err)
	}
	if _, err := a.SignInWithoutProvisioning("acme", "corp:1", Profile{Username: "alice", DisplayName: "A\x00"}, handle); code(err) != messages.ErrorExternalIdentityInvalid {
		t.Fatalf("a bad profile = %v", err)
	}
	if len(st.calls) != 0 {
		t.Fatalf("refused before the store, the store was asked %v", st.calls)
	}

	failing := errors.New("database is locked")
	st.linkErr, st.calls = failing, nil
	if _, err := a.SignInWithoutProvisioning("acme", "corp:new", Profile{Username: "carol"}, handle); !errors.Is(err, failing) || strings.Join(st.calls, ",") != "linked" {
		t.Fatalf("a failing read = %v, want it passed on", err)
	}
}
