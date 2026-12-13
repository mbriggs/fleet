package main

import (
	"bytes"
	"fmt"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"sort"
	"strings"

	"github.com/google/uuid"
	"github.com/mbriggs/fleet/assets"
)

func embeddedSkillNames() []string {
	entries, err := fs.ReadDir(assets.Skills, "skills")
	if err != nil {
		return nil
	}
	var names []string
	for _, e := range entries {
		if e.IsDir() && !strings.HasPrefix(e.Name(), ".") {
			names = append(names, e.Name())
		}
	}
	sort.Strings(names)
	return names
}

func detectSkillDirs(home string) []string {
	candidates := []string{
		filepath.Join(home, ".claude", "skills"),
		filepath.Join(home, ".agents", "skills"),
		filepath.Join(home, ".gemini", "config", "skills"),
	}
	var found []string
	for _, c := range candidates {
		if info, err := os.Stat(c); err == nil && info.IsDir() {
			found = append(found, c)
		}
	}
	return found
}

func installSkillsInto(targetDir string) ([]string, error) {
	if err := os.MkdirAll(targetDir, 0o750); err != nil {
		return nil, fmt.Errorf("creating %s: %w", targetDir, err)
	}
	var installed []string
	for _, name := range embeddedSkillNames() {
		dest := filepath.Join(targetDir, name)
		existingInfo, statErr := os.Lstat(dest)
		hadExisting := statErr == nil
		if hadExisting && existingInfo.Mode()&os.ModeSymlink != 0 {
			return nil, fmt.Errorf("refusing to overwrite symlinked skill path %s", dest)
		}

		token := strings.ReplaceAll(uuid.NewString(), "-", "")
		stage := filepath.Join(targetDir, fmt.Sprintf(".%s.stage.%s", name, token))
		backup := filepath.Join(targetDir, fmt.Sprintf(".%s.bak.%s", name, token))

		if err := copyEmbeddedSkillDir(path.Join("skills", name), stage); err != nil {
			_ = os.RemoveAll(stage)
			return nil, err
		}

		if hadExisting {
			if err := os.Rename(dest, backup); err != nil {
				_ = os.RemoveAll(stage)
				return nil, fmt.Errorf("backing up %s: %w", dest, err)
			}
		}
		if err := os.Rename(stage, dest); err != nil {
			if hadExisting {
				_ = os.Rename(backup, dest)
			}
			_ = os.RemoveAll(stage)
			return nil, fmt.Errorf("installing skill '%s': %w", name, err)
		}
		if hadExisting {
			_ = os.RemoveAll(backup)
		}
		installed = append(installed, name)
	}
	return installed, nil
}

func uninstallSkillsFrom(targetDir string) ([]string, error) {
	var removed []string
	for _, name := range embeddedSkillNames() {
		dest := filepath.Join(targetDir, name)
		info, err := os.Lstat(dest)
		if err != nil {
			continue
		}
		if info.Mode()&os.ModeSymlink != 0 {
			return nil, fmt.Errorf("refusing to remove symlinked skill path %s", dest)
		}
		if info.IsDir() {
			if err := os.RemoveAll(dest); err != nil {
				return nil, fmt.Errorf("removing %s: %w", dest, err)
			}
			removed = append(removed, name)
		}
	}
	return removed, nil
}

func skillsAreCurrent(targetDir string) bool {
	names := embeddedSkillNames()
	for _, name := range names {
		if !embeddedDirMatches(path.Join("skills", name), filepath.Join(targetDir, name)) {
			return false
		}
	}
	return true
}

func copyEmbeddedSkillDir(embedRoot, destRoot string) error {
	return fs.WalkDir(assets.Skills, embedRoot, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if p != embedRoot && strings.HasPrefix(d.Name(), ".") {
			if d.IsDir() {
				return fs.SkipDir
			}
			return nil
		}
		rel := strings.TrimPrefix(p, embedRoot)
		rel = strings.TrimPrefix(rel, "/")
		target := destRoot
		if rel != "" {
			target = filepath.Join(destRoot, filepath.FromSlash(rel))
		}
		if d.IsDir() {
			return os.MkdirAll(target, 0o750)
		}
		data, err := fs.ReadFile(assets.Skills, p)
		if err != nil {
			return err
		}
		if err := os.WriteFile(target, data, 0o600); err != nil {
			return fmt.Errorf("writing %s: %w", target, err)
		}
		return nil
	})
}

func embeddedDirMatches(embedRoot, destRoot string) bool {
	info, err := os.Lstat(destRoot)
	if err != nil || !info.IsDir() || info.Mode()&os.ModeSymlink != 0 {
		return false
	}
	ok := true
	_ = fs.WalkDir(assets.Skills, embedRoot, func(p string, d fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			ok = false
			return walkErr
		}
		if p != embedRoot && strings.HasPrefix(d.Name(), ".") {
			if d.IsDir() {
				return fs.SkipDir
			}
			return nil
		}
		rel := strings.TrimPrefix(p, embedRoot)
		rel = strings.TrimPrefix(rel, "/")
		target := destRoot
		if rel != "" {
			target = filepath.Join(destRoot, filepath.FromSlash(rel))
		}
		if d.IsDir() {
			di, err := os.Lstat(target)
			if err != nil || !di.IsDir() || di.Mode()&os.ModeSymlink != 0 {
				ok = false
				return fs.SkipAll
			}
			return nil
		}
		want, err := fs.ReadFile(assets.Skills, p)
		if err != nil {
			ok = false
			return fs.SkipAll
		}
		got, err := os.ReadFile(target)
		if err != nil || !bytes.Equal(got, want) {
			ok = false
			return fs.SkipAll
		}
		return nil
	})
	return ok
}
