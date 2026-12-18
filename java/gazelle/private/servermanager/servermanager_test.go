package servermanager

import (
	"errors"
	"os"
	"testing"
)

func TestShutdownRemovesTemporaryDirectoryWithoutConnection(t *testing.T) {
	tmpRoot := t.TempDir()
	t.Setenv("TMPDIR", tmpRoot)

	manager, err := New("workspace", "info", 1)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(manager.tmpdir) })
	if _, err := os.Stat(manager.tmpdir); err != nil {
		t.Fatalf("temporary directory was not created: %v", err)
	}

	manager.Shutdown()

	if _, err := os.Stat(manager.tmpdir); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("temporary directory still exists after shutdown: %v", err)
	}
}

func TestConnectFailureRemovesTemporaryDirectory(t *testing.T) {
	tmpRoot := t.TempDir()
	t.Setenv("TMPDIR", tmpRoot)

	manager, err := New("workspace", "info", 1)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(manager.tmpdir) })

	_, err = manager.connect(failingJavaparserLocator{})
	if err == nil {
		t.Fatal("Connect succeeded; want locator failure")
	}
	if _, err := os.Stat(manager.tmpdir); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("temporary directory still exists after failed connect: %v", err)
	}
}

type failingJavaparserLocator struct{}

func (failingJavaparserLocator) locateJavaparser([]string) (string, error) {
	return "", errors.New("test locator failure")
}

func (failingJavaparserLocator) startupFlags([]string) []string {
	return nil
}
