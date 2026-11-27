package services

import (
	"context"
	"errors"
	"log"
	"os"
	"path/filepath"

	"broll-rs/pkg/models"
	"gorm.io/gorm"
)

func OpenMediaRoot(dir, path string) (*os.Root, string, error) {
	absoluteRoot, err := filepath.Abs(dir)
	if err != nil {
		return nil, "", err
	}
	absolutePath, err := filepath.Abs(path)
	if err != nil {
		return nil, "", err
	}
	relative, err := filepath.Rel(absoluteRoot, absolutePath)
	if err != nil || !filepath.IsLocal(relative) || relative == "." {
		return nil, "", errors.New("invalid media location")
	}
	root, err := os.OpenRoot(absoluteRoot)
	return root, relative, err
}

func ValidateMediaRemoval(dir, path string) error {
	root, relative, err := OpenMediaRoot(dir, path)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	defer root.Close()
	info, err := root.Stat(relative)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err == nil && info.IsDir() {
		return errors.New("media path is a directory")
	}
	return err
}

func CompleteMediaCleanup(ctx context.Context, db *gorm.DB, dir, clipID string) error {
	return db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		var cleanup models.MediaCleanup
		if err := tx.First(&cleanup, "clip_id = ?", clipID).Error; err != nil {
			if errors.Is(err, gorm.ErrRecordNotFound) {
				return nil
			}
			return err
		}
		root, relative, err := OpenMediaRoot(dir, cleanup.Path)
		if err == nil {
			defer root.Close()
			var info os.FileInfo
			info, err = root.Lstat(relative)
			if err == nil {
				if info.IsDir() {
					return errors.New("media path is a directory")
				}
				err = root.Remove(relative)
			}
		}
		if err != nil && !errors.Is(err, os.ErrNotExist) {
			return err
		}
		return tx.Delete(&cleanup).Error
	})
}

func retryMediaCleanup(ctx context.Context, db *gorm.DB, dir string) {
	var ids []string
	if err := db.WithContext(ctx).Model(&models.MediaCleanup{}).Pluck("clip_id", &ids).Error; err != nil {
		log.Printf("List pending media cleanup: %v", err)
		return
	}
	for _, id := range ids {
		if ctx.Err() != nil {
			return
		}
		if err := CompleteMediaCleanup(ctx, db, dir, id); err != nil {
			log.Printf("Retry media cleanup for %s: %v", id, err)
		}
	}
}
