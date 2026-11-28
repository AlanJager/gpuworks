package app

import (
	"bytes"
	"errors"
	"testing"

	"gpuworks.ai/gpuworks/internal/server/messages"
	"gpuworks.ai/gpuworks/internal/server/store"
)

// The store's account errors become the codes a connector reads; the taken
// username is named, and an unknown error passes through.
func TestAccountStoreErrorsBecomeProductCodes(t *testing.T) {
	for err, want := range map[error]string{
		store.ErrNotFound:         messages.ErrorExternalIdentityNotFound,
		store.ErrProtectedAccount: messages.ErrorIdentityProtectedUser,
		store.ErrUsernameTaken:    messages.ErrorIdentityUsernameTaken,
		store.ErrIdentityTaken:    messages.ErrorExternalIdentityTaken,
		store.ErrInvalidIdentity:  messages.ErrorExternalIdentityInvalid,
	} {
		var pe *messages.ProductError
		if got := accountError(err, "alice"); !errors.As(got, &pe) || pe.Code() != want {
			t.Fatalf("%v = %v, want %s", err, got, want)
		}
	}
	var pe *messages.ProductError
	if !errors.As(accountError(store.ErrUsernameTaken, "alice"), &pe) || pe.Params()["username"] != "alice" {
		t.Fatalf("a taken username names no username: %v", pe)
	}
	other := errors.New("database is locked")
	if got := accountError(other, ""); got != other {
		t.Fatalf("an unknown error became %v", got)
	}
	if accountError(nil, "") != nil {
		t.Fatal("nil became an error")
	}
}

// The redeemer's keys are derived from the master key, each under its own
// purpose: neither is empty, they differ, so a refusal cookie is not signed
// with the key the binding handles are made with, and the same master gives
// the same keys, as every member of a cluster must.
func TestTheRedeemerKeysAreDerivedApartFromTheMasterKey(t *testing.T) {
	a, err := newSignInRedeemer(nil, "master-key-one")
	if err != nil {
		t.Fatal(err)
	}
	if len(a.BindingKey()) != 32 || len(a.RefusalKey()) != 32 {
		t.Fatalf("key lengths %d %d, want 32", len(a.BindingKey()), len(a.RefusalKey()))
	}
	if bytes.Equal(a.BindingKey(), a.RefusalKey()) {
		t.Fatal("the binding key signs refusals too")
	}
	again, err := newSignInRedeemer(nil, "master-key-one")
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(a.BindingKey(), again.BindingKey()) || !bytes.Equal(a.RefusalKey(), again.RefusalKey()) {
		t.Fatal("the same master key derived other keys")
	}
	other, err := newSignInRedeemer(nil, "master-key-two")
	if err != nil {
		t.Fatal(err)
	}
	if bytes.Equal(a.BindingKey(), other.BindingKey()) || bytes.Equal(a.RefusalKey(), other.RefusalKey()) {
		t.Fatal("another master key derived the same keys")
	}
}
