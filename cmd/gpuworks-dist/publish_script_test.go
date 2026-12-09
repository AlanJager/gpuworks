package main

import (
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// Exercise the actual publisher and adopt command. Only object storage and
// the build step are local fixtures; stop at assembly before any upload.
func TestPublishScriptRequiresDocsOnlyForUnpublishedReleases(t *testing.T) {
	const id = "v26.11.9"
	const archive = "gpuworks-" + id + "-linux-amd64.tar.gz"
	const oldTime, newTime = "2026-11-01T00:00:00Z", "2026-11-10T00:00:00Z"
	cases := []struct {
		name                        string
		published, oldDocs, newDocs bool
		corrupt, laterSource        bool
	}{
		{name: "legacy release without rebuilt docs", published: true},
		{name: "legacy release does not backfill rebuilt docs", published: true, newDocs: true},
		{name: "published docs survive rebuild without docs", published: true, oldDocs: true},
		{name: "new release without docs is refused"},
		{name: "new release with docs proceeds", newDocs: true},
		{name: "invalid published release is not adopted", published: true, corrupt: true},
		{name: "legacy release on a later source", published: true, laterSource: true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			dist := buildDist(t, newTime, archive)
			if tc.newDocs {
				writeDocs(t, dist, id)
			}
			published := t.TempDir()
			if tc.published {
				packageArchive(t, published, archive, oldTime)
				digest, err := fileSHA256(filepath.Join(published, archive))
				if err != nil {
					t.Fatal(err)
				}
				writeFile(t, filepath.Join(published, "SHA256SUMS"), digest+"  "+archive+"\n")
				if tc.oldDocs {
					writeDocs(t, published, id)
				}
				if tc.corrupt {
					writeFile(t, filepath.Join(published, "SHA256SUMS"), strings.Repeat("0", 64)+"  "+archive+"\n")
				}
			}
			remote := "oss"
			if tc.laterSource {
				remote = "obs"
			}
			fixture := newPublishFixture(t, remote, published)
			stamped := filepath.Join(t.TempDir(), "catalog-seed.json")
			writeFile(t, stamped, `{"catalog_version":"2026-12-07.0123abcd"}`+"\n")
			out, code := fixture.run(t, dist, "GPUWORKS_BUILT_AT="+newTime, "SEED_IMAGE_CATALOG="+stamped)
			adopted := tc.published && !tc.corrupt
			if !adopted && !tc.newDocs {
				if code != 1 || !strings.Contains(string(out), "formal releases require") {
					t.Fatalf("missing-docs gate: exit=%d\n%s", code, out)
				}
				if _, err := os.Stat(fixture.capture); !os.IsNotExist(err) {
					t.Fatalf("missing docs reached assembly: %v", err)
				}
				return
			}
			if code != 91 {
				t.Fatalf("should reach assembly: exit=%d\n%s", code, out)
			}
			wantDir, wantTime, wantDocs := dist, newTime, tc.newDocs
			if adopted {
				wantDir, wantTime, wantDocs = published, oldTime, tc.oldDocs
			}
			digest, err := fileSHA256(filepath.Join(wantDir, archive))
			if err != nil {
				t.Fatal(err)
			}
			want := fmt.Sprintf("%s\n%s\n%t\n", wantTime, digest, wantDocs)
			if got := string(readTree(t, fixture.repo, "assembly-input")); got != want {
				t.Fatalf("assembly input = %q, want published bytes/config %q", got, want)
			}
		})
	}
}

// The publish job builds gpuworks-dist (make dist-tool, which embeds
// $SEED_IMAGE_CATALOG through scripts/seed_catalog.sh) and checks the matrix
// pins against one image catalog: the stamped file CI hands over, or, when
// none is handed over, the checked-in seed stamped by seed_catalog.sh images.
// Neither may be the checked-in, unstamped seed.
func TestPublishScriptUsesOneStampedImageCatalogForTheToolAndThePinCheck(t *testing.T) {
	const id = "v26.11.9"
	const archive = "gpuworks-" + id + "-linux-amd64.tar.gz"
	const builtAt = "2026-11-10T00:00:00Z"
	const handedOver = `{"catalog_version":"2026-12-07.0123abcd","from":"ci"}` + "\n"
	cases := []struct {
		name string
		env  func(t *testing.T) []string
		want string
	}{
		{
			name: "CI hands over the stamped catalog",
			env: func(t *testing.T) []string {
				path := filepath.Join(t.TempDir(), "catalog-seed.json")
				writeFile(t, path, handedOver)
				return []string{"SEED_IMAGE_CATALOG=" + path}
			},
			want: handedOver,
		},
		{
			name: "the checkout stamps its own seed",
			env: func(*testing.T) []string {
				return []string{"SEED_IMAGE_CATALOG=", "SEED_IMAGE_CATALOG_PUBLISHED_AT=2026-12-07"}
			},
			want: "stamped for 2026-12-07: " + publishFixtureCheckedInSeed,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			dist := buildDist(t, builtAt, archive)
			writeDocs(t, dist, id)
			fixture := newPublishFixture(t, "oss", t.TempDir())
			env := append(tc.env(t), "GPUWORKS_BUILT_AT="+builtAt, "DIST_TEST_ASSEMBLE_PASSES=1")
			out, code := fixture.run(t, dist, env...)
			if code != 92 {
				t.Fatalf("should reach the pin check: exit=%d\n%s", code, out)
			}
			for what, path := range map[string]string{"gpuworks-dist embeds": fixture.toolSeed, "the pin check reads": fixture.pinInput} {
				got, err := os.ReadFile(path)
				if err != nil {
					t.Fatalf("%s nothing: %v\n%s", what, err, out)
				}
				if string(got) != tc.want {
					t.Errorf("%s %q, want %q", what, got, tc.want)
				}
			}
		})
	}
}

// publishFixtureCheckedInSeed stands in for the checked-in, unstamped seed.
const publishFixtureCheckedInSeed = `{"catalog_version":"unstamped"}` + "\n"

// publishFixture is a checkout of the publisher whose object storage, make
// dist-tool and go run are local stand-ins:
//   - make dist-tool copies $SEED_IMAGE_CATALOG to toolSeed;
//   - go run of the image manifest tool stamps by prefixing the date, and
//     the pin check copies the catalog it is given to pinInput and exits 92;
//   - gpuworks-dist assemble records its input in capture and exits 91, or
//     0 with DIST_TEST_ASSEMBLE_PASSES=1.
type publishFixture struct {
	repo, capture, toolSeed, pinInput string
	env                               []string
}

func newPublishFixture(t *testing.T, remote, published string) publishFixture {
	t.Helper()
	repo, bin := t.TempDir(), t.TempDir()
	for _, name := range []string{"publish_dist.sh", "dist_remotes.sh", "seed_catalog.sh"} {
		data, err := os.ReadFile(filepath.Join("..", "..", "scripts", name))
		if err != nil {
			t.Fatal(err)
		}
		path := filepath.Join(repo, "scripts", name)
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			t.Fatal(err)
		}
		writeExecutable(t, path, string(data))
	}
	seed := filepath.Join(repo, "internal", "server", "imagecatalog", "catalog-seed.json")
	if err := os.MkdirAll(filepath.Dir(seed), 0o755); err != nil {
		t.Fatal(err)
	}
	writeFile(t, seed, publishFixtureCheckedInSeed)
	writeFile(t, filepath.Join(repo, "Makefile"), `dist-tool:
	cp "$$SEED_IMAGE_CATALOG" "$(DIST_TEST_TOOL_SEED)"
	cp "$(DIST_TEST_WRAPPER)" "$(DIST_TOOL)"
`)
	writeExecutable(t, filepath.Join(bin, "go"), `#!/bin/sh
case "$*" in
  "run ./cmd/gpuworks database-migration") echo 230 ;;
  "run ./cmd/gpuworks database-migrations") echo '{"core":{"versions":[1,2,230],"digest":"00"}}' ;;
  "run ./cmd/gpuworks-image-manifest -stamp internal/server/imagecatalog/catalog-seed.json -date "*)
    printf 'stamped for %s: ' "$6"; cat "$4" ;;
  "run ./cmd/gpuworks-image-manifest -in build/runner-images/matrix.yaml -verify "*" -pins-only")
    cp "$6" "$DIST_TEST_PIN_INPUT"; exit 92 ;;
  *) exit 97 ;;
esac
`)
	wrapper := filepath.Join(bin, "dist-helper")
	writeExecutable(t, wrapper, `#!/bin/sh
exec "$DIST_TEST_EXECUTABLE" -test.run '^TestPublishScriptProcess$' -- "$@"
`)
	storage := filepath.Join(bin, "rclone")
	writeExecutable(t, storage, `#!/bin/sh
case "$1" in
  copy)
    case "$2" in
      "$DIST_TEST_REMOTE":*/releases/*) mkdir -p "$3"; cp -R "$DIST_TEST_PUBLISHED/." "$3/" ;;
      */releases/*) exit 3 ;;
      *) exit 97 ;;
    esac ;;
  copyto)
    case "$2" in */release/index.json) exit 4 ;; *) exit 97 ;; esac ;;
  cat) exit 3 ;;
  *) exit 97 ;;
esac
`)
	executable, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	f := publishFixture{
		repo:     repo,
		capture:  filepath.Join(repo, "assembly-input"),
		toolSeed: filepath.Join(bin, "tool-seed.json"),
		pinInput: filepath.Join(bin, "pin-input.json"),
	}
	f.env = append(os.Environ(),
		"PATH="+bin+string(os.PathListSeparator)+os.Getenv("PATH"), "RCLONE="+storage, "GO=",
		"DIST_TEST_PROCESS=1", "DIST_TEST_EXECUTABLE="+executable, "DIST_TEST_WRAPPER="+wrapper,
		"DIST_TEST_PUBLISHED="+published, "DIST_TEST_CAPTURE="+f.capture, "DIST_TEST_REMOTE="+remote,
		"DIST_TEST_TOOL_SEED="+f.toolSeed, "DIST_TEST_PIN_INPUT="+f.pinInput,
		"GPUWORKS_BUILD_COMMIT=abcdef0123456789",
		"GPUWORKS_DIST_SIGNING_KEY=fixture", "GPUWORKS_DIST_SIGNING_KEY_ID=fixture",
		"GPUWORKS_DIST_OSS_ACCESS_KEY_ID=fixture", "GPUWORKS_DIST_OSS_SECRET_ACCESS_KEY=fixture",
		"GPUWORKS_DIST_OBS_ACCESS_KEY_ID=fixture", "GPUWORKS_DIST_OBS_SECRET_ACCESS_KEY=fixture",
		"GPUWORKS_DIST_R2_ACCESS_KEY_ID=fixture", "GPUWORKS_DIST_R2_SECRET_ACCESS_KEY=fixture",
		"GPUWORKS_DIST_R2_ENDPOINT=https://fixture.invalid", "TMPDIR="+t.TempDir())
	return f
}

// run publishes dist on the release channel and returns the output and the
// exit code, which is never 0: the fixture stops at a gate or a sentinel.
func (f publishFixture) run(t *testing.T, dist string, env ...string) ([]byte, int) {
	t.Helper()
	cmd := exec.Command("sh", filepath.Join(f.repo, "scripts", "publish_dist.sh"), "release", dist)
	cmd.Env = append(append([]string(nil), f.env...), env...)
	out, err := cmd.CombinedOutput()
	var exit *exec.ExitError
	if !errors.As(err, &exit) {
		t.Fatalf("expected a gate failure or a sentinel: %v\n%s", err, out)
	}
	return out, exit.ExitCode()
}

func TestPublishScriptProcess(t *testing.T) {
	if os.Getenv("DIST_TEST_PROCESS") != "1" {
		return
	}
	var args []string
	for i, arg := range os.Args {
		if arg == "--" {
			args = os.Args[i+1:]
			break
		}
	}
	if len(args) == 0 {
		os.Exit(97)
	}
	switch args[0] {
	case "newer":
		// All fixture sources have no channel pointer, matching rclone's cat.
		os.Exit(1)
	case "assemble":
		flags := map[string]string{}
		for i := 1; i+1 < len(args); i += 2 {
			flags[args[i]] = args[i+1]
		}
		archives, _, err := findArchives(flags["-dist"], flags["-prefix"], flags["-release-id"])
		if err != nil || len(archives) != 1 {
			os.Exit(97)
		}
		digest, err := fileSHA256(filepath.Join(flags["-dist"], archives[0].name))
		if err != nil {
			os.Exit(97)
		}
		_, docsErr := os.Stat(filepath.Join(flags["-dist"], "docs", "SHA256SUMS"))
		body := fmt.Sprintf("%s\n%s\n%t\n", flags["-built-at"], digest, docsErr == nil)
		if err := os.WriteFile(os.Getenv("DIST_TEST_CAPTURE"), []byte(body), 0o644); err != nil {
			os.Exit(97)
		}
		if os.Getenv("DIST_TEST_ASSEMBLE_PASSES") == "1" {
			os.Exit(0)
		}
		os.Exit(91)
	default:
		os.Exit(run(args, os.Stdin, os.Stdout, os.Stderr))
	}
}

func writeExecutable(t *testing.T, path, body string) {
	t.Helper()
	if err := os.WriteFile(path, []byte(body), 0o755); err != nil {
		t.Fatal(err)
	}
}
