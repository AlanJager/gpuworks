package distribution

import (
	"strings"
	"testing"
)

func TestOfflineTemplateDownloads(t *testing.T) {
	client := Community().Client(nil)
	for _, channel := range Channels {
		catalog, urls := client.TemplateDownload(channel, nil)
		if catalog == nil || len(urls) != len(DefaultSources) || len(catalog.SHA256) != 64 || !strings.HasSuffix(urls[0], "/"+catalog.Path) {
			t.Fatalf("missing verified %s publication", channel)
		}
	}
	for _, other := range []*Client{
		{NoChannel: true}, {Edition: "private"}, {Sources: []string{"https://mirror.example"}},
	} {
		if _, links := other.TemplateDownload(ChannelRelease, nil); len(links) != 0 {
			t.Fatal("community links leaked into another distribution")
		}
	}
	catalog, _ := client.TemplateDownload(ChannelRelease, nil)
	mirror := &Client{Sources: []string{"https://user:password@secret.example", "https://mirror.example/content/"}}
	_, links := mirror.TemplateDownload(ChannelRelease, catalog)
	if len(links) != 1 || links[0] != "https://mirror.example/content/"+catalog.Path {
		t.Fatal("only the configured public mirror may be shown")
	}
}

func TestTemplateDownloadRejectsInvalidPublicationAndDamagedMetadata(t *testing.T) {
	client := Community().Client(nil)
	check := func(channel string, pub *TemplateCatalog) {
		t.Helper()
		if got, urls := client.TemplateDownload(channel, pub); got != nil || len(urls) > 0 {
			t.Fatal("invalid publication made available")
		}
	}
	check("unknown", nil)
	check(ChannelRelease, &TemplateCatalog{})
	original := bundledTemplateDownloads
	t.Cleanup(func() { bundledTemplateDownloads = original })
	for _, data := range []string{"{", "{}"} {
		bundledTemplateDownloads = []byte(data)
		check(ChannelRelease, nil)
	}
}
