package app

import (
	"errors"
	"slices"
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

// The sign-in page's codes include every refusal a connector's sign-in passes
// on that it can show, since the redeemer names them from package accounts,
// and leave out the ones a connector answers itself: a refusal that names a
// username or source, and a profile the connector built wrong.
func TestTheRedeemerNamesTheConnectorsSignInRefusals(t *testing.T) {
	got := signInRedeemer{}.SignInRefusals()
	for _, want := range []string{messages.ErrorIdentityNotProvisioned, messages.ErrorExternalIdentityTaken, messages.ErrorUserDisabled} {
		if !slices.Contains(got, want) {
			t.Fatalf("sign-in refusals %v lack %s", got, want)
		}
	}
	for _, kept := range []string{messages.ErrorExternalIdentityInvalid, messages.ErrorIdentityUsernameTaken, messages.ErrorIdentitySourceConflict} {
		if slices.Contains(got, kept) {
			t.Fatalf("sign-in refusals %v list %s, which the connector answers itself", got, kept)
		}
	}
}
