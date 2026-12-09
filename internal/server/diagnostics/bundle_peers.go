package diagnostics

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
)

// On a control-plane cluster each member keeps the collections it made
// (ADR 0120 decision 3, docs/adr/0120-member-local-data-in-a-cluster.md):
// they are not copied to the others. The list asks every member for its own
// and names, with each collection, the member that keeps it; a member that
// does not answer is named apart, so a list never passes off what it could
// not read as nothing. A download is streamed from the member that keeps
// the collection.

// BundlePeers reaches the collections the other members of a control-plane
// cluster keep. app wires it over the member route; a single server has
// none.
type BundlePeers interface {
	// Members are the cluster's members as this one knows them, itself
	// included (Self), or an error when the membership is not known.
	Members(ctx context.Context) ([]ClusterMember, error)
	// AskBundles asks member what AnswerBundles answers there to question.
	AskBundles(ctx context.Context, member ClusterMember, question []byte) ([]byte, error)
	// OpenBundle streams the archive of member's ready collection id; size
	// is its length, -1 when the member did not say. ErrBundleNotFound: the
	// member answered that it keeps no such collection ready.
	OpenBundle(ctx context.Context, member ClusterMember, id string) (body io.ReadCloser, size int64, err error)
}

// SetBundlePeers makes the list and the downloads cover the collections the
// other members keep.
func (m *Manager) SetBundlePeers(p BundlePeers) { m.peers = p }

// memberBundleAsk bounds each member's answer to a list: a member that is
// down costs the list this long, not the client's whole request.
var memberBundleAsk = 3 * time.Second

// MemberName is how a list names a member: its database address, the name
// the cluster's status and console give it.
func MemberName(member ClusterMember) string {
	if member.Address != "" {
		return member.Address
	}
	return "member-" + strconv.FormatUint(member.ID, 10)
}

// KeptBundle is a collection and the member that keeps it.
type KeptBundle struct {
	Bundle
	// Member names the member that keeps it (MemberName); empty on a single
	// server.
	Member string
	// ItemsOmitted says the member left the collection's items out of its
	// answer to fit the member route's bound; the collection itself is
	// whole. Only another member's collection in a list can be so.
	ItemsOmitted bool
	// member is the member that keeps it, for a download.
	member ClusterMember
	local  bool
}

// Local says this member keeps the collection.
func (k KeptBundle) Local() bool { return k.local }

// BundleListing is every member's collections, newest first, and the
// members that did not answer.
type BundleListing struct {
	Bundles []KeptBundle
	// Unavailable names the members that gave no answer (MemberName),
	// sorted; their collections are not in Bundles.
	Unavailable []string
}

// ErrBundleNotFound: no member that answered keeps the collection.
var ErrBundleNotFound = errors.New("no such diagnostics collection")

// BundleMemberUnavailableError is a collection that no member that answered
// keeps, or that the member keeping it could not stream: it may be kept on
// Members, which gave no answer.
type BundleMemberUnavailableError struct {
	Members []string
	Err     error
}

func (e *BundleMemberUnavailableError) Error() string {
	return fmt.Sprintf("member %s did not answer: %v", strings.Join(e.Members, ", "), e.Err)
}
func (e *BundleMemberUnavailableError) Unwrap() error { return e.Err }

// ListBundles lists every member's collections. Without peers, or when the
// membership is not known, it lists this member's alone, unnamed.
func (m *Manager) ListBundles(ctx context.Context) BundleListing {
	own := m.Bundles()
	members, self, err := m.bundleMembers(ctx)
	out := BundleListing{Bundles: make([]KeptBundle, 0, len(own))}
	for _, b := range own {
		out.Bundles = append(out.Bundles, KeptBundle{Bundle: b, Member: self.name(), member: self.ClusterMember, local: true})
	}
	if err != nil || len(members) == 0 {
		return out
	}
	answers := m.askMembers(ctx, members, memberBundleQuestion{})
	for _, a := range answers {
		if a.err != nil {
			out.Unavailable = append(out.Unavailable, MemberName(a.member))
			continue
		}
		for _, b := range a.answer.Bundles {
			out.Bundles = append(out.Bundles, KeptBundle{Bundle: b, Member: MemberName(a.member), ItemsOmitted: a.answer.omitted[b.ID], member: a.member})
		}
	}
	sort.SliceStable(out.Bundles, func(i, j int) bool { return out.Bundles[i].CreatedAt.After(out.Bundles[j].CreatedAt) })
	sort.Strings(out.Unavailable)
	return out
}

// LocateBundle finds the collection id: here, or on the member that keeps
// it. One that no answering member keeps is ErrBundleNotFound when every
// member answered, and a *BundleMemberUnavailableError naming those that
// did not otherwise.
func (m *Manager) LocateBundle(ctx context.Context, id string) (KeptBundle, error) {
	if !validID(id) {
		return KeptBundle{}, ErrBundleNotFound
	}
	members, self, err := m.bundleMembers(ctx)
	if b, ok := m.Bundle(id); ok {
		return KeptBundle{Bundle: b, Member: self.name(), member: self.ClusterMember, local: true}, nil
	}
	if err != nil || len(members) == 0 {
		return KeptBundle{}, ErrBundleNotFound
	}
	var silent []string
	var cause error
	for _, a := range m.askMembers(ctx, members, memberBundleQuestion{Bundle: id}) {
		if a.err != nil {
			silent, cause = append(silent, MemberName(a.member)), a.err
			continue
		}
		for _, b := range a.answer.Bundles {
			if b.ID == id {
				return KeptBundle{Bundle: b, Member: MemberName(a.member), ItemsOmitted: a.answer.omitted[b.ID], member: a.member}, nil
			}
		}
	}
	if len(silent) > 0 {
		sort.Strings(silent)
		return KeptBundle{}, &BundleMemberUnavailableError{Members: silent, Err: cause}
	}
	return KeptBundle{}, ErrBundleNotFound
}

// OpenKeptBundle streams the archive of a ready collection another member
// keeps (LocateBundle). One the member no longer keeps is ErrBundleNotFound;
// a member that cannot stream it is a *BundleMemberUnavailableError naming
// it.
func (m *Manager) OpenKeptBundle(ctx context.Context, kept KeptBundle) (io.ReadCloser, int64, error) {
	if kept.local || m.peers == nil {
		return nil, 0, errors.New("the collection is not kept on another member")
	}
	body, size, err := m.peers.OpenBundle(ctx, kept.member, kept.ID)
	if errors.Is(err, ErrBundleNotFound) {
		return nil, 0, ErrBundleNotFound
	}
	if err != nil {
		return nil, 0, &BundleMemberUnavailableError{Members: []string{kept.Member}, Err: err}
	}
	return body, size, nil
}

// selfMember is this member as a list names it; the zero value is a single
// server's, unnamed.
type selfMember struct {
	ClusterMember
	known bool
}

func (s selfMember) name() string {
	if !s.known {
		return ""
	}
	return MemberName(s.ClusterMember)
}

// bundleMembers are the other members to ask, and this one.
func (m *Manager) bundleMembers(ctx context.Context) ([]ClusterMember, selfMember, error) {
	if m.peers == nil {
		return nil, selfMember{}, nil
	}
	all, err := m.peers.Members(ctx)
	if err != nil {
		m.log.Warn("diagnostics collections: the cluster membership is not known; listing this member's alone", "err", err)
		return nil, selfMember{}, err
	}
	var self selfMember
	others := make([]ClusterMember, 0, len(all))
	for _, member := range all {
		if member.Self {
			self = selfMember{ClusterMember: member, known: true}
			continue
		}
		others = append(others, member)
	}
	return others, self, nil
}

type memberBundleAnswer struct {
	member ClusterMember
	answer memberBundles
	err    error
}

// askMembers asks every member at once, each within memberBundleAsk, and
// answers in the members' order.
func (m *Manager) askMembers(ctx context.Context, members []ClusterMember, q memberBundleQuestion) []memberBundleAnswer {
	question, err := json.Marshal(q)
	out := make([]memberBundleAnswer, len(members))
	var wg sync.WaitGroup
	for i, member := range members {
		out[i].member = member
		if err != nil {
			out[i].err = err
			continue
		}
		wg.Add(1)
		go func() {
			defer wg.Done()
			askCtx, cancel := context.WithTimeout(ctx, memberBundleAsk)
			defer cancel()
			raw, err := m.peers.AskBundles(askCtx, member, question)
			if err == nil {
				out[i].answer, err = decodeMemberBundles(raw)
			}
			out[i].err = err
		}()
	}
	wg.Wait()
	return out
}

// memberBundleQuestion is what one member asks another: every collection it
// keeps, or the one named Bundle.
type memberBundleQuestion struct {
	Bundle string `json:"bundle,omitempty"`
}

// memberBundleWire is a member's answer: the collections it keeps, newest
// first, and the ids of those whose items it left out to fit the bound.
type memberBundleWire struct {
	Bundles      []Bundle `json:"bundles"`
	ItemsOmitted []string `json:"items_omitted,omitempty"`
}

type memberBundles struct {
	Bundles []Bundle
	omitted map[string]bool
}

func decodeMemberBundles(raw []byte) (memberBundles, error) {
	var wire memberBundleWire
	if err := json.Unmarshal(raw, &wire); err != nil {
		return memberBundles{}, fmt.Errorf("the member's list of collections is not readable: %w", err)
	}
	out := memberBundles{Bundles: wire.Bundles, omitted: map[string]bool{}}
	for _, id := range wire.ItemsOmitted {
		out.omitted[id] = true
	}
	return out, nil
}

// memberEvidenceKept is how much of an item's evidence an answer keeps when
// the whole does not fit.
const memberEvidenceKept = 256

// AnswerBundles answers another member's question (AskBundles) with the
// collections this member keeps, in at most limit bytes. What does not fit
// is cut in steps, the collections themselves never: first each item's
// evidence to its start, then the items of the oldest collections, which
// the answer names. An answer that still does not fit is an error, and the
// asking member names this one as not answering.
func (m *Manager) AnswerBundles(question []byte, limit int) ([]byte, error) {
	var q memberBundleQuestion
	if err := json.Unmarshal(question, &q); err != nil {
		return nil, fmt.Errorf("the question about collections is not readable: %w", err)
	}
	wire := memberBundleWire{Bundles: []Bundle{}}
	if q.Bundle != "" {
		if b, ok := m.Bundle(q.Bundle); ok {
			wire.Bundles = append(wire.Bundles, b)
		}
	} else {
		wire.Bundles = m.Bundles()
	}
	raw, err := json.Marshal(wire)
	if err != nil || len(raw) <= limit {
		return raw, err
	}
	for i := range wire.Bundles {
		items := make([]BundleItem, len(wire.Bundles[i].Items))
		for j, it := range wire.Bundles[i].Items {
			if len(it.Evidence) > memberEvidenceKept {
				it.Evidence = strings.ToValidUTF8(it.Evidence[:memberEvidenceKept], "") + "…"
			}
			items[j] = it
		}
		wire.Bundles[i].Items = items
	}
	for i := len(wire.Bundles); ; i-- {
		raw, err = json.Marshal(wire)
		if err != nil || len(raw) <= limit {
			return raw, err
		}
		if i == 0 {
			return nil, fmt.Errorf("the list of collections is larger than %d bytes", limit)
		}
		wire.Bundles[i-1].Items = []BundleItem{}
		wire.ItemsOmitted = append(wire.ItemsOmitted, wire.Bundles[i-1].ID)
	}
}
