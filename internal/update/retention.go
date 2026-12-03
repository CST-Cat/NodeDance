package update

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sort"
	"syscall"

	"golang.org/x/sys/unix"
)

const DefaultRetainedVersions uint32 = 5

const AgentBackupSettingsPath = "/api/v1/agents/update-backups"

type BackupSettings struct {
	RetainedVersions uint32 `json:"retainedVersions"`
}

var ErrInvalidBackupSettings = errors.New("retainedVersions must be a positive integer")

func ReadBackupSettings(dataDir string) (BackupSettings, error) {
	fd, err := unix.Open(filepath.Join(dataDir, "update-backups.json"), unix.O_RDONLY|unix.O_NONBLOCK|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0)
	if errors.Is(err, os.ErrNotExist) {
		return BackupSettings{RetainedVersions: DefaultRetainedVersions}, nil
	}
	if err != nil {
		return BackupSettings{}, err
	}
	file := os.NewFile(uintptr(fd), "update-backups.json")
	defer file.Close()
	info, err := file.Stat()
	if err != nil {
		return BackupSettings{}, err
	}
	if !info.Mode().IsRegular() || info.Mode().Perm() != 0600 || info.Sys().(*syscall.Stat_t).Uid != uint32(os.Geteuid()) || info.Size() > 4096 {
		return BackupSettings{}, errors.New("update backup settings require a private regular file")
	}
	raw, err := io.ReadAll(io.LimitReader(file, 4097))
	if err != nil {
		return BackupSettings{}, err
	}
	var settings BackupSettings
	if len(raw) > 4096 || Decode(raw, &settings) != nil || settings.RetainedVersions == 0 {
		return BackupSettings{}, ErrInvalidBackupSettings
	}
	return settings, nil
}

func SaveBackupSettings(dataDir string, settings BackupSettings) error {
	if settings.RetainedVersions == 0 {
		return ErrInvalidBackupSettings
	}
	if err := privateDirectory(dataDir); err != nil {
		return err
	}
	raw, err := json.Marshal(settings)
	if err != nil {
		return err
	}
	return atomicFile(filepath.Join(dataDir, "update-backups.json"), raw, 0600)
}

func ReconcileBackups(ctx context.Context, component, dataDir string) error {
	_, docker := os.Stat("/.dockerenv")
	if component != "agent" || docker != nil {
		jobs, err := loadJournals(updateState(dataDir))
		if err != nil || len(jobs) == 0 {
			return err
		}
	}
	response, err := Invoke(ctx, component, dataDir, RPC{Action: "retain-backups", Request: Request{Component: component}})
	if err != nil {
		return err
	}
	if response.Status != 200 {
		return errors.New(response.Error)
	}
	return nil
}

func (m *Manager) retainBackups(ctx context.Context, component string) (BackupSettings, error) {
	target := m.Config.Targets[component]
	settings, err := ReadBackupSettings(target.DataDir)
	if err != nil {
		return BackupSettings{}, err
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	jobs := make([]Job, 0, len(m.jobs))
	for _, job := range m.jobs {
		if job.Component == component && job.Finished != nil && !job.BackupDeleted {
			jobs = append(jobs, job)
		}
	}
	sort.Slice(jobs, func(i, j int) bool {
		if jobs[i].Started.Equal(jobs[j].Started) {
			return jobs[i].ID > jobs[j].ID
		}
		return jobs[i].Started.After(jobs[j].Started)
	})
	retained := make(map[string]struct{})
	var cleanupErr error
	for _, job := range jobs {
		if err := ctx.Err(); err != nil {
			return BackupSettings{}, errors.Join(cleanupErr, err)
		}
		workspace := filepath.Join(m.Config.StateDir, job.ID)
		if err := discardRelease(workspace); err != nil {
			cleanupErr = errors.Join(cleanupErr, fmt.Errorf("discard update download %s: %w", job.ID, err))
		}
		if job.Status == "failed" && !job.Switched && !job.Snapshot && job.OldBinary == filepath.Join(workspace, "previous-binary") {
			if err := discardStagedFile(workspace, "previous-binary"); err != nil {
				cleanupErr = errors.Join(cleanupErr, fmt.Errorf("discard unused update copy %s: %w", job.ID, err))
			} else {
				job.OldBinary = ""
				cleanupErr = errors.Join(cleanupErr, m.persist(job))
			}
		}
		rollbackBackup := job.Status == "succeeded" && job.Parent == "" && job.Switched && (job.OldBinary != "" || job.OldContainer != "")
		if !rollbackBackup && !job.BackupDeleting {
			continue
		}
		if rollbackBackup && !job.BackupDeleting {
			version := job.ID
			if ValidTag(component, job.Current) || ValidDevVersion(job.Current) {
				version = job.Current
			}
			if _, duplicate := retained[version]; !duplicate && uint64(len(retained)) < uint64(settings.RetainedVersions) {
				retained[version] = struct{}{}
				continue
			}
		}
		if _, err := m.deleteBackupLocked(ctx, job); err != nil {
			cleanupErr = errors.Join(cleanupErr, fmt.Errorf("prune update backup %s: %w", job.ID, err))
		}
	}
	return settings, cleanupErr
}

func discardRelease(workspace string) error {
	return discardStagedFile(workspace, "release-binary")
}

func discardStagedFile(workspace, name string) error {
	info, err := os.Lstat(workspace)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	if !info.IsDir() {
		return errors.New("update workspace is not a regular private directory")
	}
	if err := privateDirectory(workspace); err != nil {
		return err
	}
	path := filepath.Join(workspace, name)
	info, err = os.Lstat(path)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	if !info.Mode().IsRegular() || info.Sys().(*syscall.Stat_t).Uid != uint32(os.Geteuid()) {
		return errors.New("refusing to remove an invalid staged update file")
	}
	return os.Remove(path)
}
