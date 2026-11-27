package db

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"broll-rs/pkg/models"
	"gorm.io/driver/sqlite"
	"gorm.io/gorm"
	"gorm.io/gorm/logger"
)

func InitDB(databaseURL string) (*gorm.DB, error) {
	dsn := databaseURL
	if strings.HasPrefix(dsn, "sqlite://") {
		dsn = strings.TrimPrefix(dsn, "sqlite://")
	} else if strings.HasPrefix(dsn, "sqlite:") {
		dsn = strings.TrimPrefix(dsn, "sqlite:")
	}

	if dsn == "memory:" || dsn == ":memory:" || strings.HasPrefix(dsn, ":memory:") {
		dsn = ":memory:"
	}

	if dsn != ":memory:" && !strings.Contains(dsn, "mode=memory") && !strings.HasPrefix(dsn, "file:") {
		filePath := dsn
		if idx := strings.Index(filePath, "?"); idx != -1 {
			filePath = filePath[:idx]
		}
		dir := filepath.Dir(filePath)
		if dir != "." && dir != "" {
			if err := os.MkdirAll(dir, 0755); err != nil {
				return nil, fmt.Errorf("failed to create db directory: %w", err)
			}
		}
		if _, err := os.Stat(filePath); os.IsNotExist(err) {
			file, err := os.Create(filePath)
			if err != nil {
				return nil, fmt.Errorf("failed to create db file: %w", err)
			}
			file.Close()
		}
	}

	dbDSN := dsn
	if dbDSN == "memory:" {
		dbDSN = ":memory:"
	}

	if dbDSN != ":memory:" {
		separator := "?"
		if strings.Contains(dbDSN, "?") {
			separator = "&"
		}
		dbDSN += separator + "_foreign_keys=on&_busy_timeout=5000"
	}

	gormDB, err := gorm.Open(sqlite.Open(dbDSN), &gorm.Config{
		Logger: logger.Default.LogMode(logger.Silent),
	})
	if err != nil {
		return nil, fmt.Errorf("failed to open database: %w", err)
	}

	pool, err := gormDB.DB()
	if err != nil {
		return nil, err
	}
	pool.SetMaxOpenConns(1)

	if err := gormDB.Exec("PRAGMA foreign_keys = ON;").Error; err != nil {
		return nil, fmt.Errorf("failed to enable foreign keys: %w", err)
	}

	if err := gormDB.Transaction(migrateCatalog); err != nil {
		return nil, fmt.Errorf("migrate catalog: %w", err)
	}

	if err := gormDB.Exec("CREATE INDEX IF NOT EXISTS idx_videos_project ON videos(project_id);").Error; err != nil {
		return nil, fmt.Errorf("failed to create index idx_videos_project: %w", err)
	}

	if err := gormDB.Exec("CREATE INDEX IF NOT EXISTS idx_videos_status ON videos(status);").Error; err != nil {
		return nil, fmt.Errorf("failed to create index idx_videos_status: %w", err)
	}

	if err := gormDB.Exec(`INSERT OR IGNORE INTO project_clips(project_id, clip_id)
		SELECT projects.id, videos.id FROM videos JOIN projects ON projects.id = videos.project_id`).Error; err != nil {
		return nil, fmt.Errorf("backfill project membership: %w", err)
	}

	if err := gormDB.Exec(`UPDATE videos SET source_url = CASE
		WHEN source = 'youtube' THEN 'https://www.youtube.com/watch?v=' || SUBSTR(id, 9)
		WHEN source = 'archive' THEN 'https://archive.org/details/' || SUBSTR(id, 9)
		END WHERE COALESCE(source_url, '') = '' AND id LIKE source || '\_%' ESCAPE '\'
		AND source IN ('youtube', 'archive')`).Error; err != nil {
		return nil, fmt.Errorf("backfill source pages: %w", err)
	}

	return gormDB, nil
}

// The previous Go and Rust releases both created these tables. Apply additive
// changes to preserve their constraints, column names and media paths.
func migrateCatalog(tx *gorm.DB) error {
	migrator := tx.Migrator()
	if !migrator.HasTable(&models.Project{}) {
		if err := migrator.CreateTable(&models.Project{}); err != nil {
			return err
		}
	}
	if !migrator.HasTable(&models.LibraryVideo{}) {
		if err := migrator.CreateTable(&models.LibraryVideo{}); err != nil {
			return err
		}
	} else {
		var columns []struct{ Name string }
		if err := tx.Raw("PRAGMA table_info(videos)").Scan(&columns).Error; err != nil {
			return err
		}
		present := make(map[string]bool, len(columns))
		for _, column := range columns {
			present[column.Name] = true
		}
		for _, column := range []string{"source_url", "creator", "license", "license_url", "reviewed", "notes", "job_error"} {
			if !present[column] {
				if err := migrator.AddColumn(&models.LibraryVideo{}, column); err != nil {
					return err
				}
			}
		}
	}
	return migrator.AutoMigrate(&models.SearchClip{}, &models.ProjectClip{}, &models.Beat{}, &models.BeatClip{}, &models.MediaCleanup{})
}
