package routes

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"broll-rs/pkg/config"
	"broll-rs/pkg/models"
	"broll-rs/pkg/services"
	"broll-rs/templates"
	"github.com/go-chi/chi/v5"
	"github.com/go-chi/chi/v5/middleware"
	"github.com/google/uuid"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

type App struct {
	DB     *gorm.DB
	Config config.Config
	HTTP   *http.Client
}

func NewRouter(app *App) http.Handler {
	r := chi.NewRouter()
	r.Use(middleware.Logger)
	r.Use(func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("X-Content-Type-Options", "nosniff")
			if r.Body != nil {
				r.Body = http.MaxBytesReader(w, r.Body, 16<<10)
			}
			next.ServeHTTP(w, r)
		})
	})
	r.Use(middleware.Recoverer)
	r.Use(app.requireLocalAccess)
	r.Use(http.NewCrossOriginProtection().Handler)

	// Static / UI
	r.Get("/", app.handleIndex)
	r.Get("/app.css", app.handleAppCSS)
	r.Get("/app.js", app.handleAppJS)
	r.Get("/alpine-3.13.3.min.js", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/javascript; charset=utf-8")
		w.Header().Set("Cache-Control", "public, max-age=31536000, immutable")
		_, _ = w.Write([]byte(templates.AlpineJS))
	})

	// API
	r.Route("/api", func(r chi.Router) {
		r.Get("/search", app.handleSearch)

		r.Post("/download", app.handleStartDownload)
		r.Get("/download/status/{id}", app.handleDownloadStatus)
		r.Post("/download/retry/{id}", app.handleDownloadRetry)

		r.Get("/library", app.handleListLibrary)
		r.Delete("/library/{id}", app.handleDeleteLibrary)
		r.Patch("/library/{id}/tags", app.handleUpdateTags)
		r.Patch("/library/{id}", app.handleClipDetails)
		r.Put("/projects/{project}/clips/{clip}", app.handleProjectClip)
		r.Delete("/projects/{project}/clips/{clip}", app.handleProjectClip)
		r.Get("/projects/{project}/beats", app.handleListBeats)
		r.Post("/projects/{project}/beats", app.handleCreateBeat)
		r.Put("/projects/{project}/beats/{beat}", app.handleEditBeat)
		r.Delete("/projects/{project}/beats/{beat}", app.handleDeleteBeat)
		r.Put("/projects/{project}/beats/{beat}/clips/{clip}", app.handleBeatClip)
		r.Delete("/projects/{project}/beats/{beat}/clips/{clip}", app.handleBeatClip)
		r.Get("/projects/{project}/export", app.handleExport)
		r.Get("/library/file/{id}", app.handleServeFile)

		r.Get("/projects", app.handleListProjects)
		r.Post("/projects", app.handleCreateProject)
		r.Delete("/projects/{id}", app.handleDeleteProject)
	})

	return r
}

func jsonResponse(w http.ResponseWriter, status int, data interface{}) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(data)
}

func jsonError(w http.ResponseWriter, status int, msg string) {
	jsonResponse(w, status, map[string]string{"error": msg})
}

func (app *App) handleIndex(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.Header().Set("Cache-Control", "no-cache, no-store, must-revalidate")
	_, _ = w.Write([]byte(templates.IndexHTML))
}

func (app *App) handleAppCSS(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "text/css; charset=utf-8")
	w.Header().Set("Cache-Control", "no-cache, no-store, must-revalidate")
	_, _ = w.Write([]byte(templates.AppCSS))
}

func (app *App) handleAppJS(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "application/javascript; charset=utf-8")
	w.Header().Set("Cache-Control", "no-cache, no-store, must-revalidate")
	_, _ = w.Write([]byte(templates.AppJS))
}

type searchBatch struct {
	source  string
	status  string
	results []models.VideoResult
}

func (app *App) handleSearch(w http.ResponseWriter, r *http.Request) {
	q := strings.TrimSpace(r.URL.Query().Get("q"))
	if q == "" || len(q) > 300 {
		jsonError(w, http.StatusBadRequest, "Enter a search query of up to 300 bytes")
		return
	}
	sources := []string{"pexels", "pixabay", "archive", "youtube"}
	if r.URL.Query().Has("sources") {
		sources = strings.Split(r.URL.Query().Get("sources"), ",")
	}

	start := time.Now()
	batchChan := make(chan searchBatch, 4)
	var wg sync.WaitGroup
	seen := make(map[string]bool)
	for _, source := range sources {
		source = strings.TrimSpace(source)
		if seen[source] || (source != "pexels" && source != "pixabay" && source != "archive" && source != "youtube") {
			continue
		}
		seen[source] = true
		wg.Go(func() {
			timeout := 15 * time.Second
			if source == "youtube" {
				timeout = 45 * time.Second
			}
			ctx, cancel := context.WithTimeout(r.Context(), timeout)
			defer cancel()
			batchChan <- app.searchProvider(ctx, source, q)
		})
	}

	go func() {
		wg.Wait()
		close(batchChan)
	}()

	flusher, isFlusher := w.(http.Flusher)
	isStream := isFlusher && (strings.Contains(r.Header.Get("Accept"), "text/event-stream") ||
		r.URL.Query().Get("stream") == "true" ||
		r.URL.Query().Get("stream") == "1")

	if isStream {
		w.Header().Set("Content-Type", "text/event-stream")
		w.Header().Set("Cache-Control", "no-cache")
		w.Header().Set("Connection", "keep-alive")
		w.Header().Set("X-Accel-Buffering", "no")
		w.WriteHeader(http.StatusOK)
		flusher.Flush()

		totalResults := 0
		for {
			select {
			case <-r.Context().Done():
				return
			case batch, ok := <-batchChan:
				if !ok {
					log.Printf("[search] stream finished: %d results in %s", totalResults, time.Since(start).Round(time.Millisecond))
					fmt.Fprintf(w, "event: done\ndata: {}\n\n")
					flusher.Flush()
					return
				}
				if err := app.saveSearchBatch(batch); err != nil {
					log.Printf("Store search results: %v", err)
					batch.status, batch.results = "failed", nil
				}
				status, _ := json.Marshal(map[string]string{"source": batch.source, "status": batch.status})
				if _, err := fmt.Fprintf(w, "event: provider\ndata: %s\n\n", status); err != nil {
					return
				}
				flusher.Flush()
				totalResults += len(batch.results)
				if len(batch.results) > 0 {
					data, err := json.Marshal(batch.results)
					if err == nil {
						fmt.Fprintf(w, "event: results\ndata: %s\n\n", data)
						flusher.Flush()
					}
				}
			}
		}
	}

	combined := []models.VideoResult{}
	for batch := range batchChan {
		if err := app.saveSearchBatch(batch); err != nil {
			jsonError(w, http.StatusInternalServerError, "Could not store search results")
			return
		}
		combined = append(combined, batch.results...)
	}
	log.Printf("[search] total: %d results in %s", len(combined), time.Since(start).Round(time.Millisecond))
	jsonResponse(w, http.StatusOK, combined)
}

func (app *App) searchProvider(ctx context.Context, source, q string) searchBatch {
	batch := searchBatch{source: source, status: "ready"}
	var err error
	switch source {
	case "pexels":
		if app.Config.PexelsAPIKey == "" {
			batch.status = "unconfigured"
			return batch
		}
		batch.results, err = services.DoPexelsSearch(ctx, app.HTTP, "https://api.pexels.com/videos/search", app.Config.PexelsAPIKey, q, 8)
	case "pixabay":
		if app.Config.PixabayAPIKey == "" {
			batch.status = "unconfigured"
			return batch
		}
		batch.results, err = services.DoPixabaySearch(ctx, app.HTTP, "https://pixabay.com/api/videos/", app.Config.PixabayAPIKey, q, 8)
	case "archive":
		batch.results, err = services.DoArchiveSearch(ctx, app.HTTP, services.ArchiveSearchURL, q, 6)
	case "youtube":
		batch.results, err = services.DoYouTubeSearch(ctx, q, 4, app.Config.YouTubeCookiesBrowser)
	}
	switch {
	case errors.Is(ctx.Err(), context.DeadlineExceeded):
		batch.status = "timed out"
	case err != nil:
		log.Printf("Search %s: %T", source, err)
		batch.status = "failed"
	case len(batch.results) == 0:
		batch.status = "no matches"
	}
	return batch
}

func (app *App) getLibraryVideoByID(id string) (*models.LibraryVideo, error) {
	var rec models.LibraryVideo
	err := app.DB.Table("videos v").
		Select("v.*, p.name as project_name").
		Joins("LEFT JOIN projects p ON v.project_id = p.id").
		Where("v.id = ?", id).
		Scan(&rec).Error
	if err != nil || rec.ID == "" {
		return nil, gorm.ErrRecordNotFound
	}
	return &rec, nil
}

func (app *App) saveSearchBatch(batch searchBatch) error {
	if len(batch.results) == 0 {
		return nil
	}
	clips := make([]models.SearchClip, 0, len(batch.results))
	ids := make([]string, 0, len(batch.results))
	for _, result := range batch.results {
		clips = append(clips, models.SearchClip{VideoResult: result})
		ids = append(ids, result.ID)
	}
	if err := app.DB.Clauses(clause.OnConflict{
		Columns: []clause.Column{{Name: "id"}},
		DoUpdates: clause.AssignmentColumns([]string{
			"source", "duration", "thumbnail", "preview_url", "download_url", "license",
			"source_url", "creator", "license_url", "width", "height",
		}),
	}).Create(&clips).Error; err != nil {
		return err
	}

	var saved []models.SearchClip
	if err := app.DB.Select("id", "title").Find(&saved, "id IN ?", ids).Error; err != nil {
		return err
	}
	titles := make(map[string]string, len(saved))
	for _, clip := range saved {
		titles[clip.ID] = clip.Title
	}
	for i := range batch.results {
		batch.results[i].Title = titles[batch.results[i].ID]
	}
	return nil
}

func (app *App) handleStartDownload(w http.ResponseWriter, r *http.Request) {
	var req models.DownloadRequest
	r.Body = http.MaxBytesReader(w, r.Body, 4096)
	decoder := json.NewDecoder(r.Body)
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&req); err != nil || req.ID == "" || len(req.ID) > 220 || decoder.Decode(new(json.RawMessage)) != io.EOF {
		jsonError(w, http.StatusBadRequest, "Expected a clip ID and optional project ID")
		return
	}

	err := app.DB.WithContext(r.Context()).Transaction(func(tx *gorm.DB) error {
		var clip models.LibraryVideo
		err := tx.First(&clip, "id = ?", req.ID).Error
		if errors.Is(err, gorm.ErrRecordNotFound) {
			var cleanup models.MediaCleanup
			switch err := tx.Select("clip_id").First(&cleanup, "clip_id = ?", req.ID).Error; {
			case err == nil:
				return errMediaCleanup
			case !errors.Is(err, gorm.ErrRecordNotFound):
				return err
			}
			var candidate models.SearchClip
			if err := tx.First(&candidate, "id = ?", req.ID).Error; err != nil {
				return err
			}
			if candidate.DownloadURL == nil || *candidate.DownloadURL == "" {
				return errNoDownload
			}
			clip = models.LibraryVideo{
				ID: candidate.ID, Title: candidate.Title, Source: candidate.Source,
				Thumbnail: candidate.Thumbnail, Duration: candidate.Duration, OriginalURL: candidate.DownloadURL,
				SourceURL: candidate.SourceURL, Creator: candidate.Creator, License: candidate.License,
				LicenseURL: candidate.LicenseURL, Status: "pending",
				CreatedAt: time.Now().UTC().Format(time.RFC3339Nano),
			}
			if err := tx.Clauses(clause.OnConflict{DoNothing: true}).Create(&clip).Error; err != nil {
				return err
			}
		} else if err != nil {
			return err
		}
		if req.ProjectID != nil && *req.ProjectID != "" {
			return addProjectClip(tx, *req.ProjectID, req.ID)
		}
		return nil
	})
	if err != nil {
		switch {
		case errors.Is(err, gorm.ErrRecordNotFound):
			jsonError(w, http.StatusNotFound, "Clip or project not found")
		case errors.Is(err, errMediaCleanup):
			jsonError(w, http.StatusConflict, "Previous media removal is pending. Try again shortly.")
		case errors.Is(err, errNoDownload):
			jsonError(w, http.StatusUnprocessableEntity, "This result has no downloadable media")
		default:
			log.Printf("Queue download: %v", err)
			jsonError(w, http.StatusInternalServerError, "Could not queue download")
		}
		return
	}

	record, err := app.getLibraryVideoByID(req.ID)
	if err != nil {
		jsonError(w, http.StatusInternalServerError, "Could not load download")
		return
	}
	jsonResponse(w, http.StatusOK, record)
}

var errNoDownload = errors.New("no downloadable media")
var errMediaCleanup = errors.New("media cleanup pending")

func addProjectClip(tx *gorm.DB, projectID, clipID string) error {
	var project models.Project
	if err := tx.First(&project, "id = ?", projectID).Error; err != nil {
		return err
	}
	return tx.Clauses(clause.OnConflict{DoNothing: true}).Create(&models.ProjectClip{ProjectID: projectID, ClipID: clipID}).Error
}

func (app *App) handleDownloadRetry(w http.ResponseWriter, r *http.Request) {
	id := chi.URLParam(r, "id")
	record, err := app.getLibraryVideoByID(id)
	if err != nil {
		jsonError(w, http.StatusNotFound, "Download not found")
		return
	}
	updates := map[string]any{"status": "pending", "job_error": ""}
	var candidate models.SearchClip
	if err := app.DB.First(&candidate, "id = ?", id).Error; err == nil && candidate.DownloadURL != nil && *candidate.DownloadURL != "" {
		record.OriginalURL = candidate.DownloadURL
		updates["original_url"] = candidate.DownloadURL
	}
	if record.OriginalURL == nil || *record.OriginalURL == "" {
		jsonError(w, http.StatusBadRequest, "Search for this clip again to recover its source")
		return
	}
	res := app.DB.Model(&models.LibraryVideo{}).Where("id = ? AND status = ?", id, "error").Updates(updates)
	if res.Error != nil {
		jsonError(w, http.StatusInternalServerError, "Could not queue retry")
		return
	}
	if res.RowsAffected == 0 {
		jsonError(w, http.StatusBadRequest, "Only failed downloads can be retried")
		return
	}
	record.Status, record.JobError = "pending", ""
	jsonResponse(w, http.StatusOK, record)
}

func (app *App) handleDownloadStatus(w http.ResponseWriter, r *http.Request) {
	id := chi.URLParam(r, "id")
	var vid models.LibraryVideo
	err := app.DB.Select("id, status, job_error").Where("id = ?", id).First(&vid).Error
	if err != nil {
		jsonError(w, http.StatusNotFound, fmt.Sprintf("No download record for id=%s", id))
		return
	}

	resp := models.StatusResponse{
		ID:       vid.ID,
		Status:   vid.Status,
		JobError: vid.JobError,
	}
	jsonResponse(w, http.StatusOK, resp)
}

func (app *App) handleListLibrary(w http.ResponseWriter, r *http.Request) {
	projectID := r.URL.Query().Get("project_id")

	videos := []models.LibraryVideo{}
	var memberships []models.ProjectClip
	err := app.DB.WithContext(r.Context()).Transaction(func(tx *gorm.DB) error {
		query := tx.Table("videos v").
			Select("v.*, p.name as project_name").
			Joins("LEFT JOIN projects p ON v.project_id = p.id")
		if projectID != "" {
			query = query.Where("v.project_id = ? OR EXISTS (SELECT 1 FROM project_clips WHERE clip_id = v.id AND project_id = ?)", projectID, projectID)
		}
		if err := query.Session(&gorm.Session{}).Order("v.created_at DESC").Scan(&videos).Error; err != nil {
			return err
		}
		if len(videos) == 0 {
			return nil
		}
		// Reuse the filter without binding one SQL parameter per returned clip.
		return tx.Where("clip_id IN (?)", query.Select("v.id")).Find(&memberships).Error
	})
	if err != nil {
		log.Printf("List library: %v", err)
		jsonError(w, http.StatusInternalServerError, "Could not load library")
		return
	}

	byClip := make(map[string][]string)
	for _, member := range memberships {
		byClip[member.ClipID] = append(byClip[member.ClipID], member.ProjectID)
	}
	for i := range videos {
		videos[i].ProjectIDs = byClip[videos[i].ID]
	}
	jsonResponse(w, http.StatusOK, videos)
}

func (app *App) handleDeleteLibrary(w http.ResponseWriter, r *http.Request) {
	id := chi.URLParam(r, "id")
	err := app.DB.WithContext(r.Context()).Transaction(func(tx *gorm.DB) error {
		var vid models.LibraryVideo
		if err := tx.First(&vid, "id = ?", id).Error; err != nil {
			if !errors.Is(err, gorm.ErrRecordNotFound) {
				return err
			}
			// A repeated DELETE can retry an unlink that failed after catalog removal.
			return tx.First(&models.MediaCleanup{}, "clip_id = ?", id).Error
		}
		if vid.Status == "downloading" || vid.Status == "pending" {
			return errActiveDownload
		}
		if vid.Filepath != nil && *vid.Filepath != "" {
			if err := services.ValidateMediaRemoval(app.Config.DownloadsDir, *vid.Filepath); err != nil {
				return err
			}
			if err := tx.Create(&models.MediaCleanup{ClipID: id, Path: *vid.Filepath}).Error; err != nil {
				return err
			}
		}
		if err := tx.Delete(&models.ProjectClip{}, "clip_id = ?", id).Error; err != nil {
			return err
		}
		if err := tx.Delete(&models.BeatClip{}, "clip_id = ?", id).Error; err != nil {
			return err
		}
		return tx.Delete(&vid).Error
	})
	if errors.Is(err, gorm.ErrRecordNotFound) {
		jsonError(w, http.StatusNotFound, "Clip not found")
		return
	}
	if errors.Is(err, errActiveDownload) {
		jsonError(w, http.StatusConflict, "Wait for the download to finish")
		return
	}
	if err != nil {
		log.Printf("Delete clip: %v", err)
		jsonError(w, http.StatusInternalServerError, "Could not remove clip")
		return
	}
	if err := services.CompleteMediaCleanup(r.Context(), app.DB, app.Config.DownloadsDir, id); err != nil {
		log.Printf("Clean up media for %s: %v", id, err)
		jsonError(w, http.StatusInternalServerError, "Clip removed from the catalog. Media cleanup will retry.")
		return
	}
	jsonResponse(w, http.StatusOK, map[string]string{"deleted": id})
}

var errActiveDownload = errors.New("active download")

func (app *App) handleUpdateTags(w http.ResponseWriter, r *http.Request) {
	id := chi.URLParam(r, "id")
	var body models.TagUpdate
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		jsonError(w, http.StatusBadRequest, "Invalid request body")
		return
	}

	res := app.DB.Model(&models.LibraryVideo{}).
		Where("id = ?", id).
		Update("tags", body.Tags)

	if res.Error != nil {
		jsonError(w, http.StatusInternalServerError, res.Error.Error())
		return
	}
	if res.RowsAffected == 0 {
		jsonError(w, http.StatusNotFound, fmt.Sprintf("id=%s", id))
		return
	}

	jsonResponse(w, http.StatusOK, map[string]string{"id": id, "tags": body.Tags})
}

func (app *App) openClipFile(clip models.LibraryVideo) (*os.File, error) {
	if clip.Status != "complete" || clip.Filepath == nil {
		return nil, os.ErrNotExist
	}
	root, relative, err := services.OpenMediaRoot(app.Config.DownloadsDir, *clip.Filepath)
	if err != nil {
		return nil, err
	}
	defer root.Close()
	return root.Open(relative)
}

func (app *App) handleServeFile(w http.ResponseWriter, r *http.Request) {
	var vid models.LibraryVideo
	if err := app.DB.First(&vid, "id = ?", chi.URLParam(r, "id")).Error; err != nil {
		jsonError(w, http.StatusNotFound, "Clip not found")
		return
	}
	file, err := app.openClipFile(vid)
	if err != nil {
		jsonError(w, http.StatusNotFound, "Media file unavailable")
		return
	}
	defer file.Close()
	info, err := file.Stat()
	if err != nil || !info.Mode().IsRegular() {
		jsonError(w, http.StatusNotFound, "Media file unavailable")
		return
	}
	w.Header().Set("X-Content-Type-Options", "nosniff")
	switch strings.ToLower(filepath.Ext(info.Name())) {
	case ".mp4", ".m4v":
		w.Header().Set("Content-Type", "video/mp4")
	case ".webm":
		w.Header().Set("Content-Type", "video/webm")
	case ".mov":
		w.Header().Set("Content-Type", "video/quicktime")
	default:
		w.Header().Set("Content-Type", "application/octet-stream")
	}
	http.ServeContent(w, r, info.Name(), info.ModTime(), file)
}

func (app *App) handleListProjects(w http.ResponseWriter, r *http.Request) {
	var projects []models.Project
	if err := app.DB.Order("created_at DESC").Find(&projects).Error; err != nil {
		jsonError(w, http.StatusInternalServerError, err.Error())
		return
	}
	if projects == nil {
		projects = []models.Project{}
	}
	jsonResponse(w, http.StatusOK, projects)
}

func (app *App) handleCreateProject(w http.ResponseWriter, r *http.Request) {
	var req models.CreateProjectRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		jsonError(w, http.StatusBadRequest, "Invalid request body")
		return
	}

	name := strings.TrimSpace(req.Name)
	if name == "" {
		jsonError(w, http.StatusBadRequest, "Project name cannot be empty")
		return
	}

	slug := models.Slugify(name)
	if slug == "" {
		jsonError(w, http.StatusBadRequest, "Project name produces an empty slug")
		return
	}

	id := uuid.New().String()
	now := time.Now().UTC().Format(time.RFC3339)

	proj := models.Project{
		ID:        id,
		Name:      name,
		Slug:      slug,
		CreatedAt: now,
	}

	if err := app.DB.Create(&proj).Error; err != nil {
		if strings.Contains(err.Error(), "UNIQUE") || strings.Contains(err.Error(), "unique") {
			jsonError(w, http.StatusBadRequest, fmt.Sprintf("Project '%s' already exists", name))
			return
		}
		jsonError(w, http.StatusInternalServerError, err.Error())
		return
	}

	jsonResponse(w, http.StatusOK, proj)
}

func (app *App) handleDeleteProject(w http.ResponseWriter, r *http.Request) {
	id := chi.URLParam(r, "id")
	err := app.DB.Transaction(func(tx *gorm.DB) error {
		res := tx.Delete(&models.Project{}, "id = ?", id)
		if res.Error != nil {
			return res.Error
		}
		if res.RowsAffected == 0 {
			return gorm.ErrRecordNotFound
		}
		if err := tx.Model(&models.LibraryVideo{}).Where("project_id = ?", id).Update("project_id", nil).Error; err != nil {
			return err
		}
		if err := tx.Delete(&models.ProjectClip{}, "project_id = ?", id).Error; err != nil {
			return err
		}
		beats := tx.Model(&models.Beat{}).Select("id").Where("project_id = ?", id)
		if err := tx.Delete(&models.BeatClip{}, "beat_id IN (?)", beats).Error; err != nil {
			return err
		}
		return tx.Delete(&models.Beat{}, "project_id = ?", id).Error
	})
	if errors.Is(err, gorm.ErrRecordNotFound) {
		jsonError(w, http.StatusNotFound, "Project not found")
		return
	}
	if err != nil {
		log.Printf("Delete project: %v", err)
		jsonError(w, http.StatusInternalServerError, "Could not delete project")
		return
	}
	jsonResponse(w, http.StatusOK, map[string]string{"deleted": id})
}
