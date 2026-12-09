package memberdata

import (
	"path"
	"slices"
	"strings"
)

// Kind is what a control-plane cluster does with a path under a member's
// data directory.
type Kind uint8

const (
	// KindMaterial is bytes every member must be able to read: copied by
	// their digest to the other members under the rules of its material
	// class (ADR 0095, ADR 0115).
	KindMaterial Kind = iota + 1
	// KindMemberLocalFanOut is one copy per member, each holding what that
	// member received; a reader asks every member and merges the answers,
	// naming the members that did not answer.
	KindMemberLocalFanOut
	// KindMemberLocalByDesign belongs to this member only; its Reason says
	// why no other member needs it.
	KindMemberLocalByDesign
	// KindDerivable is a cache rebuilt from other data when it is missing.
	KindDerivable
)

// String names the kind as the registry and its errors write it.
func (k Kind) String() string {
	switch k {
	case KindMaterial:
		return "material"
	case KindMemberLocalFanOut:
		return "member-local, fan-out read"
	case KindMemberLocalByDesign:
		return "member-local by design"
	case KindDerivable:
		return "derivable"
	}
	return "unknown"
}

// Class is a material class: one source of durable application bytes that
// members replicate. Every consumer of material accounts for every class,
// including classes with no current references.
type Class string

const (
	ClassMasterSecret    Class = "master-secret"
	ClassMemberIdentity  Class = "member-identity"
	ClassCatalogPackage  Class = "catalog-package"
	ClassRuntimeAsset    Class = "runtime-asset"
	ClassOfflineImage    Class = "offline-image"
	ClassBenchmarkInput  Class = "benchmark-input"
	ClassBenchmarkDetail Class = "benchmark-detail"
	ClassModelLogo       Class = "model-logo"
	ClassSSHHostKeys     Class = "ssh-host-keys"
	ClassAgentOverride   Class = "agent-override"
	// ClassBatchFile is a batch input, output or error file (ADR 0120
	// decision 1), read at batch-files/<file id>.
	ClassBatchFile Class = "batch-file"
)

// classes is every material class in the order the material manifest lists
// them. The manifest carries the list and a receiver compares it with its
// own element by element, so the order is part of the member protocol: a
// new class is appended, never inserted.
var classes = []Class{
	ClassMasterSecret, ClassMemberIdentity, ClassCatalogPackage, ClassRuntimeAsset,
	ClassOfflineImage, ClassBenchmarkInput, ClassBenchmarkDetail,
	ClassModelLogo, ClassSSHHostKeys, ClassAgentOverride, ClassBatchFile,
}

// MaterialClasses answers every material class, in manifest order.
func MaterialClasses() []Class { return slices.Clone(classes) }

// Backup is how a cluster backup carries a material path and a restore puts
// it back.
type Backup uint8

const (
	// BackupUnderData archives the path as data/<path> and a restore puts
	// it back at <path>.
	BackupUnderData Backup = iota + 1
	// BackupOwnName archives the path under its own name, outside data/
	// (the master key and the cluster enrollment directory).
	BackupOwnName
	// BackupRebuilt is not archived: a restore writes it anew for the
	// restored member (its join state and transport keys).
	BackupRebuilt
)

// Path is one registered path under the data directory.
type Path struct {
	// Name is the path relative to the data directory, with slashes. A name
	// ending in "/" is a directory and covers everything below it that no
	// longer name covers; any other name is one file. An element other than
	// the first may be a path.Match pattern ("*" for any one name).
	Name string
	Kind Kind
	// Class is the material class of a KindMaterial path; empty only for the
	// canonical copies of every class (material-replicas/).
	Class Class
	// Backup is how a cluster backup carries a KindMaterial path; zero for
	// every other kind, which a backup leaves out.
	Backup Backup
	// Reason is why the path is of its kind: the decision that says so, or
	// for KindMemberLocalByDesign why no other member needs it.
	Reason string
	// Pending names a decision that is not settled yet; the kind is the
	// recommended one until it is. Empty when the kind is decided.
	Pending string
}

// Dir reports whether the path is a directory.
func (p Path) Dir() bool { return strings.HasSuffix(p.Name, "/") }

// TopLevel answers the first element of the path's name: the name directly
// under the data directory.
func (p Path) TopLevel() string {
	first, _, _ := strings.Cut(strings.TrimSuffix(p.Name, "/"), "/")
	return first
}

// elements answers the name's elements without the directory slash.
func (p Path) elements() []string { return strings.Split(strings.TrimSuffix(p.Name, "/"), "/") }

const (
	pendingPluginReview = "ADR 0120 decision 5 amendment (plugin install record and lifecycle) is under review; the kind is the draft's 5.4.4 classification"
	pendingIndexQ4      = "ADR 0120 decision 5 amendment, question Q4: whether the imported package index becomes a material class"
)

// registry is every path a server writes under its data directory. Business
// code that writes a new path registers it here first; the architecture
// check counts literal data directory names missing from it.
var registry = []Path{
	// Material (ADR 0095, ADR 0115, ADR 0120 decisions 1 and 2).
	{Name: "master.key", Kind: KindMaterial, Class: ClassMasterSecret, Backup: BackupOwnName,
		Reason: "the key every member decrypts the replicated secrets with (ADR 0095)"},
	{Name: "cluster-enrollment/", Kind: KindMaterial, Class: ClassMemberIdentity, Backup: BackupOwnName,
		Reason: "the cluster authority and this member's certificate (ADR 0095)"},
	{Name: "gpuworks.db.join/materials/", Kind: KindMaterial, Class: ClassMemberIdentity, Backup: BackupRebuilt,
		Reason: "a joined member's identity materials (ADR 0095)"},
	{Name: "gpuworks.db.join/member.key", Kind: KindMaterial, Class: ClassMemberIdentity, Backup: BackupRebuilt,
		Reason: "a joined member's key (ADR 0095)"},
	{Name: "gpuworks.db.join/config.json", Kind: KindMaterial, Class: ClassMemberIdentity, Backup: BackupRebuilt,
		Reason: "a joined member's listener configuration (ADR 0095)"},
	{Name: "gpuworks.db.join/materials.commit", Kind: KindMaterial, Class: ClassMemberIdentity, Backup: BackupRebuilt,
		Reason: "the commit marker of a joined member's identity materials (ADR 0095)"},
	{Name: "gpuworks.db.dqlite/.transport/", Kind: KindMaterial, Class: ClassMemberIdentity, Backup: BackupRebuilt,
		Reason: "the database transport's keys and policy (ADR 0095)"},
	{Name: "catalog-packages/", Kind: KindMaterial, Class: ClassCatalogPackage, Backup: BackupUnderData,
		Reason: "installed catalog packages, by digest (ADR 0095)"},
	{Name: "catalog-packages/*/assets/", Kind: KindMaterial, Class: ClassRuntimeAsset, Backup: BackupUnderData,
		Reason: "the runtime assets inside a catalog package (ADR 0095)"},
	{Name: "images/", Kind: KindMaterial, Class: ClassOfflineImage, Backup: BackupUnderData,
		Reason: "imported offline image archives (ADR 0095)"},
	{Name: "benchmark-artifacts/", Kind: KindMaterial, Class: ClassBenchmarkDetail, Backup: BackupUnderData,
		Reason: "per-request benchmark detail files (ADR 0095)"},
	{Name: "benchmark-artifacts/tokenizer-*", Kind: KindMaterial, Class: ClassBenchmarkInput, Backup: BackupUnderData,
		Reason: "uploaded and fetched benchmark tokenizers, named by content and referenced as artifact://<name> (ADR 0120 decision 2)"},
	{Name: "model-logos/", Kind: KindMaterial, Class: ClassModelLogo, Backup: BackupUnderData,
		Reason: "uploaded model logos (ADR 0095)"},
	{Name: "ssh-hostkeys.json", Kind: KindMaterial, Class: ClassSSHHostKeys, Backup: BackupUnderData,
		Reason: "the SSH host keys installs and recovery trust on first use (ADR 0095)"},
	{Name: "compshare-hostkeys.json", Kind: KindMaterial, Class: ClassSSHHostKeys, Backup: BackupUnderData,
		Reason: "the SSH host keys CompShare installs trust on first use: a trust record a new leader must not rebuild silently (ADR 0120 decision 7)"},
	{Name: "dl/", Kind: KindMaterial, Class: ClassAgentOverride, Backup: BackupUnderData,
		Reason: "agent binaries an operator put in place of the embedded ones (ADR 0095)"},
	{Name: "batch-files/", Kind: KindMaterial, Class: ClassBatchFile, Backup: BackupUnderData,
		Reason: "batch input, output and error files, held on a majority before their row commits (ADR 0120 decision 1)"},
	{Name: "material-replicas/", Kind: KindMaterial, Backup: BackupUnderData,
		Reason: "this member's canonical copies of every class, by digest, which other members fetch from (ADR 0115)"},

	// One copy per member, read by fan-out (ADR 0120 decisions 3 and 4).
	{Name: "diagnostics/bundles/", Kind: KindMemberLocalFanOut,
		Reason: "a diagnostics bundle stays on the member that collected it; the list asks every member and a download is forwarded (ADR 0120 decision 3)"},
	{Name: "logs.db", Kind: KindMemberLocalFanOut,
		Reason: "log lines stay on the member that received them; searches ask every member (ADR 0120 decision 4)"},
	{Name: "metrics.db", Kind: KindMemberLocalFanOut,
		Reason: "metric samples stay on the member that received them; queries ask every member (ADR 0120 decision 4)"},
	{Name: "ux.db", Kind: KindMemberLocalFanOut,
		Reason: "request records stay on the member that received them; pages ask every member (ADR 0120 decision 4)"},

	// This member only.
	{Name: "gpuworks.db", Kind: KindMemberLocalByDesign,
		Reason: "a single server's database file; a cluster member's database is the engine's replica (ADR 0080)"},
	{Name: "gpuworks.db-wal", Kind: KindMemberLocalByDesign, Reason: "the single-server database's write-ahead log"},
	{Name: "gpuworks.db-shm", Kind: KindMemberLocalByDesign, Reason: "the single-server database's shared-memory index"},
	{Name: "gpuworks.db.dqlite/", Kind: KindMemberLocalByDesign,
		Reason: "this member's replica of the replicated database; the database engine replicates its content, not the material pass (ADR 0080)"},
	{Name: "gpuworks.db.join/", Kind: KindMemberLocalByDesign,
		Reason: "this member's staging and state while it joins a cluster"},
	{Name: "stats.db", Kind: KindMemberLocalByDesign,
		Reason: "every member samples the analytics series from the replicated database, so each copy is whole; the summaries move to the replicated database (ADR 0120 decision 4.3)"},
	{Name: "diagnostics/", Kind: KindMemberLocalByDesign,
		Reason: "this process's stall dumps and working files, collected into this member's bundles (ADR 0120 decision 3)"},
	{Name: "diagnostics/debug/", Kind: KindMemberLocalByDesign,
		Reason: "a debug session's capture belongs to the leadership term it ran in and ends with it; its files go into this member's bundles, which the list reads by fan-out"},
	{Name: "experience/", Kind: KindMemberLocalByDesign,
		Reason:  "the experience environment runs beside a single server; a control-plane cluster is to refuse to start it",
		Pending: "decided (a cluster answers 409), not implemented yet: until then the environment stays on the member that started it"},
	{Name: ".restore-in-progress", Kind: KindMemberLocalByDesign,
		Reason: "marks a restore of this data directory that has not finished"},
	{Name: ".scheduling-isolation-required", Kind: KindMemberLocalByDesign,
		Reason: "a restored member keeps scheduling closed until the old member is isolated"},
	{Name: "server.lock", Kind: KindMemberLocalByDesign,
		Reason: "the lock of the server process serving this data directory"},
	{Name: ".gpuworks-pending-install.json", Kind: KindMemberLocalByDesign,
		Reason: "the installer's state for this host's installation"},
	{Name: "logs/", Kind: KindMemberLocalByDesign,
		Reason:  "this process's own log file, which this member's diagnostics bundles collect",
		Pending: "not classified by an ADR"},
	{Name: "cluster-backups/", Kind: KindMemberLocalByDesign,
		Reason:  "an archive stays on the host where the operator ran the backup, who copies it off the host",
		Pending: "not classified by an ADR"},
	{Name: "expose/", Kind: KindMemberLocalByDesign,
		Reason:  "the public entry point this host's connector service publishes; one per host",
		Pending: "not classified by an ADR"},
	{Name: "initial-credentials", Kind: KindMemberLocalByDesign,
		Reason:  "the first administrator's password as the installation on this host printed it",
		Pending: "not classified by an ADR"},

	// Rebuilt from other data.
	{Name: "offline/", Kind: KindDerivable,
		Reason: "offline installation packages the server assembles from its own executable and agents"},
	{Name: "agent-cache/", Kind: KindDerivable,
		Reason: "agent binaries unpacked from the executable's embedded pack, by manifest digest"},
	{Name: "agent-upgrades/", Kind: KindDerivable,
		Reason: "sealed upgrade artifacts, sealed again from the manifest by a new leader (ADR 0090 decision 10)"},

	// The plugin directory (ADR 0120 decision 5).
	{Name: "plugins/", Kind: KindMemberLocalByDesign,
		Reason: "the plugin directory; each path below is classified on its own"},
	{Name: "plugins/*/data/", Kind: KindMemberLocalByDesign,
		Reason: "a plugin's own data directory is member-local; state that must outlive a leader change goes through the host API into the replicated database (ADR 0120 decision 5.3)"},
	{Name: "plugins/*/tmp/", Kind: KindMemberLocalByDesign,
		Reason: "a plugin's scratch directory", Pending: pendingPluginReview},
	{Name: "plugins/*/pkg/", Kind: KindDerivable,
		Reason: "unpacked from the canonical package the install record names; until the record exists the package directory is this member's only copy", Pending: pendingPluginReview},
	{Name: "plugins/*/control.json", Kind: KindDerivable,
		Reason: "written from the install record, read only by this member's host", Pending: pendingPluginReview},
	{Name: "plugins/*/upgrade.json", Kind: KindMemberLocalByDesign,
		Reason: "which upgrade changed this member's data/ and which snapshot puts it back", Pending: pendingPluginReview},
	{Name: "plugins/*/snapshots/", Kind: KindMemberLocalByDesign,
		Reason: "copies of this member's data/, which only this member can put back", Pending: pendingPluginReview},
	{Name: "plugins/.trash/", Kind: KindMemberLocalByDesign,
		Reason: "this member's removals", Pending: pendingPluginReview},
	{Name: "plugins/.incoming-*.partial/", Kind: KindMemberLocalByDesign,
		Reason: "this member's staged package", Pending: pendingPluginReview},
	{Name: "plugins/maintenance.jsonl", Kind: KindMemberLocalByDesign,
		Reason: "root steps appended offline on this member and applied when it starts", Pending: pendingPluginReview},
	{Name: "plugins/.index/", Kind: KindMemberLocalByDesign,
		Reason: "an imported package index; import it on every member", Pending: pendingIndexQ4},
}

// Registry answers every registered path.
func Registry() []Path { return slices.Clone(registry) }

// Lookup answers the registered path that covers name, a slash path relative
// to the data directory: the most specific one, a literal element winning
// over a pattern at the same depth. False when no path covers it.
func Lookup(name string) (Path, bool) {
	name = strings.TrimSuffix(name, "/")
	if name == "" || path.IsAbs(name) || path.Clean(name) != name || name == ".." || strings.HasPrefix(name, "../") {
		return Path{}, false
	}
	parts := strings.Split(name, "/")
	var best Path
	bestDepth, bestLiterals := 0, -1
	for _, p := range registry {
		elements := p.elements()
		if len(elements) > len(parts) || (!p.Dir() && len(elements) != len(parts)) {
			continue
		}
		literals := 0
		matched := true
		for i, element := range elements {
			if element == parts[i] {
				literals++
				continue
			}
			if ok, err := path.Match(element, parts[i]); err != nil || !ok {
				matched = false
				break
			}
		}
		if !matched {
			continue
		}
		if len(elements) > bestDepth || (len(elements) == bestDepth && literals > bestLiterals) {
			best, bestDepth, bestLiterals = p, len(elements), literals
		}
	}
	return best, bestDepth > 0
}

// Declared reports whether a name directly under the data directory is a
// registered path or the first element of one.
func Declared(topLevel string) bool {
	return slices.ContainsFunc(registry, func(p Path) bool { return p.TopLevel() == topLevel })
}

// ClassPaths answers the registered paths of a material class.
func ClassPaths(class Class) []Path {
	var paths []Path
	for _, p := range registry {
		if p.Kind == KindMaterial && p.Class == class {
			paths = append(paths, p)
		}
	}
	return paths
}

// BackupUnderDataNames answers the names directly under the data directory
// that a cluster backup archives as data/<name> and a restore puts back:
// the directories and the files, each sorted.
func BackupUnderDataNames() (directories, files []string) {
	return backupNames(BackupUnderData)
}

// BackupOwnNames answers the names directly under the data directory that a
// cluster backup archives under their own names and a restore puts back:
// the directories and the files, each sorted.
func BackupOwnNames() (directories, files []string) {
	return backupNames(BackupOwnName)
}

func backupNames(rule Backup) (directories, files []string) {
	for _, p := range registry {
		if p.Kind != KindMaterial || p.Backup != rule {
			continue
		}
		top := p.TopLevel()
		if p.Dir() || strings.Contains(strings.TrimSuffix(p.Name, "/"), "/") {
			if !slices.Contains(directories, top) {
				directories = append(directories, top)
			}
			continue
		}
		if !slices.Contains(files, top) {
			files = append(files, top)
		}
	}
	slices.Sort(directories)
	slices.Sort(files)
	return directories, files
}
