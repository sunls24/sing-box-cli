package config

import (
	"os"
	"path/filepath"
	"testing"
)

func TestNormalizeURL(t *testing.T) {
	cases := []struct {
		in      string
		want    string
		wantErr bool
	}{
		{"127.0.0.1:9090", "http://127.0.0.1:9090", false},
		{"http://192.168.1.1:9090/", "http://192.168.1.1:9090", false},
		{"https://api.example.com", "https://api.example.com", false},
		{"[::1]:9090", "http://[::1]:9090", false},
		{"", "", true},
		{"ftp://127.0.0.1:9090", "", true},
		{"http://", "", true},
	}
	for _, tc := range cases {
		got, err := NormalizeURL(tc.in)
		if (err != nil) != tc.wantErr {
			t.Fatalf("NormalizeURL(%q) err=%v, wantErr=%v", tc.in, err, tc.wantErr)
		}
		if got != tc.want {
			t.Fatalf("NormalizeURL(%q) = %q, want %q", tc.in, got, tc.want)
		}
	}
}

func TestLoadAndSaveRoundTrip(t *testing.T) {
	tmp := t.TempDir()
	t.Setenv("XDG_CONFIG_HOME", tmp)

	// Missing config enters first-run setup (empty backends, target path set).
	res, err := Load()
	if err != nil {
		t.Fatalf("missing config Load failed: %v", err)
	}
	wantPath := filepath.Join(tmp, "sing-box-cli", "config.json")
	if len(res.Backends) != 0 || res.ConfigPath != wantPath {
		t.Fatalf("unexpected missing config result: %+v", res)
	}

	// Save writes mode 0600 and normalizes URLs.
	fc := FileConfig{
		Default: "router",
		Backends: []Backend{
			{Name: "local", URL: "127.0.0.1:9090"},
			{Name: "router", URL: "192.168.1.1:9090", Secret: "s1"},
		},
	}
	if err := Save(wantPath, fc); err != nil {
		t.Fatalf("Save failed: %v", err)
	}
	info, err := os.Stat(wantPath)
	if err != nil {
		t.Fatalf("stat config: %v", err)
	}
	if perm := info.Mode().Perm(); perm != 0o600 {
		t.Fatalf("config mode = %o, want 0600", perm)
	}

	// Reload resolves Default to Initial index.
	res, err = Load()
	if err != nil {
		t.Fatalf("Load after Save failed: %v", err)
	}
	if len(res.Backends) != 2 || res.Initial != 1 || res.Backends[1].URL != "http://192.168.1.1:9090" || res.Backends[1].Secret != "s1" {
		t.Fatalf("unexpected loaded config: %+v", res)
	}

	if err := Save(wantPath, FileConfig{}); err == nil {
		t.Fatal("expected Save to reject empty backends")
	}
}

func TestLoadStrictConfigErrors(t *testing.T) {
	cases := []struct {
		name string
		body string
	}{
		{"invalid_json", `{not json`},
		{"empty_backends", `{"backends": []}`},
		{"duplicate_name", `{"backends": [{"name":"a","url":"127.0.0.1:9090"},{"name":"a","url":"127.0.0.1:9091"}]}`},
		{"bad_default", `{"default":"nope","backends": [{"name":"a","url":"127.0.0.1:9090"}]}`},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			tmp := t.TempDir()
			t.Setenv("XDG_CONFIG_HOME", tmp)
			dir := filepath.Join(tmp, "sing-box-cli")
			if err := os.MkdirAll(dir, 0o700); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(dir, "config.json"), []byte(tc.body), 0o600); err != nil {
				t.Fatal(err)
			}
			if _, err := Load(); err == nil {
				t.Fatalf("%s: expected error, got nil", tc.name)
			}
		})
	}
}
