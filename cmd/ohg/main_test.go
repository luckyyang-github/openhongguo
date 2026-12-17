package main

import (
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"

	"github.com/beilunyang/openhongguo/internal/cliapp"
	"github.com/beilunyang/openhongguo/internal/protocol"
)

func TestDownloadKeepsGuestProfileOnEmptyPlayback(t *testing.T) {
	var registrations atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case protocol.PathRegister:
			registrations.Add(1)
			http.SetCookie(w, &http.Cookie{Name: "ttreq", Value: "fixture-ticket", Path: "/"})
			http.ServeFile(w, r, "../../testdata/protocol/register-response.json")
		case protocol.PathSeries:
			http.ServeFile(w, r, "../../testdata/protocol/series-response.json")
		case protocol.PathPlayback, protocol.PathPlaybackV5:
			w.WriteHeader(http.StatusOK)
		default:
			http.NotFound(w, r)
		}
	}))
	defer server.Close()
	t.Setenv("OHG_API_ORIGIN", server.URL)
	t.Setenv("OHG_REGISTER_ORIGIN", server.URL)
	t.Setenv("OHG_SIGNER_URL", "")
	args := os.Args
	t.Cleanup(func() { os.Args = args })
	// A leading --new-device must not hide that this is a download.
	for _, lead := range [][]string{nil, {"--new-device"}} {
		registrations.Store(0)
		t.Setenv("OHG_CONFIG_DIR", t.TempDir())
		os.Args = append(append([]string{"ohg"}, lead...), "download", "7100000000000101", "--episodes", "1", "--dir", t.TempDir())
		if code := run(); code != cliapp.ExitUnavailable || registrations.Load() != 1 {
			t.Fatalf("%q: exit %d, registered %d times", os.Args[1:], code, registrations.Load())
		}
	}
}

func TestMigrateConfigCopiesProfileAndHistoryOnce(t *testing.T) {
	base := t.TempDir()
	oldDir, newDir := filepath.Join(base, "hgdrama"), filepath.Join(base, "openhongguo")
	if err := os.MkdirAll(oldDir, 0700); err != nil {
		t.Fatal(err)
	}
	for name, body := range map[string]string{"anonymous.json": "profile", "history.json": "history", "other.txt": "x"} {
		if err := os.WriteFile(filepath.Join(oldDir, name), []byte(body), 0600); err != nil {
			t.Fatal(err)
		}
	}
	if err := migrateConfig(oldDir, newDir); err != nil {
		t.Fatal(err)
	}
	for name, want := range map[string]string{"anonymous.json": "profile", "history.json": "history"} {
		got, err := os.ReadFile(filepath.Join(newDir, name))
		if err != nil || string(got) != want {
			t.Fatalf("%s = %q err %v", name, got, err)
		}
		if info, _ := os.Stat(filepath.Join(newDir, name)); info.Mode().Perm() != 0600 {
			t.Fatalf("%s mode %o", name, info.Mode().Perm())
		}
	}
	if _, err := os.Stat(filepath.Join(newDir, "other.txt")); err == nil {
		t.Fatal("unrelated file copied")
	}
	// Once the new directory exists, the old one is left alone.
	if err := os.WriteFile(filepath.Join(oldDir, "history.json"), []byte("newer"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := migrateConfig(oldDir, newDir); err != nil {
		t.Fatal(err)
	}
	if got, _ := os.ReadFile(filepath.Join(newDir, "history.json")); string(got) != "history" {
		t.Fatalf("history overwritten: %q", got)
	}
}

func TestMigrateConfigWithoutOldDir(t *testing.T) {
	base := t.TempDir()
	if err := migrateConfig(filepath.Join(base, "hgdrama"), filepath.Join(base, "openhongguo")); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(base, "openhongguo")); err == nil {
		t.Fatal("new dir created without anything to migrate")
	}
}
