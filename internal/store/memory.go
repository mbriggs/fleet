package store

import (
	"cmp"
	"context"
	"fmt"
	"io/fs"
	"log/slog"
	"math"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode"

	"github.com/mbriggs/fleet/internal/fleet"
)

const (
	MaxMemoryFileBytes = 4 * 1024 * 1024
	MaxAppendNoteBytes = 64 * 1024
)

// MemoryStore owns Markdown memory files under $FLEET_HOME/memory/ and keeps SQLite FTS5 in sync.
type MemoryStore struct {
	root          string
	db            *Database
	writeMu       sync.Mutex
	mtimesMu      sync.Mutex
	indexedMtimes map[fleet.RelMemoryPath]time.Time
}

func NewMemoryStore(root string, db *Database) *MemoryStore {
	return &MemoryStore{
		root:          root,
		db:            db,
		indexedMtimes: map[fleet.RelMemoryPath]time.Time{},
	}
}

func (m *MemoryStore) Root() string {
	return m.root
}

// ResolveMemoryTarget resolves a MemoryTarget into a validated RelMemoryPath.
func ResolveMemoryTarget(target fleet.MemoryTarget, callerAgent *fleet.AgentID) (fleet.RelMemoryPath, error) {
	switch target.Target {
	case "long_term":
		return fleet.LongTermMemoryPath(), nil
	case "daily":
		ymd := time.Now().UTC().Format("2006-01-02")
		if target.Date != nil && strings.TrimSpace(*target.Date) != "" {
			ymd = strings.TrimSpace(*target.Date)
		}
		return fleet.DailyMemoryPath(ymd)
	case "agent":
		if _, err := fleet.ParseAgentID(string(target.AgentID)); err != nil {
			return "", err
		}
		return fleet.MemoryPathForAgent(target.AgentID), nil
	case "agent_self":
		if callerAgent == nil {
			return "", fleet.InvalidInput("agent-self memory target requires an active agent session")
		}
		return fleet.MemoryPathForAgent(*callerAgent), nil
	default:
		return "", fleet.InvalidInput(fmt.Sprintf("unknown memory target '%s'", target.Target))
	}
}

// List returns summaries for all Markdown files under $FLEET_HOME/memory/.
func (m *MemoryStore) List() []fleet.MemoryFileSummary {
	out := []fleet.MemoryFileSummary{}
	walkMarkdownFiles(m.root, func(rel fleet.RelMemoryPath, info fs.FileInfo) {
		out = append(out, fleet.MemoryFileSummary{
			Path:      rel,
			Scope:     rel.Scope(),
			Bytes:     int(info.Size()),
			UpdatedAt: fleet.NewTimestamp(info.ModTime()),
		})
	})
	slices.SortFunc(out, func(a, b fleet.MemoryFileSummary) int {
		return cmp.Compare(a.Path, b.Path)
	})
	return out
}

// ListCharts scans Markdown memory files and extracts all fenced ```metric blocks.
func (m *MemoryStore) ListCharts() []fleet.MemoryMetricChart {
	files := []fleet.RelMemoryPath{}
	walkMarkdownFiles(m.root, func(rel fleet.RelMemoryPath, _ fs.FileInfo) {
		files = append(files, rel)
	})
	slices.Sort(files)

	charts := []fleet.MemoryMetricChart{}
	for _, rel := range files {
		full, err := EnsureNoSymlinkComponents(m.root, string(rel))
		if err != nil {
			continue
		}
		content, exists, err := ReadFileNoSymlink(full, MaxMemoryFileBytes)
		if err != nil || !exists {
			continue
		}
		charts = append(charts, ParseMetricBlocks(rel, content)...)
	}
	return charts
}

// Read reads a single memory file; returns NotFound if absent.
func (m *MemoryStore) Read(rel fleet.RelMemoryPath) (string, error) {
	full, err := EnsureNoSymlinkComponents(m.root, string(rel))
	if err != nil {
		return "", err
	}
	content, exists, err := ReadFileNoSymlink(full, MaxMemoryFileBytes)
	if err != nil {
		return "", err
	}
	if !exists {
		return "", fleet.NotFound("memory file", string(rel))
	}
	return content, nil
}

// ReadOptional reads a memory file, returning ("", false, nil) if absent.
func (m *MemoryStore) ReadOptional(rel fleet.RelMemoryPath) (string, bool, error) {
	content, err := m.Read(rel)
	if err != nil {
		if fleet.IsKind(err, fleet.ErrNotFound) {
			return "", false, nil
		}
		return "", false, err
	}
	return content, true, nil
}

// Write atomically replaces a memory file and updates the FTS5 index. With an expected
// revision, it writes nothing if the file holds something else.
func (m *MemoryStore) Write(ctx context.Context, rel fleet.RelMemoryPath, content string, expected *fleet.Revision) error {
	if len(content) > MaxMemoryFileBytes {
		return fleet.InvalidInput(fmt.Sprintf("memory file exceeds maximum size of %d bytes", MaxMemoryFileBytes))
	}
	m.writeMu.Lock()
	defer m.writeMu.Unlock()

	full, err := EnsureNoSymlinkComponents(m.root, string(rel))
	if err != nil {
		return err
	}
	if expected != nil {
		current, exists, err := ReadFileNoSymlink(full, MaxMemoryFileBytes)
		if err != nil {
			return err
		}
		var now fleet.Revision
		if exists {
			now = fleet.RevisionOf(current)
		}
		if err := fleet.CheckRevision(*expected, now); err != nil {
			return err
		}
	}
	if expected != nil && *expected == "" {
		// An agent can create the file on disk at the same moment.
		created, err := AtomicWriteNoClobber(full, []byte(content))
		if err != nil {
			return err
		}
		if !created {
			return fleet.Conflict("the file was just created, so nothing was saved")
		}
	} else if err := AtomicWrite(full, []byte(content)); err != nil {
		return err
	}
	mtime := time.Now()
	if info, err := os.Lstat(full); err == nil {
		mtime = info.ModTime()
	}
	if err := m.db.UpsertMemoryDoc(ctx, rel, rel.Scope(), content); err != nil {
		return err
	}
	m.mtimesMu.Lock()
	m.indexedMtimes[rel] = mtime
	m.mtimesMu.Unlock()
	return nil
}

// Append adds a timestamped bullet note atomically and updates the FTS5 index.
func (m *MemoryStore) Append(ctx context.Context, rel fleet.RelMemoryPath, note string) error {
	trimmed := strings.TrimSpace(note)
	if trimmed == "" {
		return fleet.InvalidInput("memory note cannot be empty")
	}
	if len(trimmed) > MaxAppendNoteBytes {
		return fleet.InvalidInput(fmt.Sprintf("memory note exceeds maximum size of %d bytes", MaxAppendNoteBytes))
	}

	m.writeMu.Lock()
	defer m.writeMu.Unlock()

	full, err := EnsureNoSymlinkComponents(m.root, string(rel))
	if err != nil {
		return err
	}
	content, exists, err := ReadFileNoSymlink(full, MaxMemoryFileBytes)
	if err != nil {
		return err
	}
	if !exists {
		content = fmt.Sprintf("# %s\n\n", defaultMemoryHeading(rel))
	}
	if content != "" && !strings.HasSuffix(content, "\n") {
		content += "\n"
	}
	entry := fmt.Sprintf("- %s — %s\n", time.Now().UTC().Format("2006-01-02 15:04 UTC"), trimmed)
	if len(content)+len(entry) > MaxMemoryFileBytes {
		return fleet.InvalidInput(fmt.Sprintf("memory file exceeds maximum size of %d bytes", MaxMemoryFileBytes))
	}
	content += entry

	if err := AtomicWrite(full, []byte(content)); err != nil {
		return err
	}
	mtime := time.Now()
	if info, err := os.Lstat(full); err == nil {
		mtime = info.ModTime()
	}
	if err := m.db.UpsertMemoryDoc(ctx, rel, rel.Scope(), content); err != nil {
		return err
	}
	m.mtimesMu.Lock()
	m.indexedMtimes[rel] = mtime
	m.mtimesMu.Unlock()
	return nil
}

// SyncFTS incrementally syncs external edits and prunes deleted files from SQLite FTS5.
func (m *MemoryStore) SyncFTS(ctx context.Context) (int, error) {
	m.writeMu.Lock()
	defer m.writeMu.Unlock()

	snapshot := map[fleet.RelMemoryPath]time.Time{}
	walkMarkdownFiles(m.root, func(rel fleet.RelMemoryPath, info fs.FileInfo) {
		snapshot[rel] = info.ModTime()
	})
	persisted, err := m.db.ListIndexedMemoryPaths(ctx)
	if err != nil {
		return 0, err
	}

	type changedEntry struct {
		rel   fleet.RelMemoryPath
		mtime time.Time
	}
	var changed []changedEntry
	removedSet := map[fleet.RelMemoryPath]struct{}{}

	m.mtimesMu.Lock()
	for rel, mt := range snapshot {
		if prev, ok := m.indexedMtimes[rel]; !ok || !prev.Equal(mt) {
			changed = append(changed, changedEntry{rel: rel, mtime: mt})
		}
	}
	for old := range m.indexedMtimes {
		if _, ok := snapshot[old]; !ok {
			removedSet[old] = struct{}{}
		}
	}
	m.mtimesMu.Unlock()

	for _, rel := range persisted {
		if _, ok := snapshot[rel]; !ok {
			removedSet[rel] = struct{}{}
		}
	}

	removals := make([]fleet.RelMemoryPath, 0, len(removedSet))
	for rel := range removedSet {
		removals = append(removals, rel)
	}
	if len(changed) == 0 && len(removals) == 0 {
		return 0, nil
	}

	docs := make([]MemoryFTSDoc, 0, len(changed))
	readMtimes := make([]changedEntry, 0, len(changed))
	for _, ch := range changed {
		full, err := EnsureNoSymlinkComponents(m.root, string(ch.rel))
		if err != nil {
			slog.Warn("skipping symlinked memory path during FTS sync", "path", ch.rel)
			continue
		}
		content, exists, err := ReadFileNoSymlink(full, MaxMemoryFileBytes)
		if err != nil {
			slog.Warn("skipping unreadable memory file during FTS sync", "path", ch.rel, "error", err)
			continue
		}
		if !exists {
			continue
		}
		docs = append(docs, MemoryFTSDoc{
			Path:    ch.rel,
			Scope:   ch.rel.Scope(),
			Content: content,
		})
		readMtimes = append(readMtimes, ch)
	}

	if err := m.db.ApplyMemoryFTSDelta(ctx, docs, removals); err != nil {
		return 0, err
	}

	m.mtimesMu.Lock()
	for _, item := range readMtimes {
		m.indexedMtimes[item.rel] = item.mtime
	}
	for _, rel := range removals {
		delete(m.indexedMtimes, rel)
	}
	m.mtimesMu.Unlock()

	return len(docs) + len(removals), nil
}

// Search syncs modified files and runs an FTS5 search.
func (m *MemoryStore) Search(ctx context.Context, query string, limit int) ([]fleet.MemorySearchHit, error) {
	if _, err := m.SyncFTS(ctx); err != nil {
		slog.Warn("memory FTS sync failed before search", "error", err)
	}
	return m.db.SearchMemory(ctx, query, limit)
}

// LoadSharedContext builds shared memory context (MEMORY.md + today & yesterday) for briefings.
func (m *MemoryStore) LoadSharedContext() (string, error) {
	var sections []string
	if lt, ok, err := m.ReadOptional(fleet.LongTermMemoryPath()); err != nil {
		return "", err
	} else if ok && strings.TrimSpace(lt) != "" {
		sections = append(sections, fmt.Sprintf("### Long-term memory (`MEMORY.md`)\n%s", fleet.ClipMemoryForBriefing(lt, 4000)))
	}

	now := time.Now().UTC()
	for _, dayOffset := range []int{0, 1} {
		ymd := now.AddDate(0, 0, -dayOffset).Format("2006-01-02")
		rel, err := fleet.DailyMemoryPath(ymd)
		if err != nil {
			continue
		}
		if body, ok, err := m.ReadOptional(rel); err != nil {
			return "", err
		} else if ok && strings.TrimSpace(body) != "" {
			sections = append(sections, fmt.Sprintf("### Daily log (`%s`)\n%s", rel, fleet.ClipTailChars(strings.TrimSpace(body), 3000)))
		}
	}
	return strings.Join(sections, "\n\n"), nil
}

func defaultMemoryHeading(rel fleet.RelMemoryPath) string {
	s := string(rel)
	if s == "MEMORY.md" {
		return "Long-term Memory"
	}
	if rest, ok := strings.CutPrefix(s, "agents/"); ok {
		if agent, ok := strings.CutSuffix(rest, ".md"); ok {
			return "Agent Notes: " + agent
		}
	}
	return strings.TrimSuffix(s, ".md")
}

func walkMarkdownFiles(root string, visit func(fleet.RelMemoryPath, fs.FileInfo)) {
	if _, err := os.Stat(root); err != nil {
		return
	}
	_ = filepath.WalkDir(root, func(p string, d fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			return nil //nolint:nilerr // best-effort walk skips unreadable entries
		}
		if p != root && strings.HasPrefix(d.Name(), ".") {
			if d.IsDir() {
				return filepath.SkipDir
			}
			return nil
		}
		if d.IsDir() || d.Type()&os.ModeSymlink != 0 || filepath.Ext(d.Name()) != ".md" {
			return nil
		}
		if info, infoErr := d.Info(); infoErr == nil && info.Mode().IsRegular() {
			if relOS, relErr := filepath.Rel(root, p); relErr == nil {
				if rel, parseErr := fleet.ParseRelMemoryPath(filepath.ToSlash(relOS)); parseErr == nil {
					visit(rel, info)
				}
			}
		}
		return nil
	})
}

// ParseMetricBlocks extracts all fenced ```metric blocks from a Markdown document.
func ParseMetricBlocks(rel fleet.RelMemoryPath, markdown string) []fleet.MemoryMetricChart {
	scope := rel.Scope()
	fallbackTitle := string(rel)
	if idx := strings.LastIndexByte(fallbackTitle, '/'); idx >= 0 {
		fallbackTitle = fallbackTitle[idx+1:]
	}
	fallbackTitle = strings.TrimSuffix(fallbackTitle, ".md")

	type activeChart struct {
		title  string
		unit   *string
		target *float64
		points []fleet.MemoryMetricPoint
	}

	var charts []fleet.MemoryMetricChart
	var active *activeChart

	for _, rawLine := range strings.Split(markdown, "\n") {
		trimmed := strings.TrimSpace(rawLine)
		if active != nil {
			if trimmed == "```" {
				if len(active.points) > 0 {
					charts = append(charts, fleet.MemoryMetricChart{
						Path:   string(rel),
						Scope:  scope,
						Title:  active.title,
						Unit:   active.unit,
						Target: active.target,
						Points: active.points,
					})
				}
				active = nil
			} else if trimmed != "" && !strings.HasPrefix(trimmed, "#") {
				if pt, ok := parseMetricPointLine(trimmed); ok {
					active.points = append(active.points, pt)
				}
			}
			continue
		}

		if rest, ok := strings.CutPrefix(trimmed, "```metric"); ok {
			if rest == "" || unicode.IsSpace(rune(rest[0])) {
				title, unit, target := parseMetricFenceHeader(strings.TrimSpace(rest), fallbackTitle)
				active = &activeChart{
					title:  title,
					unit:   unit,
					target: target,
				}
			}
		}
	}
	return charts
}

func parseMetricFenceHeader(header, fallbackTitle string) (title string, unit *string, target *float64) {
	var titleVal *string
	foundKV := false
	rest := strings.TrimSpace(header)

	for rest != "" {
		eqIdx := strings.IndexByte(rest, '=')
		if eqIdx < 0 {
			break
		}
		key := strings.TrimSpace(rest[:eqIdx])
		if strings.IndexFunc(key, unicode.IsSpace) >= 0 {
			break
		}
		foundKV = true
		val, nextRest := takeHeaderValue(rest[eqIdx+1:])
		rest = strings.TrimLeftFunc(nextRest, unicode.IsSpace)
		switch key {
		case "title", "name":
			if val != "" {
				v := val
				titleVal = &v
			}
		case "unit":
			if val != "" {
				v := val
				unit = &v
			}
		case "target", "goal":
			if n, err := strconv.ParseFloat(val, 64); err == nil && !math.IsNaN(n) && !math.IsInf(n, 0) {
				target = &n
			}
		}
	}

	if titleVal != nil {
		return *titleVal, unit, target
	}
	if !foundKV && header != "" {
		return header, unit, target
	}
	return fallbackTitle, unit, target
}

func takeHeaderValue(raw string) (val, rest string) {
	if raw == "" {
		return "", ""
	}
	if raw[0] == '"' || raw[0] == '\'' {
		q := raw[0]
		inner := raw[1:]
		if end := strings.IndexByte(inner, q); end >= 0 {
			return strings.TrimSpace(inner[:end]), inner[end+1:]
		}
		return strings.TrimSpace(inner), ""
	}
	if end := strings.IndexFunc(raw, unicode.IsSpace); end >= 0 {
		return strings.TrimSpace(raw[:end]), raw[end:]
	}
	return strings.TrimSpace(raw), ""
}

func parseMetricPointLine(line string) (fleet.MemoryMetricPoint, bool) {
	lhs, rhs, ok := strings.Cut(line, ",")
	if !ok {
		return fleet.MemoryMetricPoint{}, false
	}
	label := strings.TrimSpace(lhs)
	if label == "" {
		return fleet.MemoryMetricPoint{}, false
	}
	valRaw, noteRaw, hasNote := strings.Cut(rhs, ",")
	val, err := strconv.ParseFloat(strings.TrimSpace(valRaw), 64)
	if err != nil || math.IsNaN(val) || math.IsInf(val, 0) {
		return fleet.MemoryMetricPoint{}, false
	}
	var note *string
	if hasNote {
		if trimmed := strings.TrimSpace(noteRaw); trimmed != "" {
			note = &trimmed
		}
	}
	return fleet.MemoryMetricPoint{
		Label: label,
		Value: val,
		Note:  note,
	}, true
}
