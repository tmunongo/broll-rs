package services

import (
	"context"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"broll-rs/pkg/config"
	"broll-rs/pkg/db"
	"broll-rs/pkg/models"
)

func TestYouTubeDownloadUsesProviderID(t *testing.T) {
	original := "https://example.com/"
	got, err := downloadURL(models.LibraryVideo{
		ID: "youtube_abcdefghijk", Source: "youtube", OriginalURL: &original,
	})
	if err != nil || got != "https://www.youtube.com/watch?v=abcdefghijk" {
		t.Fatalf("downloadURL = %q, %v", got, err)
	}
}

func TestMediaTransportRejectsUnapprovedProvider(t *testing.T) {
	client := mediaClient("pexels")
	req, err := http.NewRequest(http.MethodGet, "https://example.com/media.mp4", nil)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := client.Do(req); err == nil || !strings.Contains(err.Error(), "unapproved media destination") {
		t.Fatalf("expected destination rejection, got %v", err)
	}
}

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(req *http.Request) (*http.Response, error) {
	return f(req)
}

func TestWriteMediaRejectsOversizeResponse(t *testing.T) {
	root, err := os.OpenRoot(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer root.Close()
	client := &http.Client{Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
		return &http.Response{
			StatusCode:    http.StatusOK,
			ContentLength: maxMediaBytes + 1,
			Body:          io.NopCloser(strings.NewReader("")),
		}, nil
	})}
	if err := writeMedia(context.Background(), client, root, "https://example.com/media.mp4", "clip.mp4"); err == nil {
		t.Fatal("oversize media accepted")
	}
	if _, err := root.Stat("clip.mp4"); !os.IsNotExist(err) {
		t.Fatalf("oversize media created an output file, stat error = %v", err)
	}
}

func TestQueueRecoveryAfterRestart(t *testing.T) {
	catalog, err := db.InitDB(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	clip := models.LibraryVideo{ID: "pexels_22", Title: "Interrupted clip", Source: "pexels", Status: "downloading"}
	missing := models.LibraryVideo{ID: "pexels_23", Title: "Missing file", Source: "pexels", Status: "complete"}
	if err := catalog.Create(&[]models.LibraryVideo{clip, missing}).Error; err != nil {
		t.Fatal(err)
	}
	stage := filepath.Join(dir, ".broll-stage-interrupted")
	if err := os.Mkdir(stage, 0700); err != nil {
		t.Fatal(err)
	}
	if err := reconcileDownloads(catalog, dir); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(stage); !os.IsNotExist(err) {
		t.Fatalf("interrupted stage remains: %v", err)
	}
	for id, want := range map[string]string{clip.ID: "pending", missing.ID: "error"} {
		var record models.LibraryVideo
		if err := catalog.First(&record, "id = ?", id).Error; err != nil || record.Status != want {
			t.Fatalf("%s = %q, want %q (%v)", id, record.Status, want, err)
		}
	}
	worked, err := RunNextDownload(context.Background(), catalog, config.Config{DownloadsDir: dir})
	if !worked || err != nil {
		t.Fatalf("pending job was not processed: %v %v", worked, err)
	}
	var failed models.LibraryVideo
	if err := catalog.First(&failed, "id = ?", clip.ID).Error; err != nil || failed.Status != "error" || failed.JobError == "" {
		t.Fatalf("expected a recorded job failure, got %+v (%v)", failed, err)
	}
}
