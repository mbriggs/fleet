package fleet

import (
	"database/sql/driver"
	"encoding/json"
	"fmt"
	"path"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/google/uuid"
)

const (
	maxSlugLen             = 64
	maxOpaqueIDLen         = 128
	maxMemoryPathLen       = 256
	maxMemoryPathDepth     = 8
	maxSecretKeyLen        = 128
	maxNativeSessionIDLen  = 128
	maxArtifactLocationLen = 2048

	// SQLiteTimestampLayout matches the fixed-width 24-char UTC millisecond format in fleet.db v6.
	SQLiteTimestampLayout = "2006-01-02T15:04:05.000Z"
)

// Timestamp wraps time.Time so SQLite and JSON always read/write fixed-width UTC RFC3339 milliseconds.
// Using .000 instead of .999 preserves lexicographical ORDER BY in SQLite.
type Timestamp struct {
	Time time.Time
}

func Now() Timestamp {
	return Timestamp{Time: time.Now().UTC().Truncate(time.Millisecond)}
}

func NewTimestamp(t time.Time) Timestamp {
	return Timestamp{Time: t.UTC()}
}

func ParseTimestamp(raw string) (Timestamp, error) {
	s := strings.TrimSpace(raw)
	if s == "" {
		return Timestamp{}, InvalidInput("timestamp cannot be empty")
	}
	for _, layout := range []string{time.RFC3339Nano, time.RFC3339} {
		if parsed, err := time.Parse(layout, s); err == nil {
			return Timestamp{Time: parsed.UTC()}, nil
		}
	}
	return Timestamp{}, InvalidInput(fmt.Sprintf("invalid RFC3339 timestamp '%s'", raw))
}

func (ts Timestamp) IsZero() bool {
	return ts.Time.IsZero()
}

func (ts Timestamp) String() string {
	return ts.Time.UTC().Format(SQLiteTimestampLayout)
}

func (ts Timestamp) Value() (driver.Value, error) {
	if ts.Time.IsZero() {
		return "", nil
	}
	return ts.String(), nil
}

func (ts *Timestamp) Scan(src any) error {
	if src == nil {
		ts.Time = time.Time{}
		return nil
	}
	switch v := src.(type) {
	case string:
		parsed, err := ParseTimestamp(v)
		if err != nil {
			return err
		}
		*ts = parsed
		return nil
	case []byte:
		parsed, err := ParseTimestamp(string(v))
		if err != nil {
			return err
		}
		*ts = parsed
		return nil
	case time.Time:
		ts.Time = v.UTC()
		return nil
	default:
		return fmt.Errorf("cannot scan %T into Timestamp", src)
	}
}

func (ts Timestamp) MarshalJSON() ([]byte, error) {
	return json.Marshal(ts.String())
}

func (ts *Timestamp) UnmarshalJSON(data []byte) error {
	var raw string
	if err := json.Unmarshal(data, &raw); err != nil {
		return err
	}
	parsed, err := ParseTimestamp(raw)
	if err != nil {
		return err
	}
	*ts = parsed
	return nil
}

// ValidateSlug validates a canonical lowercase fleet slug ([a-z0-9][a-z0-9_-]{0,63}).
func ValidateSlug(raw, label string) (string, error) {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return "", InvalidInput(label + " cannot be empty")
	}
	if len(trimmed) > maxSlugLen {
		return "", InvalidInput(fmt.Sprintf("%s '%s' exceeds %d characters", label, trimmed, maxSlugLen))
	}
	first := trimmed[0]
	if (first < 'a' || first > 'z') && (first < '0' || first > '9') {
		return "", InvalidInput(fmt.Sprintf("%s '%s' must start with a lowercase ASCII letter or digit", label, trimmed))
	}
	for i := 0; i < len(trimmed); i++ {
		c := trimmed[i]
		ok := (c >= 'a' && c <= 'z') || (c >= '0' && c <= '9') || c == '-' || c == '_'
		if !ok {
			return "", InvalidInput(fmt.Sprintf("%s '%s' may only contain lowercase ASCII letters, digits, '-' and '_'", label, trimmed))
		}
	}
	return trimmed, nil
}

var dangerousEnvExact = map[string]struct{}{
	"PATH":                    {},
	"HOME":                    {},
	"USER":                    {},
	"LOGNAME":                 {},
	"SHELL":                   {},
	"IFS":                     {},
	"ENV":                     {},
	"BASH_ENV":                {},
	"ZDOTDIR":                 {},
	"CDPATH":                  {},
	"SHELLOPTS":               {},
	"BASHOPTS":                {},
	"PS4":                     {},
	"NODE_OPTIONS":            {},
	"NODE_PATH":               {},
	"PYTHONSTARTUP":           {},
	"PYTHONPATH":              {},
	"PYTHONHOME":              {},
	"RUBYOPT":                 {},
	"RUBYLIB":                 {},
	"PERL5OPT":                {},
	"PERL5LIB":                {},
	"PERLLIB":                 {},
	"RUSTC_WRAPPER":           {},
	"RUSTC_WORKSPACE_WRAPPER": {},
	"RUSTFLAGS":               {},
	"HTTP_PROXY":              {},
	"HTTPS_PROXY":             {},
	"ALL_PROXY":               {},
	"NO_PROXY":                {},
	"ANTHROPIC_BASE_URL":      {},
	"OPENAI_BASE_URL":         {},
	"CLAUDE_CONFIG_DIR":       {},
	"CODEX_HOME":              {},
}

// IsDangerousEnvKey reports whether key is reserved/security-sensitive and must never be
// injected from worktree.env, agent definitions, or secrets.
func IsDangerousEnvKey(key string) bool {
	upper := strings.ToUpper(key)
	if _, found := dangerousEnvExact[upper]; found {
		return true
	}
	for _, prefix := range []string{
		"FLEET_", "DYLD_", "LD_", "GIT_", "SSH_", "XDG_", "CARGO_", "WORKTREE_",
	} {
		if strings.HasPrefix(upper, prefix) {
			return true
		}
	}
	return strings.HasSuffix(upper, "_BASE_URL")
}

// ValidateNativeSessionID validates a harness-emitted session/thread/conversation ID.
func ValidateNativeSessionID(raw string) (string, error) {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" || len(trimmed) > maxNativeSessionIDLen {
		return "", InvalidInput("invalid native session id length")
	}
	first := trimmed[0]
	if !isASCIIAlnum(first) {
		return "", InvalidInput(fmt.Sprintf("native session id '%s' must start with an ASCII letter or digit", trimmed))
	}
	for i := 0; i < len(trimmed); i++ {
		c := trimmed[i]
		if !isASCIIAlnum(c) && c != '_' && c != '-' && c != '.' && c != ':' {
			return "", InvalidInput(fmt.Sprintf("native session id '%s' contains disallowed characters", trimmed))
		}
	}
	return trimmed, nil
}

// ValidateArtifactLocation validates an artifact URL or path against script-injection schemes.
func ValidateArtifactLocation(raw string) (string, error) {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" || len(trimmed) > maxArtifactLocationLen {
		return "", InvalidInput("artifact location must be non-empty and at most 2048 characters")
	}
	for _, r := range trimmed {
		if unicode.IsControl(r) {
			return "", InvalidInput("artifact location cannot contain control characters")
		}
	}
	lower := strings.ToLower(trimmed)
	for _, bad := range []string{"javascript:", "data:", "vbscript:", "file:"} {
		if strings.HasPrefix(lower, bad) {
			return "", InvalidInput("disallowed URI scheme in artifact location")
		}
	}
	if scheme, _, hasColon := strings.Cut(trimmed, ":"); hasColon {
		if !strings.Contains(scheme, "/") && !strings.EqualFold(scheme, "http") && !strings.EqualFold(scheme, "https") {
			return "", InvalidInput(fmt.Sprintf("disallowed URI scheme '%s' in artifact location", scheme))
		}
	}
	return trimmed, nil
}

// AgentID is a validated lowercase agent slug.
type AgentID string

func ParseAgentID(raw string) (AgentID, error) {
	s, err := ValidateSlug(raw, "agent name")
	return AgentID(s), err
}

func (id AgentID) String() string { return string(id) }

func (id *AgentID) UnmarshalText(text []byte) error {
	parsed, err := ParseAgentID(string(text))
	if err != nil {
		return err
	}
	*id = parsed
	return nil
}

// RoutineID is a validated lowercase routine slug.
type RoutineID string

func ParseRoutineID(raw string) (RoutineID, error) {
	s, err := ValidateSlug(raw, "routine name")
	return RoutineID(s), err
}

func (id RoutineID) String() string { return string(id) }

func (id *RoutineID) UnmarshalText(text []byte) error {
	parsed, err := ParseRoutineID(string(text))
	if err != nil {
		return err
	}
	*id = parsed
	return nil
}

// ParseAgentOrRoutineTarget parses "<agent>" or "<agent>:<routine>".
func ParseAgentOrRoutineTarget(raw string) (AgentID, *RoutineID, error) {
	trimmed := strings.TrimSpace(raw)
	if agentRaw, routineRaw, hasColon := strings.Cut(trimmed, ":"); hasColon {
		aid, err := ParseAgentID(agentRaw)
		if err != nil {
			return "", nil, err
		}
		rid, err := ParseRoutineID(routineRaw)
		if err != nil {
			return "", nil, err
		}
		return aid, &rid, nil
	}
	aid, err := ParseAgentID(trimmed)
	return aid, nil, err
}

func validateOpaqueID(raw, label string) (string, error) {
	s := strings.TrimSpace(raw)
	if s == "" || len(s) > maxOpaqueIDLen {
		return "", InvalidInput("invalid " + label)
	}
	for i := 0; i < len(s); i++ {
		c := s[i]
		if !isASCIIAlnum(c) && c != '-' && c != '_' {
			return "", InvalidInput("invalid " + label)
		}
	}
	return s, nil
}

func shortID(s string) string {
	n := 0
	for i := range s {
		if n == 8 {
			return s[:i]
		}
		n++
	}
	return s
}

type SessionID string

func NewSessionID() SessionID { return SessionID(uuid.NewString()) }

func ParseSessionID(raw string) (SessionID, error) {
	s, err := validateOpaqueID(raw, "session id")
	return SessionID(s), err
}

func (id SessionID) String() string { return string(id) }
func (id SessionID) Short() string  { return shortID(string(id)) }

func (id *SessionID) UnmarshalText(text []byte) error {
	parsed, err := ParseSessionID(string(text))
	if err != nil {
		return err
	}
	*id = parsed
	return nil
}

type QuestionID string

func NewQuestionID() QuestionID { return QuestionID(uuid.NewString()) }

func ParseQuestionID(raw string) (QuestionID, error) {
	s, err := validateOpaqueID(raw, "question id")
	return QuestionID(s), err
}

func (id QuestionID) String() string { return string(id) }
func (id QuestionID) Short() string  { return shortID(string(id)) }

func (id *QuestionID) UnmarshalText(text []byte) error {
	parsed, err := ParseQuestionID(string(text))
	if err != nil {
		return err
	}
	*id = parsed
	return nil
}

type NotificationID string

func NewNotificationID() NotificationID { return NotificationID(uuid.NewString()) }

func ParseNotificationID(raw string) (NotificationID, error) {
	s, err := validateOpaqueID(raw, "notification id")
	return NotificationID(s), err
}

func (id NotificationID) String() string { return string(id) }
func (id NotificationID) Short() string  { return shortID(string(id)) }

func (id *NotificationID) UnmarshalText(text []byte) error {
	parsed, err := ParseNotificationID(string(text))
	if err != nil {
		return err
	}
	*id = parsed
	return nil
}

type OneShotID string

func NewOneShotID() OneShotID { return OneShotID(uuid.NewString()) }

func ParseOneShotID(raw string) (OneShotID, error) {
	s, err := validateOpaqueID(raw, "one-shot id")
	return OneShotID(s), err
}

func (id OneShotID) String() string { return string(id) }
func (id OneShotID) Short() string  { return shortID(string(id)) }

func (id *OneShotID) UnmarshalText(text []byte) error {
	parsed, err := ParseOneShotID(string(text))
	if err != nil {
		return err
	}
	*id = parsed
	return nil
}

type OutboundReplyID string

func NewOutboundReplyID() OutboundReplyID { return OutboundReplyID(uuid.NewString()) }

func ParseOutboundReplyID(raw string) (OutboundReplyID, error) {
	s, err := validateOpaqueID(raw, "outbound reply id")
	return OutboundReplyID(s), err
}

func (id OutboundReplyID) String() string { return string(id) }
func (id OutboundReplyID) Short() string  { return shortID(string(id)) }

// RelMemoryPath is a validated relative Markdown path under $FLEET_HOME/memory/.
type RelMemoryPath string

func ParseRelMemoryPath(raw string) (RelMemoryPath, error) {
	trimmed := strings.TrimSpace(raw)
	for strings.HasPrefix(trimmed, "./") {
		trimmed = strings.TrimPrefix(trimmed, "./")
	}
	if trimmed == "" || len(trimmed) > maxMemoryPathLen ||
		strings.ContainsAny(trimmed, "\x00\\`") || !utf8.ValidString(trimmed) {
		return "", InvalidInput("invalid memory path")
	}
	for _, r := range trimmed {
		if unicode.IsControl(r) {
			return "", InvalidInput("invalid memory path")
		}
	}
	if strings.HasPrefix(trimmed, "/") {
		return "", InvalidInput(fmt.Sprintf("memory path '%s' escapes memory root", trimmed))
	}
	rawParts := strings.Split(trimmed, "/")
	parts := make([]string, 0, len(rawParts))
	for _, seg := range rawParts {
		switch seg {
		case "", ".":
			continue
		case "..":
			return "", InvalidInput(fmt.Sprintf("memory path '%s' escapes memory root", trimmed))
		default:
			if strings.HasPrefix(seg, ".") {
				return "", InvalidInput(fmt.Sprintf("invalid memory path segment '%s'", seg))
			}
			parts = append(parts, seg)
		}
	}
	if len(parts) == 0 || len(parts) > maxMemoryPathDepth {
		return "", InvalidInput("memory path is empty or too deeply nested")
	}
	joined := path.Join(parts...)
	if path.Ext(joined) != ".md" {
		return "", InvalidInput(fmt.Sprintf("memory path '%s' must end with '.md'", joined))
	}
	return RelMemoryPath(joined), nil
}

func MemoryPathForAgent(agent AgentID) RelMemoryPath {
	return RelMemoryPath("agents/" + string(agent) + ".md")
}

func LongTermMemoryPath() RelMemoryPath {
	return RelMemoryPath("MEMORY.md")
}

func DailyMemoryPath(dateYMD string) (RelMemoryPath, error) {
	if len(dateYMD) != 10 {
		return "", InvalidInput(fmt.Sprintf("invalid daily memory date '%s' (expected valid YYYY-MM-DD)", dateYMD))
	}
	if _, err := time.Parse("2006-01-02", dateYMD); err != nil {
		return "", InvalidInput(fmt.Sprintf("invalid daily memory date '%s' (expected valid YYYY-MM-DD)", dateYMD))
	}
	return RelMemoryPath(dateYMD + ".md"), nil
}

func (p RelMemoryPath) String() string { return string(p) }

// AgentMemoryOwner returns the owning agent ID for agents/<id>.md or agents/<id>/<subpath>.md.
func AgentMemoryOwner(p RelMemoryPath) (AgentID, bool) {
	rest, ok := strings.CutPrefix(string(p), "agents/")
	if !ok {
		return "", false
	}
	var candidate string
	if dir, _, hasSlash := strings.Cut(rest, "/"); hasSlash {
		candidate = dir
	} else if stem, hasExt := strings.CutSuffix(rest, ".md"); hasExt {
		candidate = stem
	}
	if candidate == "" {
		return "", false
	}
	aid, err := ParseAgentID(candidate)
	if err != nil {
		return "", false
	}
	return aid, true
}

// Scope derives the display scope: "long_term", "daily", "agent:<id>", or "custom".
func (p RelMemoryPath) Scope() string {
	s := string(p)
	if s == "MEMORY.md" {
		return "long_term"
	}
	if owner, ok := AgentMemoryOwner(p); ok {
		return "agent:" + string(owner)
	}
	if !strings.Contains(s, "/") {
		if stem, ok := strings.CutSuffix(s, ".md"); ok && len(stem) == 10 {
			if _, err := time.Parse("2006-01-02", stem); err == nil {
				return "daily"
			}
		}
	}
	return "custom"
}

func (p *RelMemoryPath) UnmarshalText(text []byte) error {
	parsed, err := ParseRelMemoryPath(string(text))
	if err != nil {
		return err
	}
	*p = parsed
	return nil
}

// SecretKey is a validated environment variable name for secrets ([A-Za-z_][A-Za-z0-9_]*).
type SecretKey string

func ParseSecretKey(raw string) (SecretKey, error) {
	s := strings.TrimSpace(raw)
	if s == "" {
		return "", InvalidInput("secret key cannot be empty")
	}
	first := s[0]
	if len(s) > maxSecretKeyLen || (!isASCIIAlpha(first) && first != '_') {
		return "", InvalidInput(fmt.Sprintf("invalid secret key '%s'", s))
	}
	for i := 1; i < len(s); i++ {
		if !isASCIIAlnum(s[i]) && s[i] != '_' {
			return "", InvalidInput(fmt.Sprintf("invalid secret key '%s'", s))
		}
	}
	if IsDangerousEnvKey(s) {
		return "", InvalidInput(fmt.Sprintf("secret key '%s' is reserved and cannot be used", s))
	}
	return SecretKey(s), nil
}

func (k SecretKey) String() string { return string(k) }

func (k *SecretKey) UnmarshalText(text []byte) error {
	parsed, err := ParseSecretKey(string(text))
	if err != nil {
		return err
	}
	*k = parsed
	return nil
}

// ClipChars performs UTF-8-safe rune truncation, appending "…" when clipped.
func ClipChars(s string, maxChars int) string {
	if maxChars <= 0 {
		if s == "" {
			return ""
		}
		return "…"
	}
	count := 0
	for i := range s {
		if count == maxChars {
			return s[:i] + "…"
		}
		count++
	}
	return s
}

const memoryOmissionNotice = "\n…(earlier entries omitted; use `fleet memory show` or `fleet memory search` for full history)…\n"

// ClipTailChars keeps the most recent tail of s within maxChars runes, snapping to a newline
// boundary when doing so retains at least half of the tail budget.
func ClipTailChars(s string, maxChars int) string {
	if maxChars <= 0 {
		if s == "" {
			return ""
		}
		return "…"
	}
	runes := []rune(s)
	if len(runes) <= maxChars {
		return s
	}
	tail := string(runes[len(runes)-maxChars:])
	if nl := strings.IndexByte(tail, '\n'); nl >= 0 && nl < len(tail)/2 {
		tail = tail[nl+1:]
	}
	return strings.TrimPrefix(memoryOmissionNotice, "\n") + strings.TrimLeft(tail, "\n")
}

// ClipMemoryForBriefing keeps curated top context alongside the most recent appended entries
// when a memory file exceeds maxChars runes, preventing append-only growth from dropping new notes.
func ClipMemoryForBriefing(s string, maxChars int) string {
	trimmed := strings.TrimSpace(s)
	if maxChars <= 0 || utf8.RuneCountInString(trimmed) <= maxChars {
		return trimmed
	}
	headBudget := maxChars / 3
	if idx := firstTimestampBulletIndex(trimmed); idx > 0 {
		preamble := strings.TrimSpace(trimmed[:idx])
		rest := trimmed[idx:]
		if utf8.RuneCountInString(preamble) > headBudget {
			preamble = ClipChars(preamble, headBudget)
		}
		tailBudget := max(maxChars-utf8.RuneCountInString(preamble)-utf8.RuneCountInString(memoryOmissionNotice), maxChars/2)
		tail := sliceTailClean(rest, tailBudget)
		return preamble + memoryOmissionNotice + tail
	}
	head := strings.TrimRight(ClipChars(trimmed, headBudget), "\n")
	tailBudget := max(maxChars-utf8.RuneCountInString(head)-utf8.RuneCountInString(memoryOmissionNotice), maxChars/2)
	tail := sliceTailClean(trimmed, tailBudget)
	return head + memoryOmissionNotice + tail
}

func firstTimestampBulletIndex(s string) int {
	offset := 0
	for offset < len(s) {
		nl := strings.IndexByte(s[offset:], '\n')
		line := s[offset:]
		next := len(s)
		if nl >= 0 {
			line = s[offset : offset+nl]
			next = offset + nl + 1
		}
		if isTimestampedBulletLine(line) {
			return offset
		}
		offset = next
	}
	return -1
}

func isTimestampedBulletLine(line string) bool {
	// Matches "- YYYY-MM-DD " produced by MemoryStore.Append.
	if len(line) < 13 || line[0] != '-' || line[1] != ' ' || line[6] != '-' || line[9] != '-' || line[12] != ' ' {
		return false
	}
	_, err := time.Parse("2006-01-02", line[2:12])
	return err == nil
}

func sliceTailClean(s string, maxChars int) string {
	runes := []rune(s)
	if len(runes) <= maxChars {
		return strings.TrimLeft(s, "\n")
	}
	tail := string(runes[len(runes)-maxChars:])
	if nl := strings.IndexByte(tail, '\n'); nl >= 0 && nl < len(tail)/2 {
		tail = tail[nl+1:]
	}
	return strings.TrimLeft(tail, "\n")
}

func isASCIIAlpha(b byte) bool {
	return (b >= 'a' && b <= 'z') || (b >= 'A' && b <= 'Z')
}

func isASCIIAlnum(b byte) bool {
	return isASCIIAlpha(b) || (b >= '0' && b <= '9')
}
