package cli

import (
	"context"
	"encoding/hex"
	"errors"
	"flag"
	"fmt"
	"io"
	"log/slog"
	"os"
	"time"

	"gpuworks.ai/gpuworks/internal/server/extpkg/compat"
	"gpuworks.ai/gpuworks/internal/server/messages"
	"gpuworks.ai/gpuworks/internal/server/store"
	"gpuworks.ai/gpuworks/pkg/extapi"
)

const auditUsage = `  gpuworks audit verify [--data DIR] [--db PATH]
      recheck the audit events' hash chain and print its head`

// errAuditChainBroken is what audit verify ends with when the chain breaks:
// the finding is printed, and the exit code is not 0.
var errAuditChainBroken = errors.New("audit chain broken")

// runAudit runs the audit command for Run and answers its exit status. A
// broken chain is not logged again: audit verify has already printed where
// it breaks.
func (o Options) runAudit(log *slog.Logger, args []string) int {
	err := o.auditCommand(args, os.Stdout)
	switch {
	case err == nil || errors.Is(err, flag.ErrHelp):
		return 0
	case !errors.Is(err, errAuditChainBroken):
		o.logFailure(log, "audit verify failed", err)
	}
	return 1
}

// auditCommand runs `gpuworks audit <verb>`.
func (o Options) auditCommand(args []string, out io.Writer) error {
	if len(args) == 0 || args[0] != "verify" {
		fmt.Fprintln(out, "usage:\n"+auditUsage)
		return flag.ErrHelp
	}
	return o.auditVerify(args[1:], out)
}

// auditVerify rechecks the audit events' chain (ADR 0104 decision 10), read
// only. A SQLite database is opened read-only, with the server running or
// stopped; a replicated one as the other maintenance commands open it, only
// while the server is stopped. A database written by a release whose audit
// marker is newer than this build's is refused with PLUGIN_STATE_TOO_NEW.
// It prints how many rows it rechecked, the chain head's id and hash (to
// keep outside the database), and when the oldest remaining row and the
// latest trim anchor were appended; a break prints AUDIT_CHAIN_BROKEN and
// the id of the first row that does not link.
func (o Options) auditVerify(args []string, out io.Writer) error {
	fs := flag.NewFlagSet("audit verify", flag.ContinueOnError)
	fs.SetOutput(out)
	var dataDir, dbPath string
	fs.StringVar(&dataDir, "data", "", "data directory (default: data_dir of server.yaml next to the binary, then of the default installation, then ./data)")
	fs.StringVar(&dbPath, "db", "", "sqlite database path")
	if err := fs.Parse(args); err != nil {
		return err
	}
	backend := o.servingBackend()
	path, err := resetPasswordDatabase(dataDir, dbPath, backend.Replicated())
	if err != nil {
		return err
	}
	ctx := context.Background()
	verify := func(ctx context.Context, st *store.Store) error { return verifyAuditChain(ctx, st, out) }
	if !backend.Replicated() {
		markers, err := store.ReadPluginMarkers(path)
		if err != nil {
			return err
		}
		if err := checkAuditMarker(markers); err != nil {
			return err
		}
		st, err := store.OpenAuditReader(path)
		if err != nil {
			return err
		}
		defer st.Close()
		return verify(ctx, st)
	}
	policy, err := maintenanceDatabasePolicy(path)
	if err != nil {
		return err
	}
	opts := o.maintenanceOptions(policy)
	if opts.Release, err = lockReplicatedDatabase(path, opts.Backend, false); err != nil {
		return err
	}
	markers, err := store.ReadPluginMarkersWith(ctx, path, opts)
	if err != nil {
		return err
	}
	if err := checkAuditMarker(markers); err != nil {
		return err
	}
	if opts.Release, err = lockReplicatedDatabase(path, opts.Backend, false); err != nil {
		return err
	}
	return store.VerifyAuditChainWith(ctx, path, opts, verify)
}

// checkAuditMarker refuses a database whose audit marker is newer than this
// build reads: its chain may be hashed with an encoding this build does not
// know.
func checkAuditMarker(markers []extapi.Marker) error {
	for _, m := range markers {
		if m.Name == store.AuditMarker {
			return extapi.CheckMarkers([]extapi.Marker{m}, map[string]int{store.AuditMarker: compat.CoreMarkers()[store.AuditMarker]})
		}
	}
	return nil
}

// verifyAuditChain runs the verification to the head and prints its result.
func verifyAuditChain(ctx context.Context, st *store.Store, out io.Writer) error {
	var after *store.AuditChainLink
	var checked int64
	var last store.AuditChainCheck
	for {
		part, err := st.VerifyAuditChain(ctx, after, store.AuditVerifyMaxRows)
		if err != nil {
			return err
		}
		checked += part.Checked
		last = part
		if part.Broken != nil {
			fmt.Fprintf(out, "%s: id=%d\nchecked: %d\n", messages.ErrorAuditChainBroken, part.BrokenID, checked)
			return errAuditChainBroken
		}
		if part.Last != nil {
			after = part.Last
		}
		if part.Done {
			break
		}
	}
	fmt.Fprintf(out, "checked: %d\n", checked)
	if after != nil {
		fmt.Fprintf(out, "head: id=%d hash=%s\n", after.ID, hex.EncodeToString(after.Hash))
	} else {
		fmt.Fprintln(out, "head: none (no audit events)")
	}
	fmt.Fprintf(out, "oldest: %s\nlatest_anchor: %s\n", timeOrNone(last.OldestAt), timeOrNone(last.LatestAnchorAt))
	return nil
}

func timeOrNone(t *time.Time) string {
	if t == nil {
		return "none"
	}
	return t.UTC().Format(time.RFC3339Nano)
}
