package db_test

import (
	"database/sql"
	"path/filepath"
	"testing"

	"broll-rs/pkg/db"
	"broll-rs/pkg/models"
)

func TestInitPoolCreatesTables(t *testing.T) {
	gormDB, err := db.InitDB("sqlite::memory:")
	if err != nil {
		t.Fatalf("InitDB failed: %v", err)
	}

	p := models.Project{
		ID:        "p1",
		Name:      "Test",
		Slug:      "test",
		CreatedAt: "2024-01-01",
	}
	if err := gormDB.Create(&p).Error; err != nil {
		t.Fatalf("insert into projects failed: %v", err)
	}

	var count int64
	if err := gormDB.Model(&models.Project{}).Count(&count).Error; err != nil {
		t.Fatalf("query count failed: %v", err)
	}
	if count != 1 {
		t.Errorf("expected count 1, got %d", count)
	}
}

func TestInitPoolCreatesVideosTable(t *testing.T) {
	gormDB, err := db.InitDB("sqlite::memory:")
	if err != nil {
		t.Fatalf("InitDB failed: %v", err)
	}

	v := models.LibraryVideo{
		ID:        "v1",
		Title:     "Vid",
		Source:    "src",
		Status:    "pending",
		CreatedAt: "2024-01-01",
	}
	if err := gormDB.Create(&v).Error; err != nil {
		t.Fatalf("insert into videos failed: %v", err)
	}

	var count int64
	if err := gormDB.Model(&models.LibraryVideo{}).Count(&count).Error; err != nil {
		t.Fatalf("query count failed: %v", err)
	}
	if count != 1 {
		t.Errorf("expected count 1, got %d", count)
	}
}

func TestInitPoolIsIdempotent(t *testing.T) {
	dbURL := "file:memdb_idempotent?mode=memory&cache=shared"
	gormDB1, err := db.InitDB(dbURL)
	if err != nil {
		t.Fatalf("InitDB 1 failed: %v", err)
	}

	_, err = db.InitDB(dbURL)
	if err != nil {
		t.Fatalf("InitDB 2 failed: %v", err)
	}

	var count int64
	if err := gormDB1.Model(&models.Project{}).Count(&count).Error; err != nil {
		t.Fatalf("query count failed: %v", err)
	}
	if count != 0 {
		t.Errorf("expected count 0, got %d", count)
	}
}

func TestLegacyCatalogPreservesMediaAndBackfillsMembership(t *testing.T) {
	path := filepath.Join(t.TempDir(), "library.db")
	legacy, err := sql.Open("sqlite3", path)
	if err != nil {
		t.Fatal(err)
	}
	_, err = legacy.Exec(`
		CREATE TABLE projects (id text PRIMARY KEY, name text NOT NULL UNIQUE, slug text NOT NULL UNIQUE, created_at text NOT NULL);
		CREATE TABLE videos (
			id text PRIMARY KEY, title text NOT NULL, source text NOT NULL, filepath text, duration real,
			tags text DEFAULT '', thumbnail text, original_url text, status text NOT NULL DEFAULT 'pending',
			project_id text REFERENCES projects(id) ON DELETE SET NULL, created_at text NOT NULL
		);
		INSERT INTO projects VALUES ('p1', 'First project', 'first-project', '2024-01-01');
		INSERT INTO videos (id, title, source, filepath, status, project_id, created_at)
		VALUES ('archive_old', 'Saved footage', 'archive', 'downloads/first-project/old.mp4', 'complete', 'p1', '2024-01-01');
	`)
	legacy.Close()
	if err != nil {
		t.Fatal(err)
	}
	catalog, err := db.InitDB(path)
	if err != nil {
		t.Fatal(err)
	}
	var clip models.LibraryVideo
	if err := catalog.First(&clip, "id = ?", "archive_old").Error; err != nil {
		t.Fatal(err)
	}
	if clip.Filepath == nil || *clip.Filepath != "downloads/first-project/old.mp4" ||
		clip.SourceURL != "https://archive.org/details/old" || clip.Reviewed {
		t.Fatalf("unexpected migrated clip: %+v", clip)
	}
	var member models.ProjectClip
	if err := catalog.First(&member, "clip_id = ? AND project_id = ?", clip.ID, "p1").Error; err != nil {
		t.Fatal(err)
	}
}
