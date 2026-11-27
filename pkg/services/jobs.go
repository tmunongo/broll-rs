package services

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"broll-rs/pkg/config"
	"broll-rs/pkg/models"
	"github.com/google/uuid"
	"gorm.io/gorm"
)

func RunDownloads(ctx context.Context, db *gorm.DB, cfg config.Config) {
	if err := reconcileDownloads(db, cfg.DownloadsDir); err != nil {
		log.Printf("Recover downloads: %v", err)
	}
	ticker := time.NewTicker(time.Second)
	defer ticker.Stop()
	for {
		if ctx.Err() != nil {
			return
		}
		worked, err := RunNextDownload(ctx, db, cfg)
		if err != nil {
			log.Printf("Download worker: %v", err)
		}
		if worked && err == nil {
			continue
		}
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
	}
}

func RunNextDownload(ctx context.Context, db *gorm.DB, cfg config.Config) (bool, error) {
	var clip models.LibraryVideo
	err := db.Where("status = ?", "pending").Order("created_at, id").First(&clip).Error
	if errors.Is(err, gorm.ErrRecordNotFound) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	claim := db.Model(&models.LibraryVideo{}).Where("id = ? AND status = ?", clip.ID, "pending").Update("status", "downloading")
	if claim.Error != nil || claim.RowsAffected == 0 {
		return false, claim.Error
	}
	jobCtx, cancel := context.WithTimeout(ctx, 15*time.Minute)
	defer cancel()
	path, err := acquireMedia(jobCtx, cfg, clip)
	if err != nil {
		log.Printf("Download %s: %v", clip.ID, err)
		message := "Download failed. Check the source and retry."
		status := "error"
		if errors.Is(jobCtx.Err(), context.DeadlineExceeded) {
			message = "Download timed out."
		}
		if ctx.Err() != nil {
			status, message = "pending", ""
		}
		return true, db.Model(&clip).Updates(map[string]any{"status": status, "job_error": message}).Error
	}
	return true, db.Model(&clip).Updates(map[string]any{"status": "complete", "filepath": path, "job_error": ""}).Error
}

func reconcileDownloads(db *gorm.DB, dir string) error {
	if err := removeStagingFiles(dir); err != nil {
		log.Printf("Clean download staging files: %v", err)
	}
	if err := db.Model(&models.LibraryVideo{}).Where("status = ?", "downloading").Updates(
		map[string]any{"status": "pending", "job_error": ""}).Error; err != nil {
		return err
	}
	rootPath, err := filepath.Abs(dir)
	if err != nil {
		return err
	}
	root, err := os.OpenRoot(rootPath)
	if err != nil {
		return err
	}
	defer root.Close()
	var completed []models.LibraryVideo
	if err := db.Select("id", "filepath").Find(&completed, "status = ?", "complete").Error; err != nil {
		return err
	}
	for _, clip := range completed {
		if clip.Filepath != nil {
			absolute, err := filepath.Abs(*clip.Filepath)
			if err != nil {
				return err
			}
			relative, err := filepath.Rel(rootPath, absolute)
			if err == nil && filepath.IsLocal(relative) {
				info, err := root.Stat(relative)
				if err == nil && info.Mode().IsRegular() {
					continue
				}
				if err != nil && !errors.Is(err, os.ErrNotExist) {
					log.Printf("Check media for %s: %v", clip.ID, err)
					continue
				}
			}
		}
		if err := db.Model(&clip).Updates(map[string]any{
			"status": "error", "job_error": "Saved media is missing. Restore it or retry the download.",
		}).Error; err != nil {
			return err
		}
	}
	return nil
}

func removeStagingFiles(dir string) error {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return err
	}
	for _, entry := range entries {
		if entry.IsDir() && strings.HasPrefix(entry.Name(), ".broll-stage-") {
			if err := os.RemoveAll(filepath.Join(dir, entry.Name())); err != nil {
				return err
			}
		}
	}
	return nil
}

func acquireMedia(ctx context.Context, cfg config.Config, clip models.LibraryVideo) (string, error) {
	destination, err := downloadURL(clip)
	if err != nil {
		return "", err
	}
	root, err := os.OpenRoot(cfg.DownloadsDir)
	if err != nil {
		return "", err
	}
	defer root.Close()

	// Persisting the deterministic output before updating the row lets recovery adopt it after a crash.
	final := clip.ID + ".mp4"
	if file, err := root.Open(final); err == nil {
		info, statErr := file.Stat()
		file.Close()
		if statErr == nil && info.Mode().IsRegular() && verifyVideo(ctx, filepath.Join(cfg.DownloadsDir, final)) == nil {
			return filepath.Join(cfg.DownloadsDir, final), nil
		}
	}

	stage := ".broll-stage-" + uuid.NewString()
	if err := root.Mkdir(stage, 0700); err != nil {
		return "", err
	}
	defer root.RemoveAll(stage)
	staged := filepath.Join(stage, "clip.mp4")
	fullStage := filepath.Join(cfg.DownloadsDir, staged)

	if clip.Source == "youtube" {
		err = downloadYouTubeJob(ctx, cfg, destination, fullStage)
	} else {
		client := mediaClient(clip.Source)
		if clip.Source == "archive" {
			destination, err = resolveArchiveMedia(ctx, client, destination)
		}
		if err == nil {
			err = writeMedia(ctx, client, root, destination, staged)
		}
	}
	if err != nil {
		return "", err
	}
	info, err := root.Stat(staged)
	if err != nil {
		return "", err
	}
	if !info.Mode().IsRegular() || info.Size() == 0 || info.Size() > maxMediaBytes {
		return "", errors.New("invalid media file size or format")
	}
	if err := verifyVideo(ctx, fullStage); err != nil {
		return "", err
	}
	if err := root.Rename(staged, final); err != nil {
		return "", err
	}
	return filepath.Join(cfg.DownloadsDir, final), nil
}

func writeMedia(ctx context.Context, client *http.Client, root *os.Root, url, path string) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return err
	}
	resp, err := client.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK || resp.ContentLength > maxMediaBytes {
		return fmt.Errorf("media response rejected, HTTP %d, size %d", resp.StatusCode, resp.ContentLength)
	}
	out, err := root.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0600)
	if err != nil {
		return err
	}
	written, copyErr := io.Copy(out, io.LimitReader(resp.Body, maxMediaBytes+1))
	closeErr := out.Close()
	if copyErr != nil {
		return copyErr
	}
	if written == 0 || written > maxMediaBytes {
		return errors.New("media size outside download limits")
	}
	return closeErr
}

func mediaCommand(ctx context.Context, executable string, args ...string) *exec.Cmd {
	cmd := exec.CommandContext(ctx, executable, args...)
	cmd.WaitDelay = 2 * time.Second
	configureMediaProcess(cmd)
	return cmd
}

func verifyVideo(ctx context.Context, path string) error {
	cmd := mediaCommand(ctx, "ffprobe", "-v", "error", "-protocol_whitelist", "file", "-format_whitelist", "mov,mp4,m4a,3gp,3g2,mj2",
		"-select_streams", "v:0", "-show_entries", "stream=codec_type", "-of", "csv=p=0", "-i", path)
	output, err := cmd.Output()
	if err != nil || strings.TrimSpace(string(output)) != "video" {
		return errors.New("could not verify downloaded video with ffprobe")
	}
	return nil
}

func downloadYouTubeJob(ctx context.Context, cfg config.Config, destination, path string) error {
	args := []string{"--ignore-config", "--no-playlist", "--quiet", "--no-remote-components", "--max-filesize", "1G",
		"--format", "bv*[ext=mp4][height<=1080]+ba[ext=m4a]/b[ext=mp4][height<=1080]", "--merge-output-format", "mp4", "--output", path}
	run := func(options []string) error {
		command := mediaCommand(ctx, "yt-dlp", append(options, "--", destination)...)
		return command.Run()
	}
	if cfg.YouTubeCookiesBrowser != nil && *cfg.YouTubeCookiesBrowser != "" {
		withCookies := append(append([]string{}, args...), "--cookies-from-browser", *cfg.YouTubeCookiesBrowser)
		if err := run(withCookies); err == nil {
			return nil
		}
	}
	return run(args)
}

func resolveArchiveMedia(ctx context.Context, client *http.Client, base string) (string, error) {
	identifier := strings.TrimPrefix(base, "https://archive.org/download/")
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, "https://archive.org/metadata/"+identifier, nil)
	if err != nil {
		return "", err
	}
	resp, err := client.Do(req)
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return "", fmt.Errorf("archive metadata HTTP %d", resp.StatusCode)
	}
	var metadata struct {
		Files []struct {
			Name string          `json:"name"`
			Size json.RawMessage `json:"size"`
		} `json:"files"`
	}
	if err := json.NewDecoder(io.LimitReader(resp.Body, 8<<20)).Decode(&metadata); err != nil {
		return "", err
	}
	var best string
	var bestSize int64
	for _, file := range metadata.Files {
		size, _ := strconv.ParseInt(string(bytes.Trim(file.Size, `"`)), 10, 64)
		if !strings.EqualFold(filepath.Ext(file.Name), ".mp4") || size > maxMediaBytes || size < bestSize {
			continue
		}
		best, bestSize = file.Name, size
	}
	if best == "" {
		return "", errors.New("no suitable MP4 in Archive item")
	}
	return base + "/" + url.PathEscape(best), nil
}
