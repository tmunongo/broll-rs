package routes_test

import (
	"archive/zip"
	"bytes"
	"encoding/csv"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"broll-rs/pkg/db"
	"broll-rs/pkg/models"
	"broll-rs/pkg/routes"
	"broll-rs/templates"
)

func TestCatalogAndExportWorkflow(t *testing.T) {
	app := testApp(t)
	router := routes.NewRouter(app)
	request := func(method, path string, body any, status int) *httptest.ResponseRecorder {
		t.Helper()
		payload, err := json.Marshal(body)
		if err != nil {
			t.Fatal(err)
		}
		req := httptest.NewRequest(method, "http://localhost"+path, bytes.NewReader(payload))
		rr := executeRequest(router, req)
		if rr.Code != status {
			t.Fatalf("%s %s: got %d, want %d. %s", method, path, rr.Code, status, rr.Body.String())
		}
		return rr
	}

	var project, reuse models.Project
	parseJSON(t, request(http.MethodPost, "/api/projects", map[string]string{"name": "Rain story"}, 200), &project)
	parseJSON(t, request(http.MethodPost, "/api/projects", map[string]string{"name": "Second edit"}, 200), &reuse)
	projectPath := "/api/projects/" + project.ID

	sourcePage, media, license := "https://pexels.com/video/rain/", "https://videos.pexels.com/rain.mp4", "Pexels License"
	duration := 10.0
	search := models.SearchClip{VideoResult: models.VideoResult{
		ID: "pexels_123", Source: "pexels", Title: "Rain on a window", DownloadURL: &media,
		SourceURL: sourcePage, Creator: "Example creator", License: &license, Duration: &duration,
	}}
	if err := app.DB.Create(&search).Error; err != nil {
		t.Fatal(err)
	}

	request(http.MethodPost, "/api/download", map[string]string{"id": search.ID, "download_url": media}, 400)
	var beat models.Beat
	parseJSON(t, request(http.MethodPost, projectPath+"/beats", map[string]string{"description": "Opening line"}, 201), &beat)
	pickPath := projectPath + "/beats/" + beat.ID + "/clips/" + search.ID
	request(http.MethodPut, pickPath, map[string]any{"selected": true, "out": 11}, 400)
	request(http.MethodPut, pickPath, map[string]bool{"selected": true}, 204)
	request(http.MethodGet, projectPath+"/export", nil, 409)

	var saved models.LibraryVideo
	parseJSON(t, request(http.MethodPost, "/api/download", models.DownloadRequest{ID: search.ID, ProjectID: &project.ID}, 200), &saved)
	if saved.SourceURL != sourcePage || saved.License == nil || *saved.License != license || saved.Reviewed {
		t.Fatalf("unexpected saved provenance: %+v", saved)
	}
	request(http.MethodPost, "/api/download", models.DownloadRequest{ID: search.ID, ProjectID: &reuse.ID}, 200)

	local := filepath.Join(app.Config.DownloadsDir, "fixture.mp4")
	if err := os.WriteFile(local, []byte("media fixture"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := app.DB.Model(&saved).Updates(map[string]any{"status": "complete", "filepath": local}).Error; err != nil {
		t.Fatal(err)
	}
	request(http.MethodPut, pickPath, map[string]any{"selected": true, "in": 3.25, "out": 7}, 204)
	if err := app.DB.Model(&saved).Update("duration", 6).Error; err != nil {
		t.Fatal(err)
	}
	request(http.MethodGet, projectPath+"/export?check=1", nil, 409)
	if err := app.DB.Model(&saved).Update("duration", duration).Error; err != nil {
		t.Fatal(err)
	}
	request(http.MethodGet, projectPath+"/export?check=1", nil, 204)
	request(http.MethodPatch, "/api/library/"+search.ID, map[string]any{"reviewed": true, "tags": "rain", "notes": "Opening shot"}, 204)
	request(http.MethodGet, projectPath+"/export?check=1", nil, 204)

	archive := request(http.MethodGet, projectPath+"/export", nil, 200)
	unzip, err := zip.NewReader(bytes.NewReader(archive.Body.Bytes()), int64(archive.Body.Len()))
	if err != nil {
		t.Fatal(err)
	}
	entries := make(map[string]string)
	for _, entry := range unzip.File {
		reader, err := entry.Open()
		if err != nil {
			t.Fatal(err)
		}
		data, err := io.ReadAll(reader)
		reader.Close()
		if err != nil {
			t.Fatal(err)
		}
		entries[entry.Name] = string(data)
	}
	records, err := csv.NewReader(strings.NewReader(entries["shot-list.csv"])).ReadAll()
	if err != nil || len(records) != 2 {
		t.Fatalf("shot list: %v, %v", records, err)
	}
	if records[1][3] != "3.25" || records[1][4] != "7" || records[1][9] != "Reviewed" || entries[records[1][1]] != "media fixture" ||
		!strings.Contains(entries["credits.txt"], sourcePage) {
		t.Fatalf("unexpected archive: %v", entries)
	}

	var shared []models.LibraryVideo
	parseJSON(t, request(http.MethodGet, "/api/library?project_id="+reuse.ID, nil, 200), &shared)
	if len(shared) != 1 || len(shared[0].ProjectIDs) != 2 {
		t.Fatalf("filtered response must include both memberships: %+v", shared)
	}
	request(http.MethodDelete, projectPath, nil, 200)
	var library []models.LibraryVideo
	parseJSON(t, request(http.MethodGet, "/api/library?project_id="+reuse.ID, nil, 200), &library)
	if len(library) != 1 || len(library[0].ProjectIDs) != 1 || library[0].ProjectIDs[0] != reuse.ID {
		t.Fatalf("expected clip to survive in second project: %+v", library)
	}
	if rr := request(http.MethodGet, "/api/library/file/"+search.ID, nil, 200); rr.Body.String() != "media fixture" {
		t.Fatal("media did not survive project removal")
	}
}

func TestLocalAccessRejectsUntrustedHost(t *testing.T) {
	app := testApp(t)
	router := routes.NewRouter(app)
	req := httptest.NewRequest(http.MethodGet, "http://example.com/api/library", nil)
	rr := httptest.NewRecorder()
	router.ServeHTTP(rr, req)
	if rr.Code != http.StatusForbidden {
		t.Fatalf("status = %d, want 403", rr.Code)
	}
}

func TestDownloadRejectsTrailingValuesAndOversizedWhitespace(t *testing.T) {
	app := testApp(t)
	router := routes.NewRouter(app)
	media := "https://videos.pexels.com/clip.mp4"
	candidate := models.SearchClip{VideoResult: models.VideoResult{ID: "pexels_123", DownloadURL: &media}}
	if err := app.DB.Create(&candidate).Error; err != nil {
		t.Fatal(err)
	}
	body := `{"id":"pexels_123"}`
	for _, tc := range []struct {
		suffix string
		status int
	}{{" null", 400}, {" {}", 400}, {strings.Repeat(" ", 4096), 400}, {" \n\t", 200}} {
		req := httptest.NewRequest(http.MethodPost, "/api/download", strings.NewReader(body+tc.suffix))
		if rr := executeRequest(router, req); rr.Code != tc.status {
			t.Errorf("request with %q (%d bytes): got %d, want %d", strings.TrimSpace(tc.suffix), len(tc.suffix), rr.Code, tc.status)
		}
	}
}

func TestRetryPreservesStoredURLWhenCandidateIsEmpty(t *testing.T) {
	app := testApp(t)
	stored, empty := "https://videos.pexels.com/clip.mp4", ""
	clip := models.LibraryVideo{ID: "pexels_123", Source: "pexels", Status: "error", OriginalURL: &stored}
	if err := app.DB.Create(&clip).Error; err != nil {
		t.Fatal(err)
	}
	if err := app.DB.Create(&models.SearchClip{VideoResult: models.VideoResult{ID: clip.ID, DownloadURL: &empty}}).Error; err != nil {
		t.Fatal(err)
	}
	req := httptest.NewRequest(http.MethodPost, "/api/download/retry/"+clip.ID, nil)
	if rr := executeRequest(routes.NewRouter(app), req); rr.Code != 200 {
		t.Fatalf("retry: %d %s", rr.Code, rr.Body.String())
	}
	clip = models.LibraryVideo{}
	if err := app.DB.First(&clip, "id = ?", "pexels_123").Error; err != nil || clip.OriginalURL == nil || *clip.OriginalURL != stored || clip.Status != "pending" {
		t.Fatalf("stored clip: %+v (%v)", clip, err)
	}
}

func TestMigratedClipUnlinkSurvivesRestart(t *testing.T) {
	app := testApp(t)
	path := filepath.Join(t.TempDir(), "library.db")
	catalog, err := db.InitDB(path)
	if err != nil {
		t.Fatal(err)
	}
	id, clipID := "p1", "archive_old"
	if err := catalog.Create(&models.Project{ID: id, Name: "Legacy", Slug: "legacy"}).Error; err != nil {
		t.Fatal(err)
	}
	clip := models.LibraryVideo{ID: clipID, Source: "archive", Status: "complete", ProjectID: &id}
	if err := catalog.Create(&clip).Error; err != nil {
		t.Fatal(err)
	}
	restart := func() http.Handler {
		t.Helper()
		if pool, err := catalog.DB(); err != nil {
			t.Fatal(err)
		} else if err := pool.Close(); err != nil {
			t.Fatal(err)
		}
		catalog, err = db.InitDB(path)
		if err != nil {
			t.Fatal(err)
		}
		app.DB = catalog
		return routes.NewRouter(app)
	}
	t.Cleanup(func() {
		if pool, err := catalog.DB(); err == nil {
			pool.Close()
		}
	})
	filtered := func(router http.Handler) []models.LibraryVideo {
		t.Helper()
		rr := executeRequest(router, httptest.NewRequest(http.MethodGet, "/api/library?project_id="+id, nil))
		if rr.Code != http.StatusOK {
			t.Fatalf("list library: %d %s", rr.Code, rr.Body.String())
		}
		var list []models.LibraryVideo
		parseJSON(t, rr, &list)
		return list
	}
	router := restart()
	if list := filtered(router); len(list) != 1 || len(list[0].ProjectIDs) != 1 {
		t.Fatalf("legacy membership was not migrated: %+v", list)
	}
	if rr := executeRequest(router, httptest.NewRequest(http.MethodDelete, "/api/projects/"+id+"/clips/"+clipID, nil)); rr.Code != http.StatusNoContent {
		t.Fatalf("unlink migrated clip: %d %s", rr.Code, rr.Body.String())
	}
	if list := filtered(router); len(list) != 0 {
		t.Fatalf("membership stayed after unlink: %+v", list)
	}
	if list := filtered(restart()); len(list) != 0 {
		t.Fatalf("membership returned after restart: %+v", list)
	}
}

func TestMediaDeletionPreservesFileOnCatalogRollback(t *testing.T) {
	app := testApp(t)
	path := filepath.Join(app.Config.DownloadsDir, "fixture.mp4")
	if err := os.WriteFile(path, []byte("media fixture"), 0600); err != nil {
		t.Fatal(err)
	}
	clip := models.LibraryVideo{ID: "pexels_del", Status: "complete", Filepath: &path}
	if err := app.DB.Create(&clip).Error; err != nil {
		t.Fatal(err)
	}
	if err := app.DB.Exec(`CREATE TRIGGER reject_delete BEFORE DELETE ON videos BEGIN
		SELECT RAISE(ABORT, 'test rollback');
	END`).Error; err != nil {
		t.Fatal(err)
	}
	router := routes.NewRouter(app)
	remove := func() int {
		return executeRequest(router, httptest.NewRequest(http.MethodDelete, "/api/library/"+clip.ID, nil)).Code
	}
	if status := remove(); status != http.StatusInternalServerError {
		t.Fatalf("delete with rollback: %d", status)
	}
	if _, err := os.Stat(path); err != nil {
		t.Fatalf("rollback removed file: %v", err)
	}
	var count int64
	if err := app.DB.Model(&models.MediaCleanup{}).Count(&count).Error; err != nil || count != 0 {
		t.Fatalf("unexpected cleanup state after rollback: %d %v", count, err)
	}
	if err := app.DB.Exec("DROP TRIGGER reject_delete").Error; err != nil {
		t.Fatal(err)
	}
	if status := remove(); status != http.StatusOK {
		t.Fatalf("delete after rollback: %d", status)
	}
	if _, err := os.Stat(path); !os.IsNotExist(err) {
		t.Fatalf("expected file removed after commit: %v", err)
	}
}

func TestMediaDeletionHandlesMissingRootAndRejectsPathsOutsideIt(t *testing.T) {
	app := testApp(t)
	root := filepath.Join(app.Config.DownloadsDir, "missing")
	app.Config.DownloadsDir = root
	router := routes.NewRouter(app)
	for _, tc := range []struct {
		id   string
		path string
		want int
	}{
		{"stale", filepath.Join(root, "stale.mp4"), http.StatusOK},
		{"outside", filepath.Join(filepath.Dir(root), "outside.mp4"), http.StatusInternalServerError},
	} {
		clip := models.LibraryVideo{ID: tc.id, Status: "complete", Filepath: &tc.path}
		if err := app.DB.Create(&clip).Error; err != nil {
			t.Fatal(err)
		}
		if rr := executeRequest(router, httptest.NewRequest(http.MethodDelete, "/api/library/"+tc.id, nil)); rr.Code != tc.want {
			t.Fatalf("delete %s: %d %s", tc.id, rr.Code, rr.Body.String())
		}
	}
}

func TestRouterProtectsCatalogMediaAndExportAndServesAlpine(t *testing.T) {
	app := testApp(t)
	app.Config.AccessPassword = "test-password"
	router := routes.NewRouter(app)
	for _, path := range []string{"/api/library", "/api/library/file/clip", "/api/projects/project/export"} {
		if rr := executeRequest(router, httptest.NewRequest(http.MethodGet, path, nil)); rr.Code != http.StatusUnauthorized {
			t.Errorf("anonymous %s: %d", path, rr.Code)
		}
	}
	req := httptest.NewRequest(http.MethodGet, "/alpine-3.13.3.min.js", nil)
	req.SetBasicAuth("broll", app.Config.AccessPassword)
	rr := executeRequest(router, req)
	if rr.Code != http.StatusOK || !strings.HasPrefix(rr.Header().Get("Content-Type"), "application/javascript") ||
		rr.Body.String() != templates.AlpineJS {
		t.Fatalf("Alpine response: %d, %s", rr.Code, rr.Header().Get("Content-Type"))
	}
}

type searchTransport func(*http.Request) (*http.Response, error)

func (f searchTransport) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func TestRepeatedSearchKeepsCanonicalClipTitle(t *testing.T) {
	app := testApp(t)
	app.Config.PexelsAPIKey = "test-key"
	app.HTTP = &http.Client{Transport: searchTransport(func(r *http.Request) (*http.Response, error) {
		body := `{"videos":[{"id":123,"user":{"name":"Creator"},"video_files":[{"width":1280,"link":"https://videos.pexels.com/` +
			r.URL.Query().Get("query") + `.mp4"}]}]}`
		return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(strings.NewReader(body))}, nil
	})}
	router := routes.NewRouter(app)
	var original string
	for _, query := range []string{"rain", "window"} {
		var items []models.VideoResult
		rr := executeRequest(router, httptest.NewRequest(http.MethodGet, "/api/search?sources=pexels&q="+query, nil))
		if rr.Code != http.StatusOK {
			t.Fatalf("search: %d %s", rr.Code, rr.Body.String())
		}
		parseJSON(t, rr, &items)
		if len(items) != 1 || items[0].DownloadURL == nil || !strings.HasSuffix(*items[0].DownloadURL, query+".mp4") {
			t.Fatalf("unexpected results: %+v", items)
		}
		if original == "" {
			original = items[0].Title
		} else if items[0].Title != original {
			t.Fatalf("second search changed canonical title from %q to %q", original, items[0].Title)
		}
	}
}
