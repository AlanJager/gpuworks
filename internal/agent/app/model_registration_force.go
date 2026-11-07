package app

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"time"

	"gpuworks.ai/gpuworks/internal/agent/modelscan"
	"gpuworks.ai/gpuworks/internal/proto"
	"gpuworks.ai/gpuworks/pkg/model/modelmetadata"
)

// The optional RPC branch collects checks without changing the legacy strict
// RPC or ValidateModelDir used by downloads, copies and peer transfers.
func (n *NodeRuntime) checkForcedModelRegistration(ctx context.Context, p registerPathParams) (any, error) {
	out := struct {
		registerPathResult
		Check proto.ModelRegistrationCheck `json:"check"`
	}{}
	out.Path = filepath.Clean(p.Path)
	var warnings []string
	check := func() error {
		if err := ctx.Err(); err != nil {
			return err
		}
		if out.Path == "." || p.Path == "" {
			return fmt.Errorf("path is required")
		}
		info, err := os.Stat(out.Path)
		if err != nil {
			return err
		}
		if !info.IsDir() {
			return fmt.Errorf("path is not a directory: %s", out.Path)
		}
		var report modelmetadata.Report
		if p.StorageID != 0 {
			root, _, mountErr := n.readyMount(p.StorageID)
			if mountErr != nil {
				return mountErr
			}
			report, err = modelscan.ParseMetadataWithin(ctx, root, out.Path)
		} else {
			report, err = modelscan.ParseMetadata(ctx, out.Path)
		}
		out.Metadata = &report
		if err != nil {
			if isModelRegistrationExecutionError(err) {
				return err
			}
			warnings = append(warnings, err.Error())
		}
		if report.AccessFailure != "" {
			return errors.New(report.AccessFailure)
		}
		if err := report.ValidateSingleEntry(); err != nil {
			warnings = append(warnings, err.Error())
		} else {
			for _, issue := range report.Issues {
				detail := issue.Detail
				if detail == "" {
					detail = strings.ReplaceAll(issue.Code, "_", " ")
				}
				if issue.Path != "" && issue.Path != "." {
					detail = issue.Path + ": " + detail
				}
				if detail != "" {
					warnings = append(warnings, detail)
				}
			}
		}
		out.SizeBytes, err = modelscan.ValidateModelDir(out.Path)
		if err != nil {
			if isModelRegistrationExecutionError(err) {
				return err
			}
			warnings = append(warnings, err.Error())
			out.SizeBytes, err = registrationDirectoryBytes(ctx, out.Path)
			if err != nil {
				return err
			}
		}
		out.Revision = modelscan.HuggingFaceCommit(out.Path)
		return ctx.Err()
	}
	var err error
	if p.StorageID != 0 {
		err = n.storageDo(p.StorageID, "parse_metadata", 50*time.Second+n.storageTimeouts().scanGrace, check)
	} else {
		err = check()
	}
	if err != nil {
		// A storage watchdog can return while check still runs. Never read its
		// captured result after a failure, and never turn this into a legacy
		// unclassified RPC error that a forced caller may choose to ignore.
		return struct {
			Check proto.ModelRegistrationCheck `json:"check"`
		}{proto.ModelRegistrationCheck{Failure: err.Error()}}, nil
	}
	out.Check.Warning = strings.Join(warnings, "\n")
	return out, nil
}

func isModelRegistrationExecutionError(err error) bool {
	if errors.Is(err, modelmetadata.ErrReadLimit) {
		return false
	}
	var pathError *fs.PathError
	return errors.As(err, &pathError) || modelmetadata.IsAccessFailure(err) || errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded)
}

// Measure an unfinished/empty directory without relaxing the shared strict
// completion check. File-operation failures still abort registration.
func registrationDirectoryBytes(ctx context.Context, dir string) (int64, error) {
	resolved, err := filepath.EvalSymlinks(dir)
	if err != nil {
		return 0, err
	}
	var total int64
	err = filepath.WalkDir(resolved, func(path string, entry os.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		if err := ctx.Err(); err != nil {
			return err
		}
		if entry.IsDir() {
			return nil
		}
		info, err := entry.Info()
		if err != nil {
			return err
		}
		total += info.Size()
		return nil
	})
	return total, err
}
