package main

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/Youssef-joe/SoldierDB/engine/server"
	"github.com/Youssef-joe/SoldierDB/internal/version"
)

// The test binary runs as the command itself when this variable is set, so that
// the tests see real exit codes and flags.
const asCommand = "SOLDIERDB_TEST_AS_COMMAND"

func TestMain(m *testing.M) {
	if os.Getenv(asCommand) != "" {
		main()
		os.Exit(0)
	}
	os.Exit(m.Run())
}

func command(t *testing.T, stdin string, args ...string) (stdout, stderr string, ok bool) {
	t.Helper()
	cmd := exec.Command(os.Args[0], args...)
	cmd.Env = append(os.Environ(), asCommand+"=1", "HOME="+t.TempDir())
	cmd.Stdin = strings.NewReader(stdin)
	var out, errs strings.Builder
	cmd.Stdout, cmd.Stderr = &out, &errs
	err := cmd.Run()
	return out.String(), errs.String(), err == nil
}

func TestVersionFlag(t *testing.T) {
	out, _, ok := command(t, "", "-version")
	if want := "soldierdb " + version.Version + "\n"; !ok || out != want {
		t.Fatalf("got %q, want %q", out, want)
	}
}

func TestCheckFlag(t *testing.T) {
	path := filepath.Join(t.TempDir(), "app.db")
	if _, _, ok := command(t, "", "-db", path, "-check"); ok {
		t.Fatal("a missing file was reported as sound")
	}
	if _, err := os.Stat(path); err == nil {
		t.Fatal("-check created the file")
	}

	script := "CREATE TABLE t (id INTEGER PRIMARY KEY, body TEXT UNIQUE);\nINSERT INTO t VALUES (1, 'one'), (2, 'two');\n"
	if _, errs, ok := command(t, script, "-db", path); !ok || errs != "" {
		t.Fatalf("script failed: %s", errs)
	}
	if out, errs, ok := command(t, "", "-db", path, "-check"); !ok || !strings.Contains(out, "is sound") {
		t.Fatalf("got %q, %q", out, errs)
	}

	// Damage every page behind the two meta pages.
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	for i := 2*4096 + 100; i < len(data); i += 4096 {
		data[i] ^= 0xff
	}
	if err := os.WriteFile(path, data, 0o600); err != nil {
		t.Fatal(err)
	}
	if out, _, ok := command(t, "", "-db", path, "-check"); ok {
		t.Fatalf("damage was not found: %s", out)
	}
}

func TestPasswd(t *testing.T) {
	out, errs, ok := command(t, "secret\n", "passwd", "ann")
	if !ok {
		t.Fatal(errs)
	}
	if strings.Contains(out, "secret") {
		t.Fatal("the line contains the password")
	}
	users, err := server.ReadUsers(strings.NewReader(out))
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := users["ann"]; !ok || len(users) != 1 {
		t.Fatalf("accounts: %v", users)
	}
	for _, name := range []string{"a:b", "#ann", ""} {
		if out, _, ok := command(t, "secret\n", "passwd", name); ok {
			t.Errorf("user name %q was accepted: %s", name, out)
		}
	}
}

func TestServeRefusesOpenDoor(t *testing.T) {
	_, errs, ok := command(t, "", "serve", "-db", filepath.Join(t.TempDir(), "app.db"), "-listen", "0.0.0.0:0")
	if ok || !strings.Contains(errs, "-users") {
		t.Fatalf("got %q", errs)
	}
}
