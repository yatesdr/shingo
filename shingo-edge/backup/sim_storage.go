//go:build sim

package backup

import (
	"context"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"strings"

	"shingoedge/config"
)

// dirStorage is a Storage on a local directory, for the sim's Edge backup and
// restore rig: the dev stack runs no S3. A key is a slash path under root.
// Sim builds only (TestProductionBuild_NoRigIsCompiledIn).
type dirStorage struct{ root string }

func (d dirStorage) path(key string) (string, error) {
	clean := filepath.Clean(filepath.FromSlash(key))
	if key == "" || filepath.IsAbs(clean) || clean == ".." || strings.HasPrefix(clean, ".."+string(filepath.Separator)) {
		return "", fmt.Errorf("backup key %q is not a path under %s", key, d.root)
	}
	return filepath.Join(d.root, clean), nil
}

func (d dirStorage) Test(context.Context, string) error { return os.MkdirAll(d.root, 0o755) }

func (d dirStorage) Put(_ context.Context, key string, body io.Reader, _ int64, _ map[string]string) error {
	p, err := d.path(key)
	if err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
		return err
	}
	data, err := io.ReadAll(body)
	if err != nil {
		return err
	}
	return atomicWrite(p, data, 0o644)
}

func (d dirStorage) Get(_ context.Context, key string) (io.ReadCloser, error) {
	p, err := d.path(key)
	if err != nil {
		return nil, err
	}
	return os.Open(p)
}

func (d dirStorage) List(_ context.Context, prefix string) ([]ObjectInfo, error) {
	var out []ObjectInfo
	err := filepath.WalkDir(d.root, func(p string, e fs.DirEntry, err error) error {
		if err != nil {
			if os.IsNotExist(err) && p == d.root {
				return filepath.SkipDir
			}
			return err
		}
		if e.IsDir() || strings.HasSuffix(p, ".tmp") {
			return nil
		}
		rel, err := filepath.Rel(d.root, p)
		if err != nil {
			return err
		}
		key := filepath.ToSlash(rel)
		if !strings.HasPrefix(key, prefix) {
			return nil
		}
		info, err := e.Info()
		if err != nil {
			return err
		}
		mod := info.ModTime().UTC()
		out = append(out, ObjectInfo{Key: key, Size: info.Size(), LastModified: &mod})
		return nil
	})
	return out, err
}

func (d dirStorage) Delete(_ context.Context, key string) error {
	p, err := d.path(key)
	if err != nil {
		return err
	}
	if err := os.Remove(p); err != nil && !os.IsNotExist(err) {
		return err
	}
	return nil
}

// UseDirStorage keeps this service's backups in dir instead of S3: the sim's
// Edge backup rig. Call it before Start: the loop reads the factory.
func (s *Service) UseDirStorage(dir string) {
	s.storageFactory = func(config.BackupS3Config) (Storage, error) { return dirStorage{root: dir}, nil }
}

// SimBackupKey is the key a sim backup named name is kept under, beside this
// station's run backups.
func (s *Service) SimBackupKey(name string) string {
	return objectPrefix(s.cfg.StationID()) + "sim/" + sanitizeKeyPart(name) + ".tar.gz"
}

// SimBackupNow takes a backup as a run does (createSnapshotArchive: the
// database through VACUUM INTO and the config file, under a manifest) and
// keeps it under SimBackupKey(name), with no prune: a named backup stays
// until the stack's volume goes. A name already taken is replaced. Restore it
// with StageRestore, as the Configuration page does.
func (s *Service) SimBackupNow(ctx context.Context, name string) (string, error) {
	if strings.TrimSpace(name) == "" {
		return "", fmt.Errorf("a sim backup needs a name")
	}
	storage, _, _, err := s.storageFromConfig()
	if err != nil {
		return "", err
	}
	archivePath, _, size, cleanup, err := createSnapshotArchive(s.db, s.cfg, s.configPath, s.appVersion)
	if err != nil {
		return "", err
	}
	defer cleanup()
	f, err := os.Open(archivePath)
	if err != nil {
		return "", err
	}
	defer f.Close()
	key := s.SimBackupKey(name)
	if err := storage.Put(ctx, key, f, size, nil); err != nil {
		return "", err
	}
	return key, nil
}
