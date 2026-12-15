package distribution

import (
	_ "embed"
	"encoding/json"
	"net/url"
	"slices"
)

// A package name is content addressed. An installation without network
// access needs a verified publication before its first successful probe.
// Refresh these coordinates with the signed indexes when preparing a build.
//
//go:generate go run ../../../scripts/templatedownloads
//go:embed template_downloads.json
var bundledTemplateDownloads []byte

// TemplateDownload resolves a previously verified publication locally. Only
// the community distribution's own sources carry the bundled coordinates.
func (c *Client) TemplateDownload(channel string, publication *TemplateCatalog) (*TemplateCatalog, []string) {
	sources, err := c.sources()
	if err != nil || !KnownChannel(channel) {
		return nil, nil
	}
	if publication == nil {
		if NormalizeEdition(c.Edition) != EditionCommunity || !slices.Equal(sources, DefaultSources) || (!c.Published && len(c.Sources) > 0) {
			return nil, nil
		}
		var bundled map[string]*TemplateCatalog
		if json.Unmarshal(bundledTemplateDownloads, &bundled) != nil {
			return nil, nil
		}
		publication = bundled[channel]
	}
	if publication == nil || publication.CatalogFile.validate("template catalog") != nil {
		return nil, nil
	}
	var urls []string
	for _, source := range sources {
		// Never send credentials from an operator's mirror to a browser.
		base, err := url.Parse(source)
		if err == nil && base.User == nil {
			urls = append(urls, source+"/"+publication.Path)
		}
	}
	return publication, urls
}
