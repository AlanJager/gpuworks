package main

import (
	"crypto/ed25519"
	"crypto/rand"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"gpuworks.ai/gpuworks/internal/server/distribution"
	"gpuworks.ai/gpuworks/internal/server/inferencecatalog"
)

// Serve a signed index and distinct archive bytes for every published channel.
func TestWriteTemplateDownloadsVerifiesEveryChannelBeforeReplacingTheFile(t *testing.T) {
	public, private, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	last := distribution.Channels[len(distribution.Channels)-1]
	for _, fault := range []string{"none", "missing index", "unpublished", "damaged archive", "newer schema"} {
		t.Run(fault, func(t *testing.T) {
			objects := map[string][]byte{}
			want := map[string]distribution.TemplateCatalog{}
			for _, name := range distribution.Channels {
				if name == last && fault == "missing index" {
					continue
				}
				data := []byte("catalog-" + name)
				file := distribution.File{Path: "templates/" + name + ".tar.gz", Size: int64(len(data)), SHA256: fmt.Sprintf("%x", sha256.Sum256(data))}
				catalog := distribution.TemplateCatalog{
					CatalogFile:   distribution.CatalogFile{File: file, Version: name + "-v1"},
					SchemaVersion: 1, PackageDigest: fmt.Sprintf("%x", sha256.Sum256([]byte(name))),
				}
				if name == last && fault == "newer schema" {
					catalog.SchemaVersion = inferencecatalog.PackageSchemaVersion + 1
				}
				index := distribution.Index{Channel: name, Schema: distribution.IndexSchema, Server: distribution.ServerRelease{ReleaseID: "test-release"}}
				if name != last || fault != "unpublished" {
					index.TemplateCatalog = &catalog
				}
				body, err := json.Marshal(index)
				if err != nil {
					t.Fatal(err)
				}
				objects["/"+name+"/index.json"], err = distribution.Seal(body, "test", private)
				if err != nil {
					t.Fatal(err)
				}
				if name == last && fault == "damaged archive" {
					data[0] ^= 1
				}
				objects["/"+file.Path] = data
				want[name] = catalog
			}
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				data, ok := objects[r.URL.Path]
				if !ok {
					http.NotFound(w, r)
					return
				}
				_, _ = w.Write(data)
			}))
			defer server.Close()
			client := &distribution.Client{Sources: []string{server.URL}, Keys: distribution.Keys{"test": public}}
			dest := filepath.Join(t.TempDir(), "template_downloads.json")
			if err := os.WriteFile(dest, []byte("previous"), 0600); err != nil {
				t.Fatal(err)
			}
			writeErr := writeTemplateDownloads(t.Context(), client, dest)
			raw, err := os.ReadFile(dest)
			if err != nil {
				t.Fatal(err)
			}
			if fault != "none" {
				if writeErr == nil || string(raw) != "previous" {
					t.Fatalf("invalid publication replaced the last verified file: %v", writeErr)
				}
				return
			}
			var got map[string]distribution.TemplateCatalog
			if writeErr != nil || json.Unmarshal(raw, &got) != nil || !reflect.DeepEqual(got, want) {
				t.Fatalf("publication metadata = %+v, error = %v", got, writeErr)
			}
			if _, err := verifiedDownloads(t.Context(), client, got); err != nil {
				t.Fatal(err)
			}
			// A valid latest release must not mask an unavailable embedded pin.
			pin := got[last]
			pin.Path = "templates/expired.tar.gz"
			got[last] = pin
			if _, err := verifiedDownloads(t.Context(), client, got); err == nil {
				t.Fatal("missing pinned package was accepted")
			}
			delete(got, last)
			if _, err := verifiedDownloads(t.Context(), client, got); err == nil {
				t.Fatal("missing channel was accepted")
			}
		})
	}
}

// Exercise main's log.Fatal in a child so its exit status and output directory
// are observable without contacting a real publication server.
func TestTemplateDownloadsCommandFailsWithoutASource(t *testing.T) {
	const child = "GPUWORKS_TEST_TEMPLATE_DOWNLOADS_NO_SOURCE"
	if os.Getenv(child) == "1" {
		distribution.DefaultSources = nil
		main()
		return
	}
	cmd := exec.CommandContext(t.Context(), os.Args[0], "-test.run=^TestTemplateDownloadsCommandFailsWithoutASource$")
	cmd.Dir = t.TempDir()
	cmd.Env = append(os.Environ(), child+"=1")
	output, err := cmd.CombinedOutput()
	var exit *exec.ExitError
	if !errors.As(err, &exit) || exit.ExitCode() != 1 || !strings.Contains(string(output), distribution.ErrNoChannel.Error()) {
		t.Fatalf("command failed for the wrong reason: %v %.200s", err, output)
	}
	if _, err := os.Stat(filepath.Join(cmd.Dir, "template_downloads.json")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("unexpected file: %v", err)
	}
}
