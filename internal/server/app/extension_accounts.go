package app

import (
	"errors"
	"fmt"
	"net/http"
	"strings"
	"time"
	"unicode/utf8"

	"gpuworks.ai/gpuworks/internal/server/accounts"
	"gpuworks.ai/gpuworks/internal/server/api"
	"gpuworks.ai/gpuworks/internal/server/messages"
	"gpuworks.ai/gpuworks/internal/server/store"
)

// SignInEntry is a sign-in option a module offers on the sign-in page:
// a button that sends the browser through the core's
// /api/v1/auth/sign-in/start to Start, one of the module's AccessPublic GET
// routes. Callbacks are the module's other AccessPublic routes the sign-in
// passes through (the route its identity source returns to); with Start they
// are the module routes served while the platform is limited. Label is shown
// as is. Icon is reserved: it is passed through to the sign-in options, and
// the console does not show it.
type SignInEntry struct {
	Source    string
	Label     string
	Icon      string
	Start     string
	Callbacks []api.SignInRoute
}

// Accounts is the module's handle on the accounts of the identity sources it
// declared (package accounts). It may be called at any time; its operations
// refuse sources the module did not declare while Init ran.
func (h *Host) Accounts() *accounts.Accounts { return h.reg.accounts.For(h.name) }

// CompleteSignIn ends a connector's callback for a sign-in it verified: the
// core finds or creates the account (Accounts().SignIn), then sends the
// browser to the core's completion with the ticket, or to the sign-in page
// with the refusal, which the page shows (ADR 0085 decision 6). A callback
// ends in CompleteSignIn or RefuseSignIn and writes nothing after it.
func (h *Host) CompleteSignIn(w http.ResponseWriter, r *http.Request, source, subject string, p accounts.Profile, handle string) {
	h.finishSignIn(w, r, source, h.Accounts().Outcome(source, subject, p, handle))
}

// RefuseSignIn ends a connector's callback for a sign-in its identity source
// refused or that did not check out (a state that does not match, an error
// from the source): the browser lands on the sign-in page with
// IDENTITY_SIGN_IN_FAILED, naming the entry's label. cause is logged.
//
// A module refuses only for a source it declared, as every Accounts
// operation does; for another's source the refusal is logged and the browser
// lands on the sign-in page with SERVICE_UNAVAILABLE, naming no source.
func (h *Host) RefuseSignIn(w http.ResponseWriter, r *http.Request, source string, cause error) {
	if !h.reg.accounts.Owns(h.name, source) {
		if h.log != nil {
			h.log.Error("an extension refused a sign-in through an identity source it did not declare", "source", source, "err", cause)
		}
		// The line above names the reason; the outcome carries no error, so
		// the finisher does not log the same event again as a failed sign-in.
		h.finishSignIn(w, r, source, messages.SignInOutcome{Refusal: messages.ErrorServiceUnavailable})
		return
	}
	label := source
	for _, o := range h.reg.signIns {
		if o.Source == source && o.Module == h.name {
			label = o.Label
		}
	}
	if h.log != nil && cause != nil {
		h.log.Info("an identity source refused a sign-in", "source", source, "err", cause)
	}
	h.finishSignIn(w, r, source, accounts.Refused(source, label, cause))
}

func (h *Host) finishSignIn(w http.ResponseWriter, r *http.Request, source string, out messages.SignInOutcome) {
	finish := h.reg.finish
	if finish == nil {
		// No sign-in source was declared, so the router has no finisher.
		http.Error(w, "this server offers no sign-in through an identity source", http.StatusNotFound)
		return
	}
	finish(w, r, source, out)
}

// DeclareIdentitySources claims identity source names (user_identities.source)
// for this module. A name belongs to one module; claiming one another module
// claimed is IDENTITY_SOURCE_CONFLICT.
func (h *Host) DeclareIdentitySources(sources ...string) error {
	if h.reg.closed {
		return ErrHostClosed
	}
	return h.reg.accounts.Declare(h.name, sources...)
}

// OfferSignIn puts a sign-in entry on the sign-in page. Its source must be one
// the module declared, Start one of its own AccessPublic GET routes, and the
// entry follows the feature of that route: it is left out while the feature is
// locked or hidden. A source has at most one entry.
func (h *Host) OfferSignIn(e SignInEntry) error {
	if h.reg.closed {
		return ErrHostClosed
	}
	if !h.reg.accounts.Owns(h.name, e.Source) {
		return messages.NewProductError(messages.ErrorIdentitySourceConflict,
			fmt.Sprintf("extension %s did not declare identity source %s", h.name, e.Source), map[string]any{"source": e.Source})
	}
	if strings.TrimSpace(e.Label) == "" || utf8.RuneCountInString(e.Label) > 64 {
		return fmt.Errorf("extension %s: sign-in entry %s needs a label of 1-64 characters", h.name, e.Source)
	}
	for _, p := range append([]string{e.Start}, callbackPatterns(e.Callbacks)...) {
		if !strings.HasPrefix(p, "/x/"+h.name+"/") && p != "/x/"+h.name {
			return fmt.Errorf("extension %s: sign-in entry %s names %q, outside /x/%s", h.name, e.Source, p, h.name)
		}
	}
	for _, prev := range h.reg.signIns {
		if prev.Source == e.Source {
			return fmt.Errorf("extension %s: identity source %s offers a sign-in twice", h.name, e.Source)
		}
	}
	h.reg.signIns = append(h.reg.signIns, api.SignInOption{Source: e.Source, Label: e.Label, Icon: e.Icon, Start: e.Start,
		Callbacks: e.Callbacks, Module: h.name})
	return nil
}

func callbackPatterns(routes []api.SignInRoute) []string {
	out := make([]string, len(routes))
	for i, r := range routes {
		out[i] = r.Pattern
	}
	return out
}

// accountStore adapts the server store to accounts.Store: the store's rows
// become accounts.User and accounts.Account, a missing link on a read is
// accounts.ErrNotLinked, and the store's refusals become the product codes a
// connector reads.
type accountStore struct{ st *store.Store }

func accountUser(u *store.User) accounts.User {
	return accounts.User{ID: u.ID, Username: u.Username, Admin: u.IsAdmin(), Disabled: u.DisabledAt != nil}
}

func (s accountStore) LinkedAccount(source, subject string) (accounts.User, uint, error) {
	u, link, err := s.st.LinkedAccount(source, subject)
	if errors.Is(err, store.ErrNotFound) {
		return accounts.User{}, 0, accounts.ErrNotLinked
	}
	if err != nil {
		return accounts.User{}, 0, err
	}
	return accountUser(u), link.ID, nil
}

func (s accountStore) CreateExternalUser(username, source, subject string) (accounts.User, uint, error) {
	u, link, err := s.st.CreateExternalUser(username, source, subject)
	if err != nil {
		return accounts.User{}, 0, accountError(err, username)
	}
	return accountUser(u), link.ID, nil
}

func (s accountStore) RenameLinkedAccount(source, subject, username string) (accounts.User, error) {
	u, err := s.st.RenameLinkedAccount(source, subject, username)
	if err != nil {
		return accounts.User{}, accountError(err, username)
	}
	return accountUser(u), nil
}

func (s accountStore) DisableLinkedAccount(source, subject string) (accounts.User, error) {
	u, err := s.st.DisableLinkedAccount(source, subject)
	if err != nil {
		return accounts.User{}, accountError(err, "")
	}
	return accountUser(u), nil
}

func (s accountStore) EnableLinkedAccount(source, subject string) (accounts.User, error) {
	u, err := s.st.EnableLinkedAccount(source, subject)
	if err != nil {
		return accounts.User{}, accountError(err, "")
	}
	return accountUser(u), nil
}

func (s accountStore) RevokeLinkedAccountSessions(source, subject string) (accounts.User, int, error) {
	u, n, err := s.st.RevokeLinkedAccountSessions(source, subject)
	if err != nil {
		return accounts.User{}, 0, accountError(err, "")
	}
	return accountUser(u), n, nil
}

func (s accountStore) AccountsBySource(source string, after uint, limit int) ([]accounts.Account, uint, error) {
	rows, next, err := s.st.AccountsBySource(source, after, limit)
	if err != nil {
		return nil, 0, accountError(err, "")
	}
	out := make([]accounts.Account, len(rows))
	for i, r := range rows {
		out[i] = accounts.Account{Subject: r.Subject, UserID: r.UserID, Username: r.Username, Protected: r.Protected, Disabled: r.Disabled}
	}
	return out, next, nil
}

func (s accountStore) IssueSignInTicket(userID, linkID uint, source, handle string, ttl time.Duration) (string, error) {
	return s.st.IssueSignInTicket(userID, linkID, source, handle, ttl)
}

// accountError turns the store's account errors into the product errors a
// connector reads; other errors pass through.
func accountError(err error, username string) error {
	switch {
	case err == nil:
		return nil
	case errors.Is(err, store.ErrNotFound):
		return messages.WrapProductError(messages.ErrorExternalIdentityNotFound, "no account is linked to this identity", nil, err)
	case errors.Is(err, store.ErrProtectedAccount):
		return messages.WrapProductError(messages.ErrorIdentityProtectedUser,
			"an identity connector cannot disable, enable, rename or sign out an administrator", nil, err)
	case errors.Is(err, store.ErrUsernameTaken):
		return messages.WrapProductError(messages.ErrorIdentityUsernameTaken, "another account already has this username",
			map[string]any{"username": username}, err)
	case errors.Is(err, store.ErrIdentityTaken):
		return messages.WrapProductError(messages.ErrorExternalIdentityTaken, "the external identity is already linked", nil, err)
	case errors.Is(err, store.ErrInvalidIdentity):
		return messages.WrapProductError(messages.ErrorExternalIdentityInvalid, "the source or subject is not a valid external identity", nil, err)
	}
	return err
}
