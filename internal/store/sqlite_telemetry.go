package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"math"
	"strings"
	"unicode"

	"github.com/mbriggs/fleet/internal/fleet"
)

// MemoryFTSDoc is a single document upsert for the derived FTS5 table.
type MemoryFTSDoc struct {
	Path    fleet.RelMemoryPath
	Scope   string
	Content string
}

func (d *Database) RecordMetric(
	ctx context.Context,
	agentID fleet.AgentID,
	sessionID *fleet.SessionID,
	name string,
	value float64,
	unit *string,
	tags json.RawMessage,
) (fleet.MetricPoint, error) {
	if math.IsNaN(value) || math.IsInf(value, 0) {
		return fleet.MetricPoint{}, fleet.InvalidInput("metric value must be a finite number")
	}
	recordedAt := fleet.Now()
	var sidArg, tagsArg any
	if sessionID != nil {
		sidArg = string(*sessionID)
	}
	var cleanTags json.RawMessage
	if len(tags) > 0 && string(tags) != "null" {
		tagsArg = string(tags)
		cleanTags = append(json.RawMessage(nil), tags...)
	}
	res, err := d.db.ExecContext(ctx, `
		INSERT INTO metrics (agent_id, session_id, name, value, unit, tags_json, recorded_at)
		VALUES (?, ?, ?, ?, ?, ?, ?)
	`, string(agentID), sidArg, name, value, unit, tagsArg, recordedAt)
	if err != nil {
		return fleet.MetricPoint{}, sqlErr(err)
	}
	id, _ := res.LastInsertId()
	return fleet.MetricPoint{
		ID:         id,
		AgentID:    agentID,
		SessionID:  sessionID,
		Name:       name,
		Value:      value,
		Unit:       unit,
		Tags:       cleanTags,
		RecordedAt: recordedAt,
	}, nil
}

func (d *Database) ListMetrics(ctx context.Context, agentID *fleet.AgentID, metricName *string, limit int) ([]fleet.MetricPoint, error) {
	return d.ListLatestMetrics(ctx, agentID, metricName, limit, 0)
}

// ListLatestMetrics returns at most perName points of each measurement, or any number if it's 0, so one
// that's recorded often can't crowd out the others.
func (d *Database) ListLatestMetrics(ctx context.Context, agentID *fleet.AgentID, metricName *string, limit, perName int) ([]fleet.MetricPoint, error) {
	lim := clampLimit(limit, 200, 2000)
	var aidArg, nameArg any
	if agentID != nil {
		aidArg = string(*agentID)
	}
	if metricName != nil {
		nameArg = *metricName
	}
	rows, err := d.db.QueryContext(ctx, `
		SELECT id, agent_id, session_id, name, value, unit, tags_json, recorded_at
		FROM (
			SELECT *, ROW_NUMBER() OVER (PARTITION BY agent_id, name ORDER BY recorded_at DESC, rowid DESC) AS nth
			FROM metrics
			WHERE (? IS NULL OR agent_id = ?) AND (? IS NULL OR name = ?)
		)
		WHERE ? = 0 OR nth <= ?
		ORDER BY recorded_at DESC
		LIMIT ?
	`, aidArg, aidArg, nameArg, nameArg, perName, perName, lim)
	if err != nil {
		return nil, sqlErr(err)
	}
	defer func() { _ = rows.Close() }()

	out := []fleet.MetricPoint{}
	for rows.Next() {
		var m fleet.MetricPoint
		var aidStr, recStr string
		var sidStr, unitStr, tagsStr sql.NullString
		if err := rows.Scan(&m.ID, &aidStr, &sidStr, &m.Name, &m.Value, &unitStr, &tagsStr, &recStr); err != nil {
			return nil, sqlErr(err)
		}
		aid, err := fleet.ParseAgentID(aidStr)
		if err != nil {
			return nil, err
		}
		m.AgentID = aid
		if sidStr.Valid {
			sid, err := fleet.ParseSessionID(sidStr.String)
			if err != nil {
				return nil, err
			}
			m.SessionID = &sid
		}
		if unitStr.Valid {
			v := unitStr.String
			m.Unit = &v
		}
		if tagsStr.Valid {
			if !json.Valid([]byte(tagsStr.String)) {
				return nil, fleet.StoreErr("corrupt metric tags_json", nil)
			}
			m.Tags = json.RawMessage(tagsStr.String)
		}
		ts, err := fleet.ParseTimestamp(recStr)
		if err != nil {
			return nil, fleet.StoreErr("invalid metric timestamp", err)
		}
		m.RecordedAt = ts
		out = append(out, m)
	}
	if err := rows.Err(); err != nil {
		return nil, sqlErr(err)
	}
	return out, nil
}

func (d *Database) AddArtifact(
	ctx context.Context,
	sessionID fleet.SessionID,
	agentID fleet.AgentID,
	threadID *fleet.ThreadID,
	kind, label, location string,
) (fleet.ArtifactRecord, error) {
	cleanLoc, err := fleet.ValidateArtifactLocation(location)
	if err != nil {
		return fleet.ArtifactRecord{}, err
	}
	createdAt := fleet.Now()

	tx, err := d.db.BeginTx(ctx, nil)
	if err != nil {
		return fleet.ArtifactRecord{}, sqlErr(err)
	}
	defer func() { _ = tx.Rollback() }()

	effectiveThreadID, err := resolveArtifactThreadID(ctx, tx, sessionID, threadID)
	if err != nil {
		return fleet.ArtifactRecord{}, err
	}
	var threadArg any
	if effectiveThreadID != nil {
		threadArg = string(*effectiveThreadID)
	}

	res, err := tx.ExecContext(ctx, `
		INSERT INTO artifacts (session_id, agent_id, thread_id, kind, label, location, created_at)
		VALUES (?, ?, ?, ?, ?, ?, ?)
	`, string(sessionID), string(agentID), threadArg, kind, label, cleanLoc, createdAt)
	if err != nil {
		return fleet.ArtifactRecord{}, sqlErr(err)
	}
	id, _ := res.LastInsertId()

	if pullRequest.MatchString(cleanLoc) {
		if _, err := tx.ExecContext(ctx, "UPDATE sessions SET pr_url = ? WHERE id = ?", cleanLoc, string(sessionID)); err != nil {
			return fleet.ArtifactRecord{}, sqlErr(err)
		}
	}
	if err := tx.Commit(); err != nil {
		return fleet.ArtifactRecord{}, sqlErr(err)
	}

	return fleet.ArtifactRecord{
		ID:        id,
		SessionID: sessionID,
		AgentID:   agentID,
		ThreadID:  effectiveThreadID,
		Kind:      kind,
		Label:     label,
		Location:  cleanLoc,
		CreatedAt: createdAt,
	}, nil
}

func resolveArtifactThreadID(ctx context.Context, tx *sql.Tx, sessionID fleet.SessionID, explicit *fleet.ThreadID) (*fleet.ThreadID, error) {
	if explicit != nil {
		v := *explicit
		return &v, nil
	}
	var raw sql.NullString
	if err := tx.QueryRowContext(ctx, "SELECT thread_id FROM sessions WHERE id = ?", string(sessionID)).Scan(&raw); err != nil {
		return nil, sqlErr(err)
	}
	if !raw.Valid || raw.String == "" {
		return nil, nil
	}
	parsed, err := fleet.ParseThreadID(raw.String)
	if err != nil {
		return nil, err
	}
	return &parsed, nil
}

func (d *Database) ListArtifacts(ctx context.Context, sessionID fleet.SessionID) ([]fleet.ArtifactRecord, error) {
	return queryArtifacts(ctx, d.db, `
		SELECT id, session_id, agent_id, thread_id, kind, label, location, created_at
		FROM artifacts WHERE session_id = ? ORDER BY created_at ASC LIMIT 200
	`, string(sessionID))
}

func queryArtifacts(ctx context.Context, q queryer, query string, args ...any) ([]fleet.ArtifactRecord, error) {
	rows, err := q.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, sqlErr(err)
	}
	defer func() { _ = rows.Close() }()

	out := []fleet.ArtifactRecord{}
	for rows.Next() {
		a, err := scanArtifact(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, a)
	}
	return out, sqlErr(rows.Err())
}

func scanArtifact(s rowScanner) (fleet.ArtifactRecord, error) {
	var a fleet.ArtifactRecord
	var sidStr, aidStr, createdStr string
	var tidStr sql.NullString
	if err := s.Scan(&a.ID, &sidStr, &aidStr, &tidStr, &a.Kind, &a.Label, &a.Location, &createdStr); err != nil {
		return fleet.ArtifactRecord{}, sqlErr(err)
	}
	sid, err := fleet.ParseSessionID(sidStr)
	if err != nil {
		return fleet.ArtifactRecord{}, err
	}
	aid, err := fleet.ParseAgentID(aidStr)
	if err != nil {
		return fleet.ArtifactRecord{}, err
	}
	if tidStr.Valid && tidStr.String != "" {
		tid, err := fleet.ParseThreadID(tidStr.String)
		if err != nil {
			return fleet.ArtifactRecord{}, err
		}
		a.ThreadID = &tid
	}
	ts, err := fleet.ParseTimestamp(createdStr)
	if err != nil {
		return fleet.ArtifactRecord{}, fleet.StoreErr("invalid artifact timestamp", err)
	}
	a.SessionID = sid
	a.AgentID = aid
	a.CreatedAt = ts
	return a, nil
}

func (d *Database) UpsertMemoryDoc(ctx context.Context, path fleet.RelMemoryPath, scope, content string) error {
	return d.ApplyMemoryFTSDelta(ctx, []MemoryFTSDoc{{Path: path, Scope: scope, Content: content}}, nil)
}

func (d *Database) ApplyMemoryFTSDelta(ctx context.Context, upserts []MemoryFTSDoc, removals []fleet.RelMemoryPath) error {
	tx, err := d.db.BeginTx(ctx, nil)
	if err != nil {
		return sqlErr(err)
	}
	defer func() { _ = tx.Rollback() }()

	for _, rel := range removals {
		if _, err := tx.ExecContext(ctx, "DELETE FROM memory_fts WHERE path = ?", string(rel)); err != nil {
			return sqlErr(err)
		}
	}
	for _, doc := range upserts {
		if _, err := tx.ExecContext(ctx, "DELETE FROM memory_fts WHERE path = ?", string(doc.Path)); err != nil {
			return sqlErr(err)
		}
		if _, err := tx.ExecContext(ctx,
			"INSERT INTO memory_fts (path, scope, content) VALUES (?, ?, ?)",
			string(doc.Path), doc.Scope, doc.Content,
		); err != nil {
			return sqlErr(err)
		}
	}
	return sqlErr(tx.Commit())
}

func (d *Database) ListIndexedMemoryPaths(ctx context.Context) ([]fleet.RelMemoryPath, error) {
	rows, err := d.db.QueryContext(ctx, "SELECT path FROM memory_fts")
	if err != nil {
		return nil, sqlErr(err)
	}
	defer func() { _ = rows.Close() }()

	out := []fleet.RelMemoryPath{}
	for rows.Next() {
		var raw string
		if err := rows.Scan(&raw); err != nil {
			return nil, sqlErr(err)
		}
		if rel, err := fleet.ParseRelMemoryPath(raw); err == nil {
			out = append(out, rel)
		}
	}
	if err := rows.Err(); err != nil {
		return nil, sqlErr(err)
	}
	return out, nil
}

// SanitizeFTSQuery turns an arbitrary user query string into a safe FTS5 MATCH expression.
func SanitizeFTSQuery(raw string) string {
	clipped := takeRunes(raw, 512)
	fields := strings.Fields(clipped)
	tokens := make([]string, 0, min(len(fields), 16))
	for _, tok := range fields {
		var b strings.Builder
		runeCount := 0
		for _, r := range tok {
			if unicode.IsLetter(r) || unicode.IsDigit(r) || r == '_' || r == '-' {
				b.WriteRune(r)
				runeCount++
				if runeCount >= 64 {
					break
				}
			}
		}
		if runeCount == 0 {
			continue
		}
		if runeCount >= 2 {
			tokens = append(tokens, `"`+b.String()+`"*`)
		} else {
			tokens = append(tokens, `"`+b.String()+`"`)
		}
		if len(tokens) >= 16 {
			break
		}
	}
	return strings.Join(tokens, " ")
}

func takeRunes(s string, maxRunes int) string {
	n := 0
	for i := range s {
		if n == maxRunes {
			return s[:i]
		}
		n++
	}
	return s
}

func (d *Database) SearchMemory(ctx context.Context, query string, limit int) ([]fleet.MemorySearchHit, error) {
	sanitized := SanitizeFTSQuery(query)
	if sanitized == "" {
		return []fleet.MemorySearchHit{}, nil
	}
	lim := clampLimit(limit, 20, 100)
	rows, err := d.db.QueryContext(ctx, `
		SELECT path, scope, snippet(memory_fts, 2, '[', ']', '…', 20) AS snippet
		FROM memory_fts WHERE memory_fts MATCH ? ORDER BY bm25(memory_fts) LIMIT ?
	`, sanitized, lim)
	if err != nil {
		return nil, sqlErr(err)
	}
	defer func() { _ = rows.Close() }()

	out := []fleet.MemorySearchHit{}
	for rows.Next() {
		var pathStr, scope, snippet string
		if err := rows.Scan(&pathStr, &scope, &snippet); err != nil {
			return nil, sqlErr(err)
		}
		rel, err := fleet.ParseRelMemoryPath(pathStr)
		if err != nil {
			return nil, err
		}
		out = append(out, fleet.MemorySearchHit{
			Path:    rel,
			Scope:   scope,
			Snippet: snippet,
		})
	}
	if err := rows.Err(); err != nil {
		return nil, sqlErr(err)
	}
	return out, nil
}
