package avcontrol

import (
	"os"
	"path/filepath"
	"testing"
)

func TestResolvePathOrder(t *testing.T) {
	// Run from an empty folder so no development copy is found by accident.
	dir := t.TempDir()
	old, _ := os.Getwd()
	if err := os.Chdir(dir); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chdir(old) })
	home := t.TempDir()
	t.Setenv("HOME", home)

	t.Setenv("AVCONTROL_CONFIG", "")
	t.Setenv("STREAMING_CONFIG", "")
	if got, want := ResolvePath(), filepath.Join(home, ".config", "streaming", "avcontrol.yaml"); got != want {
		t.Fatalf("default %q want %q", got, want)
	}

	t.Setenv("STREAMING_CONFIG", "/data/streaming/config.json")
	if got, want := ResolvePath(), "/data/streaming/avcontrol.yaml"; got != want {
		t.Fatalf("beside the streaming config %q want %q", got, want)
	}

	if err := os.MkdirAll("avcontrol", 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join("avcontrol", "avcontrol.yaml"), []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	if got, want := ResolvePath(), filepath.Join("avcontrol", "avcontrol.yaml"); got != want {
		t.Fatalf("development copy %q want %q", got, want)
	}

	t.Setenv("AVCONTROL_CONFIG", " \t/tmp/explicit.yaml\t ")
	if got, want := ResolvePath(), "/tmp/explicit.yaml"; got != want {
		t.Fatalf("explicit setting %q want %q", got, want)
	}
}
