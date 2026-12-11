//go:build linux && dqlite

package app

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path"
	"strings"
	"time"

	"gpuworks.ai/gpuworks/internal/server/benchexec"
	"gpuworks.ai/gpuworks/internal/server/materialsync"
	"gpuworks.ai/gpuworks/internal/server/memberdata"
	"gpuworks.ai/gpuworks/internal/server/store"
)

// After a successful derivation a member removes the data-class files no row
// names any longer (ADR 0148 decision 4). Only final, content-named files are
// candidates: an offline image blob <sha256>.tar, a model logo
// <sha256>.<ext>, a published benchmark detail. Stages, temporaries, files a
// row names however wrong the row is, uploaded tokenizers and catalog
// packages are never removed here.

// materialSweepClasses are the classes whose consumer files the sweep looks
// at, each with the rule that says a name is a final, content-named file.
var materialSweepClasses = []struct {
	class MaterialClass
	final func(name string) bool
}{
	{MaterialOfflineImage, func(name string) bool {
		digest, ok := strings.CutSuffix(name, ".tar")
		return ok && validMaterialDigest(digest)
	}},
	{MaterialModelLogo, func(name string) bool {
		_, ok := store.ModelLogoDigest(name)
		return ok
	}},
	{MaterialBenchmarkDetail, benchexec.IsPublishedDetailName},
}

// materialSweepCandidates lists the final files under the swept classes'
// directories that wanted neither wants nor names, by path relative to the
// data directory.
func materialSweepCandidates(data *os.Root, wanted materialWanted) ([]materialsync.Candidate, error) {
	keep := make(map[string]bool, len(wanted.Items)+len(wanted.Named))
	for _, item := range wanted.Items {
		keep[item.Path] = true
	}
	for _, name := range wanted.Named {
		keep[name] = true
	}
	var candidates []materialsync.Candidate
	for _, swept := range materialSweepClasses {
		dir, ok := memberdata.ClassDir(swept.class)
		if !ok {
			return nil, fmt.Errorf("material class %s has no directory to sweep", swept.class)
		}
		entries, err := fsReadDir(data, dir)
		if errors.Is(err, os.ErrNotExist) {
			continue
		}
		if err != nil {
			return nil, err
		}
		for _, entry := range entries {
			name := path.Join(dir, entry.Name())
			if !entry.Type().IsRegular() || !swept.final(entry.Name()) || keep[name] {
				continue
			}
			// The class's own registered path must cover it: a tokenizer
			// lives in the detail directory but is another class.
			if p, ok := memberdata.Lookup(name); !ok || p.Kind != memberdata.KindMaterial || p.Class != swept.class {
				continue
			}
			info, err := entry.Info()
			if errors.Is(err, os.ErrNotExist) {
				continue
			}
			if err != nil {
				return nil, err
			}
			candidates = append(candidates, materialsync.Candidate{Path: name, ModTime: info.ModTime(), Data: true})
		}
	}
	return candidates, nil
}

// fsReadDir reads one directory below root.
func fsReadDir(root *os.Root, dir string) ([]os.DirEntry, error) {
	f, err := root.Open(dir)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	return f.ReadDir(-1)
}

// sweepMaterials removes the candidates the sweep decides on, after checking
// each against a fresh derivation: a path a row names by then stays, and a
// fresh derivation that fails removes nothing. It answers the paths removed.
func (c *materialCompletion) sweepMaterials(ctx context.Context, st *store.Store, dataDir string, wanted materialWanted, now time.Time) ([]string, error) {
	data, err := os.OpenRoot(dataDir)
	if err != nil {
		return nil, err
	}
	defer data.Close()
	candidates, err := materialSweepCandidates(data, wanted)
	if err != nil {
		return nil, err
	}
	decided := c.sweep.Decide(now, c.fullInterval(), candidates)
	if len(decided) == 0 {
		return nil, nil
	}
	var fresh materialWanted
	if err := st.WithMaterialReadTx(ctx, func(tx *store.MaterialReadTx) error {
		var err error
		fresh, err = materialWantedAt(ctx, tx)
		return err
	}); err != nil {
		return nil, fmt.Errorf("check removals against the rows: %w", err)
	}
	named := make(map[string]bool, len(fresh.Items)+len(fresh.Named))
	for _, item := range fresh.Items {
		named[item.Path] = true
	}
	for _, name := range fresh.Named {
		named[name] = true
	}
	var removed []string
	var errs []error
	for _, name := range decided {
		if named[name] {
			continue
		}
		if err := data.Remove(name); err != nil && !errors.Is(err, os.ErrNotExist) {
			errs = append(errs, err)
			continue
		}
		removed = append(removed, name)
	}
	c.sweep.Removed(removed)
	return removed, errors.Join(errs...)
}
