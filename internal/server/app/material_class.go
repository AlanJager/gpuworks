package app

import (
	"path"
	"slices"
	"strings"

	"gpuworks.ai/gpuworks/internal/server/memberdata"
)

// MaterialClass identifies a source of durable application bytes. A consumer
// must account for every class, including classes with no current references.
// The classes are defined once, with the data directory paths they are read
// from, in internal/server/memberdata; the registry is untagged so the backup
// coverage guard runs in every build.
type MaterialClass = memberdata.Class

const (
	MaterialMasterSecret    = memberdata.ClassMasterSecret
	MaterialMemberIdentity  = memberdata.ClassMemberIdentity
	MaterialCatalogPackage  = memberdata.ClassCatalogPackage
	MaterialRuntimeAsset    = memberdata.ClassRuntimeAsset
	MaterialOfflineImage    = memberdata.ClassOfflineImage
	MaterialBenchmarkInput  = memberdata.ClassBenchmarkInput
	MaterialBenchmarkDetail = memberdata.ClassBenchmarkDetail
	MaterialModelLogo       = memberdata.ClassModelLogo
	MaterialSSHHostKeys     = memberdata.ClassSSHHostKeys
	MaterialAgentOverride   = memberdata.ClassAgentOverride
	// MaterialBatchFile is a batch input, output or error file (ADR 0120
	// decision 1), read at batch-files/<file id>.
	MaterialBatchFile = memberdata.ClassBatchFile
)

// requiredMaterialClasses is every material class in manifest order.
var requiredMaterialClasses = memberdata.MaterialClasses()

// enrollmentDirectory holds the cluster enrollment bundle under the data
// directory.
const enrollmentDirectory = "cluster-enrollment"

// batchFileDirectory holds the batch files' bytes under the data directory,
// one file per id.
const batchFileDirectory = "batch-files"

func validMaterialConsumerPath(class MaterialClass, name string) bool {
	if name == "" || strings.ContainsAny(name, "\\\x00") || path.IsAbs(name) || path.Clean(name) != name || name == "." || name == ".." || strings.HasPrefix(name, "../") {
		return false
	}
	under := func(root string) bool { return strings.HasPrefix(name, root+"/") && len(name) > len(root)+1 }
	switch class {
	case MaterialMasterSecret:
		return name == "master.key"
	case MaterialMemberIdentity:
		return under(enrollmentDirectory) || under("gpuworks.db.join/materials") || under("gpuworks.db.dqlite/.transport") || name == "gpuworks.db.join/member.key" || name == "gpuworks.db.join/config.json" || name == "gpuworks.db.join/materials.commit"
	case MaterialCatalogPackage:
		return under("catalog-packages")
	case MaterialRuntimeAsset:
		return under("catalog-packages") && strings.Contains(name, "/assets/")
	case MaterialOfflineImage:
		return under("images")
	case MaterialBenchmarkInput, MaterialBenchmarkDetail:
		return under("benchmark-artifacts")
	case MaterialModelLogo:
		return under("model-logos")
	case MaterialSSHHostKeys:
		return slices.ContainsFunc(memberdata.ClassPaths(MaterialSSHHostKeys), func(p memberdata.Path) bool { return p.Name == name })
	case MaterialAgentOverride:
		return under("dl")
	case MaterialBatchFile:
		return under(batchFileDirectory) && !strings.Contains(name[len(batchFileDirectory)+1:], "/")
	default:
		return false
	}
}
