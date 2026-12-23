package store

import (
	"bytes"
	"cmp"
	"errors"
	"fmt"
	"image"
	"image/png"
	"log/slog"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"

	"github.com/mbriggs/fleet/internal/fleet"
)

const (
	AvatarFile     = "fleet-avatar.png"
	AvatarSize     = 160
	AvatarBytes    = AvatarSize * AvatarSize * 4
	MaxAvatarBytes = 512 * 1024
)

// AgentStore manages directory-based agents/<name>/agent.md, avatars, and routines/<routine>.md.
type AgentStore struct {
	dir string
	mu  sync.Mutex
}

func NewAgentStore(dir string) *AgentStore {
	return &AgentStore{dir: dir}
}

func (s *AgentStore) Dir() string {
	return s.dir
}

func (s *AgentStore) AgentDirFor(id fleet.AgentID) string {
	return filepath.Join(s.dir, string(id))
}

func (s *AgentStore) PathFor(id fleet.AgentID) string {
	return filepath.Join(s.dir, string(id), "agent.md")
}

func (s *AgentStore) AvatarPathFor(id fleet.AgentID) string {
	return filepath.Join(s.dir, string(id), AvatarFile)
}

func (s *AgentStore) RoutinesDirFor(id fleet.AgentID) string {
	return filepath.Join(s.dir, string(id), "routines")
}

func (s *AgentStore) RoutinePathFor(agentID fleet.AgentID, routineID fleet.RoutineID) string {
	return filepath.Join(s.dir, string(agentID), "routines", string(routineID)+".md")
}

// List loads all valid agents sorted alphabetically by name, skipping malformed files with a warning.
func (s *AgentStore) List() ([]fleet.AgentDef, error) {
	entries, err := os.ReadDir(s.dir)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return []fleet.AgentDef{}, nil
		}
		return nil, fleet.IOErr("reading agents dir "+s.dir, err)
	}
	agents := make([]fleet.AgentDef, 0, len(entries))
	for _, entry := range entries {
		if !entry.IsDir() {
			continue
		}
		agentDir := filepath.Join(s.dir, entry.Name())
		agentPath := filepath.Join(agentDir, "agent.md")
		if _, err := os.Lstat(agentPath); err != nil {
			continue
		}
		def, err := loadAgentFile(agentPath, filepath.Join(agentDir, "routines"))
		if err != nil {
			slog.Warn("skipping invalid agent file", "path", agentPath, "error", err)
			continue
		}
		agents = append(agents, def)
	}
	slices.SortFunc(agents, func(a, b fleet.AgentDef) int {
		return cmp.Compare(a.Meta.Name, b.Meta.Name)
	})
	return agents, nil
}

// Get loads a single agent by ID, distinguishing NotFound from YAML config errors.
func (s *AgentStore) Get(id fleet.AgentID) (fleet.AgentDef, error) {
	agentPath := s.PathFor(id)
	raw, exists, err := ReadFileNoSymlink(agentPath, fleet.MaxAgentFileBytes)
	if err != nil {
		return fleet.AgentDef{}, err
	}
	if !exists {
		return fleet.AgentDef{}, fleet.NotFound("agent", string(id))
	}
	def, err := fleet.ParseAgentMarkdown(raw, agentPath)
	if err != nil {
		return fleet.AgentDef{}, err
	}
	def.AvatarVersion = avatarVersion(agentPath)
	routines, err := loadRoutinesDir(s.RoutinesDirFor(id))
	if err != nil {
		return fleet.AgentDef{}, err
	}
	def.Routines = routines
	return def, nil
}

// Avatar reads the raw PNG bytes for an agent's avatar without following symlinks.
func (s *AgentStore) Avatar(id fleet.AgentID) ([]byte, error) {
	avatarPath := s.AvatarPathFor(id)
	data, exists, err := ReadBytesNoSymlink(avatarPath, MaxAvatarBytes)
	if err != nil {
		return nil, err
	}
	if !exists {
		return nil, fleet.NotFound("avatar", string(id))
	}
	return data, nil
}

// SetAvatar stores a 160x160 RGBA pixel buffer as PNG, or deletes the avatar when rgba is nil.
func (s *AgentStore) SetAvatar(id fleet.AgentID, rgba []byte) error {
	s.mu.Lock()
	defer s.mu.Unlock()

	agentDir := s.AgentDirFor(id)
	info, err := os.Lstat(agentDir)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return fleet.NotFound("agent", string(id))
		}
		return fleet.IOErr("stat "+agentDir, err)
	}
	if info.Mode()&os.ModeSymlink != 0 {
		return fleet.Forbidden("refusing to follow symlinked agent directory " + agentDir)
	}
	if !info.IsDir() {
		return fleet.NotFound("agent", string(id))
	}
	if _, err := os.Lstat(s.PathFor(id)); err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return fleet.NotFound("agent", string(id))
		}
		return fleet.IOErr("stat "+s.PathFor(id), err)
	}

	avatarPath := s.AvatarPathFor(id)
	if rgba == nil {
		err := RemoveRegularFile(avatarPath, "avatar", string(id))
		if fleet.IsKind(err, fleet.ErrNotFound) {
			return nil
		}
		return err
	}
	if len(rgba) != AvatarBytes {
		return fleet.InvalidInput(fmt.Sprintf("avatar must be %dx%d RGBA (%d bytes), got %d", AvatarSize, AvatarSize, AvatarBytes, len(rgba)))
	}
	pngBytes, err := encodeAvatarPNG(rgba)
	if err != nil {
		return err
	}
	return AtomicWrite(avatarPath, pngBytes)
}

func encodeAvatarPNG(rgba []byte) ([]byte, error) {
	img := &image.RGBA{
		Pix:    rgba,
		Stride: AvatarSize * 4,
		Rect:   image.Rect(0, 0, AvatarSize, AvatarSize),
	}
	var buf bytes.Buffer
	if err := png.Encode(&buf, img); err != nil {
		return nil, fleet.InternalErr("encoding avatar png", err)
	}
	return buf.Bytes(), nil
}

// ReadSource reads the raw Markdown text of agents/<id>/agent.md.
func (s *AgentStore) ReadSource(id fleet.AgentID) (string, error) {
	raw, exists, err := ReadFileNoSymlink(s.PathFor(id), fleet.MaxAgentFileBytes)
	if err != nil {
		return "", err
	}
	if !exists {
		return "", fleet.NotFound("agent", string(id))
	}
	return raw, nil
}

// Create creates a new agent directory and agent.md, failing on case-insensitive name collisions.
func (s *AgentStore) Create(agent fleet.AgentDef) (fleet.AgentDef, error) {
	s.mu.Lock()
	defer s.mu.Unlock()

	if err := EnsureOwnerDir(s.dir); err != nil {
		return fleet.AgentDef{}, err
	}
	if err := checkCaseCollision(s.dir, string(agent.Meta.Name), "agent"); err != nil {
		return fleet.AgentDef{}, err
	}

	rendered, err := fleet.RenderAgentMarkdown(agent)
	if err != nil {
		return fleet.AgentDef{}, err
	}
	agentDir := s.AgentDirFor(agent.Meta.Name)
	if err := EnsureOwnerDir(agentDir); err != nil {
		return fleet.AgentDef{}, err
	}
	path := s.PathFor(agent.Meta.Name)
	created, err := AtomicWriteNoClobber(path, []byte(rendered))
	if err != nil {
		return fleet.AgentDef{}, err
	}
	if !created {
		return fleet.AgentDef{}, fleet.Conflict(fmt.Sprintf("agent '%s' already exists", agent.Meta.Name))
	}
	return s.Get(agent.Meta.Name)
}

// SaveGuardrails replaces only an agent's guardrails, so an edit made while they were being
// worked out isn't lost.
func (s *AgentStore) SaveGuardrails(id fleet.AgentID, guardrails fleet.Guardrails) (fleet.AgentDef, error) {
	s.mu.Lock()
	defer s.mu.Unlock()

	agent, err := s.Get(id)
	if err != nil {
		return fleet.AgentDef{}, err
	}
	agent.Meta.Guardrails = guardrails
	rendered, err := fleet.RenderAgentMarkdown(agent)
	if err != nil {
		return fleet.AgentDef{}, err
	}
	if err := EnsureOwnerDir(s.AgentDirFor(agent.Meta.Name)); err != nil {
		return fleet.AgentDef{}, err
	}
	if err := AtomicWrite(s.PathFor(agent.Meta.Name), []byte(rendered)); err != nil {
		return fleet.AgentDef{}, err
	}
	return s.Get(agent.Meta.Name)
}

// SaveSource validates and persists raw Markdown source for an existing agent.
func (s *AgentStore) SaveSource(id fleet.AgentID, raw string, expected *fleet.Revision) (fleet.AgentDef, error) {
	s.mu.Lock()
	defer s.mu.Unlock()

	path := s.PathFor(id)
	parsed, err := fleet.ParseAgentMarkdown(raw, path)
	if err != nil {
		return fleet.AgentDef{}, err
	}
	if parsed.Meta.Name != id {
		return fleet.AgentDef{}, fleet.InvalidInput(fmt.Sprintf("frontmatter name '%s' must match agent '%s'", parsed.Meta.Name, id))
	}
	if expected != nil {
		current, exists, err := ReadFileNoSymlink(path, fleet.MaxAgentFileBytes)
		if err != nil {
			return fleet.AgentDef{}, err
		}
		// Saving an edit never brings back something that was deleted.
		if !exists {
			return fleet.AgentDef{}, fleet.Conflict("this was deleted since it was opened, so nothing was saved")
		}
		if err := fleet.CheckRevision(*expected, fleet.RevisionOf(current)); err != nil {
			return fleet.AgentDef{}, err
		}
	}
	if err := EnsureOwnerDir(s.AgentDirFor(id)); err != nil {
		return fleet.AgentDef{}, err
	}
	if err := AtomicWrite(path, []byte(raw)); err != nil {
		return fleet.AgentDef{}, err
	}
	return s.Get(id)
}

// Delete removes an agent directory, its agent.md, avatar, and routines safely without following symlinks.
func (s *AgentStore) Delete(id fleet.AgentID) error {
	s.mu.Lock()
	defer s.mu.Unlock()

	agentDir := s.AgentDirFor(id)
	info, err := os.Lstat(agentDir)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return fleet.NotFound("agent", string(id))
		}
		return fleet.IOErr("stat "+agentDir, err)
	}
	if info.Mode()&os.ModeSymlink != 0 {
		return fleet.Forbidden("refusing to delete symlinked agent directory " + agentDir)
	}
	if !info.IsDir() {
		return fleet.NotFound("agent", string(id))
	}

	avatarPath := s.AvatarPathFor(id)
	if aInfo, err := os.Lstat(avatarPath); err == nil && aInfo.Mode().IsRegular() {
		if err := RemoveRegularFile(avatarPath, "avatar", string(id)); err != nil {
			return err
		}
	}
	agentMD := s.PathFor(id)
	if _, err := os.Lstat(agentMD); err == nil {
		if err := RemoveRegularFile(agentMD, "agent", string(id)); err != nil {
			return err
		}
	}
	if err := removeRoutinesDir(s.RoutinesDirFor(id)); err != nil {
		return err
	}
	_ = os.Remove(agentDir)
	return nil
}

// --- Routine CRUD ---

func (s *AgentStore) GetRoutine(agentID fleet.AgentID, routineID fleet.RoutineID) (fleet.RoutineDef, error) {
	if _, err := s.Get(agentID); err != nil {
		return fleet.RoutineDef{}, err
	}
	path := s.RoutinePathFor(agentID, routineID)
	raw, exists, err := ReadFileNoSymlink(path, fleet.MaxAgentFileBytes)
	if err != nil {
		return fleet.RoutineDef{}, err
	}
	if !exists {
		return fleet.RoutineDef{}, fleet.NotFound("routine", fmt.Sprintf("%s:%s", agentID, routineID))
	}
	return fleet.ParseRoutineMarkdown(raw, path)
}

func (s *AgentStore) ReadRoutineSource(agentID fleet.AgentID, routineID fleet.RoutineID) (fleet.RoutineDef, string, error) {
	if _, err := s.Get(agentID); err != nil {
		return fleet.RoutineDef{}, "", err
	}
	path := s.RoutinePathFor(agentID, routineID)
	raw, exists, err := ReadFileNoSymlink(path, fleet.MaxAgentFileBytes)
	if err != nil {
		return fleet.RoutineDef{}, "", err
	}
	if !exists {
		return fleet.RoutineDef{}, "", fleet.NotFound("routine", fmt.Sprintf("%s:%s", agentID, routineID))
	}
	def, err := fleet.ParseRoutineMarkdown(raw, path)
	if err != nil {
		return fleet.RoutineDef{}, "", err
	}
	return def, raw, nil
}

func (s *AgentStore) CreateRoutine(agentID fleet.AgentID, routine fleet.RoutineDef) (fleet.RoutineDef, error) {
	s.mu.Lock()
	defer s.mu.Unlock()

	if _, err := s.Get(agentID); err != nil {
		return fleet.RoutineDef{}, err
	}
	rDir := s.RoutinesDirFor(agentID)
	if err := EnsureOwnerDir(rDir); err != nil {
		return fleet.RoutineDef{}, err
	}
	fileName := string(routine.Meta.Name) + ".md"
	if err := checkCaseCollision(rDir, fileName, "routine"); err != nil {
		return fleet.RoutineDef{}, err
	}
	rendered, err := fleet.RenderRoutineMarkdown(routine)
	if err != nil {
		return fleet.RoutineDef{}, err
	}
	path := s.RoutinePathFor(agentID, routine.Meta.Name)
	created, err := AtomicWriteNoClobber(path, []byte(rendered))
	if err != nil {
		return fleet.RoutineDef{}, err
	}
	if !created {
		return fleet.RoutineDef{}, fleet.Conflict(fmt.Sprintf("routine '%s:%s' already exists", agentID, routine.Meta.Name))
	}
	return fleet.ParseRoutineMarkdown(rendered, path)
}

func (s *AgentStore) SaveRoutine(agentID fleet.AgentID, routine fleet.RoutineDef) (fleet.RoutineDef, error) {
	s.mu.Lock()
	defer s.mu.Unlock()

	if _, err := s.Get(agentID); err != nil {
		return fleet.RoutineDef{}, err
	}
	rDir := s.RoutinesDirFor(agentID)
	if err := EnsureOwnerDir(rDir); err != nil {
		return fleet.RoutineDef{}, err
	}
	rendered, err := fleet.RenderRoutineMarkdown(routine)
	if err != nil {
		return fleet.RoutineDef{}, err
	}
	path := s.RoutinePathFor(agentID, routine.Meta.Name)
	if err := AtomicWrite(path, []byte(rendered)); err != nil {
		return fleet.RoutineDef{}, err
	}
	return fleet.ParseRoutineMarkdown(rendered, path)
}

func (s *AgentStore) SaveRoutineSource(agentID fleet.AgentID, routineID fleet.RoutineID, raw string, expected *fleet.Revision) (fleet.RoutineDef, error) {
	s.mu.Lock()
	defer s.mu.Unlock()

	if _, err := s.Get(agentID); err != nil {
		return fleet.RoutineDef{}, err
	}
	rDir := s.RoutinesDirFor(agentID)
	if err := EnsureOwnerDir(rDir); err != nil {
		return fleet.RoutineDef{}, err
	}
	path := s.RoutinePathFor(agentID, routineID)
	parsed, err := fleet.ParseRoutineMarkdown(raw, path)
	if err != nil {
		return fleet.RoutineDef{}, err
	}
	if parsed.Meta.Name != routineID {
		return fleet.RoutineDef{}, fleet.InvalidInput(fmt.Sprintf("frontmatter name '%s' must match routine '%s'", parsed.Meta.Name, routineID))
	}
	if expected != nil {
		current, exists, err := ReadFileNoSymlink(path, fleet.MaxAgentFileBytes)
		if err != nil {
			return fleet.RoutineDef{}, err
		}
		// Saving an edit never brings back something that was deleted.
		if !exists {
			return fleet.RoutineDef{}, fleet.Conflict("this was deleted since it was opened, so nothing was saved")
		}
		if err := fleet.CheckRevision(*expected, fleet.RevisionOf(current)); err != nil {
			return fleet.RoutineDef{}, err
		}
	}
	if err := AtomicWrite(path, []byte(raw)); err != nil {
		return fleet.RoutineDef{}, err
	}
	return parsed, nil
}

func (s *AgentStore) DeleteRoutine(agentID fleet.AgentID, routineID fleet.RoutineID) error {
	s.mu.Lock()
	defer s.mu.Unlock()

	path := s.RoutinePathFor(agentID, routineID)
	return RemoveRegularFile(path, "routine", fmt.Sprintf("%s:%s", agentID, routineID))
}

// --- Internal helpers ---

func checkCaseCollision(dir, targetName, entity string) error {
	entries, err := os.ReadDir(dir)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil
		}
		return fleet.IOErr("reading "+dir, err)
	}
	for _, entry := range entries {
		if strings.EqualFold(entry.Name(), targetName) {
			return fleet.Conflict(fmt.Sprintf("%s '%s' already exists", entity, strings.TrimSuffix(targetName, ".md")))
		}
	}
	return nil
}

func avatarVersion(agentPath string) *string {
	avatarPath := filepath.Join(filepath.Dir(agentPath), AvatarFile)
	info, err := os.Lstat(avatarPath)
	if err != nil || !info.Mode().IsRegular() {
		return nil
	}
	v := strconv.FormatInt(info.ModTime().UnixNano(), 10)
	return &v
}

func loadAgentFile(agentPath, routinesDir string) (fleet.AgentDef, error) {
	raw, exists, err := ReadFileNoSymlink(agentPath, fleet.MaxAgentFileBytes)
	if err != nil {
		return fleet.AgentDef{}, err
	}
	if !exists {
		return fleet.AgentDef{}, fleet.NotFound("agent", agentPath)
	}
	def, err := fleet.ParseAgentMarkdown(raw, agentPath)
	if err != nil {
		return fleet.AgentDef{}, err
	}
	def.AvatarVersion = avatarVersion(agentPath)
	routines, err := loadRoutinesDir(routinesDir)
	if err != nil {
		return fleet.AgentDef{}, err
	}
	def.Routines = routines
	return def, nil
}

func loadRoutinesDir(routinesDir string) ([]fleet.RoutineDef, error) {
	info, err := os.Lstat(routinesDir)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return []fleet.RoutineDef{}, nil
		}
		return nil, fleet.IOErr("stat "+routinesDir, err)
	}
	if info.Mode()&os.ModeSymlink != 0 || !info.IsDir() {
		return []fleet.RoutineDef{}, nil
	}
	entries, err := os.ReadDir(routinesDir)
	if err != nil {
		return nil, fleet.IOErr("reading routines dir "+routinesDir, err)
	}
	routines := make([]fleet.RoutineDef, 0, len(entries))
	for _, entry := range entries {
		if !entry.Type().IsRegular() || filepath.Ext(entry.Name()) != ".md" {
			continue
		}
		path := filepath.Join(routinesDir, entry.Name())
		raw, exists, err := ReadFileNoSymlink(path, fleet.MaxAgentFileBytes)
		if err != nil || !exists {
			slog.Warn("skipping invalid routine file", "path", path, "error", err)
			continue
		}
		def, err := fleet.ParseRoutineMarkdown(raw, path)
		if err != nil {
			slog.Warn("skipping invalid routine file", "path", path, "error", err)
			continue
		}
		routines = append(routines, def)
	}
	slices.SortFunc(routines, func(a, b fleet.RoutineDef) int {
		return cmp.Compare(a.Meta.Name, b.Meta.Name)
	})
	return routines, nil
}

func removeRoutinesDir(routinesDir string) error {
	info, err := os.Lstat(routinesDir)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil
		}
		return fleet.IOErr("stat "+routinesDir, err)
	}
	if info.Mode()&os.ModeSymlink != 0 {
		return fleet.Forbidden("refusing to delete symlinked routines dir " + routinesDir)
	}
	if !info.IsDir() {
		return nil
	}
	entries, err := os.ReadDir(routinesDir)
	if err != nil {
		return fleet.IOErr("reading "+routinesDir, err)
	}
	for _, entry := range entries {
		p := filepath.Join(routinesDir, entry.Name())
		if err := RemoveRegularFile(p, "routine", p); err != nil {
			return err
		}
	}
	_ = os.Remove(routinesDir)
	return nil
}
