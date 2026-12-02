package pushstate

import (
	"context"
	"fmt"
	"slices"

	"gpuworks.ai/gpuworks/internal/server/featuregate"
	"gpuworks.ai/gpuworks/internal/server/messages"
	"gpuworks.ai/gpuworks/pkg/extapi"
)

// Module is a compiled module that pushes tables in process
// (app.Host.PushState, ADR 0084 decision 6): the same kinds, checks, merge
// and persistence as a plugin package's push, with an identity built from
// what the module declared instead of a verified package bound to a
// connection.
//
// The rule: a module is trusted as compiled in, so what it declares needs
// no administrator's approval and no certificate, but it is all the module
// gets. The kinds it declares are at once its approved push permissions and
// its certificate's table grants (and, for a kind only a namespace
// authority pushes, make it its own authority); a kind it did not declare
// is refused exactly as a plugin's is (PLUGIN_STATE_NOT_PERMITTED), so it
// cannot push a privileged kind it did not declare. Its availability rows
// may name only the feature keys it declared (gate self, or none), and its
// notices only the codes it declared or the core's feature codes
// (PLUGIN_STATE_NOT_OWNER otherwise). It pushes as the owner named by its
// module name, which no plugin package may take (extpkg.CheckIDFree), under
// the project publisher. It runs in the server's process, so it is never
// down: its grants never narrow, and it gets no down banner.
type Module struct {
	// Name is the module's name: the owner of what it pushes.
	Name string
	// Tables are the kinds it pushes.
	Tables []string
	// Features are the feature keys its availability rows answer for.
	Features []extapi.FeatureDecl
	// Codes are the product codes its notices use.
	Codes []string
}

// moduleGeneration is the process generation every push of a compiled
// module carries: its process is the server's, never replaced while the
// server runs.
const moduleGeneration = 1

// Check refuses a declaration the module could not push by: a kind this
// build does not define or named twice, a feature key that is not valid,
// named twice, or whose gate a module cannot answer for (gate authority
// names another package's certificate), or a code named twice.
func (m Module) Check() error {
	for i, kind := range m.Tables {
		if kindNamed(kind) == nil {
			return fmt.Errorf("pushed state: %s is not a table kind of this build", kind)
		}
		if slices.Contains(m.Tables[:i], kind) {
			return fmt.Errorf("pushed state: table %s declared twice", kind)
		}
	}
	for i, f := range m.Features {
		switch {
		case !featuregate.Key(f.Key).Valid():
			return fmt.Errorf("pushed state: feature key %q is not valid", f.Key)
		case f.Gate != extapi.GateSelf && f.Gate != extapi.GateNone:
			return fmt.Errorf("pushed state: feature %s has gate %q; a module answers for its own keys (self) or none", f.Key, f.Gate)
		case f.Presentation != extapi.PresentationPromote && f.Presentation != extapi.PresentationConceal:
			return fmt.Errorf("pushed state: feature %s has presentation %q", f.Key, f.Presentation)
		}
		for _, g := range m.Features[:i] {
			if g.Key == f.Key {
				return fmt.Errorf("pushed state: feature %s declared twice", f.Key)
			}
		}
	}
	for i, c := range m.Codes {
		if c == "" || slices.Contains(m.Codes[:i], c) {
			return fmt.Errorf("pushed state: code %q is empty or declared twice", c)
		}
	}
	return nil
}

// grants are the certificate grants the module's declaration stands for.
func (m Module) grants() extapi.CertGrants {
	g := extapi.CertGrants{FeatureNS: []string{""}, Tables: slices.Clone(m.Tables)}
	for _, kind := range m.Tables {
		if k := kindNamed(kind); k != nil && k.access == accessAuthority {
			g.AuthorityID = m.Name
		}
	}
	return g
}

// modulePackages are the packages mods stand for.
func modulePackages(mods []Module) []Package {
	out := make([]Package, 0, len(mods))
	for _, m := range mods {
		out = append(out, m.Package())
	}
	return out
}

// Package is the module as the installed packages pushed state answers
// for: always verified.
func (m Module) Package() Package {
	return Package{ID: m.Name, Publisher: extapi.ProjectPublisher, Grants: m.grants(), Features: slices.Clone(m.Features), Verified: true}
}

// Pusher is the identity the module's pushes are checked as.
func (m Module) Pusher() Pusher {
	perms := make([]string, 0, len(m.Tables))
	for _, kind := range m.Tables {
		perms = append(perms, "push:"+kind)
	}
	return Pusher{ID: m.Name, Publisher: extapi.ProjectPublisher, Grants: m.grants(), Permissions: perms,
		Codes: slices.Clone(m.Codes), Generation: moduleGeneration}
}

// Withdraw removes pusher's own table of kind and every override of it, in
// one commit, as if it had never pushed it: its rows stop counting at
// once, the holds it set are released in one pass of the scheduling holds,
// and its next push of the kind starts a fresh table. A pusher withdraws
// only a kind it may push (PLUGIN_STATE_NOT_PERMITTED otherwise, as for a
// push); withdrawing a table it does not hold commits nothing new and
// succeeds. A refusal is a *messages.ProductError; a persistence failure is
// returned as it is and changes nothing.
func (s *State) Withdraw(ctx context.Context, pusher Pusher, kind string) error {
	if kindNamed(kind) == nil {
		return messages.NewProductError(messages.ErrorPluginStateNotPermitted, "no table kind "+kind+" exists to withdraw",
			map[string]any{"kind": kind, "needs": "push:" + kind})
	}
	if w := permitted(&pusher, kind); w != nil {
		return messages.NewProductError(w.Code, w.Message, map[string]any(w.Params))
	}
	return s.clearOp(ctx, pusher.ID, kind)
}
