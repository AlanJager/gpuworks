package api

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"io/fs"
	"net/http"
	"path"

	"github.com/go-chi/chi/v5"

	"gpuworks.ai/gpuworks/internal/server/api/dto"
	"gpuworks.ai/gpuworks/internal/server/auth"
	"gpuworks.ai/gpuworks/internal/server/distribution"
	"gpuworks.ai/gpuworks/internal/server/inferencecatalog"
	"gpuworks.ai/gpuworks/internal/server/store"
)

func (a *apiHandlers) onlineTemplateRoutes(r chi.Router) {
	r.Get("/inference-templates/channels", a.templateChannels)
	r.Get("/inference-templates/channels/{channel}", a.listOnlineTemplates)
	r.Get("/inference-templates/channels/{channel}/spec", a.onlineTemplateDetail)
	r.Post("/inference-templates/channels/{channel}", a.importOnlineTemplate)
}

// The picker gets its choices from the publisher's registry. Selecting one
// does not change the distribution channel used for upgrades.
func (a *apiHandlers) templateChannels(w http.ResponseWriter, r *http.Request) {
	if !a.requireChannel(w) {
		return
	}
	selected := a.channelName()
	if !distribution.KnownChannel(selected) {
		selected = distribution.Channels[0]
	}
	// This endpoint must work on the first boot of an air-gapped server.
	choices := dto.TemplateChannels{Channels: distribution.Channels, DefaultChannel: selected}
	for _, channel := range choices.Channels {
		var publication *distribution.TemplateCatalog
		if snapshot := a.lastOnlineCatalog.Load(); snapshot != nil && snapshot.channel == channel {
			publication = &snapshot.publication
		} else if fetched, err, _, ok := a.updates.TryCached(channel); ok && err == nil && fetched != nil {
			publication = fetched.Index.TemplateCatalog
		}
		catalog, urls := a.d.Outside.channel().TemplateDownload(channel, publication)
		if len(urls) > 0 && catalog.SchemaVersion <= inferencecatalog.PackageSchemaVersion {
			choices.Downloads = append(choices.Downloads, dto.TemplateDownload{Channel: channel, Version: catalog.Version, SHA256: catalog.SHA256, URLs: urls})
		}
	}
	w.Header().Set("Cache-Control", "private, no-store")
	writeJSON(w, http.StatusOK, choices)
}

// Keep just the last verified download. Each reader parses its own copy of
// the catalog because spec validation normalizes the selection in place.
type onlineCatalogSnapshot struct {
	channel     string
	publication distribution.TemplateCatalog
	raw         []byte
}

func (s *onlineCatalogSnapshot) read(w http.ResponseWriter) (*distribution.TemplateCatalog, inferencecatalog.Archive, bool) {
	archive, _, err := inferencecatalog.ReadPackageArchiveTolerant(bytes.NewReader(s.raw))
	if err != nil {
		writeOfficialCatalogRejected(w, err)
		return nil, inferencecatalog.Archive{}, false
	}
	return &s.publication, archive, true
}

// readOnlineCatalog reads the signed publication on demand without changing
// the installation's update channel. Import pins the digest shown by preview.
func (a *apiHandlers) readOnlineCatalog(w http.ResponseWriter, r *http.Request, expected string) (*distribution.TemplateCatalog, inferencecatalog.Archive, bool) {
	ctx, cancel := context.WithTimeout(r.Context(), updatesTimeout)
	defer cancel()
	var empty inferencecatalog.Archive
	channel := chi.URLParam(r, "channel")
	if !distribution.KnownChannel(channel) {
		writeProductError(w, http.StatusBadRequest, ErrorUpdateChannelInvalid, "unknown template channel", map[string]any{"channel": channel})
		return nil, empty, false
	}
	// Preview exactly what the open list showed. Every import and list refresh
	// still checks the live signed index, including when the archive is cached.
	cached := a.lastOnlineCatalog.Load()
	if r.Method == http.MethodGet && expected != "" && cached != nil && cached.channel == channel && cached.publication.PackageDigest == expected {
		return cached.read(w)
	}
	fetched, ok := a.fetchChannelIndex(ctx, w, channel)
	if !ok {
		return nil, empty, false
	}
	publication := fetched.Index.TemplateCatalog
	if publication == nil {
		writeNotPublished(w, "template_catalog")
		return nil, empty, false
	}
	if expected != "" && publication.PackageDigest != expected {
		writeProductError(w, http.StatusConflict, ErrorOnlineCatalogChanged, "the selected catalog changed; reload it before importing", nil)
		return nil, empty, false
	}
	if publication.SchemaVersion > inferencecatalog.PackageSchemaVersion {
		writeProductError(w, http.StatusConflict, ErrorUpdateCatalogIncompatible, "the published inference template catalog needs a newer server",
			map[string]any{"schema_version": publication.SchemaVersion, "supported": inferencecatalog.PackageSchemaVersion})
		return nil, empty, false
	}
	if cached != nil && cached.channel == channel && cached.publication == *publication {
		return cached.read(w)
	}
	raw, ok := a.channelFile(ctx, w, fetched, publication.File)
	if !ok {
		return nil, empty, false
	}
	snapshot := &onlineCatalogSnapshot{channel: channel, publication: *publication, raw: raw}
	verified, archive, ok := snapshot.read(w)
	if ok {
		a.lastOnlineCatalog.Store(snapshot)
	}
	return verified, archive, ok
}

func (a *apiHandlers) listOnlineTemplates(w http.ResponseWriter, r *http.Request) {
	publication, archive, ok := a.readOnlineCatalog(w, r, "")
	if !ok {
		return
	}
	items := []dto.OnlineTemplateSpec{}
	for _, model := range archive.Package.Catalog.Models {
		for _, spec := range model.Specs {
			items = append(items, dto.OnlineTemplateSpec{
				ModelID: model.ModelID, SpecName: spec.Name, Engine: spec.Engine,
				DisplayNameZHCN: spec.DisplayNameZHCN, DisplayNameEN: spec.DisplayNameEN,
			})
		}
	}
	w.Header().Set("Cache-Control", "private, no-store")
	writeJSON(w, http.StatusOK, dto.OnlineTemplates{
		Channel: chi.URLParam(r, "channel"), OnlineTemplateList: dto.NewList(items), CanImport: canRequest(r, auth.ActionTemplatesManage), Version: publication.Version, PackageDigest: publication.PackageDigest,
	})
}

type onlineSpecSelection struct {
	ModelID       string `json:"model_id"`
	SpecName      string `json:"spec_name"`
	PackageDigest string `json:"package_digest"`
	Overwrite     bool   `json:"overwrite"`
}

type onlineSpec struct {
	publication *distribution.TemplateCatalog
	rows        []store.InferenceModel
	files       fs.FS
}

// Details and imports resolve the exact same signed selection. A catalog
// replaced after the list was opened must be reviewed again.
func (a *apiHandlers) onlineSelection(w http.ResponseWriter, r *http.Request, req onlineSpecSelection) *onlineSpec {
	digest, err := hex.DecodeString(req.PackageDigest)
	if err != nil || len(digest) != sha256.Size || req.ModelID == "" || req.SpecName == "" {
		writeProductError(w, http.StatusBadRequest, ErrorOnlineSelectionRequired, "select a model and spec from an online catalog", nil)
		return nil
	}
	publication, archive, ok := a.readOnlineCatalog(w, r, req.PackageDigest)
	if !ok {
		return nil
	}
	catalog, tree, err := archive.SelectSpec(req.ModelID, req.SpecName)
	if errors.Is(err, fs.ErrNotExist) {
		writeProductError(w, http.StatusNotFound, ErrorOnlineSpecUnavailable, "the selected spec is unavailable", nil)
		return nil
	}
	if err != nil {
		writeErr(w, http.StatusBadRequest, catalogInvalid(err))
		return nil
	}
	rows, err := inferencecatalog.ToFlatStoreModels(catalog)
	if err != nil {
		writeErr(w, http.StatusBadRequest, catalogInvalid(err))
		return nil
	}
	return &onlineSpec{publication: publication, rows: rows, files: tree}
}

func (a *apiHandlers) onlineTemplateDetail(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	selected := a.onlineSelection(w, r, onlineSpecSelection{ModelID: q.Get("model_id"), SpecName: q.Get("spec_name"), PackageDigest: q.Get("package_digest")})
	if selected == nil {
		return
	}
	model := inferenceTemplateView(selected.rows[0])
	for target, name := range map[*string]string{&model.ReadmeZHCNContent: model.ReadmeZHCN, &model.ReadmeENContent: model.ReadmeEN} {
		if name == "" {
			continue
		}
		data, err := fs.ReadFile(selected.files, path.Join("models", model.ModelID, name))
		if err != nil {
			writeErr(w, http.StatusInternalServerError, err)
			return
		}
		*target = string(data)
	}
	w.Header().Set("Cache-Control", "private, no-store")
	writeJSON(w, http.StatusOK, model)
}

func (a *apiHandlers) importOnlineTemplate(w http.ResponseWriter, r *http.Request) {
	var req onlineSpecSelection
	if !decodeJSONBody(w, r, &req) {
		return
	}
	selected := a.onlineSelection(w, r, req)
	if selected == nil {
		return
	}
	rows, publication := selected.rows, selected.publication
	channel := chi.URLParam(r, "channel")
	err := a.updateCatalog(func(change *catalogChange) error {
		if err := change.put(selected.files); err != nil {
			return err
		}
		change.attach(rows)
		return a.d.Store.ImportOnlineInferenceSpec(rows, req.Overwrite, channel, publication.Version)
	})
	if err != nil {
		if errors.Is(err, store.ErrInferenceCatalogConflict) {
			writeProductError(w, http.StatusConflict, ErrorOnlineSpecConflict, "a user spec with this name already exists", nil)
		} else {
			writeErr(w, http.StatusInternalServerError, err)
		}
		return
	}
	writeJSON(w, http.StatusOK, dto.OnlineTemplateImported{Channel: channel, TemplateID: rows[0].ID, SpecName: req.SpecName, Version: publication.Version})
}
