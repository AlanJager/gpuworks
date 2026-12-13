package store

import (
	"crypto/sha256"
	"encoding/binary"
	"errors"
	"fmt"
	"strings"
	"unicode/utf8"

	"gorm.io/gorm"

	"gpuworks.ai/gpuworks/internal/server/auth"
)

// The hash chain of the audit events (ADR 0104 decision 9, which carries out
// ADR 0071 decision 19). Every row is hashed in the write transaction that
// appends it: hash = SHA-256(prev_hash ‖ enc(row)), where enc is the
// versioned canonical encoding below and prev_hash the previous row's hash.
// One chain covers the whole installation: a database has one writer
// transaction at a time (SQLite's single write connection; in a cluster the
// leader's queued writer), and the head is read in that transaction, so two
// appends never see the same head. If they ever did, the second insert would
// hit the primary key and roll back with its write.

// AuditHashVersion is the canonical encoding new rows are hashed with. A
// later version raises it together with the audit marker
// (AuditMarkerVersion), so a release that cannot compute it refuses to start
// rather than extend the chain wrongly; a row keeps the version it was
// hashed with.
const AuditHashVersion = 1

// auditZeroHash is the prev_hash of the first row.
var auditZeroHash = make([]byte, auditHashSize)

// auditEncodingV1 is the canonical encoding version 1 of row: the version
// byte, then every column but hash_version, prev_hash and hash in table
// order. An integer is 8 bytes big-endian two's complement; a text is a
// 4-byte big-endian length and the stored bytes (UTF-8, not normalized);
// anchor_hash is its 32 raw bytes; a nullable column starts with a presence
// byte (0 NULL, 1 a value), so an empty text and NULL differ. The encoding is
// a published contract (docs/reference/audit-events.md): version 1 never
// changes; a new column means a new version.
func auditEncodingV1(row *AuditEvent) []byte {
	b := make([]byte, 0, 256)
	b = append(b, 1)
	b = encInt(b, int64(row.ID))
	b = encInt(b, row.At)
	b = encInt(b, int64(row.TenantID))
	b = encText(b, row.ActorKind)
	if row.ActorUserID == nil {
		b = append(b, 0)
	} else {
		b = append(b, 1)
		b = encInt(b, int64(*row.ActorUserID))
	}
	b = encText(b, row.ActorName)
	b = encNullText(b, row.OnBehalfOf)
	b = encText(b, row.Action)
	b = encNullText(b, row.ObjectKind)
	b = encNullText(b, row.ObjectID)
	b = encNullText(b, row.ObjectName)
	b = encText(b, row.Result)
	b = encNullText(b, row.Code)
	b = encNullText(b, row.RequestID)
	b = encNullText(b, row.ClientAddr)
	b = encNullText(b, row.PeerAddr)
	b = encNullText(b, row.CredentialRef)
	if row.AnchorHash == nil {
		b = append(b, 0)
	} else {
		b = append(b, 1)
		b = append(b, row.AnchorHash...)
	}
	return b
}

func encInt(b []byte, v int64) []byte { return binary.BigEndian.AppendUint64(b, uint64(v)) }

func encText(b []byte, s string) []byte {
	b = binary.BigEndian.AppendUint32(b, uint32(len(s)))
	return append(b, s...)
}

func encNullText(b []byte, s *string) []byte {
	if s == nil {
		return append(b, 0)
	}
	return encText(append(b, 1), *s)
}

// errAuditHashVersion is a row hashed with an encoding this build does not
// know. The audit marker keeps such a database from being opened by it, so
// meeting one is a damaged row.
var errAuditHashVersion = errors.New("audit event hashed with an unknown encoding version")

// auditLinkHash is the hash of row after prev, by row's HashVersion.
func auditLinkHash(prev []byte, row *AuditEvent) ([]byte, error) {
	if row.HashVersion != 1 {
		return nil, fmt.Errorf("%w: %d", errAuditHashVersion, row.HashVersion)
	}
	h := sha256.New()
	h.Write(prev)
	h.Write(auditEncodingV1(row))
	return h.Sum(nil), nil
}

// auditChainHead is the last row of the chain: its id and hash.
type auditChainHead struct {
	ID   uint64
	Hash []byte
}

// readAuditChainHead reads the chain head in tx: the row with the highest id,
// one primary key lookup. It reads across tenants (the chain is the
// installation's), through the cross-tenant handle; an empty table has none.
func readAuditChainHead(tx *gorm.DB) (auditChainHead, bool, error) {
	var heads []auditChainHead
	if err := acrossTenants(tx).auditEvents().Select("id", "hash").Order("id DESC").Limit(1).Find(&heads).Error; err != nil {
		return auditChainHead{}, false, err
	}
	if len(heads) == 0 {
		return auditChainHead{}, false, nil
	}
	return heads[0], true, nil
}

// appendAuditEvent is the one insert of audit_events: it reads the chain head
// in tx, gives row the next id, links it to the head, hashes it and inserts it
// through the tenant handle of the row's tenant. row's text columns are cut
// to their limits first, so what is hashed is what is stored. The head is
// never cached: a rolled back transaction or a new cluster leader would leave
// a cache wrong, and reading it is one lookup by primary key.
func appendAuditEvent(tx *gorm.DB, s *Store, row *AuditEvent) error {
	if err := validAuditRow(row); err != nil {
		return err
	}
	limitAuditText(row)
	head, ok, err := readAuditChainHead(tx)
	if err != nil {
		return err
	}
	row.ID, row.PrevHash = 1, auditZeroHash
	if ok {
		row.ID, row.PrevHash = head.ID+1, head.Hash
	}
	row.HashVersion = AuditHashVersion
	if row.Hash, err = auditLinkHash(row.PrevHash, row); err != nil {
		return err
	}
	return s.InTenant(row.TenantID).mark(tx).Create(row).Error
}

// auditInsertBatch is how many rows one insert of appendAuditEvents carries:
// under SQLite's bound-parameter limit with every column of a row bound.
const auditInsertBatch = 500

// appendAuditEvents appends rows, all of one tenant, to the chain in tx in
// their order: the head is read once and each row links to the one before
// it, inserted a batch per statement, so a write that records an event per
// object (a batch delete) spends a constant number of statements on them.
func appendAuditEvents(tx *gorm.DB, s *Store, rows []*AuditEvent) error {
	if len(rows) == 0 {
		return nil
	}
	tenant := rows[0].TenantID
	for _, row := range rows {
		if err := validAuditRow(row); err != nil {
			return err
		}
		if row.TenantID != tenant {
			return fmt.Errorf("%w: one batch, several tenants", errAuditRowInvalid)
		}
		limitAuditText(row)
	}
	head, ok, err := readAuditChainHead(tx)
	if err != nil {
		return err
	}
	prevID, prevHash := uint64(0), auditZeroHash
	if ok {
		prevID, prevHash = head.ID, head.Hash
	}
	for _, row := range rows {
		row.ID, row.PrevHash, row.HashVersion = prevID+1, prevHash, AuditHashVersion
		if row.Hash, err = auditLinkHash(row.PrevHash, row); err != nil {
			return err
		}
		prevID, prevHash = row.ID, row.Hash
	}
	return s.InTenant(tenant).mark(tx).CreateInBatches(rows, auditInsertBatch).Error
}

// errAuditRowInvalid is a row appendAuditEvent refuses: a programming error
// in the caller, which fails the write rather than leave it unrecorded or
// recorded without its actor, action or tenant.
var errAuditRowInvalid = errors.New("audit event incomplete")

func validAuditRow(row *AuditEvent) error {
	switch {
	case row.TenantID == 0:
		return fmt.Errorf("%w: no tenant", errAuditRowInvalid)
	case row.Action == "":
		return fmt.Errorf("%w: no action", errAuditRowInvalid)
	case row.ActorName == "":
		return fmt.Errorf("%w: no actor", errAuditRowInvalid)
	}
	switch row.ActorKind {
	case AuditActorSession, AuditActorPlatformToken, AuditActorAPIKey, AuditActorSystem, AuditActorExtension:
	default:
		return fmt.Errorf("%w: actor kind %q", errAuditRowInvalid, row.ActorKind)
	}
	switch row.Result {
	case AuditResultOK:
		if row.Code != nil {
			return fmt.Errorf("%w: an ok event with a code", errAuditRowInvalid)
		}
	case AuditResultRefused, AuditResultFailed:
		if row.Code == nil || *row.Code == "" {
			return fmt.Errorf("%w: a %s event without a code", errAuditRowInvalid, row.Result)
		}
	default:
		return fmt.Errorf("%w: result %q", errAuditRowInvalid, row.Result)
	}
	if (row.AnchorHash != nil) != (row.Action == auditTrimAction) {
		return fmt.Errorf("%w: an anchor hash belongs to audit.trim and only to it", errAuditRowInvalid)
	}
	return nil
}

// limitAuditText makes every text column of row clean text and cuts it to
// its limit: an invalid UTF-8 sequence and every C0 control character
// (NUL included) become U+FFFD. A path parameter can carry any bytes; the
// export, a JSON document, carries only UTF-8, and the replicated database
// stores a text up to its first NUL, so the bytes hashed are the bytes
// stored and exported, and an outside verifier recomputes the hash from
// exactly what it reads.
func limitAuditText(row *AuditEvent) {
	l := auditTextLimits
	row.ActorName = cutUTF8(cleanAuditText(row.ActorName), l.actorName)
	row.Action = cutUTF8(cleanAuditText(row.Action), l.action)
	for _, c := range []struct {
		p     **string
		limit int
	}{
		{&row.OnBehalfOf, l.onBehalfOf}, {&row.ObjectKind, l.objectKind}, {&row.ObjectID, l.objectID},
		{&row.ObjectName, l.objectName}, {&row.Code, l.code}, {&row.RequestID, l.requestID},
		{&row.ClientAddr, l.addr}, {&row.PeerAddr, l.addr}, {&row.CredentialRef, l.credential},
	} {
		if *c.p != nil {
			if v := cutUTF8(cleanAuditText(**c.p), c.limit); v != **c.p {
				*c.p = &v
			}
		}
	}
}

// cleanAuditText is s as valid UTF-8 without C0 control characters, each
// invalid sequence and control character replaced by U+FFFD.
func cleanAuditText(s string) string {
	clean := utf8.ValidString(s)
	for i := 0; clean && i < len(s); i++ {
		clean = s[i] >= 0x20 && s[i] != 0x7f
	}
	if clean {
		return s
	}
	return strings.Map(func(r rune) rune {
		if r < 0x20 || r == 0x7f {
			return utf8.RuneError
		}
		return r
	}, strings.ToValidUTF8(s, "\uFFFD"))
}

// cutUTF8 is s cut to at most n bytes, at a rune boundary.
func cutUTF8(s string, n int) string {
	if len(s) <= n {
		return s
	}
	for n > 0 && !utf8.RuneStart(s[n]) {
		n--
	}
	return s[:n]
}

// auditTrimAction names the trim's anchor rows (auth.AuditTrim).
const auditTrimAction = auth.AuditTrim
