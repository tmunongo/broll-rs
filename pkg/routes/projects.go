package routes

import (
	"encoding/json"
	"errors"
	"net/http"
	"strings"

	"broll-rs/pkg/models"
	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

func (app *App) handleClipDetails(w http.ResponseWriter, r *http.Request) {
	var input struct {
		Notes    string `json:"notes"`
		Tags     string `json:"tags"`
		Reviewed bool   `json:"reviewed"`
	}
	if err := json.NewDecoder(r.Body).Decode(&input); err != nil || len(input.Notes) > 4000 || len(input.Tags) > 1000 {
		jsonError(w, http.StatusBadRequest, "Invalid notes, tags, or review status")
		return
	}
	res := app.DB.Model(&models.LibraryVideo{}).Where("id = ?", chi.URLParam(r, "id")).
		Updates(map[string]any{"notes": strings.TrimSpace(input.Notes), "tags": strings.TrimSpace(input.Tags), "reviewed": input.Reviewed})
	if res.Error != nil || res.RowsAffected != 1 {
		err := res.Error
		if err == nil {
			err = gorm.ErrRecordNotFound
		}
		projectError(w, err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

func (app *App) handleProjectClip(w http.ResponseWriter, r *http.Request) {
	projectID, clipID := chi.URLParam(r, "project"), chi.URLParam(r, "clip")
	err := app.DB.Transaction(func(tx *gorm.DB) error {
		if r.Method == http.MethodPut {
			var clip models.LibraryVideo
			if err := tx.Select("id").First(&clip, "id = ?", clipID).Error; err != nil {
				return err
			}
			return addProjectClip(tx, projectID, clipID)
		}
		if err := tx.Delete(&models.ProjectClip{}, "project_id = ? AND clip_id = ?", projectID, clipID).Error; err != nil {
			return err
		}
		return tx.Model(&models.LibraryVideo{}).Where("project_id = ? AND id = ?", projectID, clipID).Update("project_id", nil).Error
	})
	if err != nil {
		projectError(w, err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

type beatItem struct {
	models.BeatClip
	Title     string `json:"title"`
	Source    string `json:"source"`
	SourceURL string `json:"source_url"`
	Thumbnail string `json:"thumbnail"`
	Status    string `json:"status"`
	Reviewed  bool   `json:"reviewed"`
}

type beatView struct {
	models.Beat
	Clips []beatItem `json:"clips"`
}

func loadProjectBeats(db *gorm.DB, projectID string) ([]beatView, error) {
	var beats []models.Beat
	if err := db.Where("project_id = ?", projectID).Order("position, id").Find(&beats).Error; err != nil {
		return nil, err
	}
	var items []beatItem
	if err := db.Table("beat_clips bc").Select(`bc.*, COALESCE(v.title, s.title, bc.clip_id) AS title,
		COALESCE(v.source, s.source, '') AS source, COALESCE(NULLIF(v.source_url, ''), s.source_url, '') AS source_url,
		COALESCE(v.thumbnail, s.thumbnail, '') AS thumbnail, COALESCE(v.status, '') AS status,
		COALESCE(v.reviewed, 0) AS reviewed`).
		Joins("JOIN beats b ON b.id = bc.beat_id").
		Joins("LEFT JOIN videos v ON v.id = bc.clip_id").
		Joins("LEFT JOIN search_clips s ON s.id = bc.clip_id").
		Where("b.project_id = ?", projectID).Order("bc.selected DESC, title, bc.clip_id").Scan(&items).Error; err != nil {
		return nil, err
	}
	byBeat := make(map[string][]beatItem)
	for _, item := range items {
		byBeat[item.BeatID] = append(byBeat[item.BeatID], item)
	}
	views := make([]beatView, 0, len(beats))
	for _, beat := range beats {
		clips := byBeat[beat.ID]
		if clips == nil {
			clips = []beatItem{}
		}
		views = append(views, beatView{Beat: beat, Clips: clips})
	}
	return views, nil
}

func (app *App) handleListBeats(w http.ResponseWriter, r *http.Request) {
	beats, err := loadProjectBeats(app.DB, chi.URLParam(r, "project"))
	if err != nil {
		projectError(w, err)
		return
	}
	jsonResponse(w, http.StatusOK, beats)
}

func readBeat(r *http.Request) (string, bool) {
	var input struct {
		Description string `json:"description"`
	}
	if err := json.NewDecoder(r.Body).Decode(&input); err != nil {
		return "", false
	}
	text := strings.TrimSpace(input.Description)
	return text, text != "" && len(text) <= 1000
}

func (app *App) handleCreateBeat(w http.ResponseWriter, r *http.Request) {
	description, ok := readBeat(r)
	if !ok {
		jsonError(w, http.StatusBadRequest, "Enter a beat description of up to 1,000 bytes")
		return
	}
	id := chi.URLParam(r, "project")
	beat := models.Beat{ID: uuid.NewString(), ProjectID: id, Description: description}
	err := app.DB.Transaction(func(tx *gorm.DB) error {
		var project models.Project
		if err := tx.Select("id").First(&project, "id = ?", id).Error; err != nil {
			return err
		}
		if err := tx.Model(&models.Beat{}).Where("project_id = ?", id).Select("COALESCE(MAX(position), 0) + 1").Scan(&beat.Position).Error; err != nil {
			return err
		}
		return tx.Create(&beat).Error
	})
	if err != nil {
		projectError(w, err)
		return
	}
	jsonResponse(w, http.StatusCreated, beat)
}

func (app *App) handleEditBeat(w http.ResponseWriter, r *http.Request) {
	description, ok := readBeat(r)
	if !ok {
		jsonError(w, http.StatusBadRequest, "Enter a beat description of up to 1,000 bytes")
		return
	}
	res := app.DB.Model(&models.Beat{}).Where("project_id = ? AND id = ?", chi.URLParam(r, "project"), chi.URLParam(r, "beat")).
		Update("description", description)
	if res.Error != nil {
		projectError(w, res.Error)
		return
	}
	if res.RowsAffected == 0 {
		projectError(w, gorm.ErrRecordNotFound)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

func (app *App) handleDeleteBeat(w http.ResponseWriter, r *http.Request) {
	projectID, beatID := chi.URLParam(r, "project"), chi.URLParam(r, "beat")
	err := app.DB.Transaction(func(tx *gorm.DB) error {
		res := tx.Delete(&models.Beat{}, "project_id = ? AND id = ?", projectID, beatID)
		if res.Error != nil {
			return res.Error
		}
		if res.RowsAffected == 0 {
			return gorm.ErrRecordNotFound
		}
		return tx.Delete(&models.BeatClip{}, "beat_id = ?", beatID).Error
	})
	if err != nil {
		projectError(w, err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

var errClipRange = errors.New("invalid clip range")

func validClipRange(pick models.BeatClip, duration *float64) bool {
	if (pick.In != nil && *pick.In < 0) || (pick.Out != nil && *pick.Out <= 0) ||
		(pick.In != nil && pick.Out != nil && *pick.Out <= *pick.In) {
		return false
	}
	return duration == nil ||
		((pick.In == nil || *pick.In < *duration) && (pick.Out == nil || *pick.Out <= *duration))
}

func (app *App) handleBeatClip(w http.ResponseWriter, r *http.Request) {
	projectID, beatID, clipID := chi.URLParam(r, "project"), chi.URLParam(r, "beat"), chi.URLParam(r, "clip")
	pick := models.BeatClip{BeatID: beatID, ClipID: clipID}
	if r.Method == http.MethodPut {
		var input struct {
			Selected bool     `json:"selected"`
			In       *float64 `json:"in"`
			Out      *float64 `json:"out"`
		}
		if err := json.NewDecoder(r.Body).Decode(&input); err != nil {
			jsonError(w, http.StatusBadRequest, "Invalid clip selection")
			return
		}
		pick.Selected, pick.In, pick.Out = input.Selected, input.In, input.Out
		if !validClipRange(pick, nil) {
			projectError(w, errClipRange)
			return
		}
	}
	err := app.DB.Transaction(func(tx *gorm.DB) error {
		var beat models.Beat
		if err := tx.Select("id").First(&beat, "id = ? AND project_id = ?", beatID, projectID).Error; err != nil {
			return err
		}
		if r.Method == http.MethodDelete {
			return tx.Delete(&models.BeatClip{}, "beat_id = ? AND clip_id = ?", beatID, clipID).Error
		}

		var clip models.LibraryVideo
		err := tx.First(&clip, "id = ?", clipID).Error
		switch {
		case err == nil:
			if !validClipRange(pick, clip.Duration) {
				return errClipRange
			}
			if err := addProjectClip(tx, projectID, clipID); err != nil {
				return err
			}
		case errors.Is(err, gorm.ErrRecordNotFound):
			var candidate models.SearchClip
			if err := tx.Select("id", "duration").First(&candidate, "id = ?", clipID).Error; err != nil {
				return err
			}
			if !validClipRange(pick, candidate.Duration) {
				return errClipRange
			}
		default:
			return err
		}
		if pick.Selected {
			if err := tx.Model(&models.BeatClip{}).Where("beat_id = ? AND selected = ?", beatID, true).Update("selected", false).Error; err != nil {
				return err
			}
		}
		return tx.Clauses(clause.OnConflict{UpdateAll: true}).Create(&pick).Error
	})
	if err != nil {
		projectError(w, err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

func projectError(w http.ResponseWriter, err error) {
	switch {
	case errors.Is(err, gorm.ErrRecordNotFound):
		jsonError(w, http.StatusNotFound, "Project, clip, or beat not found")
	case errors.Is(err, errClipRange):
		jsonError(w, http.StatusBadRequest, "Enter an in/out range within the clip duration")
	default:
		jsonError(w, http.StatusInternalServerError, "Could not update the catalog")
	}
}
