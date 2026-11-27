package services

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"gorm.io/gorm"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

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

func TestArchiveJobVerifiesMediaAndRetriesItsFinalWrite(t *testing.T) {
	ffmpeg, err := exec.LookPath("ffmpeg")
	if err != nil {
		t.Skip("ffmpeg unavailable")
	}
	if _, err := exec.LookPath("ffprobe"); err != nil {
		t.Skip("ffprobe unavailable")
	}
	dir := t.TempDir()
	video := filepath.Join(dir, "fixture.mp4")
	if output, err := exec.Command(ffmpeg, "-v", "error", "-f", "lavfi", "-i", "color=size=32x32:duration=1",
		"-c:v", "mpeg4", video).CombinedOutput(); err != nil {
		t.Fatalf("generate MP4: %v %s", err, output)
	}
	data, err := os.ReadFile(video)
	if err != nil {
		t.Fatal(err)
	}
	catalog, err := db.InitDB(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	url := "https://archive.org/download/item"
	clip := models.LibraryVideo{ID: "archive_item", Source: "archive", Status: "pending", OriginalURL: &url}
	if err := catalog.Create(&clip).Error; err != nil {
		t.Fatal(err)
	}

	var calls []string
	client := &http.Client{Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
		calls = append(calls, req.URL.String())
		var body io.Reader
		switch req.URL.String() {
		case "https://archive.org/metadata/item":
			body = strings.NewReader(`{"files":[{"name":"clip sample.mp4","size":"2000"}]}`)
		case url + "/clip%20sample.mp4":
			body = bytes.NewReader(data)
		default:
			return nil, fmt.Errorf("unexpected Archive request: %s", req.URL)
		}
		return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(body)}, nil
	})}
	writes := 0
	if err := catalog.Callback().Update().Before("gorm:update").Register("test:finalize", func(tx *gorm.DB) {
		if updates, ok := tx.Statement.Dest.(map[string]any); ok && updates["status"] == "complete" {
			writes++
			if writes == 1 {
				tx.AddError(errors.New("transient database failure"))
			}
		}
	}); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	worked, err := runNextDownload(ctx, catalog, config.Config{DownloadsDir: dir}, func(string) *http.Client { return client })
	if !worked || err != nil || len(calls) != 2 || writes != 2 {
		t.Fatalf("Archive job: worked=%v err=%v requests=%v final writes=%d", worked, err, calls, writes)
	}
	if err := catalog.First(&clip, "id = ?", clip.ID).Error; err != nil || clip.Status != "complete" || clip.Filepath == nil ||
		clip.Duration == nil || *clip.Duration <= 0 {
		t.Fatalf("completed clip: %+v (%v)", clip, err)
	}
	got, err := os.ReadFile(*clip.Filepath)
	if err != nil || !bytes.Equal(got, data) {
		t.Fatalf("read published media: %v", err)
	}
}

func TestFailedMediaCleanupCanBeRetried(t *testing.T) {
	catalog, err := db.InitDB(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	path := filepath.Join(dir, "clip.mp4")
	cleanup := models.MediaCleanup{ClipID: "clip", Path: path}
	if err := catalog.Create(&cleanup).Error; err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(path, 0700); err != nil {
		t.Fatal(err)
	}
	if err := CompleteMediaCleanup(t.Context(), catalog, dir, cleanup.ClipID); err == nil {
		t.Fatal("expected unlink to fail on a directory")
	}
	var pending int64
	if err := catalog.Model(&models.MediaCleanup{}).Count(&pending).Error; err != nil || pending != 1 {
		t.Fatalf("cleanup was lost: %d %v", pending, err)
	}
	if err := os.Remove(path); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte("fixture"), 0600); err != nil {
		t.Fatal(err)
	}
	retryMediaCleanup(t.Context(), catalog, dir)
	if _, err := os.Stat(path); !os.IsNotExist(err) {
		t.Fatalf("retry failed to unlink media: %v", err)
	}
	if err := catalog.Model(&models.MediaCleanup{}).Count(&pending).Error; err != nil || pending != 0 {
		t.Fatalf("completed cleanup retained: %d %v", pending, err)
	}
}
