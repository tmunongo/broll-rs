package routes

import (
	"archive/zip"
	"encoding/csv"
	"errors"
	"fmt"
	"io"
	"log"
	"mime"
	"net/http"
	"os"
	"path"
	"path/filepath"
	"strconv"
	"strings"

	"broll-rs/pkg/models"
	"github.com/go-chi/chi/v5"
)

type exportRow struct {
	description string
	pick        beatItem
}

func (app *App) handleExport(w http.ResponseWriter, r *http.Request) {
	id := chi.URLParam(r, "project")
	var project models.Project
	if err := app.DB.First(&project, "id = ?", id).Error; err != nil {
		projectError(w, err)
		return
	}
	beats, err := loadProjectBeats(app.DB, id)
	if err != nil {
		projectError(w, err)
		return
	}
	var rows []exportRow
	var ids []string
	for _, beat := range beats {
		for _, pick := range beat.Clips {
			if pick.Selected {
				rows = append(rows, exportRow{beat.Description, pick})
				ids = append(ids, pick.ClipID)
			}
		}
	}
	if len(rows) == 0 {
		jsonError(w, http.StatusConflict, "Select at least one clip on a script beat")
		return
	}

	var videos []models.LibraryVideo
	if err := app.DB.Find(&videos, "id IN ?", ids).Error; err != nil {
		projectError(w, err)
		return
	}
	byID := make(map[string]models.LibraryVideo)
	for _, video := range videos {
		byID[video.ID] = video
	}
	for _, row := range rows {
		video := byID[row.pick.ClipID]
		if video.Status != "complete" || video.Filepath == nil {
			jsonError(w, http.StatusConflict, "Download each selected clip before exporting")
			return
		}
		if (row.pick.In != nil || row.pick.Out != nil) && video.Duration == nil {
			jsonError(w, http.StatusConflict, "Cannot verify in/out points for a selected clip with unknown duration")
			return
		}
		if !validClipRange(row.pick.BeatClip, video.Duration) {
			jsonError(w, http.StatusConflict, "Correct the in/out points on the selected clips before exporting")
			return
		}
	}

	if r.URL.Query().Get("check") == "1" {
		for _, video := range videos {
			file, err := app.openClipFile(video)
			if err != nil {
				jsonError(w, http.StatusConflict, "A selected clip is missing from disk")
				return
			}
			file.Close()
		}
		w.WriteHeader(http.StatusNoContent)
		return
	}

	// Build the archive before sending headers so a missing file yields an actionable response.
	out, err := os.CreateTemp("", "broll-export-*.zip")
	if err != nil {
		projectError(w, err)
		return
	}
	defer out.Close()
	defer os.Remove(out.Name())
	if err := app.writeProjectArchive(r, out, rows, byID); err != nil {
		if errors.Is(err, os.ErrNotExist) {
			jsonError(w, http.StatusConflict, "A selected clip is missing from disk")
		} else {
			log.Printf("Build project archive: %v", err)
			projectError(w, err)
		}
		return
	}
	if _, err := out.Seek(0, io.SeekStart); err != nil {
		projectError(w, err)
		return
	}
	info, err := out.Stat()
	if err != nil {
		projectError(w, err)
		return
	}
	filename := project.Slug + ".zip"
	w.Header().Set("Content-Type", "application/zip")
	w.Header().Set("Content-Disposition", mime.FormatMediaType("attachment", map[string]string{"filename": filename}))
	http.ServeContent(w, r, filename, info.ModTime(), out)
}

func (app *App) writeProjectArchive(r *http.Request, out io.Writer, rows []exportRow, byID map[string]models.LibraryVideo) error {
	archive := zip.NewWriter(out)
	names := make(map[string]string)
	var credits strings.Builder
	var manifest strings.Builder
	csvWriter := csv.NewWriter(&manifest)
	if err := csvWriter.Write([]string{"Beat", "File", "Title", "In (seconds)", "Out (seconds)", "Creator", "Source", "License", "License URL", "Rights review", "Notes"}); err != nil {
		return err
	}
	for _, row := range rows {
		if err := r.Context().Err(); err != nil {
			return err
		}
		video := byID[row.pick.ClipID]
		license := ""
		if video.License != nil {
			license = *video.License
		}
		review := "Needs review"
		if video.Reviewed {
			review = "Reviewed"
		}
		name := names[video.ID]
		if name == "" {
			title := []rune(models.Slugify(video.Title))
			if len(title) > 55 {
				title = title[:55]
			}
			if len(title) == 0 {
				title = []rune("clip")
			}
			ext := strings.ToLower(filepath.Ext(*video.Filepath))
			switch ext {
			case ".mp4", ".mov", ".webm", ".m4v":
			default:
				ext = ".video"
			}
			name = path.Join("clips", fmt.Sprintf("%03d-%s%s", len(names)+1, string(title), ext))
			if err := app.copyExportFile(r, archive, video, name); err != nil {
				return err
			}
			names[video.ID] = name
			credit := video.Title
			if video.Creator != "" {
				credit += " — " + video.Creator
			}
			for _, detail := range []string{video.SourceURL, license, video.LicenseURL} {
				if detail != "" {
					credit += "\n" + detail
				}
			}
			credits.WriteString(credit + "\n\n")
		}
		fields := []string{row.description, name, video.Title, exportSeconds(row.pick.In), exportSeconds(row.pick.Out),
			video.Creator, video.SourceURL, license, video.LicenseURL, review, video.Notes}
		for i, field := range fields {
			if trimmed := strings.TrimSpace(field); trimmed != "" && strings.ContainsRune("=+-@", rune(trimmed[0])) {
				fields[i] = "'" + field
			}
		}
		if err := csvWriter.Write(fields); err != nil {
			return err
		}
	}
	csvWriter.Flush()
	if err := csvWriter.Error(); err != nil {
		return err
	}
	for _, entry := range []struct{ name, content string }{
		{"shot-list.csv", manifest.String()},
		{"credits.txt", credits.String()},
	} {
		writer, err := archive.Create(entry.name)
		if err != nil {
			return err
		}
		if _, err := io.WriteString(writer, entry.content); err != nil {
			return err
		}
	}
	return archive.Close()
}

func (app *App) copyExportFile(r *http.Request, archive *zip.Writer, video models.LibraryVideo, name string) error {
	file, err := app.openClipFile(video)
	if err != nil {
		return err
	}
	defer file.Close()
	info, err := file.Stat()
	if err != nil {
		return err
	}
	if !info.Mode().IsRegular() {
		return os.ErrNotExist
	}
	writer, err := archive.CreateHeader(&zip.FileHeader{Name: name, Method: zip.Store})
	if err != nil {
		return err
	}
	_, err = io.Copy(writer, exportReader{request: r, reader: file})
	return err
}

type exportReader struct {
	request *http.Request
	reader  io.Reader
}

func (r exportReader) Read(p []byte) (int, error) {
	if err := r.request.Context().Err(); err != nil {
		return 0, err
	}
	return r.reader.Read(p)
}

func exportSeconds(value *float64) string {
	if value == nil {
		return ""
	}
	return strconv.FormatFloat(*value, 'f', -1, 64)
}
