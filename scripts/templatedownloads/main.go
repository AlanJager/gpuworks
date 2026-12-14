// Command templatedownloads records the public package coordinates for a
// console which may never have reached a distribution source.
package main

import (
	"context"
	"encoding/json"
	"fmt"
	"log"
	"os"
	"time"

	"gpuworks.ai/gpuworks/internal/server/distribution"
)

func main() {
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	if err := writeTemplateDownloads(ctx, distribution.Community().Client(nil), "template_downloads.json"); err != nil {
		log.Fatal(err)
	}
}

func writeTemplateDownloads(ctx context.Context, client *distribution.Client, dest string) error {
	catalogs := make(map[string]distribution.TemplateCatalog)
	for _, channel := range distribution.Channels {
		index, err := client.FetchIndex(ctx, channel)
		if err != nil {
			return err
		}
		catalog := index.Index.TemplateCatalog
		if catalog == nil {
			return fmt.Errorf("%s does not publish a template catalog", channel)
		}
		if _, _, err := client.ReadFile(ctx, index, catalog.File); err != nil {
			return err
		}
		catalogs[channel] = *catalog
	}
	raw, err := json.MarshalIndent(catalogs, "", "  ")
	if err != nil {
		return err
	}
	return os.WriteFile(dest, append(raw, '\n'), 0644)
}
