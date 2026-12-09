package memberdata

import (
	"path"
	"slices"
	"strings"
	"testing"

	"gpuworks.ai/gpuworks/internal/benchrun"
)

// Every registered path is one of the four kinds, says why, and carries
// exactly the fields its kind has: a material path its class (only the
// canonical copies of every class have none) and how a backup carries it,
// any other kind neither. Names are clean relative slash paths, each once.
func TestEveryRegisteredPathIsOneKindAndSaysWhy(t *testing.T) {
	seen := map[string]bool{}
	for _, p := range Registry() {
		name := strings.TrimSuffix(p.Name, "/")
		if name == "" || path.IsAbs(name) || path.Clean(name) != name || strings.HasPrefix(name, "../") || strings.ContainsAny(name, "\\\x00") {
			t.Errorf("%q is not a clean path relative to the data directory", p.Name)
		}
		for _, element := range p.elements() {
			if _, err := path.Match(element, "x"); err != nil {
				t.Errorf("%q: element %q is not a pattern: %v", p.Name, element, err)
			}
		}
		if strings.ContainsAny(p.TopLevel(), "*?[") {
			t.Errorf("%q: the name directly under the data directory must be literal", p.Name)
		}
		if seen[p.Name] {
			t.Errorf("%q is registered twice", p.Name)
		}
		seen[p.Name] = true
		if strings.TrimSpace(p.Reason) == "" {
			t.Errorf("%q gives no reason for its kind", p.Name)
		}
		switch p.Kind {
		case KindMaterial:
			if p.Class == "" && p.Name != "material-replicas/" {
				t.Errorf("material path %q has no class", p.Name)
			}
			if p.Class != "" && !slices.Contains(MaterialClasses(), p.Class) {
				t.Errorf("material path %q has class %q, which is not a material class", p.Name, p.Class)
			}
			if p.Backup == 0 {
				t.Errorf("material path %q does not say how a cluster backup carries it", p.Name)
			}
		case KindMemberLocalFanOut, KindMemberLocalByDesign, KindDerivable:
			if p.Class != "" || p.Backup != 0 {
				t.Errorf("%s path %q has a material class or backup rule", p.Kind, p.Name)
			}
		default:
			t.Errorf("%q has no kind", p.Name)
		}
	}
}

// Every material class has the paths its bytes are read from, so a class
// cannot be added without saying where it lives, and the class list keeps
// the manifest order members compare element by element.
func TestEveryMaterialClassHasItsPaths(t *testing.T) {
	want := []Class{
		ClassMasterSecret, ClassMemberIdentity, ClassCatalogPackage, ClassRuntimeAsset,
		ClassOfflineImage, ClassBenchmarkInput, ClassBenchmarkDetail,
		ClassModelLogo, ClassSSHHostKeys, ClassAgentOverride, ClassBatchFile,
	}
	if got := MaterialClasses(); !slices.Equal(got, want) {
		t.Fatalf("material classes = %v, want %v in this order: the manifest lists them and a receiver compares the list element by element, so a new class is appended", got, want)
	}
	for _, class := range MaterialClasses() {
		if len(ClassPaths(class)) == 0 {
			t.Errorf("material class %q has no registered path", class)
		}
	}
}

// Lookup answers the most specific registered path, a literal element
// winning over a pattern, and nothing for a name no path covers.
func TestLookupAnswersTheMostSpecificPath(t *testing.T) {
	for _, tc := range []struct {
		name string
		want string
		kind Kind
		ok   bool
	}{
		{"master.key", "master.key", KindMaterial, true},
		{"catalog-packages/" + strings.Repeat("a", 64) + "/package.yaml", "catalog-packages/", KindMaterial, true},
		{"catalog-packages/" + strings.Repeat("a", 64) + "/assets/runtime.bin", "catalog-packages/*/assets/", KindMaterial, true},
		{"benchmark-artifacts/tokenizer-0123456789abcdef.json", "benchmark-artifacts/tokenizer-*", KindMaterial, true},
		{"benchmark-artifacts/run-1-point-1.jsonl.gz", "benchmark-artifacts/", KindMaterial, true},
		{"gpuworks.db.join/materials/bundle.json", "gpuworks.db.join/materials/", KindMaterial, true},
		{"gpuworks.db.join/state", "gpuworks.db.join/", KindMemberLocalByDesign, true},
		{"gpuworks.db.dqlite/.transport/policy.json", "gpuworks.db.dqlite/.transport/", KindMaterial, true},
		{"gpuworks.db.dqlite/cluster.yaml", "gpuworks.db.dqlite/", KindMemberLocalByDesign, true},
		{"diagnostics/bundles/b-1.tar.gz", "diagnostics/bundles/", KindMemberLocalFanOut, true},
		{"diagnostics/stalls/1.txt", "diagnostics/", KindMemberLocalByDesign, true},
		{"plugins/acme/data/state.db", "plugins/*/data/", KindMemberLocalByDesign, true},
		{"plugins/acme/pkg/1.0.0/bin", "plugins/*/pkg/", KindDerivable, true},
		{"plugins/.index/acme/index.json", "plugins/.index/", KindMemberLocalByDesign, true},
		{"plugins/.incoming-acme.partial/x", "plugins/.incoming-*.partial/", KindMemberLocalByDesign, true},
		{"agent-cache/abc/agent", "agent-cache/", KindDerivable, true},
		{"master.key/x", "", 0, false},
		{"unregistered.json", "", 0, false},
		{"../master.key", "", 0, false},
		{"/master.key", "", 0, false},
	} {
		got, ok := Lookup(tc.name)
		if ok != tc.ok || got.Name != tc.want || got.Kind != tc.kind {
			t.Errorf("Lookup(%q) = %q %s %v, want %q %s %v", tc.name, got.Name, got.Kind, ok, tc.want, tc.kind, tc.ok)
		}
	}
}

// What a cluster backup archives is read off the registry: every material
// path but the rebuilt identity, under data/ or under its own name.
func TestBackupNamesComeFromTheRegistry(t *testing.T) {
	directories, files := BackupUnderDataNames()
	if want := []string{"batch-files", "benchmark-artifacts", "catalog-packages", "dl", "images", "material-replicas", "model-logos"}; !slices.Equal(directories, want) {
		t.Errorf("directories archived under data/ = %v, want %v", directories, want)
	}
	if want := []string{"compshare-hostkeys.json", "ssh-hostkeys.json"}; !slices.Equal(files, want) {
		t.Errorf("files archived under data/ = %v, want %v", files, want)
	}
	directories, files = BackupOwnNames()
	if want := []string{"cluster-enrollment"}; !slices.Equal(directories, want) {
		t.Errorf("directories archived under their own names = %v, want %v", directories, want)
	}
	if want := []string{"master.key"}; !slices.Equal(files, want) {
		t.Errorf("files archived under their own names = %v, want %v", files, want)
	}
	underDirs, underFiles := BackupUnderDataNames()
	ownDirs, ownFiles := BackupOwnNames()
	for _, p := range Registry() {
		archived := slices.Concat(underDirs, underFiles, ownDirs, ownFiles)
		switch {
		case p.Kind == KindMaterial && p.Backup != BackupRebuilt && !slices.Contains(archived, p.TopLevel()):
			t.Errorf("material path %q is not archived", p.Name)
		case p.Kind != KindMaterial && slices.Contains(archived, p.Name):
			t.Errorf("%s path %q is archived", p.Kind, p.Name)
		}
	}
}

// A path still waiting for a decision, or for a decided change to be
// implemented, says which, and keeps the kind it has meanwhile.
func TestPendingPathsNameTheirDecision(t *testing.T) {
	pending := 0
	for _, p := range Registry() {
		if p.Pending == "" {
			continue
		}
		pending++
		if !strings.Contains(p.Pending, "ADR") && !strings.Contains(p.Pending, "not classified") && !strings.Contains(p.Pending, "not implemented") {
			t.Errorf("%q is pending on %q, which names no decision", p.Name, p.Pending)
		}
	}
	if pending == 0 {
		t.Fatal("no pending path: drop this test with the last one")
	}
}

// Declared answers the names directly under the data directory the registry
// covers.
func TestDeclaredTopLevelNames(t *testing.T) {
	for _, name := range []string{"master.key", "plugins", "gpuworks.db.join", "logs.db", "agent-cache"} {
		if !Declared(name) {
			t.Errorf("Declared(%q) = false", name)
		}
	}
	for _, name := range []string{"", "plugins/acme", "unregistered", "*"} {
		if Declared(name) {
			t.Errorf("Declared(%q) = true", name)
		}
	}
}

// The benchmark tokenizer references are of the material reference form.
func TestTokenizerReferencesUseTheMaterialScheme(t *testing.T) {
	if benchrun.ArtifactTokenizerScheme != RefScheme {
		t.Fatalf("benchrun.ArtifactTokenizerScheme = %q, memberdata.RefScheme = %q", benchrun.ArtifactTokenizerScheme, RefScheme)
	}
}
