package config

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"strings"

	"github.com/infercrane/infercrane/internal/keychain"
)

const (
	// CredentialStoreKeychain marks a context whose key is in the OS keychain.
	CredentialStoreKeychain = "keychain"
	// CredentialFromEnvironment and CredentialFromConfigFile describe where
	// the CLI found its key. They are shown by `auth status`.
	CredentialFromEnvironment = "INFERCRANE_API_KEY"
	CredentialFromConfigFile  = "config file"
	// HostedConsoleURL is the InferCrane dashboard for the hosted product.
	HostedConsoleURL = "https://console.infercrane.com"
	// HostedControlURL is the hosted control plane. A client command uses it
	// when no URL comes from a flag, INFERCRANE_URL, or a saved context. A
	// local or self-hosted control plane is named with one of those.
	HostedControlURL = "https://api.infercrane.com"
)

// secretStore is replaced in tests so they never touch a real keychain.
var secretStore = keychain.Default

// NormalizeConsoleURL validates a dashboard URL and drops a trailing slash.
func NormalizeConsoleURL(value string) (string, error) {
	parsed, err := url.Parse(strings.TrimSpace(value))
	if err != nil || (parsed.Scheme != "http" && parsed.Scheme != "https") || parsed.Host == "" || parsed.User != nil || parsed.RawQuery != "" || parsed.Fragment != "" {
		return "", fmt.Errorf("INFERCRANE_CONSOLE_URL must be an absolute HTTP(S) URL without credentials, query, or fragment")
	}
	return strings.TrimRight(parsed.String(), "/"), nil
}

// ResolveConsoleURL picks the dashboard for a control plane:
// INFERCRANE_CONSOLE_URL, then the context's saved console URL, then the
// hosted dashboard when the control plane is the hosted product. Local and
// self-hosted control planes have no dashboard until one is configured, and
// the empty result means no links are printed.
func ResolveConsoleURL(controlURL, configured string) (string, error) {
	if value := strings.TrimSpace(os.Getenv("INFERCRANE_CONSOLE_URL")); value != "" {
		return NormalizeConsoleURL(value)
	}
	if strings.TrimSpace(configured) != "" {
		return NormalizeConsoleURL(configured)
	}
	if parsed, err := url.Parse(controlURL); err == nil && parsed.Scheme == "https" {
		host := strings.ToLower(parsed.Hostname())
		if host == "infercrane.com" || strings.HasSuffix(host, ".infercrane.com") {
			return HostedConsoleURL, nil
		}
	}
	return "", nil
}

// ClientLogin is a credential issued by `infercrane login`.
type ClientLogin struct {
	Context, ControlURL, ConsoleURL, APIKey string
}

// StoredLogin says where a login was saved. It never contains the key.
type StoredLogin struct {
	Path, Context string
	// Store is the keychain name, or CredentialFromConfigFile.
	Store string
	// KeychainError explains why the keychain was not used, when it was not.
	KeychainError string
}

// SaveClientLogin stores the key in the OS keychain when one is available and
// falls back to the 0600 config file otherwise. The context is selected.
func SaveClientLogin(login ClientLogin) (StoredLogin, error) {
	if login.Context == "" {
		login.Context = "default"
	}
	if login.APIKey == "" {
		return StoredLogin{}, errors.New("a credential is required")
	}
	parsed, err := url.Parse(login.ControlURL)
	if err != nil || (parsed.Scheme != "http" && parsed.Scheme != "https") || parsed.Host == "" || parsed.User != nil || parsed.RawQuery != "" || parsed.Fragment != "" {
		return StoredLogin{}, fmt.Errorf("InferCrane URL must be absolute HTTP(S) without credentials, query, or fragment")
	}
	if login.ConsoleURL != "" {
		if login.ConsoleURL, err = NormalizeConsoleURL(login.ConsoleURL); err != nil {
			return StoredLogin{}, err
		}
	}
	stored, err := readClientFile()
	if err != nil {
		return StoredLogin{}, err
	}
	contexts := upgradedContexts(stored)
	previous := contexts[login.Context]
	next := ClientContext{URL: login.ControlURL, ConsoleURL: login.ConsoleURL}
	result := StoredLogin{Context: login.Context, Store: CredentialFromConfigFile}

	secrets := secretStore()
	account, accountErr := clientKeychainAccount(login.Context, parsed.Host)
	if errors.Is(accountErr, errKeychainAccountTooLong) {
		return StoredLogin{}, accountErr
	}
	if accountErr == nil {
		accountErr = secrets.Set(account, login.APIKey)
	}
	if accountErr == nil {
		next.CredentialStore, next.KeychainAccount = CredentialStoreKeychain, account
		result.Store = secrets.Name()
	} else {
		if keychain.Required() {
			return StoredLogin{}, fmt.Errorf("INFERCRANE_CREDENTIAL_STORE=keychain, but the key could not be stored: %w", accountErr)
		}
		next.APIKey = login.APIKey
		result.KeychainError = accountErr.Error()
	}
	if previous.CredentialStore == CredentialStoreKeychain && previous.KeychainAccount != "" && previous.KeychainAccount != next.KeychainAccount && ownsKeychainAccount(previous.KeychainAccount) {
		_ = secrets.Delete(previous.KeychainAccount)
	}
	contexts[login.Context] = next
	path, err := writeClientFile(clientFile{Current: login.Context, Contexts: contexts})
	if err != nil {
		if next.KeychainAccount != "" {
			_ = secrets.Delete(next.KeychainAccount)
		}
		return StoredLogin{}, err
	}
	result.Path = path
	return result, nil
}

// ClearedLogin reports what `infercrane logout` removed locally.
type ClearedLogin struct {
	Path, Context string
	// Removed lists where a key was deleted: the keychain name and/or the
	// config file.
	Removed []string
}

// ClearClientCredential removes a context's key from the keychain and the
// config file. The context keeps its control-plane and dashboard URLs so the
// next `infercrane login` reuses them.
func ClearClientCredential(contextName string) (ClearedLogin, error) {
	stored, err := readClientFile()
	if err != nil {
		return ClearedLogin{}, err
	}
	if contextName == "" {
		contextName = stored.Current
	}
	if contextName == "" {
		contextName = "default"
	}
	contexts := upgradedContexts(stored)
	selected, ok := contexts[contextName]
	result := ClearedLogin{Context: contextName}
	if !ok {
		return result, nil
	}
	// An unscoped item read from a non-default config file may be the default
	// config's own login; only the context entry is cleared then.
	if selected.CredentialStore == CredentialStoreKeychain && selected.KeychainAccount != "" && ownsKeychainAccount(selected.KeychainAccount) {
		secrets := secretStore()
		if deleteErr := secrets.Delete(selected.KeychainAccount); deleteErr == nil {
			result.Removed = append(result.Removed, secrets.Name())
		} else if !errors.Is(deleteErr, keychain.ErrNotFound) {
			return ClearedLogin{}, fmt.Errorf("remove the InferCrane credential from the %s: %w", secrets.Name(), deleteErr)
		}
	}
	if selected.APIKey != "" {
		result.Removed = append(result.Removed, CredentialFromConfigFile)
	}
	selected.APIKey, selected.CredentialStore, selected.KeychainAccount = "", "", ""
	contexts[contextName] = selected
	current := stored.Current
	if current == "" {
		current = contextName
	}
	if result.Path, err = writeClientFile(clientFile{Current: current, Contexts: contexts}); err != nil {
		return ClearedLogin{}, err
	}
	return result, nil
}

func upgradedContexts(stored clientFile) map[string]ClientContext {
	contexts := make(map[string]ClientContext, len(stored.Contexts)+1)
	for name, item := range stored.Contexts {
		contexts[name] = item
	}
	if stored.Contexts == nil && stored.URL != "" {
		contexts["default"] = ClientContext{URL: stored.URL, APIKey: stored.APIKey}
	}
	return contexts
}

func writeClientFile(file clientFile) (string, error) {
	path, err := clientConfigPath()
	if err != nil {
		return "", err
	}
	if err = os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return "", fmt.Errorf("create config directory: %w", err)
	}
	encoded, _ := json.MarshalIndent(file, "", "  ")
	encoded = append(encoded, '\n')
	if err = os.WriteFile(path, encoded, 0o600); err != nil {
		return "", fmt.Errorf("write client config: %w", err)
	}
	if err = os.Chmod(path, 0o600); err != nil {
		return "", fmt.Errorf("secure client config: %w", err)
	}
	return path, nil
}

// clientKeychainAccount names the keychain item for a context's key. The
// default config file (~/.config/infercrane/config.json) keeps CONTEXT@HOST,
// so existing logins resolve as before. Any other config file, chosen with
// INFERCRANE_CONFIG or XDG_CONFIG_HOME, appends a digest of its path: a login
// there never replaces the key another config file stored for the same
// context and host. Saved contexts keep the account they were stored under.
func clientKeychainAccount(contextName, host string) (string, error) {
	scope, err := configKeychainScope()
	if err != nil {
		return "", err
	}
	return scopedKeychainAccount(contextName+"@"+host, scope, func() (string, error) {
		return keychain.ScopedAccountName(contextName, host, scope)
	})
}

// errKeychainAccountTooLong refuses a context whose keychain item name would
// pass the 128 characters the keychain tools accept. Login fails instead of
// quietly storing the key in the config file.
var errKeychainAccountTooLong = errors.New("keychain item name is too long")

// scopedKeychainAccount checks the length of base plus its scope before
// naming the item.
func scopedKeychainAccount(base, scope string, name func() (string, error)) (string, error) {
	length := len(base)
	if scope != "" {
		length += 1 + len(scope)
	}
	if length > keychainAccountLimit {
		return "", fmt.Errorf("%w: %q needs %d characters for its keychain item, over the %d allowed; use a shorter context name", errKeychainAccountTooLong, base, length, keychainAccountLimit)
	}
	return name()
}

const keychainAccountLimit = 128

// ownsKeychainAccount reports whether this config file alone uses a keychain
// item, so replacing or clearing its key may delete the item. A non-default
// config file owns only items carrying its own scope: an unscoped item it
// saved before scoping existed may be the default config file's as well.
func ownsKeychainAccount(account string) bool {
	scope, err := configKeychainScope()
	if err != nil {
		return false
	}
	return scope == "" || strings.HasSuffix(account, ":"+scope)
}

// configKeychainScope is empty for the default config file and "config-"
// plus 10 hex characters of the SHA-256 of the config path otherwise. Both
// paths are compared and hashed with symlinks resolved, so /tmp and
// /private/tmp, or a symlinked XDG_CONFIG_HOME, name one file once.
func configKeychainScope() (string, error) {
	path, err := clientConfigPath()
	if err != nil {
		return "", err
	}
	if path, err = filepath.Abs(path); err != nil {
		return "", fmt.Errorf("resolve client config path: %w", err)
	}
	path = resolveExistingPath(path)
	if home, homeErr := os.UserHomeDir(); homeErr == nil && path == resolveExistingPath(filepath.Join(home, ".config", "infercrane", "config.json")) {
		return "", nil
	}
	sum := sha256.Sum256([]byte(path))
	return "config-" + hex.EncodeToString(sum[:])[:10], nil
}

// resolveExistingPath resolves symlinks in the longest part of an absolute
// path that exists; the config file itself may not exist yet.
func resolveExistingPath(path string) string {
	dir, rest := filepath.Clean(path), ""
	for {
		if resolved, err := filepath.EvalSymlinks(dir); err == nil {
			return filepath.Join(resolved, rest)
		}
		parent := filepath.Dir(dir)
		if parent == dir {
			return path
		}
		rest = filepath.Join(filepath.Base(dir), rest)
		dir = parent
	}
}

// ClientConfigPath is the config file the CLI reads and writes:
// INFERCRANE_CONFIG, then XDG_CONFIG_HOME, then ~/.config/infercrane.
func ClientConfigPath() (string, error) { return clientConfigPath() }
