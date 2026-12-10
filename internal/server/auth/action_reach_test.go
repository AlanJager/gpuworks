package auth

import (
	"slices"
	"testing"
)

// readsOnly is a reach that takes the reads it is told of and nothing else,
// as a read token's does.
type readsOnly struct {
	core      map[Action]bool
	extension map[string]bool
}

func (r readsOnly) Takes(a Action) bool { return r.core[a] }
func (r readsOnly) TakesExtension(extension, action string) bool {
	return r.extension[extension+" "+action]
}

// What the caller is offered is what Decide allows narrowed by the
// credential's reach, for core and extension actions alike, and the
// console's action set is the same answer. Without a reach (a login
// session, a write token) the offer is Decide's answer.
func TestOffersNarrowsDecideByTheCredentialsReach(t *testing.T) {
	reach := readsOnly{
		core:      map[Action]bool{ActionNodesRead: true},
		extension: map[string]bool{"acme acme.read": true},
	}
	session := Claims{UserID: 1, Role: RoleAdmin}
	token := Claims{UserID: 1, Role: RoleAdmin, Reach: reach}
	member := Claims{UserID: 7, Role: "user", Reach: reach}

	for _, tc := range []struct {
		name   string
		claims Claims
		act    Action
		want   bool
	}{
		{"session read", session, ActionNodesRead, true},
		{"session write", session, ActionNodesDelete, true},
		{"token read", token, ActionNodesRead, true},
		{"token write the role allows", token, ActionNodesDelete, false},
		{"member read", member, ActionNodesRead, true},
		{"member action above the role, reach or not", member, ActionNodesTerminal, false},
	} {
		if got := tc.claims.Offers(tc.act); got != tc.want {
			t.Errorf("%s: Offers(%s) = %t, want %t", tc.name, tc.act.Name(), got, tc.want)
		}
		if tc.claims.Offers(tc.act) && !tc.claims.May(tc.act) {
			t.Errorf("%s: offered %s that Decide refuses", tc.name, tc.act.Name())
		}
	}
	if !session.OffersExtension("acme", "acme.set") || !token.OffersExtension("acme", "acme.read") || token.OffersExtension("acme", "acme.set") {
		t.Fatal("extension offers do not follow the reach")
	}
	// A reach that takes everything never offers what the restrictions keep.
	asked := 0
	restricted := Claims{UserID: 7, Role: "user", Restrictions: testRestrictions(), Reach: countingReach{&asked}}
	if !restricted.OffersExtension("acme_reports", "acme_reports.read") || restricted.OffersExtension("acme_reports", "acme_reports.write") {
		t.Fatal("an extension offer does not follow the restrictions")
	}

	actions := token.Actions()
	if !slices.Contains(actions, ActionNodesRead.Name()) || slices.Contains(actions, ActionNodesDelete.Name()) {
		t.Fatalf("a read token's console actions = %v, want nodes.read and no write", actions)
	}
	if !slices.Contains(session.Actions(), ActionNodesDelete.Name()) {
		t.Fatal("a session's console actions lost a write its role allows")
	}
}

// The reach is asked only after Decide allows, so the refusal path of the
// role and the restrictions never calls it.
func TestOffersAsksTheReachOnlyWhenDecideAllows(t *testing.T) {
	asked := 0
	member := Claims{UserID: 7, Role: "user", Reach: countingReach{&asked}}
	if member.Offers(ActionNodesTerminal) || asked != 0 {
		t.Fatalf("refused by the role, reach asked %d times", asked)
	}
	if !member.Offers(ActionNodesRead) || asked != 1 {
		t.Fatalf("allowed by the role, reach asked %d times", asked)
	}
}

type countingReach struct{ n *int }

func (c countingReach) Takes(Action) bool                  { *c.n++; return true }
func (c countingReach) TakesExtension(string, string) bool { *c.n++; return true }
