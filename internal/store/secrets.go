package store

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"hash/fnv"
	"log/slog"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/BurntSushi/toml"
	"github.com/google/uuid"

	"github.com/mbriggs/fleet/internal/fleet"
)

const (
	KeychainService = "com.fleet.daemon"
	maxConfigBytes  = 512 * 1024
	maxTokenBytes   = 4 * 1024
	opTimeout       = 15 * time.Second
)

// LoadConfig loads $FLEET_HOME/config.toml, returning DefaultConfig() when absent.
func LoadConfig(path string) (fleet.Config, error) {
	cfg := fleet.DefaultConfig()
	raw, exists, err := ReadFileNoSymlink(path, maxConfigBytes)
	if err != nil {
		return fleet.Config{}, err
	}
	if !exists {
		return cfg, nil
	}
	meta, err := toml.Decode(raw, &cfg)
	if err != nil {
		return fleet.Config{}, fleet.ConfigErr(fmt.Sprintf("parsing config %s: %v", path, err))
	}
	for _, key := range meta.Undecoded() {
		if len(key) > 1 && key[len(key)-1] == "allowed_hosts" {
			return fleet.Config{}, fleet.ConfigErr(fmt.Sprintf("%s: move allowed_hosts above every [table]; it is inside [%s]", path, key[0]))
		}
	}
	// Older encoders wrote zero for an unset timeout.
	if cfg.ProvisionTimeoutSecs == 0 {
		cfg.ProvisionTimeoutSecs = fleet.DefaultProvisionTimeoutSecs
	}
	if err := cfg.ValidateReliability(); err != nil {
		return fleet.Config{}, err
	}
	if err := cfg.ValidateAllowedHosts(); err != nil {
		return fleet.Config{}, err
	}
	return cfg, nil
}

// SaveConfig atomically writes $FLEET_HOME/config.toml with mode 0600.
func SaveConfig(path string, cfg fleet.Config) error {
	var buf bytes.Buffer
	if err := toml.NewEncoder(&buf).Encode(cfg); err != nil {
		return fleet.ConfigErr(fmt.Sprintf("serializing config: %v", err))
	}
	return AtomicWrite(path, buf.Bytes())
}

// LoadOrCreateWebToken loads or atomically creates a 64-hex-char owner-only token file.
// Used for both web.token and web.cookie.
func LoadOrCreateWebToken(path string) (string, error) {
	if existing, exists, err := ReadFileNoSymlink(path, maxTokenBytes); err != nil {
		return "", err
	} else if exists {
		TightenOwnerOnlyPerms(path)
		trimmed := strings.TrimSpace(existing)
		if len(trimmed) >= 32 {
			return trimmed, nil
		}
		token, err := generateSecretToken()
		if err != nil {
			return "", err
		}
		if err := AtomicWrite(path, []byte(token+"\n")); err != nil {
			return "", err
		}
		return token, nil
	}

	token, err := generateSecretToken()
	if err != nil {
		return "", err
	}
	created, err := AtomicWriteNoClobber(path, []byte(token+"\n"))
	if err != nil {
		return "", err
	}
	if created {
		return token, nil
	}

	if existing, exists, err := ReadFileNoSymlink(path, maxTokenBytes); err != nil {
		return "", err
	} else if exists {
		TightenOwnerOnlyPerms(path)
		trimmed := strings.TrimSpace(existing)
		if len(trimmed) >= 32 {
			return trimmed, nil
		}
	}
	return "", fleet.StoreErr("failed to load or initialize token at "+path, nil)
}

func generateSecretToken() (string, error) {
	buf := make([]byte, 32)
	if _, err := rand.Read(buf); err != nil {
		return "", fleet.InternalErr("generating random token", err)
	}
	return hex.EncodeToString(buf), nil
}

// SecretsStore manages $FLEET_HOME/secrets.toml with 1Password (`op`) and macOS Keychain fallback.
type SecretsStore struct {
	Values    map[string]string
	namespace string
}

// String redacts secret values so logs and fmt formatting never leak them.
func (s *SecretsStore) String() string {
	if s == nil {
		return "SecretsStore{nil}"
	}
	keys := make([]string, 0, len(s.Values))
	for k := range s.Values {
		keys = append(keys, k)
	}
	slices.Sort(keys)
	return fmt.Sprintf("SecretsStore{keys:%v, redacted:true}", keys)
}

func NewSecretsStore() *SecretsStore {
	return &SecretsStore{Values: map[string]string{}}
}

// LoadSecrets loads $FLEET_HOME/secrets.toml without leaking secret values in parse errors.
func LoadSecrets(path string) (*SecretsStore, error) {
	TightenOwnerOnlyPerms(path)
	store := &SecretsStore{
		Values:    map[string]string{},
		namespace: namespaceForPath(path),
	}
	raw, exists, err := ReadFileNoSymlink(path, maxConfigBytes)
	if err != nil {
		return nil, err
	}
	if !exists {
		return store, nil
	}
	var values map[string]string
	if _, err := toml.Decode(raw, &values); err != nil {
		// Redact TOML error details so malformed lines containing secret values are never echoed.
		return nil, fleet.ConfigErr(fmt.Sprintf("parsing secrets %s: invalid TOML syntax (details redacted)", path))
	}
	if values != nil {
		store.Values = values
	}
	return store, nil
}

// Save atomically persists secrets.toml with mode 0600 and sorted keys.
func (s *SecretsStore) Save(path string) error {
	var buf bytes.Buffer
	if err := toml.NewEncoder(&buf).Encode(s.Values); err != nil {
		return fleet.ConfigErr(fmt.Sprintf("serializing secrets: %v", err))
	}
	return AtomicWrite(path, buf.Bytes())
}

func (s *SecretsStore) Get(key string) (string, bool) {
	if s == nil || s.Values == nil {
		return "", false
	}
	v, ok := s.Values[key]
	return v, ok
}

func (s *SecretsStore) Clone() *SecretsStore {
	if s == nil {
		return NewSecretsStore()
	}
	return &SecretsStore{
		Values:    maps.Clone(s.Values),
		namespace: s.namespace,
	}
}

type opRefEntry struct {
	key string
	ref string
}

// ResolveMany resolves typed secret keys, expanding op:// references via `op` with Keychain fallback.
func (s *SecretsStore) ResolveMany(ctx context.Context, keys []fleet.SecretKey, daemonPath *string) (map[string]string, error) {
	names := make([]string, len(keys))
	for i, k := range keys {
		names[i] = string(k)
	}
	return s.ResolveNames(ctx, names, daemonPath)
}

// ResolveNames resolves secret names, expanding op:// references via `op` with Keychain fallback.
func (s *SecretsStore) ResolveNames(ctx context.Context, keys []string, daemonPath *string) (map[string]string, error) {
	resolved, opRefs, err := s.partitionKeys(keys)
	if err != nil {
		return nil, err
	}
	if len(opRefs) == 0 {
		return resolved, nil
	}
	pairs, err := resolveOpWithKeychainFallback(ctx, opRefs, daemonPath, s.namespace)
	if err != nil {
		return nil, err
	}
	for k, v := range pairs {
		resolved[k] = v
	}
	return resolved, nil
}

func (s *SecretsStore) partitionKeys(keys []string) (map[string]string, []opRefEntry, error) {
	resolved := map[string]string{}
	var opRefs []opRefEntry
	for _, key := range keys {
		if _, err := fleet.ParseSecretKey(key); err != nil {
			return nil, nil, err
		}
		raw, ok := s.Values[key]
		if !ok {
			continue
		}
		if strings.HasPrefix(raw, "op://") {
			if err := ValidateOpReference(raw); err != nil {
				return nil, nil, err
			}
			opRefs = append(opRefs, opRefEntry{key: key, ref: raw})
		} else {
			resolved[key] = raw
		}
	}
	return resolved, opRefs, nil
}

// SyncOpToKeychain mirrors all op:// references in secrets.toml into macOS Login Keychain.
func (s *SecretsStore) SyncOpToKeychain(ctx context.Context, daemonPath *string) ([]string, error) {
	return s.syncOpToKeychainWith(ctx, daemonPath, resolveOpRefs, keychainSet)
}

func (s *SecretsStore) syncOpToKeychainWith(
	ctx context.Context,
	daemonPath *string,
	resolveFn func(context.Context, []opRefEntry, *string) (map[string]string, error),
	storeFn func(service, account string, secret []byte) error,
) ([]string, error) {
	opRefs, err := s.validatedOpRefs()
	if err != nil {
		return nil, err
	}
	if len(opRefs) == 0 {
		return []string{}, nil
	}
	pairs, err := resolveFn(ctx, opRefs, daemonPath)
	if err != nil {
		return nil, err
	}
	refMap := make(map[string]string, len(opRefs))
	for _, entry := range opRefs {
		refMap[entry.key] = entry.ref
	}
	synced := make([]string, 0, len(opRefs))
	for _, entry := range opRefs {
		val := pairs[entry.key]
		account := keychainAccount(s.namespace, entry.key, refMap[entry.key])
		if err := storeFn(KeychainService, account, []byte(val)); err != nil {
			return nil, err
		}
		synced = append(synced, entry.key)
	}
	return synced, nil
}

func (s *SecretsStore) validatedOpRefs() ([]opRefEntry, error) {
	keys := make([]string, 0, len(s.Values))
	for k := range s.Values {
		keys = append(keys, k)
	}
	slices.Sort(keys)
	var out []opRefEntry
	for _, k := range keys {
		v := s.Values[k]
		if strings.HasPrefix(v, "op://") {
			if _, err := fleet.ParseSecretKey(k); err != nil {
				return nil, err
			}
			if err := ValidateOpReference(v); err != nil {
				return nil, err
			}
			out = append(out, opRefEntry{key: k, ref: v})
		}
	}
	return out, nil
}

// DeleteKeychainEntry deletes both the namespaced v2 account and any legacy raw-key account.
func (s *SecretsStore) DeleteKeychainEntry(key string, opRef *string) {
	if opRef != nil {
		keychainDelete(KeychainService, keychainAccount(s.namespace, key, *opRef))
	}
	keychainDelete(KeychainService, key)
}

func fnv1a64(input string) uint64 {
	h := fnv.New64a()
	_, _ = h.Write([]byte(input))
	return h.Sum64()
}

func namespaceForPath(path string) string {
	parent := filepath.Dir(path)
	canonical := path
	if resolved, err := filepath.EvalSymlinks(parent); err == nil {
		canonical = filepath.Join(resolved, filepath.Base(path))
	}
	return fmt.Sprintf("%016x", fnv1a64(canonical))
}

func keychainAccount(namespace, key, opRef string) string {
	ns := namespace
	if ns == "" {
		ns = "default"
	}
	return fmt.Sprintf("v2:%s:%s:%016x", ns, key, fnv1a64(opRef))
}

// SanitizeSearchPath filters a PATH string to absolute, existing, non-world-writable directories.
func SanitizeSearchPath(raw string) string {
	var safe []string
	for _, entry := range filepath.SplitList(raw) {
		if entry == "" {
			continue
		}
		if !filepath.IsAbs(entry) {
			slog.Warn("dropping relative directory from PATH", "entry", entry)
			continue
		}
		if isSafePathDir(entry) {
			safe = append(safe, entry)
		} else if _, statErr := os.Stat(entry); statErr == nil {
			slog.Warn("dropping unsafe directory from PATH", "entry", entry)
		}
	}
	return strings.Join(safe, string(os.PathListSeparator))
}

// NormalizeDaemonSearchPath sanitizes raw PATH for a multi-repo background daemon.
// When mise shims exist on disk, cwd-specific mise install directories are collapsed
// into the dynamic shims directory so each repository resolves its own .mise.toml tools.
func NormalizeDaemonSearchPath(raw string) string {
	home, _ := os.UserHomeDir()
	return normalizeDaemonSearchPathWith(raw, resolveMiseDataDir(home, os.LookupEnv))
}

func resolveMiseDataDir(home string, lookup func(string) (string, bool)) string {
	if v, ok := lookup("MISE_DATA_DIR"); ok && strings.TrimSpace(v) != "" {
		return filepath.Clean(strings.TrimSpace(v))
	}
	if v, ok := lookup("XDG_DATA_HOME"); ok && strings.TrimSpace(v) != "" {
		return filepath.Join(filepath.Clean(strings.TrimSpace(v)), "mise")
	}
	if strings.TrimSpace(home) == "" {
		return ""
	}
	return filepath.Join(filepath.Clean(home), ".local", "share", "mise")
}

func normalizeDaemonSearchPathWith(raw, miseDataDir string) string {
	sanitized := SanitizeSearchPath(raw)
	entries := splitNonEmptyPath(sanitized)
	if miseDataDir == "" {
		return joinUniquePaths(entries)
	}
	shimsDir := filepath.Join(miseDataDir, "shims")
	if !isSafePathDir(shimsDir) {
		return joinUniquePaths(entries)
	}

	installsDir := filepath.Clean(filepath.Join(miseDataDir, "installs"))
	installsPrefix := installsDir + string(os.PathSeparator)

	out := make([]string, 0, len(entries)+1)
	insertedShims := false
	for _, entry := range entries {
		cleaned := filepath.Clean(entry)
		if cleaned == shimsDir || cleaned == installsDir || strings.HasPrefix(cleaned, installsPrefix) {
			if !insertedShims {
				out = append(out, shimsDir)
				insertedShims = true
			}
			continue
		}
		out = append(out, entry)
	}
	if !insertedShims {
		out = insertBeforeSystemDirs(out, shimsDir)
	}
	return joinUniquePaths(out)
}

func insertBeforeSystemDirs(entries []string, dir string) []string {
	for i, entry := range entries {
		switch filepath.Clean(entry) {
		case "/opt/homebrew/bin", "/opt/homebrew/sbin", "/usr/local/bin", "/usr/bin", "/bin":
			out := make([]string, 0, len(entries)+1)
			out = append(out, entries[:i]...)
			out = append(out, dir)
			out = append(out, entries[i:]...)
			return out
		}
	}
	return append(entries, dir)
}

func splitNonEmptyPath(raw string) []string {
	if raw == "" {
		return nil
	}
	parts := filepath.SplitList(raw)
	out := make([]string, 0, len(parts))
	for _, p := range parts {
		if p != "" {
			out = append(out, p)
		}
	}
	return out
}

func joinUniquePaths(entries []string) string {
	seen := make(map[string]struct{}, len(entries))
	out := make([]string, 0, len(entries))
	for _, e := range entries {
		cleaned := filepath.Clean(e)
		if _, dup := seen[cleaned]; dup {
			continue
		}
		seen[cleaned] = struct{}{}
		out = append(out, e)
	}
	return strings.Join(out, string(os.PathListSeparator))
}

func isSafePathDir(dir string) bool {
	info, err := os.Stat(dir)
	if err != nil || !info.IsDir() {
		return false
	}
	if info.Mode().Perm()&0o002 != 0 {
		return false
	}
	return true
}

// ValidateOpReference rejects malformed or template-injecting 1Password references.
func ValidateOpReference(reference string) error {
	if !strings.HasPrefix(reference, "op://") || len(reference) <= 5 {
		return fleet.InvalidInput("invalid 1Password reference")
	}
	if strings.ContainsAny(reference, "\n\r\x00") || strings.Contains(reference, "}}") {
		return fleet.InvalidInput(fmt.Sprintf("invalid characters in 1Password reference '%s'", reference))
	}
	return nil
}

func resolveOpWithKeychainFallback(ctx context.Context, opRefs []opRefEntry, daemonPath *string, namespace string) (map[string]string, error) {
	pairs, opErr := resolveOpRefs(ctx, opRefs, daemonPath)
	if opErr == nil {
		return pairs, nil
	}
	if keychainSupported {
		if kcPairs, kcErr := readKeychainSecrets(opRefs, namespace); kcErr == nil {
			slog.Warn("1Password CLI unavailable; resolved secret(s) from macOS Keychain fallback",
				"error", opErr,
				"count", len(kcPairs),
			)
			return kcPairs, nil
		}
	}
	return nil, fleet.ConfigErr(fmt.Sprintf(
		"%v (run `fleet secret sync` or `fleet install` from an interactive terminal to mirror `op://` secrets into macOS Keychain)",
		opErr,
	))
}

func readKeychainSecrets(opRefs []opRefEntry, namespace string) (map[string]string, error) {
	out := make(map[string]string, len(opRefs))
	for _, entry := range opRefs {
		account := keychainAccount(namespace, entry.key, entry.ref)
		raw, err := keychainGet(KeychainService, account, entry.key)
		if err != nil {
			return nil, err
		}
		if !utf8.Valid(raw) {
			return nil, fleet.ConfigErr(fmt.Sprintf("non-UTF-8 Keychain value for '%s'", entry.key))
		}
		out[entry.key] = string(raw)
	}
	return out, nil
}

func opCommand(ctx context.Context, daemonPath *string, args ...string) *exec.Cmd {
	var safePath string
	if daemonPath != nil && strings.TrimSpace(*daemonPath) != "" {
		safePath = SanitizeSearchPath(*daemonPath)
	}
	bin := "op"
	if safePath != "" {
		for _, dir := range filepath.SplitList(safePath) {
			cand := filepath.Join(dir, "op")
			if info, err := os.Stat(cand); err == nil && !info.IsDir() && info.Mode().Perm()&0o111 != 0 {
				bin = cand
				break
			}
		}
	}
	cmd := exec.CommandContext(ctx, bin, args...)
	if safePath != "" {
		cmd.Env = replaceOrAppendEnv(os.Environ(), "PATH", safePath)
	}
	return cmd
}

func replaceOrAppendEnv(env []string, key, value string) []string {
	prefix := key + "="
	out := make([]string, 0, len(env)+1)
	replaced := false
	for _, kv := range env {
		if strings.HasPrefix(kv, prefix) {
			if !replaced {
				out = append(out, prefix+value)
				replaced = true
			}
			continue
		}
		out = append(out, kv)
	}
	if !replaced {
		out = append(out, prefix+value)
	}
	return out
}

func resolveOpRefs(ctx context.Context, opRefs []opRefEntry, daemonPath *string) (map[string]string, error) {
	switch len(opRefs) {
	case 0:
		return map[string]string{}, nil
	case 1:
		return readSingleOpRef(ctx, opRefs[0], daemonPath)
	default:
		return injectOpSecrets(ctx, opRefs, daemonPath)
	}
}

func readSingleOpRef(ctx context.Context, entry opRefEntry, daemonPath *string) (map[string]string, error) {
	tctx, cancel := context.WithTimeout(ctx, opTimeout)
	defer cancel()

	cmd := opCommand(tctx, daemonPath, "read", "--no-newline", entry.ref)
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	err := cmd.Run()
	if errors.Is(tctx.Err(), context.DeadlineExceeded) {
		return nil, fleet.ConfigErr(fmt.Sprintf("1Password `op read` timed out for '%s'", entry.ref))
	}
	if err != nil {
		msg := strings.TrimSpace(stderr.String())
		if msg == "" {
			msg = err.Error()
		}
		return nil, fleet.ConfigErr(fmt.Sprintf("1Password `op read` failed for '%s': %s", entry.ref, msg))
	}
	if !utf8.Valid(stdout.Bytes()) {
		return nil, fleet.ConfigErr(fmt.Sprintf("non-UTF-8 secret returned for '%s'", entry.ref))
	}
	val := strings.TrimRight(stdout.String(), "\r\n")
	return map[string]string{entry.key: val}, nil
}

func buildOpInjectTemplate(refs []opRefEntry, sep string) string {
	parts := make([]string, len(refs))
	for i, r := range refs {
		parts[i] = "{{ " + r.ref + " }}"
	}
	return strings.Join(parts, "\n"+sep+"\n")
}

func parseOpInjectOutput(refs []opRefEntry, sep, stdout string) (map[string]string, error) {
	delimiter := "\n" + sep + "\n"
	parts := strings.Split(stdout, delimiter)
	if len(parts) != len(refs) {
		return nil, fleet.ConfigErr(fmt.Sprintf(
			"1Password `op inject` returned %d values for %d references", len(parts), len(refs),
		))
	}
	out := make(map[string]string, len(refs))
	for i, r := range refs {
		out[r.key] = strings.TrimRight(parts[i], "\r\n")
	}
	return out, nil
}

func injectOpSecrets(ctx context.Context, refs []opRefEntry, daemonPath *string) (map[string]string, error) {
	tctx, cancel := context.WithTimeout(ctx, opTimeout)
	defer cancel()

	sep := "__FLEET_OP_SEP_" + strings.ReplaceAll(uuid.NewString(), "-", "") + "__"
	tpl := buildOpInjectTemplate(refs, sep)

	cmd := opCommand(tctx, daemonPath, "inject")
	cmd.Stdin = strings.NewReader(tpl)
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	err := cmd.Run()
	if errors.Is(tctx.Err(), context.DeadlineExceeded) {
		return nil, fleet.ConfigErr(fmt.Sprintf("`op inject` timed out after %ds", int(opTimeout.Seconds())))
	}
	if err != nil {
		msg := strings.TrimSpace(stderr.String())
		if msg == "" {
			msg = err.Error()
		}
		return nil, fleet.ConfigErr(fmt.Sprintf("1Password `op inject` failed: %s", msg))
	}
	if !utf8.Valid(stdout.Bytes()) {
		return nil, fleet.ConfigErr("non-UTF-8 output from `op inject`")
	}
	return parseOpInjectOutput(refs, sep, stdout.String())
}
