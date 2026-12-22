package fleet

import (
	"fmt"
	"net/netip"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"unicode"
)

const (
	DefaultProvisionTimeoutSecs          = 300
	DefaultWebPort                uint16 = 7420
	DefaultAskInlineWaitSecs      uint64 = 45
	DefaultApprovalInlineWaitSecs uint64 = 120
	DefaultConversationIdleMins   uint64 = 720
	DefaultTelegramTokenSecret           = "TELEGRAM_BOT_TOKEN" //nolint:gosec // G101: secret key name, not a credential value
)

// Paths holds resolved filesystem locations and listen port for one fleet instance.
// Environment overrides always win over config.toml so worktree lanes stay isolated.
type Paths struct {
	Home            string
	ConfigFile      string
	SecretsFile     string
	AgentsDir       string
	MemoryDir       string
	DBPath          string
	RunsDir         string
	AdminSocket     string
	AgentSocket     string
	WebTokenPath    string
	WebCookiePath   string
	DaemonLockPath  string
	WebPort         uint16
	WebPortFromEnv  bool
	AgentsDirEnvSet bool
}

// ResolvePaths reads environment variables with defaults under ~/.local/share/fleet.
func ResolvePaths() (Paths, error) {
	return ResolvePathsFromLookup(os.LookupEnv)
}

// ResolvePathsFromLookup resolves Paths from a pure lookup function.
func ResolvePathsFromLookup(lookup func(string) (string, bool)) (Paths, error) {
	nonEmpty := func(k string) (string, bool) {
		v, ok := lookup(k)
		if !ok {
			return "", false
		}
		t := strings.TrimSpace(v)
		return t, t != ""
	}

	var home string
	var err error
	if raw, ok := nonEmpty("FLEET_HOME"); ok {
		home, err = ExpandTilde(raw)
	} else {
		home, err = defaultFleetHome()
	}
	if err != nil {
		return Paths{}, err
	}

	agentsDir := filepath.Join(home, "agents")
	agentsFromEnv := false
	if raw, ok := nonEmpty("FLEET_AGENTS_DIR"); ok {
		agentsDir, err = ExpandTilde(raw)
		if err != nil {
			return Paths{}, err
		}
		agentsFromEnv = true
	}

	adminSock := filepath.Join(home, "admin.sock")
	if raw, ok := nonEmpty("FLEET_ADMIN_SOCKET"); ok {
		adminSock, err = ExpandTilde(raw)
		if err != nil {
			return Paths{}, err
		}
	}

	agentSock := filepath.Join(filepath.Dir(adminSock), "agent.sock")
	if raw, ok := nonEmpty("FLEET_AGENT_SOCKET"); ok {
		agentSock, err = ExpandTilde(raw)
		if err != nil {
			return Paths{}, err
		}
	}

	webPort := DefaultWebPort
	portFromEnv := false
	if raw, ok := nonEmpty("FLEET_PORT"); ok {
		parsed, parseErr := strconv.ParseUint(raw, 10, 16)
		if parseErr != nil {
			return Paths{}, ConfigErr(fmt.Sprintf("invalid FLEET_PORT '%s': %v", raw, parseErr))
		}
		webPort = uint16(parsed)
		portFromEnv = true
	}

	return Paths{
		Home:            home,
		ConfigFile:      filepath.Join(home, "config.toml"),
		SecretsFile:     filepath.Join(home, "secrets.toml"),
		AgentsDir:       agentsDir,
		MemoryDir:       filepath.Join(home, "memory"),
		DBPath:          filepath.Join(home, "fleet.db"),
		RunsDir:         filepath.Join(home, "runs"),
		AdminSocket:     adminSock,
		AgentSocket:     agentSock,
		WebTokenPath:    filepath.Join(home, "web.token"),
		WebCookiePath:   filepath.Join(home, "web.cookie"),
		DaemonLockPath:  filepath.Join(home, "daemon.lock"),
		WebPort:         webPort,
		WebPortFromEnv:  portFromEnv,
		AgentsDirEnvSet: agentsFromEnv,
	}, nil
}

// PathsFromRoot builds isolated paths rooted at root (for tests and ephemeral instances).
func PathsFromRoot(root string, webPort uint16) Paths {
	return Paths{
		Home:            root,
		ConfigFile:      filepath.Join(root, "config.toml"),
		SecretsFile:     filepath.Join(root, "secrets.toml"),
		AgentsDir:       filepath.Join(root, "agents"),
		MemoryDir:       filepath.Join(root, "memory"),
		DBPath:          filepath.Join(root, "fleet.db"),
		RunsDir:         filepath.Join(root, "runs"),
		AdminSocket:     filepath.Join(root, "admin.sock"),
		AgentSocket:     filepath.Join(root, "agent.sock"),
		WebTokenPath:    filepath.Join(root, "web.token"),
		WebCookiePath:   filepath.Join(root, "web.cookie"),
		DaemonLockPath:  filepath.Join(root, "daemon.lock"),
		WebPort:         webPort,
		WebPortFromEnv:  true,
		AgentsDirEnvSet: true,
	}
}

// EffectivePort returns the active TCP port honoring env override precedence over config.toml.
func (p Paths) EffectivePort(cfg Config) uint16 {
	if p.WebPortFromEnv {
		return p.WebPort
	}
	if cfg.WebPort != nil {
		return *cfg.WebPort
	}
	return p.WebPort
}

// WithConfig applies config overrides only when the matching env var was not set.
func (p Paths) WithConfig(cfg Config) (Paths, error) {
	if !p.AgentsDirEnvSet && cfg.AgentsDir != nil && strings.TrimSpace(*cfg.AgentsDir) != "" {
		expanded, err := ExpandTilde(*cfg.AgentsDir)
		if err != nil {
			return Paths{}, err
		}
		p.AgentsDir = expanded
	}
	if !p.WebPortFromEnv && cfg.WebPort != nil {
		p.WebPort = *cfg.WebPort
	}
	return p, nil
}

// Config is the top-level daemon configuration stored in $FLEET_HOME/config.toml.
type Config struct {
	CoverageMaxAgeMinutes   map[string]uint32    `toml:"coverage_max_age_minutes,omitempty" json:"coverage_max_age_minutes,omitempty"`
	QuestionTTLMinutes      map[string]uint32    `toml:"question_ttl_minutes,omitempty" json:"question_ttl_minutes,omitempty"`
	Readiness               map[string]Readiness `toml:"readiness,omitempty" json:"readiness,omitempty"`
	PatrolOnFailure         bool                 `toml:"patrol_on_failure,omitempty" json:"patrol_on_failure,omitempty"`
	ProvisionTimeoutSecs    uint32               `toml:"provision_timeout_secs,omitempty" json:"provision_timeout_secs,omitempty"`
	AgentsDir               *string              `toml:"agents_dir,omitempty" json:"agents_dir,omitempty"`
	BindHost                string               `toml:"bind_host" json:"bind_host"`
	AllowInsecureRemoteBind bool                 `toml:"allow_insecure_remote_bind" json:"allow_insecure_remote_bind"`
	AllowedHosts            []string             `toml:"allowed_hosts,omitempty" json:"allowed_hosts,omitempty"`
	WebPort                 *uint16              `toml:"web_port,omitempty" json:"web_port,omitempty"`
	DefaultHarness          HarnessKind          `toml:"default_harness" json:"default_harness"`
	DaemonPath              *string              `toml:"daemon_path,omitempty" json:"daemon_path,omitempty"`
	AskInlineWaitSecs       uint64               `toml:"ask_inline_wait_secs" json:"ask_inline_wait_secs"`
	ApprovalInlineWaitSecs  uint64               `toml:"approval_inline_wait_secs" json:"approval_inline_wait_secs"`
	ConversationIdleMinutes uint64               `toml:"conversation_idle_minutes" json:"conversation_idle_minutes"`
	MacOSNotifications      bool                 `toml:"macos_notifications" json:"macos_notifications"`
	Telegram                TelegramConfig       `toml:"telegram" json:"telegram"`
	Watchdog                WatchdogConfig       `toml:"watchdog" json:"watchdog"`
}

// Readiness describes prerequisites for preparing an agent's lanes.
type Readiness struct {
	Binaries   []string `toml:"binaries" json:"binaries"`
	MinFreeGiB uint32   `toml:"min_free_gib" json:"min_free_gib"`
}

type TelegramConfig struct {
	Enabled       bool    `toml:"enabled" json:"enabled"`
	AllowedUserID *int64  `toml:"allowed_user_id,omitempty" json:"allowed_user_id,omitempty"`
	UserIDSecret  *string `toml:"user_id_secret,omitempty" json:"user_id_secret,omitempty"`
	TokenSecret   string  `toml:"token_secret" json:"token_secret"`
	APIBaseURL    *string `toml:"api_base_url,omitempty" json:"api_base_url,omitempty"`
}

type WatchdogConfig struct {
	Enabled         bool   `toml:"enabled" json:"enabled"`
	MaxSilenceSecs  uint64 `toml:"max_silence_secs" json:"max_silence_secs"`
	BaseBackoffSecs uint64 `toml:"base_backoff_secs" json:"base_backoff_secs"`
	MaxBackoffSecs  uint64 `toml:"max_backoff_secs" json:"max_backoff_secs"`
	// ThreadWaitSecs is how long a thread may wait for a review. Zero turns it off.
	ThreadWaitSecs uint64 `toml:"thread_wait_secs" json:"thread_wait_secs"`
	// EmptyReviews is how many reviews in a row may decide nothing. Zero turns it off.
	EmptyReviews uint32 `toml:"empty_reviews" json:"empty_reviews"`
	// FollowUpSecs is how long a follow-up may go unanswered, and ParkedSecs how long
	// watched or unverified work may sit, before it returns to review. Zero turns it off.
	FollowUpSecs uint64 `toml:"follow_up_secs" json:"follow_up_secs"`
	ParkedSecs   uint64 `toml:"parked_secs" json:"parked_secs"`
	// How long Ops has to clear a check before the operator hears about it.
	OpsDeadlineSecs       uint64 `toml:"ops_deadline_secs" json:"ops_deadline_secs"`
	OpsBrokenDeadlineSecs uint64 `toml:"ops_broken_deadline_secs" json:"ops_broken_deadline_secs"`
}

func DefaultConfig() Config {
	return Config{
		ProvisionTimeoutSecs:    DefaultProvisionTimeoutSecs,
		BindHost:                "127.0.0.1",
		DefaultHarness:          HarnessClaude,
		AskInlineWaitSecs:       DefaultAskInlineWaitSecs,
		ApprovalInlineWaitSecs:  DefaultApprovalInlineWaitSecs,
		ConversationIdleMinutes: DefaultConversationIdleMins,
		Telegram: TelegramConfig{
			TokenSecret: DefaultTelegramTokenSecret,
		},
		Watchdog: WatchdogConfig{
			Enabled:         true,
			MaxSilenceSecs:  DefaultWatchdogMaxSilenceSecs,
			BaseBackoffSecs: DefaultWatchdogBaseBackoffSecs,
			MaxBackoffSecs:  DefaultWatchdogMaxBackoffSecs,

			ThreadWaitSecs:        DefaultThreadWaitSecs,
			EmptyReviews:          DefaultEmptyReviews,
			FollowUpSecs:          DefaultFollowUpSecs,
			ParkedSecs:            DefaultParkedSecs,
			OpsDeadlineSecs:       DefaultOpsDeadlineSecs,
			OpsBrokenDeadlineSecs: DefaultOpsBrokenDeadlineSecs,
		},
	}
}

// ValidateBindHost ensures bind_host is valid and non-loopback requires explicit opt-in.
func (c Config) ValidateBindHost() error {
	host := strings.TrimSpace(c.BindHost)
	if host == "" {
		return ConfigErr("bind_host cannot be empty")
	}
	for _, r := range host {
		if unicode.IsControl(r) || unicode.IsSpace(r) {
			return ConfigErr("bind_host cannot be empty")
		}
	}
	if IsLoopbackHost(host) {
		return nil
	}
	if _, err := netip.ParseAddr(strings.TrimSuffix(strings.TrimPrefix(host, "["), "]")); err != nil {
		return ConfigErr(fmt.Sprintf("bind_host '%s' must be 'localhost' or a valid IP address", host))
	}
	if !c.AllowInsecureRemoteBind {
		return ConfigErr(fmt.Sprintf(
			"refusing to bind plaintext HTTP dashboard to non-loopback address '%s' without allow_insecure_remote_bind = true in config.toml",
			host,
		))
	}
	return nil
}

// ValidateAllowedHosts lowercases allowed_hosts and accepts only full DNS names. Wildcards
// and IP addresses would weaken the Host check that blocks DNS rebinding.
func (c *Config) ValidateAllowedHosts() error {
	normalized := make([]string, 0, len(c.AllowedHosts))
	for _, raw := range c.AllowedHosts {
		host := strings.ToLower(raw)
		if !isFullDNSName(host) {
			return ConfigErr(fmt.Sprintf(
				"allowed_hosts entry '%s' must be a full DNS name such as mac.example.ts.net, without a scheme, port, path or wildcard", raw))
		}
		normalized = append(normalized, host)
	}
	c.AllowedHosts = normalized
	return nil
}

func isFullDNSName(host string) bool {
	if _, err := netip.ParseAddr(host); err == nil || len(host) > 253 {
		return false
	}
	if strings.ContainsFunc(host, func(r rune) bool {
		return !strings.ContainsRune("abcdefghijklmnopqrstuvwxyz0123456789-.", r)
	}) {
		return false
	}
	labels := strings.Split(host, ".")
	for _, label := range labels {
		if label == "" || len(label) > 63 || strings.HasPrefix(label, "-") || strings.HasSuffix(label, "-") {
			return false
		}
	}
	// Browsers read a numeric last label as an IPv4 address, such as 127.1.
	return len(labels) > 1 && strings.ContainsFunc(labels[len(labels)-1], func(r rune) bool { return r >= 'a' && r <= 'z' })
}

// IsLoopbackHost reports whether host refers strictly to localhost or a loopback IP.
func IsLoopbackHost(host string) bool {
	trimmed := strings.TrimSuffix(strings.TrimPrefix(strings.TrimSpace(host), "["), "]")
	if strings.EqualFold(trimmed, "localhost") {
		return true
	}
	addr, err := netip.ParseAddr(trimmed)
	return err == nil && addr.IsLoopback()
}

// FormatURLHost brackets raw IPv6 literals for HTTP URL authorities.
func FormatURLHost(host string) string {
	trimmed := strings.TrimSpace(host)
	if strings.Contains(trimmed, ":") && !strings.HasPrefix(trimmed, "[") {
		return "[" + trimmed + "]"
	}
	return trimmed
}

// ExpandTilde expands a leading "~" or "~/" to the current user's home directory.
func ExpandTilde(input string) (string, error) {
	if strings.ContainsRune(input, '\x00') {
		return "", ConfigErr("path cannot contain NUL bytes")
	}
	if input == "~" {
		home, err := os.UserHomeDir()
		if err != nil || home == "" {
			return "", ConfigErr("could not resolve home directory")
		}
		return home, nil
	}
	if rest, ok := strings.CutPrefix(input, "~/"); ok {
		home, err := os.UserHomeDir()
		if err != nil || home == "" {
			return "", ConfigErr("could not resolve home directory")
		}
		return filepath.Join(home, rest), nil
	}
	return input, nil
}

func defaultFleetHome() (string, error) {
	home, err := os.UserHomeDir()
	if err != nil || home == "" {
		return "", ConfigErr("could not determine user home directory")
	}
	return filepath.Join(home, ".local", "share", "fleet"), nil
}

// ValidateReliability canonicalizes the same agent:key spelling used by
// scheduler and coverage lookups, rejecting colliding aliases.
func (c *Config) ValidateReliability() error {
	for agent, req := range c.Readiness {
		id, err := ParseAgentID(agent)
		if err != nil || string(id) != agent {
			return ConfigErr("invalid readiness agent " + agent)
		}
		for _, bin := range req.Binaries {
			if strings.TrimSpace(bin) == "" || bin == "." || bin == ".." || filepath.Base(bin) != bin {
				return ConfigErr("readiness." + agent + " requires executable names without paths")
			}
		}
	}
	for _, policy := range []struct {
		name   string
		limits *map[string]uint32
	}{
		{"coverage_max_age_minutes", &c.CoverageMaxAgeMinutes}, {"question_ttl_minutes", &c.QuestionTTLMinutes},
	} {
		if *policy.limits == nil {
			continue
		}
		normalized := make(map[string]uint32, len(*policy.limits))
		for raw, n := range *policy.limits {
			a, r, err := ParseAgentOrRoutineTarget(raw)
			if err != nil || r == nil {
				return ConfigErr(policy.name + " requires agent:key, got " + raw)
			}
			key := string(a) + ":" + string(*r)
			if _, exists := normalized[key]; exists {
				return ConfigErr(policy.name + " duplicate target " + key)
			}
			normalized[key] = n
		}
		*policy.limits = normalized
	}
	return nil
}
