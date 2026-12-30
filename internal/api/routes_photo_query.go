package api

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json/v2"
	"errors"
	"fmt"
	"io"
	"net/http"
	"reflect"
	"strconv"
	"strings"
	"time"

	"github.com/danielgtaylor/huma/v2"
	"github.com/danielgtaylor/huma/v2/conditional"

	"go.kenn.io/docbank/document"
	"go.kenn.io/docbank/internal/corestore"
	"go.kenn.io/docbank/internal/photostore"
	"go.kenn.io/docbank/internal/processing"
	"go.kenn.io/docbank/internal/processingstore"
	"go.kenn.io/docbank/internal/query"
	"go.kenn.io/docbank/internal/querystore"
)

func photoQueryRanking(ctx context.Context, d Deps, request photostore.PhotoBrowseRequest) (photostore.PhotoRanking, error) {
	ranking := photostore.PhotoRanking{RequestedMode: request.Query.Mode, ActualMode: query.ModeLexical, FallbackReason: "provider_unavailable"}
	if request.Hidden {
		ranking.FallbackReason = "hidden_photos"
	} else if d.Processing != nil {
		return d.Processing.SearchPhotos(ctx, request)
	}
	return ranking, nil
}

type LookupPhotoFlagsRequest struct {
	AssetIDs []string `json:"asset_ids" format:"uuid" minItems:"1" maxItems:"20000"`
}

type PhotoFlagsResponse struct {
	Items []photostore.PhotoFlagRow `json:"items"`
}

func registerPhotoQueryRoutes(api huma.API, d Deps, service *documentQueryService, gate *OperationGate, snapshots *querystore.QuerySnapshotService) {
	huma.Register(api, huma.Operation{
		OperationID: "lookupPhotoFlags", Method: http.MethodPost, Path: "/api/v1/photos/assets/flags",
		Summary: "Read current flags for visible photo assets", MaxBodyBytes: 1 << 20,
	}, func(ctx context.Context, in *struct{ Body LookupPhotoFlagsRequest }) (*struct{ Body PhotoFlagsResponse }, error) {
		items, err := d.Store.LookupPhotoFlags(ctx, in.Body.AssetIDs)
		if err != nil {
			return nil, FromStoreError(err)
		}
		return &struct{ Body PhotoFlagsResponse }{Body: PhotoFlagsResponse{Items: items}}, nil
	})

	recipes := make(map[string]string, 3)
	for _, size := range []string{"grid", "fit", "large"} {
		recipe, err := processing.VisualPreviewRecipeForSize(size)
		if err != nil {
			panic(err)
		}
		_, fingerprint, err := document.MarshalVisualPreviewRecipeV1(recipe)
		if err != nil {
			panic(err)
		}
		recipes[size] = fingerprint
	}
	huma.Register(api, huma.Operation{
		OperationID: "listPhotoAssets", Method: http.MethodPost, Path: "/api/v1/photos/assets/query",
		Summary:      "Browse matching photo assets",
		MaxBodyBytes: query.MaxInputBytes + (64 << 10),
	}, func(ctx context.Context, in *struct{ Body PhotoBrowseRequest }) (*struct{ Body PhotoBrowsePage }, error) {
		if in.Body.Projection != "map" && in.Body.PageSize > querystore.MaxDocumentCatalogPageSize {
			return nil, NewError(http.StatusUnprocessableEntity, "invalid_photo_query", fmt.Sprintf("page_size must be at most %d without projection map", querystore.MaxDocumentCatalogPageSize))
		}
		value, err := parseWorkspaceQuery(in.Body.Query)
		if err != nil {
			return nil, err
		}
		metadataSort := value.Sort
		value = photoRankingQuery(value)
		request := photoRankingRequest(value, in.Body.Hidden, photostore.CoverageSelection{Configuration: in.Body.Coverage.Configuration, ProfileFingerprint: in.Body.Coverage.ProfileFingerprint})
		request.Stacks = in.Body.Stacks && in.Body.Projection != "map"
		request.PageSize, request.Recipes, request.Facets = in.Body.PageSize, recipes, in.Body.Facets
		var boundary *photostore.PhotoBrowsePosition
		frozen := value.Mode != query.ModeLexical || in.Body.SnapshotID != ""
		var ranking photostore.PhotoRanking
		if in.Body.JumpMonth != "" && (in.Body.Cursor != "" || in.Body.SnapshotID != "" || in.Body.Projection != "") {
			return nil, FromStoreError(fmt.Errorf("%w: jump_month can't be combined with cursor, snapshot_id, or projection", corestore.ErrInvalidPhotoQuery))
		}
		if in.Body.Cursor != "" && in.Body.SnapshotID == "" {
			if value.Mode != query.ModeLexical && !request.Hidden {
				return nil, FromStoreError(corestore.ErrInvalidPhotoCursor)
			}
			cursor, cursorErr := service.decodePhotoCursor(in.Body.Cursor)
			if cursorErr != nil {
				return nil, FromStoreError(cursorErr)
			}
			boundary = &cursor.Position
			ranking = photostore.PhotoRanking{RequestedMode: value.Mode, ActualMode: query.ModeLexical}
			request.Query.Mode = query.ModeLexical
			frozen = false
		}
		if value.Mode != query.ModeLexical && in.Body.SnapshotID == "" && request.Hidden {
			ranking = photostore.PhotoRanking{RequestedMode: value.Mode, ActualMode: query.ModeLexical, FallbackReason: "hidden_photos"}
			request.Query.Mode = query.ModeLexical
			request.Query.Sort = metadataSort
			frozen = false
		}
		if in.Body.JumpMonth != "" && frozen {
			return nil, FromStoreError(fmt.Errorf("%w: jump_month needs a lexical query", corestore.ErrInvalidPhotoQuery))
		}
		request.JumpMonth = in.Body.JumpMonth
		if in.Body.Projection == "map" {
			request.Recipes = map[string]string{"grid": recipes["grid"]}
		}
		var page photostore.PhotoBrowsePage
		var snapshot querystore.SnapshotPage
		if frozen {
			owner, ok := workspaceSnapshotOwner(ctx)
			if !ok {
				return nil, NewError(http.StatusUnauthorized, "unauthorized", "authenticated snapshot owner is missing")
			}
			if snapshots == nil {
				return nil, NewError(http.StatusServiceUnavailable, "workspace_unavailable", "workspace query snapshots are unavailable")
			}
			if in.Body.SnapshotID != "" {
				snapshot, err = snapshots.PhotoPage(ctx, owner, in.Body.SnapshotID, in.Body.Cursor, querystore.SnapshotRequest{PhotoHidden: request.Hidden, Photos: true, Query: value, Coverage: request.Coverage, PageSize: min(request.PageSize, 250), PhotoProjection: in.Body.Projection})
			} else {
				snapshot, err = snapshots.Create(ctx, owner, querystore.SnapshotRequest{PhotoProjection: in.Body.Projection, Photos: true, Query: value, Coverage: request.Coverage, PageSize: min(request.PageSize, 250), RankPhotos: func(buildCtx context.Context) (photostore.PhotoRanking, error) {
					return photoQueryRanking(buildCtx, d, request)
				}})
			}
			if err == nil {
				page, err = snapshots.CurrentPhotoPage(ctx, snapshot, request)
			}
		} else {
			page, err = d.Store.ListPhotoAssets(ctx, request, boundary)
		}
		if err != nil {
			return nil, workspaceQueryError(err)
		}
		if err := d.Store.PhotoStackBestShots(ctx, page.Stacks, in.Body.Hidden); err != nil {
			d.Logger.Warn("compute photo best shots", "error", err)
		}
		wire := PhotoBrowsePage{
			GroupingIncomplete: page.GroupingIncomplete,
			Items:              make([]PhotoBrowseRow, len(page.Items)), Total: page.Total, BurstGapSeconds: page.BurstGapSeconds,
			Facets: fromStoreFacets(page.Facets), RelevanceAvailable: page.RelevanceAvailable,
		}
		if !frozen && value.Mode != query.ModeLexical {
			wire.PhotoSearchStatus = fromStorePhotoSearchStatus(&ranking)
		}
		if frozen {
			wire.MemberHash = snapshot.MemberHash
			wire.SnapshotID, wire.NextCursor = snapshot.SnapshotID, snapshot.NextCursor
			if ranking := snapshot.PhotoRanking; ranking != nil {
				wire.PhotoSearchStatus = fromStorePhotoSearchStatus(ranking)
			}
		}
		for _, stack := range page.Stacks {
			wire.Stacks = append(wire.Stacks, PhotoStack{AssetIDs: stack.AssetIDs, RepresentativeID: stack.RepresentativeID, Proposals: stack.Proposals})
		}
		if in.Body.Projection == "map" {
			wire.Items = []PhotoBrowseRow{}
			wire.MapItems = make([]PhotoMapRow, len(page.Items))
		}
		for i, row := range page.Items {
			if in.Body.Projection == "map" {
				mapped := PhotoMapRow{Rotation: row.Rotation, AssetID: row.AssetID, DisplayFileID: row.DisplayFileID, Revision: row.Revision, Name: row.Name, CaptureTime: row.Fields.CaptureTime, FileModifiedTime: row.FileModifiedTime, WidthPX: row.Fields.WidthPX, HeightPX: row.Fields.HeightPX, Latitude: row.Fields.Latitude, Longitude: row.Fields.Longitude}
				if slot, ok := row.Previews["grid"]; ok {
					mapped.Previews.Grid = photoPreviewSlot(row.AssetID, slot.State, slot.Generation)
				}
				if browserSessionRequest(ctx) && d.Cfg.Web.MapTiles.TileURL == "" {
					mapped.Latitude, mapped.Longitude = nil, nil
				}
				wire.MapItems[i] = mapped
				continue
			}
			slots := map[string]PhotoPreviewSlot{}
			for size, slot := range row.Previews {
				out := photoPreviewSlot(row.AssetID, slot.State, slot.Generation)
				slots[size] = out
			}
			wire.Items[i] = PhotoBrowseRow{
				MatchedAISuggestion: row.MatchedAISuggestion, AssetID: row.AssetID, Kind: row.Kind, Revision: row.Revision,
				Rotation: row.Rotation,
				Rating:   row.Rating, Flag: row.Flag,
				DisplayFileID: row.DisplayFileID, NodeID: row.NodeID,
				ContentVersionID: row.ContentVersionID, Name: row.Name, MediaType: row.MediaType,
				ImportTime: row.ImportTime, CaptureTime: row.Fields.CaptureTime,
				FileModifiedTime:     row.FileModifiedTime,
				CaptureTimePrecision: row.Fields.CaptureTimePrecision,
				CaptureTimeTimezone:  row.Fields.CaptureTimeTimezone,
				CaptureTimeOffset:    row.Fields.CaptureTimeOffset,
				WidthPX:              row.Fields.WidthPX, HeightPX: row.Fields.HeightPX,
				CameraMake:          row.Fields.CameraMake,
				CameraModel:         row.Fields.CameraModel,
				LensMake:            row.Fields.LensMake,
				LensModel:           row.Fields.LensModel,
				ISO:                 row.Fields.ISO,
				ExposureTimeSeconds: row.Fields.ExposureTimeSeconds,
				FNumber:             row.Fields.FNumber,
				ExposureBiasEV:      row.Fields.ExposureBiasEV,
				FocalLengthMM:       row.Fields.FocalLengthMM,
				Orientation:         row.Fields.Orientation,
				Previews:            PhotoPreviewSlots{Grid: slots["grid"], Fit: slots["fit"], Large: slots["large"]},
				Quality:             photoQualityWire(row),
			}
		}
		if page.Next != nil {
			wire.NextCursor, err = service.encodePhotoCursor(*page.Next)
			if err != nil {
				return nil, FromStoreError(err)
			}
		}
		return &struct{ Body PhotoBrowsePage }{Body: wire}, nil
	})
	huma.Register(api, huma.Operation{
		OperationID: "preparePhotoPreview", Method: http.MethodPost,
		Path:    "/api/v1/photos/assets/{asset_id}/preview",
		Summary: "Prepare a display preview or an assigned source grid preview",
	}, func(ctx context.Context, in *struct {
		AssetID string `path:"asset_id" format:"uuid"`
		Body    PreparePhotoPreviewRequest
	}) (*struct{ Body PhotoPreviewSlot }, error) {
		if in.Body.Size == "grid" && in.Body.PersonID == "" && in.Body.FaceID == "" {
			return nil, NewError(http.StatusUnprocessableEntity, "invalid_photo_query", "Grid previews require person_id or face_id.")
		}
		if in.Body.PersonID != "" && in.Body.FaceID != "" || in.Body.Size != "grid" && (in.Body.PersonID != "" || in.Body.FaceID != "") {
			return nil, NewError(http.StatusUnprocessableEntity, "invalid_photo_query", "Use one source grant, for grid previews only.")
		}
		ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
		defer cancel()
		recipe, err := processing.VisualPreviewRecipeForSize(in.Body.Size)
		if err != nil {
			return nil, err
		}
		var view photostore.VisualPreviewView
		err = gate.MutateContext(ctx, func() error {
			page, err := d.Store.ListPhotoAssets(ctx, photostore.PhotoBrowseRequest{
				Query: query.Query{V: 1, Syntax: "advanced", Mode: query.ModeLexical, Filters: query.Filters{AssetIDs: []string{in.AssetID}}, Sort: query.Sort{Field: "capture_time", Direction: "desc"}}, PageSize: 1, Hidden: in.Body.Hidden,
			}, nil)
			if err != nil {
				return err
			}
			if len(page.Items) != 1 {
				return corestore.ErrNotFound
			}
			if in.Body.FaceID != "" {
				if err := d.Store.FacePhotoPreviewSource(ctx, in.AssetID, in.Body.ContentVersionID, in.Body.FaceID); err != nil {
					return err
				}
			} else if in.Body.PersonID != "" {
				if err := d.Store.PersonPhotoPreviewSource(ctx, in.AssetID, in.Body.ContentVersionID, in.Body.PersonID); err != nil {
					return err
				}
			} else if page.Items[0].ContentVersionID != in.Body.ContentVersionID {
				return NewError(http.StatusConflict, "photo_display_changed", "The photo display changed. Refresh Library.")
			}
			view, err = processing.EnsureVisualPreview(ctx, d.Store, d.Blobs, in.Body.ContentVersionID, recipe)
			if err != nil {
				return err
			}
			view, err = d.Store.PhotoVisualPreviewByGeneration(ctx, in.AssetID, view.Generation.GenerationID, in.Body.PersonID, in.Body.FaceID)
			return err
		})
		if err != nil {
			if _, ok := errors.AsType[*Error](err); ok {
				return nil, err
			}
			if errors.Is(err, context.DeadlineExceeded) {
				return nil, NewError(http.StatusServiceUnavailable, "photo_preview_unavailable", "Preview preparation timed out. Retry.")
			}
			if errors.Is(err, context.Canceled) {
				return nil, NewError(http.StatusServiceUnavailable, "photo_preview_unavailable", "Preview preparation was canceled. Retry.")
			}
			if processing.IsSourceContentUnavailable(err) {
				return nil, NewError(http.StatusServiceUnavailable, "photo_preview_unavailable", "The photo source bytes are unavailable.")
			}
			return nil, workspaceQueryError(err)
		}
		slot := photoPreviewSlot(in.AssetID, string(view.Generation.Preview.State), &view.Generation)
		if slot.URL != "" && in.Body.PersonID != "" {
			slot.URL += "?person_id=" + in.Body.PersonID
		} else if in.Body.FaceID != "" && slot.URL != "" {
			slot.URL += "?face_id=" + in.Body.FaceID
		}
		return &struct{ Body PhotoPreviewSlot }{Body: slot}, nil
	})
	huma.Register(api, huma.Operation{
		OperationID: "readPhotoPreview", Method: http.MethodGet,
		Path:        "/api/v1/photos/assets/{asset_id}/previews/{generation_id}",
		Summary:     "Read verified bytes of an eligible exact photo preview",
		Description: "Returns 304 Not Modified without a body when If-None-Match matches an eligible generation. Private HTTP caches must revalidate before reuse.",
		Responses: map[string]*huma.Response{
			"200": {
				Description: "Verified JPEG preview",
				Content: map[string]*huma.MediaType{"image/jpeg": {
					Schema: &huma.Schema{Type: openAPIStringType, Format: openAPIBinaryFormat},
				}},
			},
			"304": {Description: "The cached preview is still eligible and unchanged"},
			"default": {Description: "Error", Content: map[string]*huma.MediaType{
				new(Error).ContentType("application/json"): {
					Schema: api.OpenAPI().Components.Schemas.Schema(reflect.TypeFor[Error](), true, ""),
				},
			}},
		},
	}, func(ctx context.Context, in *struct {
		AssetID      string `path:"asset_id"`
		GenerationID string `path:"generation_id"`
		IfNoneMatch  string `header:"If-None-Match"`
		PersonID     string `query:"person_id" format:"uuid"`
		FaceID       string `query:"face_id" format:"uuid"`
	}) (*huma.StreamResponse, error) {
		view, err := d.Store.PhotoVisualPreviewByGeneration(ctx, in.AssetID, in.GenerationID, in.PersonID, in.FaceID)
		if err != nil {
			return nil, FromStoreError(err)
		}
		output := view.Generation.Preview.Output
		if view.Generation.Preview.State != document.VisualPreviewReady || output == nil {
			return nil, FromStoreError(corestore.ErrNotFound)
		}
		if output.Size <= 0 || output.Size > webPreviewImageMaxBytes || output.MediaType != "image/jpeg" {
			return nil, NewError(http.StatusInternalServerError, "photo_preview_corrupt", "The photo preview has invalid output metadata.")
		}
		setCacheHeaders := func(hctx huma.Context) {
			hctx.SetHeader("ETag", strconv.Quote(in.GenerationID))
			hctx.SetHeader("Cache-Control", "private, no-cache")
			if view.Hidden || in.PersonID != "" || in.FaceID != "" {
				hctx.SetHeader("Cache-Control", "no-store")
			}
			hctx.SetHeader("Vary", "X-Api-Key, Authorization, Cookie, "+WebSessionHeader)
		}
		condition := conditional.Params{IfNoneMatch: strings.Split(in.IfNoneMatch, ",")}
		for i, value := range condition.IfNoneMatch {
			condition.IfNoneMatch[i] = strings.TrimSpace(value)
		}
		if condition.PreconditionFailed(in.GenerationID, time.Time{}) != nil {
			return &huma.StreamResponse{Body: func(hctx huma.Context) {
				setCacheHeaders(hctx)
				hctx.SetStatus(http.StatusNotModified)
			}}, nil
		}
		stream, size, err := d.Blobs.OpenStreamContext(ctx, output.BlobSHA256)
		if err != nil {
			return nil, NewError(http.StatusServiceUnavailable, "photo_preview_unavailable", "The photo preview bytes are unavailable.")
		}
		defer func() { _ = stream.Close() }()
		if size != output.Size {
			return nil, NewError(http.StatusInternalServerError, "photo_preview_corrupt", "The photo preview size disagrees with its generation.")
		}
		body, err := io.ReadAll(io.LimitReader(stream, size+1))
		if err != nil || int64(len(body)) != size || !stream.Verified() {
			return nil, NewError(http.StatusInternalServerError, "photo_preview_corrupt", "The photo preview failed verification.")
		}
		digest := sha256.Sum256(body)
		if hex.EncodeToString(digest[:]) != output.BlobSHA256 {
			return nil, NewError(http.StatusInternalServerError, "photo_preview_corrupt", "The photo preview digest disagrees with its generation.")
		}
		return &huma.StreamResponse{Body: func(hctx huma.Context) {
			setCacheHeaders(hctx)
			hctx.SetHeader("Content-Type", output.MediaType)
			hctx.SetHeader("Content-Length", strconv.FormatInt(size, 10))
			hctx.SetHeader("Content-Digest", contentDigest(digest[:]))
			hctx.SetHeader("X-Content-Type-Options", "nosniff")
			_, _ = hctx.BodyWriter().Write(body)
		}}, nil
	})
}

// photoRankingQuery keeps live and saved photo queries on the same browse path.
func photoRankingQuery(value query.Query) query.Query {
	if value.Mode != query.ModeLexical && strings.TrimSpace(value.Text) == "" {
		value.Mode = query.ModeLexical
	}
	if value.Mode != query.ModeLexical {
		value.Sort = query.Sort{Field: "relevance", Direction: "desc"}
	}
	return value
}

func photoRankingRequest(value query.Query, hidden bool, coverage photostore.CoverageSelection) photostore.PhotoBrowseRequest {
	return photostore.PhotoBrowseRequest{Query: value, Hidden: hidden, Coverage: coverage, SourceMetadataFingerprint: processing.SourceMetadataExtractorFingerprint}
}

type photoCursorPayload struct {
	Type     string                         `json:"type"`
	IssuedAt int64                          `json:"iat"`
	Position photostore.PhotoBrowsePosition `json:"position"`
}

func (service *documentQueryService) encodePhotoCursor(position photostore.PhotoBrowsePosition) (string, error) {
	payload, err := json.Marshal(photoCursorPayload{Type: "photo-v2", IssuedAt: service.now().Unix(), Position: position})
	if err != nil {
		return "", fmt.Errorf("encode photo cursor: %w", err)
	}
	cursor := service.signCursorEnvelope(payload)
	if len(cursor) > MaxDocumentCursorBytes {
		return "", corestore.ErrInvalidPhotoCursor
	}
	return cursor, nil
}

func (service *documentQueryService) decodePhotoCursor(raw string) (photoCursorPayload, error) {
	payload, err := service.verifyCursorEnvelope(raw)
	if err != nil {
		return photoCursorPayload{}, fmt.Errorf("%w: %w", corestore.ErrInvalidPhotoCursor, err)
	}
	var cursor photoCursorPayload
	if err := json.Unmarshal(payload, &cursor, json.RejectUnknownMembers(true)); err != nil {
		return photoCursorPayload{}, corestore.ErrInvalidPhotoCursor
	}
	position := cursor.Position
	if cursor.Type != "photo-v2" || query.ValidateTextOperand("asset", position.AssetID) != nil ||
		len(position.Key) > photostore.MaxPhotoSortKeyBytes || len(position.QueryIdentity) != 64 ||
		position.Missing && position.Key != "" || position.Total < 0 {
		return photoCursorPayload{}, corestore.ErrInvalidPhotoCursor
	}
	if _, err := hex.DecodeString(position.QueryIdentity); err != nil {
		return photoCursorPayload{}, corestore.ErrInvalidPhotoCursor
	}
	now := service.now()
	issued := time.Unix(cursor.IssuedAt, 0)
	if now.Before(issued) {
		return photoCursorPayload{}, corestore.ErrInvalidPhotoCursor
	}
	if !now.Before(issued.Add(documentCursorTTL)) {
		return photoCursorPayload{}, corestore.ErrDocumentCursorExpired
	}
	return cursor, nil
}

func photoQualityWire(row photostore.PhotoBrowseRow) *PhotoQuality {
	if row.Kind != "photo" {
		return nil
	}
	q, preview := &PhotoQuality{State: "pending", Signals: row.Quality}, row.Previews["grid"]
	if row.Quality != nil {
		q.State, q.FaceReports = "ready", row.Quality.FaceReports
	}
	if row.QualityUnavailable || row.Quality == nil && (preview.State == "unsupported" || preview.State == "failed") {
		q.State, q.Signals = "unavailable", nil
	}
	return q
}

func photoPreviewSlot(assetID, state string, generation *processingstore.VisualPreviewGeneration) PhotoPreviewSlot {
	slot := PhotoPreviewSlot{State: state}
	if generation == nil {
		return slot
	}
	slot.GenerationID = generation.GenerationID
	if state == "ready" {
		output := generation.Preview.Output
		slot.URL = fmt.Sprintf("/api/v1/photos/assets/%s/previews/%s", assetID, generation.GenerationID)
		slot.SHA256 = output.BlobSHA256
		slot.Size, slot.Width, slot.Height = &output.Size, &output.Width, &output.Height
		slot.MediaType = output.MediaType
	}
	return slot
}
