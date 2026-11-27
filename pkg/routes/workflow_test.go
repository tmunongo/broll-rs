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

	"broll-rs/pkg/models"
	"broll-rs/pkg/routes"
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
