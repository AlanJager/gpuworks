// Command templatedownloads records the public package coordinates for a
// console which may never have reached a distribution source.
package main

import (
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"log"
	"os"
	"time"

	"gpuworks.ai/gpuworks/internal/server/distribution"
	"gpuworks.ai/gpuworks/internal/server/inferencecatalog"
)

func main() {
	check := flag.Bool("check", false, "verify the embedded packages without updating them")
	flag.Parse()
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	client := distribution.Community().Client(nil)
	if *check {
		pins := make(map[string]distribution.TemplateCatalog)
		for _, name := range distribution.Channels {
			if catalog, _ := client.TemplateDownload(name, nil); catalog != nil {
				pins[name] = *catalog
			}
		}
		if _, err := verifiedDownloads(ctx, client, pins); err != nil {
			log.Fatalf("offline template packages: %v. Refresh with go generate ./internal/server/distribution", err)
		}
		return
	}
	if err := writeTemplateDownloads(ctx, client, "template_downloads.json"); err != nil {
		log.Fatal(err)
	}
}

func writeTemplateDownloads(ctx context.Context, client *distribution.Client, dest string) error {
	catalogs, err := verifiedDownloads(ctx, client, nil)
	if err != nil {
		return err
	}
	raw, err := json.MarshalIndent(catalogs, "", "  ")
	if err != nil {
		return err
	}
	return os.WriteFile(dest, append(raw, '\n'), 0644)
}

// Generation follows signed indexes. Release checks verify the exact files
// baked into the server, even after a channel has moved to a newer package.
func verifiedDownloads(ctx context.Context, client *distribution.Client, pins map[string]distribution.TemplateCatalog) (map[string]distribution.TemplateCatalog, error) {
	catalogs := make(map[string]distribution.TemplateCatalog)
	for _, channel := range distribution.Channels {
		index, err := client.FetchIndex(ctx, channel)
		if err != nil {
			return nil, err
		}
		catalog := index.Index.TemplateCatalog
		if pins != nil {
			pin, ok := pins[channel]
			if !ok {
				return nil, fmt.Errorf("no bundled package for %s", channel)
			}
			catalog = &pin
		}
		if catalog == nil || catalog.SchemaVersion > inferencecatalog.PackageSchemaVersion {
			return nil, fmt.Errorf("%s has no compatible template catalog", channel)
		}
		if _, _, err := client.ReadFile(ctx, index, catalog.File); err != nil {
			return nil, fmt.Errorf("%s: %w", channel, err)
		}
		catalogs[channel] = *catalog
	}
	return catalogs, nil
}
