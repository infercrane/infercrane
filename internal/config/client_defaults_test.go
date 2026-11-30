package config

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// With no flag, INFERCRANE_URL, or saved context, a client command targets
// the hosted service and its dashboard, not a local port.
func TestClientTargetsTheHostedServiceByDefault(t *testing.T) {
	useKeychain(t, true)
	target, err := LoadClientTarget("")
	if err != nil || target.ControlURL != HostedControlURL || target.ConsoleURL != HostedConsoleURL || target.ClientContextName != "default" {
		t.Fatalf("target=%#v err=%v", target, err)
	}
	if _, err = LoadClient(); err != ErrNotSignedIn {
		t.Fatalf("no key must say not signed in, got %v", err)
	}

	// INFERCRANE_URL names a local or self-hosted control plane.
	t.Setenv("INFERCRANE_URL", "http://127.0.0.1:8080")
	if target, err = LoadClientTarget(""); err != nil || target.ControlURL != "http://127.0.0.1:8080" || target.ConsoleURL != "" {
		t.Fatalf("env target=%#v err=%v", target, err)
	}
	t.Setenv("INFERCRANE_URL", "")

	// init stores a key it did not get from a sign-in: it never picks the
	// hosted service on its own.
	if _, err = InitializeClientContext("ci", "", "ic_pasted_00000000000000000000", true); !errors.Is(err, ErrNoControlPlane) {
		t.Fatalf("init without a URL: %v", err)
	}

	// A saved context keeps its own URL.
	if _, err = SaveClientLogin(ClientLogin{Context: "local", ControlURL: "http://127.0.0.1:8080", APIKey: loginKey}); err != nil {
		t.Fatal(err)
	}
	if target, err = LoadClientTarget(""); err != nil || target.ControlURL != "http://127.0.0.1:8080" {
		t.Fatalf("saved target=%#v err=%v", target, err)
	}
}

// Two config folders signed in to the same context and host keep separate
// keychain items; the default config file keeps the unscoped name.
func TestKeychainItemIsScopedToANonDefaultConfigFile(t *testing.T) {
	fake := useKeychain(t, true)
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("XDG_CONFIG_HOME", "")

	first := filepath.Join(t.TempDir(), "first", "config.json")
	second := filepath.Join(t.TempDir(), "second", "config.json")
	const firstKey, secondKey = "ic_first_000000000000000000000000", "ic_second_00000000000000000000000"
	t.Setenv("INFERCRANE_CONFIG", first)
	if _, err := SaveClientLogin(ClientLogin{ControlURL: HostedControlURL, APIKey: firstKey}); err != nil {
		t.Fatal(err)
	}
	t.Setenv("INFERCRANE_CONFIG", second)
	if _, err := SaveClientLogin(ClientLogin{ControlURL: HostedControlURL, APIKey: secondKey}); err != nil {
		t.Fatal(err)
	}
	if len(fake.items) != 2 {
		t.Fatalf("each config folder needs its own item: %v", fake.items)
	}
	for path, want := range map[string]string{first: firstKey, second: secondKey} {
		t.Setenv("INFERCRANE_CONFIG", path)
		cfg, err := LoadClient()
		if err != nil || cfg.APIKey != want {
			t.Fatalf("%s: key=%q err=%v", path, cfg.APIKey, err)
		}
	}

	// XDG_CONFIG_HOME selects another folder too.
	t.Setenv("INFERCRANE_CONFIG", "")
	t.Setenv("XDG_CONFIG_HOME", filepath.Join(t.TempDir(), "xdg"))
	if _, err := SaveClientLogin(ClientLogin{ControlURL: HostedControlURL, APIKey: loginKey}); err != nil {
		t.Fatal(err)
	}
	if len(fake.items) != 3 {
		t.Fatalf("XDG_CONFIG_HOME login replaced another item: %v", fake.items)
	}

	// The default file, also reached as XDG_CONFIG_HOME=~/.config, keeps
	// CONTEXT@HOST, so logins made before this change still resolve.
	for _, xdg := range []string{"", filepath.Join(home, ".config")} {
		t.Setenv("XDG_CONFIG_HOME", xdg)
		if scope, err := configKeychainScope(); err != nil || scope != "" {
			t.Fatalf("default config scope=%q err=%v", scope, err)
		}
	}
	if _, err := SaveClientLogin(ClientLogin{ControlURL: HostedControlURL, APIKey: loginKey}); err != nil {
		t.Fatal(err)
	}
	if fake.items["default@api.infercrane.com"] != loginKey {
		t.Fatalf("default config item=%v", fake.items)
	}
}

// A context saved before scoping names its own keychain item and keeps
// reading it from a non-default config file.
func TestExistingContextKeepsItsStoredKeychainAccount(t *testing.T) {
	fake := useKeychain(t, true)
	fake.items["default@api.infercrane.com"] = loginKey
	path := os.Getenv("INFERCRANE_CONFIG")
	if err := os.WriteFile(path, []byte(`{"current_context":"default","contexts":{"default":{"url":"https://api.infercrane.com","credential_store":"keychain","keychain_account":"default@api.infercrane.com"}}}`), 0o600); err != nil {
		t.Fatal(err)
	}
	cfg, err := LoadClient()
	if err != nil || cfg.APIKey != loginKey {
		t.Fatalf("cfg=%#v err=%v", cfg, err)
	}
}

// Agent keys sit next to the config file, so they are scoped the same way.
func TestAgentKeychainItemIsScopedToANonDefaultConfigFile(t *testing.T) {
	fake := useKeychain(t, true)
	for _, folder := range []string{"one", "two"} {
		t.Setenv("INFERCRANE_CONFIG", filepath.Join(t.TempDir(), folder, "config.json"))
		if _, err := SaveAgentCredential("default", HostedControlURL, AgentCredential{AgentID: "agent-" + folder, Key: "ic_agent_" + folder + "_000000000000000000000"}); err != nil {
			t.Fatal(err)
		}
		loaded, found, err := LoadAgentCredential("default", HostedControlURL)
		if err != nil || !found || loaded.AgentID != "agent-"+folder {
			t.Fatalf("%s: loaded=%#v found=%t err=%v", folder, loaded, found, err)
		}
	}
	if len(fake.items) != 2 {
		t.Fatalf("agent items=%v", fake.items)
	}
	for account := range fake.items {
		if !strings.HasPrefix(account, "agent:default@api.infercrane.com:config-") {
			t.Fatalf("agent account=%q", account)
		}
	}
}

// A second config folder saved before scoping shares the default config's
// unscoped item. Signing in there again stores a scoped item and leaves the
// shared one for the default config.
func TestReloginInASecondConfigKeepsTheSharedLegacyItem(t *testing.T) {
	fake := useKeychain(t, true)
	t.Setenv("HOME", t.TempDir())
	fake.items["default@api.infercrane.com"] = loginKey
	path := os.Getenv("INFERCRANE_CONFIG")
	if err := os.WriteFile(path, []byte(`{"current_context":"default","contexts":{"default":{"url":"https://api.infercrane.com","credential_store":"keychain","keychain_account":"default@api.infercrane.com"}}}`), 0o600); err != nil {
		t.Fatal(err)
	}
	const newKey = "ic_new_0000000000000000000000000000"
	if _, err := SaveClientLogin(ClientLogin{ControlURL: HostedControlURL, APIKey: newKey}); err != nil {
		t.Fatal(err)
	}
	if fake.items["default@api.infercrane.com"] != loginKey || len(fake.items) != 2 {
		t.Fatalf("the shared item was replaced or deleted: %v", fake.items)
	}
	if cfg, err := LoadClient(); err != nil || cfg.APIKey != newKey {
		t.Fatalf("cfg key=%q err=%v", cfg.APIKey, err)
	}
}

// A key from the environment, an agent key, or a server configuration never
// goes to the hosted service because nothing named a control plane: a server
// holds its own operator key in INFERCRANE_API_KEY.
func TestEnvironmentKeyWithoutAControlPlaneIsRefused(t *testing.T) {
	for _, variable := range []string{"INFERCRANE_API_KEY", "INFERCRANE_AGENT_KEY", "INFERCRANE_DATABASE_URL"} {
		t.Run(variable, func(t *testing.T) {
			useKeychain(t, true)
			t.Setenv(variable, "operator-value-0000000000000000")
			if _, err := LoadClient(); !errors.Is(err, ErrNoControlPlane) {
				t.Fatalf("LoadClient: %v", err)
			}
			if _, err := LoadClientTarget(""); !errors.Is(err, ErrNoControlPlane) || !strings.Contains(err.Error(), "set INFERCRANE_URL (https://api.infercrane.com for the hosted service)") {
				t.Fatalf("LoadClientTarget: %v", err)
			}
			// login never sends a key, so it still defaults to the hosted service.
			if target, err := LoadLoginTarget(""); err != nil || target.ControlURL != HostedControlURL {
				t.Fatalf("login target=%#v err=%v", target, err)
			}
			// A named control plane is used as before.
			t.Setenv("INFERCRANE_URL", "http://127.0.0.1:8080")
			if target, err := LoadClientTarget(""); err != nil || target.ControlURL != "http://127.0.0.1:8080" {
				t.Fatalf("named target=%#v err=%v", target, err)
			}
		})
	}
}

// The CLI reads INFERCRANE_CONTROL_URL before INFERCRANE_URL, like the SDKs.
func TestControlURLVariableComesBeforeTheCLIVariable(t *testing.T) {
	useKeychain(t, true)
	t.Setenv("INFERCRANE_URL", "http://127.0.0.1:8080")
	t.Setenv("INFERCRANE_CONTROL_URL", "https://control.example")
	if target, err := LoadClientTarget(""); err != nil || target.ControlURL != "https://control.example" {
		t.Fatalf("target=%#v err=%v", target, err)
	}
	if value, name := ClientURLFromEnvironment(); value != "https://control.example" || name != "INFERCRANE_CONTROL_URL" {
		t.Fatalf("value=%q name=%q", value, name)
	}
}

// A named context that does not exist is an error before any request, except
// for login, which creates it.
func TestMissingNamedContextIsAnError(t *testing.T) {
	useKeychain(t, true)
	if _, err := SaveClientLogin(ClientLogin{Context: "work", ControlURL: "http://127.0.0.1:8080", APIKey: loginKey}); err != nil {
		t.Fatal(err)
	}
	if _, err := LoadClientTarget("typo"); err == nil || !strings.Contains(err.Error(), `context "typo" was not found`) {
		t.Fatalf("target: %v", err)
	}
	if target, err := LoadLoginTarget("new"); err != nil || target.ClientContextName != "new" || target.ControlURL != HostedControlURL {
		t.Fatalf("login target=%#v err=%v", target, err)
	}
}

// Logging out of a second config folder that still names the shared,
// unscoped item clears its own entry and leaves the item to the default config.
func TestLogoutInASecondConfigKeepsTheSharedLegacyItem(t *testing.T) {
	fake := useKeychain(t, true)
	t.Setenv("HOME", t.TempDir())
	fake.items["default@api.infercrane.com"] = loginKey
	path := os.Getenv("INFERCRANE_CONFIG")
	if err := os.WriteFile(path, []byte(`{"current_context":"default","contexts":{"default":{"url":"https://api.infercrane.com","credential_store":"keychain","keychain_account":"default@api.infercrane.com"}}}`), 0o600); err != nil {
		t.Fatal(err)
	}
	cleared, err := ClearClientCredential("")
	if err != nil || len(cleared.Removed) != 0 {
		t.Fatalf("cleared=%#v err=%v", cleared, err)
	}
	if fake.items["default@api.infercrane.com"] != loginKey {
		t.Fatalf("shared item deleted: %v", fake.items)
	}
	if _, err = LoadClient(); err != ErrNotSignedIn {
		t.Fatalf("this config must be signed out: %v", err)
	}
}

// One config file reached through a symlink gets one scope, and the default
// file reached through a symlinked folder stays unscoped.
func TestKeychainScopeResolvesSymlinks(t *testing.T) {
	useKeychain(t, true)
	real := t.TempDir()
	link := filepath.Join(t.TempDir(), "link")
	if err := os.Symlink(real, link); err != nil {
		t.Fatal(err)
	}
	t.Setenv("INFERCRANE_CONFIG", filepath.Join(real, "config.json"))
	direct, err := configKeychainScope()
	if err != nil || direct == "" {
		t.Fatalf("direct=%q err=%v", direct, err)
	}
	t.Setenv("INFERCRANE_CONFIG", filepath.Join(link, "config.json"))
	if linked, err := configKeychainScope(); err != nil || linked != direct {
		t.Fatalf("linked=%q direct=%q err=%v", linked, direct, err)
	}

	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("INFERCRANE_CONFIG", "")
	if err = os.MkdirAll(filepath.Join(home, ".config"), 0o700); err != nil {
		t.Fatal(err)
	}
	homeLink := filepath.Join(t.TempDir(), "config-link")
	if err = os.Symlink(filepath.Join(home, ".config"), homeLink); err != nil {
		t.Fatal(err)
	}
	t.Setenv("XDG_CONFIG_HOME", homeLink)
	if scope, err := configKeychainScope(); err != nil || scope != "" {
		t.Fatalf("symlinked default scope=%q err=%v", scope, err)
	}
}

// A context name that makes the scoped item longer than the keychain allows
// fails the login instead of quietly storing the key in the file.
func TestLongContextNameFailsClearly(t *testing.T) {
	fake := useKeychain(t, true)
	name := strings.Repeat("c", 100)
	if _, err := SaveClientLogin(ClientLogin{Context: name, ControlURL: HostedControlURL, APIKey: loginKey}); err == nil || !strings.Contains(err.Error(), "use a shorter context name") {
		t.Fatalf("err=%v", err)
	}
	if len(fake.items) != 0 {
		t.Fatalf("items=%v", fake.items)
	}
	body, _ := os.ReadFile(os.Getenv("INFERCRANE_CONFIG"))
	if strings.Contains(string(body), loginKey) {
		t.Fatal("key fell back to the config file")
	}
}

// Clearing an agent key in a second config folder leaves a shared, unscoped
// item to the default config.
func TestClearAgentCredentialKeepsTheSharedLegacyItem(t *testing.T) {
	fake := useKeychain(t, true)
	t.Setenv("HOME", t.TempDir())
	fake.items["agent:default@api.infercrane.com"] = "ic_agent_shared_00000000000000000"
	path := filepath.Join(filepath.Dir(os.Getenv("INFERCRANE_CONFIG")), "agent-credentials.json")
	if err := os.WriteFile(path, []byte(`{"agents":{"default@api.infercrane.com":{"agent_id":"a1","name":"laptop","credential_store":"keychain","keychain_account":"agent:default@api.infercrane.com"}}}`), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := ClearAgentCredential("default", HostedControlURL); err != nil {
		t.Fatal(err)
	}
	if len(fake.items) != 1 {
		t.Fatalf("shared agent item deleted: %v", fake.items)
	}
	if _, found, err := LoadAgentCredential("default", HostedControlURL); err != nil || found {
		t.Fatalf("entry kept: found=%t err=%v", found, err)
	}
}
