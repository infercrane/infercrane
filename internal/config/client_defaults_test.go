package config

import (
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

	// init with no URL stores the hosted service as well.
	path, err := InitializeClientContext("ci", "", "ic_pasted_00000000000000000000", true)
	if err != nil {
		t.Fatal(err)
	}
	body, _ := os.ReadFile(path)
	if !strings.Contains(string(body), `"url": "`+HostedControlURL+`"`) {
		t.Fatalf("config=%s", body)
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
