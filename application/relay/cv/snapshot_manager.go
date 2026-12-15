package cv

import (
	"fmt"
	"os"
	"path/filepath"
	"time"

	"github.com/google/uuid"
)

// SnapshotManager handles saving and retrieving frame snapshots
type SnapshotManager struct {
	baseDir string
}

// NewSnapshotManager creates a new snapshot manager with the given base directory
func NewSnapshotManager(baseDir string) *SnapshotManager {
	return &SnapshotManager{baseDir: baseDir}
}

// SaveSnapshot copies frame data to snapshot storage and returns relative path
// Organizes snapshots by date (YYYY-MM-DD) for easy cleanup and browsing
func (sm *SnapshotManager) SaveSnapshot(frameData []byte) (string, error) {
	// Create date-based subdirectory (YYYY-MM-DD)
	date := time.Now().Format("2006-01-02")
	dateDir := filepath.Join(sm.baseDir, date)
	if err := os.MkdirAll(dateDir, 0755); err != nil {
		return "", fmt.Errorf("failed to create snapshot directory: %w", err)
	}

	// Generate unique filename
	snapshotID := uuid.New().String()
	filename := fmt.Sprintf("snapshot_%s.jpg", snapshotID)
	fullPath := filepath.Join(dateDir, filename)

	// Write frame data
	if err := os.WriteFile(fullPath, frameData, 0644); err != nil {
		return "", fmt.Errorf("failed to write snapshot: %w", err)
	}

	// Return relative path for storage in database metadata
	return fmt.Sprintf("%s/%s", date, filename), nil
}

// GetSnapshotPath returns full filesystem path for a relative snapshot path
func (sm *SnapshotManager) GetSnapshotPath(relativePath string) string {
	return filepath.Join(sm.baseDir, relativePath)
}

// BaseDir returns the directory snapshots are written into.
func (sm *SnapshotManager) BaseDir() string {
	return sm.baseDir
}

// DeleteOldSnapshots removes snapshots older than the specified number of days.
// Callers that hold evidence locks should use PruneSnapshots with the protected
// relative paths instead, so locked evidence survives.
func (sm *SnapshotManager) DeleteOldSnapshots(daysToKeep int) error {
	_, _, err := PruneSnapshots(sm.baseDir, time.Now().AddDate(0, 0, -daysToKeep), nil)
	return err
}

// PruneSnapshots deletes snapshot files in date directories older than cutoff.
// Paths listed in protected (relative form "YYYY-MM-DD/file.jpg") are kept, and
// a date directory is removed only when nothing in it is left. Returns how many
// files were removed and how many bytes that freed.
func PruneSnapshots(baseDir string, cutoff time.Time, protected map[string]struct{}) (int, int64, error) {
	entries, err := os.ReadDir(baseDir)
	if err != nil {
		if os.IsNotExist(err) {
			return 0, 0, nil
		}
		return 0, 0, fmt.Errorf("failed to read snapshot directory: %w", err)
	}

	removed := 0
	var freed int64
	for _, dayEntry := range entries {
		if !dayEntry.IsDir() {
			continue
		}
		dirDate, err := time.Parse("2006-01-02", dayEntry.Name())
		if err != nil || !dirDate.Before(cutoff) {
			continue
		}
		dayDir := filepath.Join(baseDir, dayEntry.Name())
		files, err := os.ReadDir(dayDir)
		if err != nil {
			continue
		}
		kept := 0
		for _, f := range files {
			if f.IsDir() {
				kept++
				continue
			}
			rel := dayEntry.Name() + "/" + f.Name()
			if _, ok := protected[rel]; ok {
				kept++
				continue
			}
			if info, statErr := f.Info(); statErr == nil {
				freed += info.Size()
			}
			if err := os.Remove(filepath.Join(dayDir, f.Name())); err != nil {
				kept++
				continue
			}
			removed++
		}
		if kept == 0 {
			_ = os.Remove(dayDir)
		}
	}
	return removed, freed, nil
}
