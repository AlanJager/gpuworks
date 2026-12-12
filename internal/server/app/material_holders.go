//go:build linux && dqlite

package app

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"sync"
	"time"

	"gpuworks.ai/gpuworks/internal/server/memberdata"
	"gpuworks.ai/gpuworks/internal/server/messages"
	"gpuworks.ai/gpuworks/internal/server/store"
)

// The four routes that read this member's bytes (GET and HEAD of a canonical
// copy, the batch read and the package archive) answer through one decision
// (ADR 0148 decision 1): who may read, and which digests this member serves
// at all. The answer never says what this member holds: a caller that may
// not read and a digest no servable class covers get the same 403, and only
// a servable digest this member lacks is a 404.

// materialHolderInFlight is the most requests one admitted key has on the
// holder routes at once; a batch read counts as one.
const materialHolderInFlight = 4

// materialHolderRetryAfter is what a caller over that limit is told to wait.
const materialHolderRetryAfter = time.Second

// materialHolders is this member's state for the holder routes. Its zero
// value serves nothing: every read is refused as undecided until the first
// successful derivation of the wanted set and the first cleanup after it.
type materialHolders struct {
	mu sync.Mutex
	// ready says the first derivation and cleanup have run.
	ready bool
	// wanted are the keys of the last derived wanted set: single files by
	// digest, packages by package digest.
	wanted map[string]bool
	// members are the key fingerprints of the database members this member
	// last observed.
	members map[string]bool
	// inFlight counts each admitted key's requests under way.
	inFlight map[string]int
	// manifests caches, by manifest digest, the digests a published
	// manifest lists; a manifest's bytes never change under its digest.
	manifests map[string]materialManifestDigests
	// published are the published manifests the last cleanup read, of
	// members that are not revoked, and their non-secret trust-root
	// entries; secrets are the master key and member identity digests those
	// manifests list. A request classifies against these and reads no
	// publication itself (ADR 0148 decision 1).
	published, secrets map[string]bool
	// transit are the manifests this member received by push, by the
	// sender's key, with their non-secret trust-root entries
	// (material_holders_push.go).
	transit map[string]materialTransit
	// held are the copies this member holds for a majority write, another
	// member's or its own, by digest; they are served for a grace.
	held map[string]materialHold
	// kept are the digests this process wrote or took for such a write
	// that its cleanup has not removed: data candidates, with their grace
	// (material_sweep_copies.go).
	kept map[string]bool
	// interval is one full sync interval, how long a transit stays past
	// its last push; zero is materialFullSyncInterval's default.
	interval time.Duration
}

// rememberWanted takes wanted as the set the routes serve data-class files
// from, after a derivation that succeeded.
func (h *materialHolders) rememberWanted(wanted materialWanted) {
	keys := make(map[string]bool, len(wanted.Items))
	for _, item := range wanted.Items {
		keys[item.Key] = true
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	h.wanted = keys
}

// open lets the routes serve bytes: the first derivation and the first
// cleanup after it have run.
func (h *materialHolders) open() {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.ready = true
}

// opened answers whether the routes serve bytes.
func (h *materialHolders) opened() bool {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.ready
}

// observeMembers records the database members this member last read.
func (h *materialHolders) observeMembers(members []store.ClusterTransportMember) {
	keys := make(map[string]bool, len(members))
	for _, member := range members {
		keys[member.KeyFingerprint] = true
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	h.members = keys
}

// materialReadRefusal is why the holder routes did not serve a read.
type materialReadRefusal struct {
	status int
	// undecided says no verdict was reached (not ready, the database gave
	// no answer): the caller takes this member as unavailable.
	undecided bool
	reason    string
}

var (
	errMaterialReadForbidden = &materialReadRefusal{status: http.StatusForbidden, reason: "material read forbidden"}
	errMaterialReadBusy      = &materialReadRefusal{status: http.StatusTooManyRequests, reason: "too many material reads"}
	errMaterialReadNotReady  = &materialReadRefusal{status: http.StatusServiceUnavailable, undecided: true, reason: "material reads are not open yet"}
	errMaterialReadNoAnswer  = &materialReadRefusal{status: http.StatusServiceUnavailable, undecided: true, reason: "material read authorization unavailable"}
)

func (r *materialReadRefusal) Error() string { return r.reason }

// write answers the refusal.
func (r *materialReadRefusal) write(w http.ResponseWriter) {
	switch {
	case r.status == http.StatusForbidden:
		w.Header().Set(materialManifestRefusalHeader, messages.ErrorMaterialReadForbidden)
	case r.status == http.StatusTooManyRequests:
		w.Header().Set("Retry-After", strconv.Itoa(int(materialHolderRetryAfter/time.Second)))
	case r.undecided:
		w.Header().Set(materialRefusalHeader, materialRefusalInterrupted)
	}
	http.Error(w, r.reason, r.status)
}

// materialReaderSource reads a caller's admission: *store.Store.
type materialReaderSource interface {
	ClusterMaterialReaderForVerifiedKey(ctx context.Context, clusterID, keyFingerprint string) (store.ClusterMaterialReader, error)
	AdmittedMaterialManifests(ctx context.Context, clusterID string) ([]store.MaterialManifestRecord, error)
}

// admit decides whether the caller of r may read at all and counts its
// request; release ends it, and key is the caller's key fingerprint. The caller has a certificate of this cluster
// for a key with an admission that is not revoked, for the address the
// admission names; one that is not a database member reads only within its
// invitation's lifetime after its admission.
func (h *materialHolders) admit(r *http.Request, bundle *enrollmentBundle, st materialReaderSource, now time.Time) (key string, release func(), refusal *materialReadRefusal) {
	h.mu.Lock()
	ready := h.ready
	h.mu.Unlock()
	if !ready {
		return "", nil, errMaterialReadNotReady
	}
	leaf := r.TLS.PeerCertificates[0]
	key, err := bundle.trust.VerifyMember(leaf, now)
	if err != nil {
		return "", nil, errMaterialReadForbidden
	}
	reader, err := st.ClusterMaterialReaderForVerifiedKey(r.Context(), bundle.info.ClusterID, key)
	if errors.Is(err, store.ErrClusterAdmissionRejected) {
		return "", nil, errMaterialReadForbidden
	}
	if err != nil {
		return "", nil, errMaterialReadNoAnswer
	}
	host, _, err := net.SplitHostPort(reader.Admission.Address)
	if err != nil || leaf.VerifyHostname(host) != nil {
		return "", nil, errMaterialReadForbidden
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	if !h.members[key] && now.After(reader.Admission.AdmittedAt.Add(reader.JoinWindow)) {
		return "", nil, errMaterialReadForbidden
	}
	if h.inFlight[key] >= materialHolderInFlight {
		return "", nil, errMaterialReadBusy
	}
	if h.inFlight == nil {
		h.inFlight = map[string]int{}
	}
	h.inFlight[key]++
	return key, func() {
		h.mu.Lock()
		defer h.mu.Unlock()
		if h.inFlight[key]--; h.inFlight[key] <= 0 {
			delete(h.inFlight, key)
		}
	}, nil
}

// servable answers whether this member serves every one of digests to the
// admitted caller whose key is caller, from what it holds in memory alone
// (ADR 0148 decision 1). The master key and member identity digests the
// published manifests and the transits list are forbidden first, whatever
// else names them. Served to any admitted caller: a key of the last derived
// wanted set, a copy this process wrote for a majority write still in its
// grace, and a published manifest of a member that is not revoked with its
// ssh-host-keys and agent-override entries, as the last cleanup read them.
// Served only to the member that pushed them: a manifest in transit with
// its non-secret trust-root entries, and a copy received for a majority
// write still in its grace. Everything else is forbidden.
func (h *materialHolders) servable(caller string, digests []string) *materialReadRefusal {
	h.mu.Lock()
	defer h.mu.Unlock()
	now := time.Now()
	for _, digest := range digests {
		if !validMaterialDigest(digest) || h.secretLocked(digest, now) {
			return errMaterialReadForbidden
		}
		if !h.wanted[digest] && !h.heldForLocked(caller, digest, now) && !h.published[digest] && !h.transitFromLocked(caller, digest, now) {
			return errMaterialReadForbidden
		}
	}
	return nil
}

// secretLocked answers whether digest is the master key or a member
// identity listed by a published manifest the last cleanup read or by a
// manifest in transit.
func (h *materialHolders) secretLocked(digest string, now time.Time) bool {
	if h.secrets[digest] {
		return true
	}
	for sender, transit := range h.transit {
		if h.transitEndedLocked(sender, transit, now) {
			continue
		}
		if transit.secrets[digest] {
			return true
		}
	}
	return false
}

// materialManifestDigests are the digests a manifest lists, by what a
// holder does with them: entries are its non-secret trust-root entries,
// secrets its master key and member identity.
type materialManifestDigests struct {
	entries, secrets []string
}

// rememberPublished takes the publications the cleanup just read, and what
// they list, as the ones the routes serve from.
func (h *materialHolders) rememberPublished(published, secrets map[string]bool) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.published, h.secrets = published, secrets
}

// manifestEntries answers the digests the published manifest pointer names
// lists, read from this member's copy of it; none when this member holds no
// valid copy.
func (h *materialHolders) manifestEntries(clusterID, replicas string, pointer store.MaterialManifestRecord) materialManifestDigests {
	if !validMaterialDigest(pointer.Digest) || pointer.Bytes <= 0 || pointer.Bytes > maxMaterialManifestBytes {
		return materialManifestDigests{}
	}
	h.mu.Lock()
	listed, cached := h.manifests[pointer.Digest]
	h.mu.Unlock()
	if cached {
		return listed
	}
	raw, err := os.ReadFile(filepath.Join(replicas, pointer.Digest[:2], pointer.Digest))
	if err != nil || int64(len(raw)) != pointer.Bytes {
		return materialManifestDigests{}
	}
	if sum := sha256.Sum256(raw); hex.EncodeToString(sum[:]) != pointer.Digest {
		return materialManifestDigests{}
	}
	manifest, err := parseMaterialManifest(raw, store.ClusterIdentity{ClusterID: clusterID}, uint64(pointer.SourceMemberID), pointer.SourceKey)
	if errors.Is(err, errMaterialManifestVersion) {
		manifest, err = earlierMaterialManifest(raw, clusterID, uint64(pointer.SourceMemberID), pointer.SourceKey)
	}
	if err != nil {
		return materialManifestDigests{}
	}
	listed = manifestDigestsOf(manifest)
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.manifests == nil {
		h.manifests = map[string]materialManifestDigests{}
	}
	h.manifests[pointer.Digest] = listed
	return listed
}

// manifestDigestsOf sorts the digests manifest lists.
func manifestDigestsOf(manifest materialManifest) materialManifestDigests {
	var listed materialManifestDigests
	for _, file := range manifest.Files {
		tier, _ := memberdata.TierOf(file.Class)
		switch {
		case tier != memberdata.TierTrustRoot || !validMaterialDigest(file.SHA256):
		case memberdata.Secret(file.Class):
			listed.secrets = append(listed.secrets, file.SHA256)
		default:
			listed.entries = append(listed.entries, file.SHA256)
		}
	}
	return listed
}

// authorizeMaterialRead admits a request on a holder route: its shape, then
// its caller. next checks the digests it reads with materialReadServable
// before it opens any file.
func authorizeMaterialRead(bundle *enrollmentBundle, st materialReaderSource, receiver *materialReceiver, emptyBody bool, next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if !materialMemberRequestShape(w, r, emptyBody) {
			return
		}
		key, release, refusal := receiver.holders.admit(r, bundle, st, time.Now().UTC())
		if refusal != nil {
			refusal.write(w)
			return
		}
		defer release()
		if r.Context().Err() != nil {
			return
		}
		next(w, r.WithContext(context.WithValue(r.Context(), materialReadCaller{}, key)))
	}
}

// materialReadCaller keys the admitted caller's key fingerprint in a
// holder route's request context.
type materialReadCaller struct{}

// materialReadServable answers whether this member serves every one of
// digests, and answers the request itself when not.
func materialReadServable(w http.ResponseWriter, r *http.Request, receiver *materialReceiver, digests []string) bool {
	caller, _ := r.Context().Value(materialReadCaller{}).(string)
	refusal := errMaterialReadForbidden
	if caller != "" {
		refusal = receiver.holders.servable(caller, digests)
	}
	if refusal != nil {
		refusal.write(w)
		return false
	}
	return true
}
